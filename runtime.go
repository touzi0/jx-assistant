package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// 后台运行时：会话执行注册表 + 全局事件总线。
// 派发的子任务在独立 goroutine 里跑；主对话的 SSE 断了也不影响执行，
// 进度通过 /api/events 全局事件流推给所有在线前端。
//
// 会话执行（sessionRun）拥有独立于 HTTP 请求的 ctx 与订阅者集合：发送消息的
// 请求只是「接上这条流」，浏览器刷新/关页只断开订阅，执行继续跑完并落库；
// 重新打开页面用 GET /api/sessions/{id}/stream 再接上继续看。只有显式停止
// （POST /stop）或进程退出才会终止执行。

type sessionRun struct {
	ctx       context.Context
	cancel    context.CancelFunc
	startedAt time.Time
	done      chan struct{} // 执行结束即关闭，订阅者据此退出等待

	mu       sync.Mutex
	subs     map[int]chan Event
	nextSub  int
	partial  string // 当前步骤已流出的正文（重连时补发，避免丢半句）
	thinking string // 当前步骤已流出的思考原文
	stopped  bool   // 是否由用户显式停止
	killed   bool   // 是否已被停止看门狗强制终结（执行体迟到醒来后据此跳过终态交代）
	cleanEnd bool   // 本轮是否正常收尾（没出错、没被停止）：收口时据此决定要不要兜底续发队列

	modelAbort *modelAbortEntry // 模型调用进行中的步级打断句柄（插话立即打断用）。只在主循环调模型的窗口内非 nil——工具执行段走 toolStep 的宽限打断
	toolStep   *toolStep        // 当前工具步（工具执行段入口登记、段尾注销）：整条撤回立即取消它；插话则宽限到点才取消它（见 scheduleSteerAbort）

	// 整条撤回（用户收回自己刚发的插话，让这次打扰没发生过）：撤回请求由
	// handleRetract 登记在这里，执行体在步边界（循环顶 / 模型调用返回后 /
	// 每个工具派发前 / 收尾前）消费——删库、广播 retracted、按需续跑。
	retractSeq       int64         // 待处理的撤回起点（用户消息 seq）；0=没有
	retractInterject bool          // 被撤的是插话（origin=interject）：删完后可能要从中断前的状态重新调模型
	retractConsumed  chan struct{} // setRetract 时创建、applyRetract 处理完关闭：handleRetract 据此立刻返回，不用干等执行体收口
	retractResumed   bool          // 最近一次撤回的处理结果：是否续跑了
	cutSeq           int64         // 本轮最近一次被插话打断的半截助手行 seq（0=没有）：撤回紧跟其后的插话时连它一起删

	sess *SessionMeta // 本轮真正持有的会话对象（后台审批提权要落到它身上，见 executeRun）

	// shareTurn 本轮是否由「分享访客」发起（访客经分享链接发的消息/插话）：
	// 真 → 这一轮里跨会话/派发类工具调用期直接拒绝（shareBlockedTools），
	// 且上下文里附加一句「本条来自分享访客」（context.go timeAfter）。只活在
	// 内存里的运行态，不落库。
	shareTurnMu sync.Mutex
	shareTurn   bool
}

// setShareTurn 标记本轮为分享访客触发（shareTurn 的写侧，锁内）。
func (r *sessionRun) setShareTurn(v bool) {
	r.shareTurnMu.Lock()
	r.shareTurn = v
	r.shareTurnMu.Unlock()
}

// isShareTurn 本轮是否分享访客触发（shareTurn 的读侧，锁内）。
func (r *sessionRun) isShareTurn() bool {
	r.shareTurnMu.Lock()
	defer r.shareTurnMu.Unlock()
	return r.shareTurn
}

// PendingMsg 是执行中的一条待生效用户消息：插话（下一步调用模型前注入）
// 或排队（本轮结束后作为独立一轮发送）。放在服务端，刷新页面不丢。
// Kind/Origin 是它落库时的类型与来源（空 = chat，即用户自己发的）；
// AI 助理主管派发注入的需求带 report/task——排队或插话后排到落库，
// 界面照旧按「AI 助理主管说的」渲染成左对齐通知，不会变成用户气泡。
// ToolName 非空 = 这是一条**合成工具回执对**（后台作业/后台询问等的异步
// 结果）：Content 是回执正文（落库为 tool 行），ToolName/ToolArgs 是回显的
// 调用名与参数（落库为 assistant+tool_calls 行），落库收口在 landToolPair。
// 语义＝「当初那次调用的后续结果晚到了」，走与真实工具调用完全相同的
// 消息路径（详见《消息类型规范.md》origin=toolreport）。
type PendingMsg struct {
	ID        string `json:"id"`
	Content   string `json:"content"`
	CreatedAt string `json:"createdAt"`
	Kind      string `json:"kind,omitempty"`
	Origin    string `json:"origin,omitempty"`
	ToolName  string `json:"toolName,omitempty"`
	ToolArgs  string `json:"toolArgs,omitempty"`
}

// PendingState 是某个会话当前的待生效消息快照（随会话详情与事件下发）。
type PendingState struct {
	Steer  []*PendingMsg `json:"steer"`
	Queue  []*PendingMsg `json:"queue"`
	Paused bool          `json:"paused"`        // 队列暂停：本轮结束后排队消息保留不自动发送
	Ver    int64         `json:"ver,omitempty"` // 队列变更版本号（每次增删/排水/暂停都递增）：快照的取值时刻标记，前端只接受比已应用更新的快照——取值早、投递晚的旧快照回放会把已排水的插话重新画成「插话中」虚线框
}

func (a *App) initRuntime() {
	a.runners = map[string]*sessionRun{}
	a.mgrTurns = map[string]mgrTurnGrant{}
	a.mgrTurnGen = map[string]int64{}
	a.subscribers = map[chan Event]bool{}
	a.grants = map[string]*Grant{}
	a.approvals = map[string]*Approval{}
	a.questions = map[string]*UserQuestion{}
	a.remotes = map[string]*remoteClient{}
	a.pendingSteer = map[string][]*PendingMsg{}
	a.pendingQueue = map[string][]*PendingMsg{}
	a.queuePaused = map[string]bool{}
	a.pendVer = map[string]int64{}
	a.runErrors = map[string]runErr{}
	a.stopWatchdog = stopWatchdogDefault // 停止看门狗：协作取消后 3 秒仍未收口就强制终结（测试可缩短）
	a.steerToolWait = steerToolWaitDefault // 插话遇到工具执行：宽限这么久还没结束才取消工具步
	a.steerToolKillWait = steerToolKillWaitDefault // 插话取消工具步后仍不返回的补刀等待（按 PID 强杀工具子进程）
	a.streamKills = map[string]func(){} // 在跑模型流的强断句柄登记（llm.go 注册，硬终结时调用）
	// 受保护路径：助手配置文件本身与数据目录（含 API Key 与会话记录），
	// 任何模式禁访问。注意只保护配置文件本身，不保护其所在目录——默认
	// 工作区就是程序目录，整目录保护会让开箱即用的会话什么都写不了。
	a.protectPaths = []string{}
	if abs, err := filepath.Abs(a.CfgPath); err == nil {
		a.protectPaths = append(a.protectPaths, strings.ToLower(filepath.Clean(abs)))
	}
	if abs, err := filepath.Abs(a.Cfg.DataDir); err == nil {
		a.protectPaths = append(a.protectPaths, strings.ToLower(filepath.Clean(abs)))
	}
}

// beginRun 登记一次会话执行（ctx 独立于发起它的 HTTP 请求）；已在跑则返回 false。
func (a *App) beginRun(id string) (*sessionRun, bool) {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	if _, ok := a.runners[id]; ok {
		return nil, false
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &sessionRun{ctx: ctx, cancel: cancel, startedAt: time.Now(), done: make(chan struct{}),
		subs: map[int]chan Event{}}
	a.runners[id] = r
	a.clearRunError(id)             // 新一轮开始：上一次的报错条自动消失
	_ = a.Store.SetLastStop(id, "") // 侧栏「⚠ 已中断」随之收掉（这一轮正在跑）
	// 新一轮开始：上一轮遗留的「用户已请求停止」标志作废——那一次停止已经收口，
	// 不能再拿来解释这一轮的中断（见 Store.ClearStopPending）
	_ = a.Store.ClearStopPending(id)
	_ = a.Store.UpdateStatus(id, "running")
	a.markRunOwner(id)     // 记下「本实例在跑它」：别的实例启动时不会把它误判成中断
	a.ensureRunHeartbeat() // 有在跑的会话时才起心跳，空闲时零唤醒（见 runowner.go）
	return r, true
}

// liveSession 返回本会话当前那一轮持有的会话对象（没在跑就 nil）。后台审批
// 在别的协程里落地提权时用它：工具执行时读的是这个活对象，只改库里那份，
// 当前这一轮下一步仍按旧档走。
func (a *App) liveSession(id string) *SessionMeta {
	a.runMu.Lock()
	run := a.runners[id]
	a.runMu.Unlock()
	if run == nil {
		return nil
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.sess
}

// finishRun 注销执行、关闭订阅者并置为空闲：按 id 摘注册表里**当前**那一轮。
// 看门狗硬终结（forceStopRun）与少数无执行体引用的调用点用这个入口。
func (a *App) finishRun(id string) {
	a.runMu.Lock()
	r, ok := a.runners[id]
	if ok {
		delete(a.runners, id)
	}
	a.runMu.Unlock()
	if !ok {
		return
	}
	a.closeRun(id, r)
}

// finishRunOf 带执行体身份的收口：只有注册表里还是这一轮（指针相同）才动手。
// 停止看门狗硬终结之后，用户可能立刻开新一轮；卡死的旧执行体迟到醒来再按 id
// 盲摘会把新一轮误摘掉（状态被改回空闲、执行权凭空消失）。按身份对上才收口，
// 对不上说明这一轮已被别人收掉（正常收口 / 硬终结都算），全部动作幂等跳过。
// 执行体自己的 defer 一律走这个入口。
func (a *App) finishRunOf(id string, r *sessionRun) {
	a.runMu.Lock()
	cur, ok := a.runners[id]
	if !ok || cur != r {
		a.runMu.Unlock()
		return
	}
	delete(a.runners, id)
	a.runMu.Unlock()
	a.closeRun(id, r)
}

// closeRun 是 finishRun / finishRunOf 共用的收口体（调用时已从注册表摘下这一轮）：
// 关闭订阅者与 done、取消残余 ctx、置空闲、清归属与停止待收标志、触发交付与
// 兜底续发。
func (a *App) closeRun(id string, r *sessionRun) {
	a.dropManagerTurnOf(id, r) // 经理代批授权随轮撤销（mgrnotify.go）：收口即失去代决窗口
	r.mu.Lock()
	for i, ch := range r.subs {
		close(ch)
		delete(r.subs, i)
	}
	r.mu.Unlock()
	close(r.done)
	r.cancel()
	_ = a.Store.UpdateStatus(id, "idle")
	a.clearRunOwner(id) // 归属随本轮收口一起清掉（下一轮的归属由下一次 beginRun 写）
	// 这一轮已经收口（正常完成 / 用户停止 / 报错都走这里）：待收口的「用户已请求
	// 停止」标志随之作废——停止记录本身保留，历史仍查得出来（Store.StopRecord）
	_ = a.Store.ClearStopPending(id)
	// 本轮结束（正常/停止/报错收口都走这里）：执行已登记的会话后交付。
	// 异步执行避免大文件搬运拖住收口；认领机制保证与启动恢复不重不漏。
	go a.flushDeliveries(id)
	// 收口这一侧兜底续发：本轮已经在收尾、消息却恰好在续发循环走完之后才挤进
	// 队列（派发回报 / 插话 / 前端排队都可能撞上这个窗口）——执行权此刻已从注册
	// 表摘掉，再查一次：还有待发消息就再拉一轮把它发出去，不再出现「消息躺在
	// 队列里、界面上等用户点继续发送」。只认正常收尾＋开关开着；出错或被用户
	// 停止的队列照旧保留给用户处置。
	if r.endedCleanly() && a.queueAutoSendOn() && !a.queuePausedOf(id) && a.hasQueued(id) {
		if m, err := a.Store.Get(id); err == nil {
			log.Printf("[排队] 会话 %s 收口时队列仍有待发消息，自动拉起下一轮", id)
			a.kickQueue(m)
		}
	}
}

// runOf 取会话执行中的运行体；未在执行返回 nil。
func (a *App) runOf(id string) *sessionRun {
	a.runMu.Lock()
	r := a.runners[id]
	a.runMu.Unlock()
	return r
}

// 停止的触发者口径（StopRecord.Actor 的取值）：两种都是「人为叫停」——Kind 一律
// 记 stopByUser（重启恢复据此按人为停止认，而不是当成服务重启那种意外中断），
// 区别只在落库说明与回报首句里怎么称呼触发者。
const (
	stopActorUser      = "user"      // 用户亲自点界面上的停止按钮（POST /stop → App.stopRun）
	stopActorAssistant = "assistant" // AI 助理主管按用户指示代停（stop_session 工具 → App.stopRunBy）
)

// stopActorLabel 停止触发者的中文称呼（回报首句用）。
func stopActorLabel(actor string) string {
	if actor == stopActorAssistant {
		return "AI 助理主管（受用户指示）"
	}
	return "用户"
}

// stopTriggerNote 触发方式的一句话说明：落库的 StopRecord.Note 与回报首句共用
// 同一份文案，两处口径不会漂。
func stopTriggerNote(actor string) string {
	if actor == stopActorAssistant {
		return "AI 助理主管按用户指示代停（等效用户点停止按钮）"
	}
	return "用户点击停止按钮"
}

// stopRun 请求停止会话执行（人工点「停止」按钮的入口：POST /api/sessions/{id}/stop
// → handleStop）。分级停止：先协作式取消（模型流、工具、等待都会收到 ctx 取消），
// 3 秒仍未收口由停止看门狗强制终结（见 watchStop/forceStopRun）；并连带终止该
// 会话全部后台作业——停止要彻底：作业的 ctx 独立挂 Background()（跨轮存活是它的
// 常态），不在这里一并取消的话，停止后会话看着空闲、作业还在后台跑（见 jobs.go
// 的 stopSessionJobs）。同理连带作废挂着的待审批计划（后台计划归属会话不归属轮，
// 见 voidPlansOnStop）。
// 同时把「人为停止」这件事落库（见 store.go 的 StopRecord）：只记内存的话，
// 服务一重启意图就丢了，启动恢复把「用户主动叫停」误报成「服务重启中断」，
// AI 助理主管据此还会重新派发/续跑用户已经叫停的任务。
func (a *App) stopRun(id string) bool {
	return a.stopRunBy(id, stopActorUser, stopTriggerNote(stopActorUser))
}

// voidPlansOnStop 是停止的连带动作（stopRunBy 调用，用户点停止 / AI 助理主管代停 /
// 「取消计划」都走这里）：作废该会话挂着的待审批计划（interact.go 的
// voidPendingPlans——后台计划与重启遗留的那份在这里收；普通计划在等的由本轮
// ctx 取消收口，工具结果自带说明）。回执只落库不叫醒：停止之后不该再为一句
// 「已取消」拉起一轮，也不往暂停后余下的排队里塞东西，模型下次被调时看到即可。
// 本轮正在收尾时（工具结果等行还在写）等它收口再落，不插进它正在写的工具配对
// 中间。返回是否真有计划被作废（空闲会话的停止据此也算成功）。
func (a *App) voidPlansOnStop(id string) bool {
	m, err := a.Store.Get(id)
	if err != nil {
		return false
	}
	pairs := a.voidPendingPlans(m, planVoidByStop)
	if len(pairs) == 0 {
		return false
	}
	land := func() {
		for _, pm := range pairs {
			a.landToolPair(m, pm, nil)
		}
	}
	if r := a.runOf(id); r != nil {
		go func() {
			<-r.done
			land()
		}()
		return true
	}
	land()
	return true
}

// stopRunBy 是带**触发者**的停止入口：停止动作与 stopRun 完全一致（同一套协作式
// 取消 + 终止该会话后台作业 + 停止原因落库），只有落库的 Actor/Note 不同——人工点
// 按钮走 stopActorUser，AI 助理主管的 stop_session 工具按用户指示代停走
// stopActorAssistant。这样「谁把任务停了」在停止记录、重启恢复与派发回报里都分得开
// （两者都算人为叫停：Kind 都是 stopByUser，不会被当成故障而重新派发）。
func (a *App) stopRunBy(id, actor, note string) bool {
	jobsKilled := a.stopSessionJobs(id)
	plansVoided := a.voidPlansOnStop(id)
	r := a.runOf(id)
	if r == nil {
		// 执行体不在跑但作业 / 待审批计划还在：终止了作业、收掉了计划也算停止成功
		return jobsKilled > 0 || plansVoided
	}
	r.mu.Lock()
	first := !r.stopped // 连点停止只记一次，不把计数打花
	r.stopped = true
	r.mu.Unlock()
	if first {
		nowMS := time.Now().UnixMilli()
		if strings.TrimSpace(note) == "" {
			note = stopTriggerNote(actor)
		}
		_ = a.Store.SetStopRecord(id, StopRecord{
			Kind: stopByUser, Actor: actor, At: now(), AtMs: nowMS,
			Manual: true, // 这一轮还没收口：重启恢复按「人为停止」优先认它
			Note:   note,
		})
		log.Printf("[停止] 会话 %s 由%s请求停止（停止原因已落库，重启后仍可查）", id, stopActorLabel(actor))
	}
	r.cancel()
	// 停止看门狗：协作取消只是「请求」，不保证生效——模型流/工具卡死不响应
	// ctx 时，会话会永远停在「停止中」。首次停止请求时挂一个兜底定时器，到点
	// 仍未见收口就强制终结，保证停止请求最终必然生效（见 watchStop）。
	if first {
		go a.watchStop(id, r)
	}
	return true
}

// stopWatchdogDefault 停止看门狗的默认等待：协作取消发出后等这么久仍未收口，
// 就升级为强制终结。取消传播到收口正常在亚秒级（模型流读被 transport 掐断、
// 子进程被 Kill、等待走 ctx.Done），3 秒只兜「卡死不响应取消」的极端情况。
const stopWatchdogDefault = 3 * time.Second

// watchStop 是停止的看门狗（stopRunBy 在首次停止请求时启动）：先给协作取消
// 一个收口的窗口——执行体正常收口会关闭 done，这里就地退出、什么都不做；
// 到点仍在注册表里（且还是同一轮）说明取消没能让执行体停下来（模型流/工具
// 卡死不响应 ctx），升级为强制终结（forceStopRun）。分级停止保证「点停止」
// 最终必然生效，会话不会永远停在「停止中」。
func (a *App) watchStop(id string, r *sessionRun) {
	delay := a.stopWatchdog
	if delay <= 0 {
		delay = stopWatchdogDefault
	}
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-r.done: // 协作取消已生效、执行体自行收口
		return
	case <-t.C:
	}
	// 只处理还是同一轮的情况：等待期间若已收口又开了新一轮（指针不同），
	// 新一轮不是这次停止请求的对象，绝不动它。
	if a.runOf(id) != r {
		return
	}
	a.forceStopRun(id, r)
}

// forceStopRun 强制终结一轮对取消无响应的执行（分级停止的第二级）：
//  1. 再发一次取消（幂等）；
//  2. 强制断开该会话在跑的模型流连接（不依赖 ctx 的硬断，见 killSessionStreams）；
//  3. 终止该会话仍在跑的后台作业与子进程（协作阶段已发过取消，这里对还没
//     死的按 PID 补刀，见 killSessionChildren）；
//  4. 强制收口（finishRun：摘注册表、关闭订阅者、置空闲、清归属）——之后
//     执行体再醒来，finishRunOf 认出注册表里已不是自己，收口幂等空转，
//     不会把状态改回去；终态交代被 wasKilled 拦住，不再写库发事件。
//
// 只动这一个会话：其他正在执行的会话、发布流程（隔离目录构建）一概不碰。
func (a *App) forceStopRun(id string, r *sessionRun) {
	if !r.markKilled() {
		return // 已被终结过（并发触发）
	}
	delay := a.stopWatchdog
	if delay <= 0 {
		delay = stopWatchdogDefault
	}
	log.Printf("[停止] 会话 %s 协作取消 %v 后仍未收口，强制终结：断模型流、终止子进程与后台作业、置为停止态", id, delay)
	r.cancel()
	a.killSessionStreams(id)
	a.stopSessionJobs(id)
	killSessionChildren(id)
	// 硬终结的键释放兜底：执行体卡死（多半卡在桌面连接器调用上）不再走
	// executeRun 的终态收口，这里补一次。此刻该会话的 MCP 调用可能还挂着
	// （desktopCalls>0，让路），等它 120 秒超时后 mcpclient 杀进程时会用
	// force 版再兜一次——两层总有一层接得住。
	releaseStuckKeys("force_stop")
	a.finishRun(id) // 此刻注册表里还是这一轮，等价于按身份收口
	// 中断卡片（进上下文、带「继续」）：硬终结路径执行体不会再交代终态，由这里落
	if m, err := a.Store.Get(id); err == nil {
		a.landUserSide(m, stopCardText(a.stopRecordOf(id), now()), kindReport, "interrupt", nil)
	}
	// 执行体不会再来交代终态（wasKilled 拦住），由这里代发：前端立即见到
	// 停止完成、会话回到可交互的空闲态
	a.broadcast(Event{Type: "stopped", SessionID: id})
	a.broadcast(Event{Type: "session_updated", SessionID: id})
}

// registerStreamKill 登记该会话当前模型流的强制断开器（agent.go 的流回调注册，
// llm.go streamChatOnce 在拿到响应体时建立）。同一会话同一时刻只有一条在跑的
// 模型流（主循环串行调用），后注册的覆盖先注册的。
func (a *App) registerStreamKill(id string, abort func()) {
	a.streamKillMu.Lock()
	a.streamKills[id] = abort
	a.streamKillMu.Unlock()
}

// clearStreamKill 注销该会话的模型流断开器（流正常结束时调用）。
func (a *App) clearStreamKill(id string) {
	a.streamKillMu.Lock()
	delete(a.streamKills, id)
	a.streamKillMu.Unlock()
}

// modelAbortEntry 是一次模型调用的打断句柄：beginModelStream 创建、模型调用
// 结束时经 end() 按身份注销。为什么带身份：强停收口与新轮开跑之间存在竞态
// 窗口，迟到醒来的旧循环不能误清注册表里已属于新一轮的句柄。
type modelAbortEntry struct {
	r      *sessionRun
	cancel context.CancelFunc
}

// beginModelStream 登记该会话当前模型调用的步级取消器（RunAgent 每次调模型前
// 注册、调用结束注销）。插话到达时 kickModelStream 用它掐断当前模型流，让
// 插话立即生效——而不是等模型把这轮思考/正文全部吐完。cancel 独立于 run.ctx：
// 只取消本步的模型调用，主循环继续（带着插话重组上下文重调）；用户停止仍走
// run.ctx 取消，两者不混。会话不在执行注册表里（直接调 RunAgent 的测试等
// 场景）时返回 nil，kick 静默无效、插话照旧走下一步注入。
func (a *App) beginModelStream(id string, cancel context.CancelFunc) *modelAbortEntry {
	r := a.runOf(id)
	if r == nil {
		return nil
	}
	e := &modelAbortEntry{r: r, cancel: cancel}
	r.mu.Lock()
	r.modelAbort = e
	r.mu.Unlock()
	return e
}

// end 注销本次注册（模型调用结束、即将进入工具执行段时调用）。注册表里的
// 句柄必须还是自己（见 modelAbortEntry 的身份说明）才清。
func (e *modelAbortEntry) end() {
	if e == nil {
		return
	}
	e.r.mu.Lock()
	if e.r.modelAbort == e {
		e.r.modelAbort = nil
	}
	e.r.mu.Unlock()
}

// kickModelStream 打断该会话正在进行的模型调用（若有）：插话/撤回入队后调用。
// 不在模型调用中（工具执行段 / 会话空闲 / 已收口）就是空操作——插话走
// kickForSteer 的宽限打断，撤回走 cancelToolStep 立即取消工具步。
func (a *App) kickModelStream(id string) {
	r := a.runOf(id)
	if r == nil {
		return
	}
	r.mu.Lock()
	e := r.modelAbort
	r.mu.Unlock()
	if e != nil {
		e.cancel()
	}
}

// kickForSteer 是「插话入队后」的统一打断入口（pushPending / 提前为插话都走
// 这里）：模型调用中立即掐断当前流（原行为不变）；工具执行中给宽限——
// 先不打断，等 steerToolWait（5 秒）工具还没结束才取消当前工具步。
func (a *App) kickForSteer(id string) {
	r := a.runOf(id)
	if r == nil {
		return
	}
	r.mu.Lock()
	model, step := r.modelAbort, r.toolStep
	r.mu.Unlock()
	if model != nil {
		model.cancel()
		return
	}
	if step != nil {
		a.scheduleSteerAbort(id, step)
	}
}

// ---------- 插话遇到工具执行：宽限后打断（与停止同一套 ctx 取消） ----------
//
// 设计意图（2026-12-15 用户口径）：插话来时如果正在跑命令（下载等待、长命令），
// 不能像原来那样一直等它自己结束；但也不能一插话就杀——大多数命令两三秒就
// 完了，正常跑完再注入插话最好。所以分两级：
//  1. 插话入队后先给工具一个宽限期（steerToolWaitDefault=5 秒：比停止看门狗
//     的 3 秒多等 2 秒，覆盖常见的 2-3 秒短命令）；期间命令自己结束 → 照旧在
//     下一步调用模型前注入，正常完成、不打断；
//  2. 宽限到点仍在跑 → 取消当前工具步（与停止/撤回同一套 ctx 取消：
//     exec.CommandContext 的 cmd.Cancel 按 Job Object 整树终止子进程），工具
//     结果带「用户插话，工具执行被中止」落库，用户的话紧接着注入、本轮继续；
//  3. 取消后再等 steerToolKillWaitDefault（2 秒）工具仍不返回 → 按 PID 对仍在
//     跑的工具子进程补刀（停止看门狗第二级的单步版，只动工具子进程、不动
//     后台作业）。
//
// 若宽限期内用户把插话撤回/编辑移出了队列（队列已空），到点不打断工具。
const (
	steerToolWaitDefault     = 5 * time.Second
	steerToolKillWaitDefault = 2 * time.Second
)

// toolStep 是一次工具执行段的登记（主循环进入工具段时 beginToolStep，段尾
// end）：把「取消当前工具步」的句柄与插话的宽限定时器收在一处，段尾统一收口
// （停定时器、注销、取消 ctx），迟到到点的定时器看到 closed 直接空转。
type toolStep struct {
	r      *sessionRun // 不在执行注册表里（直接调 RunAgent 的测试）时为 nil
	cancel context.CancelFunc

	mu         sync.Mutex
	closed     bool
	steerAbort bool // 本步是被插话宽限到点取消的（与撤回的立即取消区分）
	steerTimer *time.Timer
	killTimer  *time.Timer
}

// beginToolStep 登记当前工具步（工具执行段入口调用）。
func (r *sessionRun) beginToolStep(cancel context.CancelFunc) *toolStep {
	s := &toolStep{cancel: cancel}
	if r == nil {
		return s
	}
	s.r = r
	r.mu.Lock()
	r.toolStep = s
	r.mu.Unlock()
	return s
}

// end 工具段结束：注销登记、停掉还没到点的定时器、取消本步 ctx（幂等）。
func (s *toolStep) end() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.closed = true
	if s.steerTimer != nil {
		s.steerTimer.Stop()
		s.steerTimer = nil
	}
	if s.killTimer != nil {
		s.killTimer.Stop()
		s.killTimer = nil
	}
	s.mu.Unlock()
	if s.r != nil {
		s.r.mu.Lock()
		if s.r.toolStep == s {
			s.r.toolStep = nil
		}
		s.r.mu.Unlock()
	}
	s.cancel()
}

// steerAborted 本步是否因插话宽限到点被取消（主循环据此给工具调用补
// 「用户插话，工具执行被中止」的结尾，而不是按撤回把结果丢掉）。
func (s *toolStep) steerAborted() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.steerAbort
}

// isClosed 工具段是否已结束（定时器到点时的复核）。
func (s *toolStep) isClosed() bool {
	if s == nil {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// scheduleSteerAbort 插话到达且当前在工具执行段：起宽限计时，到点仍在跑才
// 取消本步。同一步多条插话只按第一条的到点时间算一次。
func (a *App) scheduleSteerAbort(sessionID string, s *toolStep) {
	wait := a.steerToolWait
	if wait <= 0 {
		wait = steerToolWaitDefault
	}
	killWait := a.steerToolKillWait
	if killWait <= 0 {
		killWait = steerToolKillWaitDefault
	}
	s.mu.Lock()
	if s.closed || s.steerAbort || s.steerTimer != nil {
		s.mu.Unlock()
		return
	}
	s.steerTimer = time.AfterFunc(wait, func() {
		// 插话可能在宽限期内被撤回/编辑移出了队列：没有待生效插话就不打断工具。
		// 清掉计时器后复核一次：若是清空前一刻刚来了新插话（它的 schedule 看到
		// 旧计时器还在就跳过了），这里替它重新起表，不丢宽限打断。
		if !a.hasPendingSteer(sessionID) {
			s.mu.Lock()
			if !s.closed {
				s.steerTimer = nil
			}
			s.mu.Unlock()
			if !s.isClosed() && a.hasPendingSteer(sessionID) {
				a.scheduleSteerAbort(sessionID, s)
			}
			return
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return
		}
		s.steerAbort = true
		s.steerTimer = nil
		s.mu.Unlock()
		log.Printf("[插话] 会话 %s 正在执行的工具已等 %v 仍未结束，取消当前工具步（与停止同一套取消，子进程整树终止）", sessionID, wait)
		s.cancel()
		s.mu.Lock()
		if !s.closed {
			s.killTimer = time.AfterFunc(killWait, func() {
				s.mu.Lock()
				closed := s.closed
				if !closed {
					s.killTimer = nil
				}
				s.mu.Unlock()
				if closed {
					return
				}
				n := killSessionToolChildren(sessionID)
				log.Printf("[插话] 会话 %s 取消后 %v 工具仍未返回，按进程树补刀终止 %d 个子进程", sessionID, killWait, n)
				s.cancel()
			})
		}
		s.mu.Unlock()
	})
	s.mu.Unlock()
}

// hasPendingSteer 会话插话队列里是否还有待生效消息（宽限到点时的复核）。
func (a *App) hasPendingSteer(sessionID string) bool {
	a.pendMu.Lock()
	defer a.pendMu.Unlock()
	return len(a.pendingSteer[sessionID]) > 0
}

// killSessionToolChildren 是插话取消工具步后的补刀（停止看门狗第二级的单步版）：
// 按 PID 强杀该会话登记在册、仍在跑的工具子进程（后台作业是跨轮的独立资源，
// 不随插话打断——排除 Label=job:* 的登记项）。返回补刀的进程数。
func killSessionToolChildren(id string) int {
	childRegMu.Lock()
	mine := []*childRun{}
	for _, c := range childReg {
		if c.SessionID == id && c.Exit() == "" && c.PID > 0 && !strings.HasPrefix(c.Label, "job:") {
			mine = append(mine, c)
		}
	}
	childRegMu.Unlock()
	for _, c := range mine {
		killChildTree(c.PID)
		c.setExit("被插话打断（强制终止）")
	}
	return len(mine)
}

// killSessionStreams 强制断开该会话在跑的模型流连接。ctx 取消本应让 HTTP 流
// 中断（请求挂在 run.ctx 上），这里是硬终结的第二重保险：万一某条流不响应
// 取消，直接关闭响应体，读流立刻以错误返回。
func (a *App) killSessionStreams(id string) {
	a.streamKillMu.Lock()
	abort := a.streamKills[id]
	delete(a.streamKills, id)
	a.streamKillMu.Unlock()
	if abort != nil {
		abort()
	}
}

// ---------- 整条撤回（用户收回自己刚发的消息，让这次打扰没发生过） ----------
//
// 设计意图：用户本不想打断模型，却不小心发了一条插话——要能把它收回来，让模型
// 顺着之前的路继续调用，等于这次打扰没发生。撤回不是「停止 + 删除 + 重新开始」
// 的拼接：执行体不收口、不落停止记录、不向派发方回报，只是在步边界把 seq 起的
// 行删掉，再按删完的历史重新组装上下文调模型。模型看到的就是插话前那一刻的
// 历史，被打断的那一步重新来过。
//
// 分工：handleRetract 负责校验、登记（setRetract）、掐当前模型流 / 取消当前工具步，
// 然后等执行体消费；执行体在步边界调 applyRetract。执行体若在消费前就收口了
// （竞态窗口极小），handler 自己兜底删库（空闲口径：删了就完，不续跑）。

// errRetracted 是「本轮开头那条用户消息被整条撤回」的收尾哨兵：没有"之前的路"
// 可续，本轮就此结束——不是报错（不进报错条）、不是停止（不留停止记录与标记）。
var errRetracted = errors.New("本轮消息已被撤回")

// setRetract 登记一条待处理的撤回（幂等覆盖：同一时刻只会有一条），返回「已被
// 执行体处理」的信号通道（handler 等它，不用干等执行体收口）。interject=被撤的是
// 插话；要不要续跑在 applyRetract 里按删完后的历史尾巴再判一次。
func (r *sessionRun) setRetract(seq int64, interject bool) <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.retractSeq, r.retractInterject = seq, interject
	r.retractConsumed = make(chan struct{})
	return r.retractConsumed
}

// takeRetract 取走待处理的撤回（没有返回 0）。
func (r *sessionRun) takeRetract() (int64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	seq, interject := r.retractSeq, r.retractInterject
	r.retractSeq, r.retractInterject = 0, false
	return seq, interject
}

// finishRetract 执行体处理完撤回后叫醒等待的 handler，并留下续跑与否的结果。
func (r *sessionRun) finishRetract(resumed bool) {
	r.mu.Lock()
	r.retractResumed = resumed
	ch := r.retractConsumed
	r.retractConsumed = nil
	r.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

func (r *sessionRun) retractResumedFlag() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.retractResumed
}

func (r *sessionRun) hasRetract() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.retractSeq > 0
}

// setCutSeq 记下本轮最近一次被插话打断的半截助手行（打断分支落库后调用）。
func (r *sessionRun) setCutSeq(seq int64) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.cutSeq = seq
	r.mu.Unlock()
}

// cancelToolStep 取消该会话正在执行的工具步（整条撤回用，立即取消）：工具收到
// ctx 取消尽力收手（与停止同一套取消语义），主循环在工具段退出后处理撤回。
// 不在工具段就是空操作（模型调用中由 kickModelStream 负责）。
func (a *App) cancelToolStep(id string) {
	r := a.runOf(id)
	if r == nil {
		return
	}
	r.mu.Lock()
	s := r.toolStep
	r.mu.Unlock()
	if s != nil {
		s.cancel()
	}
}

// retractFrom 算出撤回的实际删除起点并删库：被撤的插话若紧跟在本轮某次被打断
// 的半截助手行之后，连半截一起删——留着它，模型会看到「自己被打断过」却没插话，
// 打扰就没消失干净。多条插话同批落地时只有第一条紧跟着半截，撤后面的保留半截
// （那是前一条插话引起的打断，该留）。返回删除起点与条数。
func (a *App) retractFrom(sess *SessionMeta, run *sessionRun, seq int64) (int64, int) {
	from := seq
	if run != nil {
		run.mu.Lock()
		cut := run.cutSeq
		run.mu.Unlock()
		if cut > 0 && cut < seq {
			if first, ok := a.Store.FirstUserSeqAfter(sess.ID, cut); ok && first == seq {
				from = cut
			}
		}
	}
	removed, err := a.Store.TruncateFrom(sess.ID, from)
	if err != nil {
		log.Printf("[撤回] 会话 %s 删除 seq>=%d 失败: %v", sess.ID, from, err)
		return from, 0
	}
	// 那一轮已经不存在了：报错条与侧栏「⚠ 已中断」随之收掉
	a.clearRunError(sess.ID)
	_ = a.Store.SetLastStop(sess.ID, "")
	a.auditWrite(sess, map[string]any{"type": "retract", "seq": seq, "from": from, "removed": removed})
	return from, removed
}

// applyRetract 执行体在步边界消费待处理的撤回：删库、把 retracted 推给前端
// （本地同步截断、清半截流式）。返回 true=已处理且应续跑；false=没有待处理的撤回，
// 或不该续跑（调用方据此结束本轮）。
//
// 续跑的判定：被撤的是插话，且删完之后历史的尾巴不是助手行。尾巴是助手行＝上一轮
// 已经答完（这条插话是上一轮收口后才落地、作为独立一轮发出去的——排队/转排队的
// 插话就是这种），撤掉它只是把这一问去掉，不能再调模型（否则模型会对着已答完的
// 上下文再冒出一句）；尾巴是用户行 / 工具结果 / 系统通知＝上一轮停在半路，模型
// 该从那里接着做。
func (a *App) applyRetract(sess *SessionMeta, run *sessionRun, emit func(Event)) bool {
	seq, interject := run.takeRetract()
	if seq <= 0 {
		return false
	}
	from, _ := a.retractFrom(sess, run, seq)
	resume := interject && a.Store.LastChatRoleBefore(sess.ID, from) != "assistant"
	log.Printf("[撤回] 会话 %s 已撤回 seq=%d（删除自 seq=%d 起），%s", sess.ID, seq, from,
		map[bool]string{true: "从中断前重新调模型", false: "本轮结束"}[resume])
	if emit != nil {
		emit(Event{Type: "retracted", Seq: from})
	}
	run.finishRetract(resume)
	return resume
}

// stopReportHead 组织「这一轮被停掉」的派发回报首句（见 runSubAgent 的 stopped
// 分支）：触发者与触发方式分开写（人工点按钮 / AI 助理主管按用户指示代停），但
// 「已由用户手动停止」这个说法必须原样保留——上游提示词（agent.go 的
// assistantPrompt「回报里的中断原因必须照着认」）与重启恢复（runowner.go 的
// reapInterruptedSession）都按这句话认「人为叫停」，措辞一漂就会有人把它当成
// 意外中断而重新派发。
func stopReportHead(sub *SessionMeta, rec StopRecord, at string, rounds, steps int) string {
	note := strings.TrimSpace(rec.Note)
	if note == "" {
		note = stopTriggerNote(rec.Actor)
	}
	return "【派发回报】任务会话「" + sub.Title + "」（" + sub.ID + "）已由用户手动停止（" + note +
		"，停止时间 " + at + "｜触发者：" + stopActorLabel(rec.Actor) + "｜进度：见下方摘要（共 " +
		itoa(rounds) + " 轮 / " + itoa(steps) + " 步））。这是用户主动叫停，不是异常中断、不是故障。"
}

// ---------- 中断卡片（用户停止 / 服务重启共用） ----------
//
// 设计意图：中断——不管是用户点的还是服务重启——可能落在思考到一半、输出到一半、
// 工具执行到一半，卡片要让模型知道「这是中途停止的，不是它自己答完了」。卡片进
// 上下文（发给模型的是 user 消息），前端渲染成左侧虚线通知块；卡上的「继续」按钮
// 只是快捷方式——替用户发一条「继续」消息，走正常发送路径，没有别的逻辑。

// stopCardText 用户停止卡片全文：照停止记录写触发者与停止原因（人工点按钮与
// AI 助理主管代停分得开，与派发回报首句同一份口径）。
func stopCardText(rec StopRecord, at string) string {
	actor := strings.TrimSpace(rec.Actor)
	if actor == "" {
		actor = stopActorUser
	}
	note := strings.TrimSpace(rec.Note)
	if note == "" {
		note = stopTriggerNote(actor)
	}
	return "【用户中断】" + stopActorLabel(actor) + "在 " + at + " 停止了执行（" + note + "）。"
}

// cutCardText 传输中断卡片全文：模型输出到一半流断了、自动重试都没接上。说清
// 原因与时间。与用户停止卡同款（origin=interrupt、尾部挂「继续」）——两者的共同点
// 就是"这一步没有完整执行完"。
func cutCardText(cause error, at string) string {
	reason := truncateRunes(strings.Join(strings.Fields(cause.Error()), " "), 160)
	return "【执行中断】模型输出在传输中途断开，自动重试 " + itoa(modelTries) + " 次仍未接上（原因：" +
		reason + "；时间 " + at + "）。"
}

// stopRecordOf 读会话最近一条人为停止记录；没有就按用户点停止按钮认。
func (a *App) stopRecordOf(id string) StopRecord {
	if rec := a.Store.GetStopRecord(id); rec.Kind == stopByUser {
		return rec
	}
	return StopRecord{Kind: stopByUser, Actor: stopActorUser}
}

// publish 把一个执行事件发给该会话的全部订阅者（订阅者跟不上就丢帧，绝不阻塞执行）。
func (r *sessionRun) publish(ev Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, ch := range r.subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

// observe 记录当前步骤已流出的正文/思考，供重连补发。
func (r *sessionRun) observe(ev Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch ev.Type {
	case "delta":
		r.partial += ev.Delta
	case "reasoning":
		r.partial += ""
		r.thinking += ev.Delta
	case "message", "done", "retry", "retracted":
		r.partial, r.thinking = "", ""
	}
}

// snapshot 取当前进行中的流式文本（重连时先补上，再接后续增量）。
func (r *sessionRun) snapshot() (string, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.partial, r.thinking
}

// subscribe 订阅该执行的后续事件；返回的收尾函数必须调用（断开订阅）。
func (r *sessionRun) subscribe() (chan Event, func()) {
	ch := make(chan Event, 128)
	r.mu.Lock()
	id := r.nextSub
	r.nextSub++
	r.subs[id] = ch
	r.mu.Unlock()
	return ch, func() {
		r.mu.Lock()
		if _, ok := r.subs[id]; ok {
			delete(r.subs, id)
			close(ch)
		}
		r.mu.Unlock()
	}
}

// IsRunning 判断会话是否在执行（内存注册表为准，数据库状态只作启动恢复用）。
func (a *App) IsRunning(id string) bool {
	return a.runOf(id) != nil
}

// broadcast 向所有在线前端广播事件（无订阅者时丢弃，不阻塞）。
func (a *App) broadcast(ev Event) {
	a.evtMu.Lock()
	defer a.evtMu.Unlock()
	for ch := range a.subscribers {
		select {
		case ch <- ev:
		default: // 订阅者跟不上就丢帧，事件流只做进度通知
		}
	}
}

// pushPending 记下一条待生效消息：mode=steer 插话（下一步调用模型前注入），
// 其他按排队（本轮结束后作为独立一轮发送）。kind/origin 决定它落库后的身份
// （空 = chat，即用户自己发的；AI 助理主管派发注入的传 report/task）。
// steer 入队后走 kickForSteer：模型正在思考/吐正文就立即掐断，主循环下一步
// 带着插话重组重调；工具执行中则宽限 5 秒（steerToolWaitDefault），正常跑完
// 就照旧注入，宽限到点还没结束才取消工具步、强制打断并注入——所有插话入口
// （用户 interject、排队坞提前、AI 派发投递）在此统一生效。
func (a *App) pushPending(sessionID, mode, content, kind, origin string) *PendingMsg {
	return a.pushPendingMsg(sessionID, mode, &PendingMsg{Content: content, Kind: kind, Origin: origin})
}

// pushPendingMsg 是 pushPending 的完整形态：待生效项由调用方整体构造
// （合成工具回执对带 ToolName/ToolArgs，见 PendingMsg），入队与 kick 行为
// 与 pushPending 完全一致——回执对与普通插话共用同一套时机语义。
func (a *App) pushPendingMsg(sessionID, mode string, pm *PendingMsg) *PendingMsg {
	a.enqueuePending(sessionID, mode, pm)
	if mode == "steer" {
		a.kickForSteer(sessionID)
	}
	a.broadcastPending(sessionID)
	return pm
}

// enqueuePending 是 pushPendingMsg 的「只入队、不 kick、不广播」那一半：登记待
// 生效项并抬版本号。多条要一起进插话队列时用 pushPendingBatch（入队完再统一
// kick + 广播），避免第一条的 kick 把主循环提前叫醒排水、后面的还没进队。
func (a *App) enqueuePending(sessionID, mode string, pm *PendingMsg) {
	pm.ID = newID()
	pm.CreatedAt = now()
	a.pendMu.Lock()
	if mode == "steer" {
		a.pendingSteer[sessionID] = append(a.pendingSteer[sessionID], pm)
	} else {
		a.pendingQueue[sessionID] = append(a.pendingQueue[sessionID], pm)
	}
	a.bumpPendingLocked(sessionID)
	a.pendMu.Unlock()
}

// pushPendingBatch 一次入队多条待生效项（保持顺序），插话模式只在最后 kick 一次：
// 用户的话与「计划已取消」的回执对必须同一步到达模型——分两次 push 的话，第一次
// 的 kick 会在作废完成之前就叫醒主循环排水，用户的话先到、回执没到，模型白跑
// 一轮再被打断（handleInterject 的后台计划路径）。
func (a *App) pushPendingBatch(sessionID, mode string, pms []*PendingMsg) {
	if len(pms) == 0 {
		return
	}
	for _, pm := range pms {
		a.enqueuePending(sessionID, mode, pm)
	}
	if mode == "steer" {
		a.kickForSteer(sessionID)
	}
	a.broadcastPending(sessionID)
}

// delivery 是一次投递的结果：Started=true 表示消息已落库并已占住执行权
// （Run 是执行权句柄，由调用方接上自己的执行体）；Started=false 表示目标会话
// 正在执行、消息已进待生效队列，Mode 是排队还是插话。
type delivery struct {
	Started bool
	Run     *sessionRun
	Mode    string
}

// deliverToSession 是「往会话里投递一条用户侧消息」的统一收口：前端发消息
// （handleChat / handleInterject）与 AI 助理主管派发注入共用同一套语义——空闲就
// 落库并占住执行权，执行中一律**插话**：AI 发话（派发回报、求助、待办转达、
// 转达需求）要的是对方立刻看到，排队等下一轮既滞后也传不上话。用户自己在
// 执行中发消息才按其「对话中途发送行为」设置选排队/插话（handleInterject）。
// kind/origin 决定消息身份（chat=用户气泡，aiuser=AI 发出的用户消息，
// report=系统通知），语义上的差异只体现在这里，投递行为完全一致。
func (a *App) deliverToSession(m *SessionMeta, content, kind, origin string) *delivery {
	lock := a.sessLock(m.ID)
	lock.Lock()
	defer lock.Unlock()
	// 执行中：一律插话（与 handleInterject 同一套队列与落库时机）
	if a.IsRunning(m.ID) {
		a.pushPending(m.ID, "steer", content, kind, origin)
		return &delivery{Mode: "steer"}
	}
	run, ok := a.beginRun(m.ID)
	if !ok { // 极小概率竞态：刚被别的入口占住，同样插话（注入它接下来的一步）
		a.pushPending(m.ID, "steer", content, kind, origin)
		return &delivery{Mode: "steer"}
	}
	a.landUserSide(m, content, kind, origin, nil)
	return &delivery{Started: true, Run: run}
}

// deliverToSessionNoKick 是「投递但绝不拉起执行」的变体（人为叫停的回报专用）：
// 目标会话忙则照常插话进它正在执行的那一轮（那是它自己已在跑的一轮，下一次
// 调用模型前注入——不是我们拉起的）；空闲则**只落库**，不占执行权、不起汇报轮。
// 为什么叫停要走它：用户刚把任务停掉，AI 助理主管不该被这条回报自动叫醒——那是
// 它自作主张（重新派发/续跑）的来源；用户下次与它对话时自然看到回报（见
// stop_session_test.go 的验收：回报必须落库、但主对话不得自动起轮）。投递路径
// 仍然唯一（同一把会话锁、同一个 landUserSide/pushPending），与 deliverToSession
// 只差「空闲时是否占住执行权」一件事，不存在第三条旁路。
func (a *App) deliverToSessionNoKick(m *SessionMeta, content, kind, origin string) {
	lock := a.sessLock(m.ID)
	lock.Lock()
	defer lock.Unlock()
	if a.IsRunning(m.ID) {
		a.pushPending(m.ID, "steer", content, kind, origin)
		return
	}
	a.landUserSide(m, content, kind, origin, nil)
}

// originToolReport 是合成工具回执对两行（assistant+tool_calls / tool）的
// origin 标记：后台异步完成的回执以「当初那次调用的后续结果」形态回到会话，
// 前端据此强制按普通工具行折叠（不升格计划卡/子任务卡），详见《消息类型规范.md》。
const originToolReport = "toolreport"

// landToolPair 是合成工具回执对落库的唯一收口：assistant（tool_calls，函数名
// 与参数由回执构造方回显）+ 紧随的 tool（回执正文）两行 kind=chat。与真实
// 工具调用同路径：组装层原样进上下文（配对由 repairToolPairing 兜底）、前端
// 按工具行折叠、repairDanglingToolCalls 视为已配对。emit 为空走全局广播
// （空闲投递），否则走本轮订阅通道（插话注入，与 landUserSide 同口径）。
// 侧栏活动时间按 touchesActivity 纪律不刷新（工具结果不算会话活动；唤醒轮
// 的最终输出照常刷新）。
func (a *App) landToolPair(m *SessionMeta, pm *PendingMsg, emit func(Event)) {
	args := strings.TrimSpace(pm.ToolArgs)
	if args == "" {
		args = "{}"
	}
	callID := "call-" + newID()
	asm := a.appendRow(m, StoredMessage{
		Message: Message{Role: "assistant", ToolCalls: []ToolCall{{ID: callID, Type: "function",
			Function: ToolCallFunc{Name: pm.ToolName, Arguments: args}}}},
		Kind: kindChat, Origin: originToolReport, CreatedAt: now(),
	})
	tsm := a.appendRow(m, StoredMessage{
		Message: Message{Role: "tool", Content: clipToolResult(pm.Content), ToolCallID: callID},
		Kind:    kindChat, Origin: originToolReport, CreatedAt: now(),
	})
	ev := func(e Event) {
		if emit != nil {
			emit(e)
		} else {
			a.broadcast(e)
		}
	}
	ev(Event{Type: "message", Message: &asm.Message, Seq: asm.Seq, Kind: kindChat, Origin: originToolReport})
	ev(Event{Type: "message", Message: &tsm.Message, Seq: tsm.Seq, Kind: kindChat, Origin: originToolReport})
}

// toolReportPair 组装一条合成工具回执对（后台作业/后台请求收尾投递用）：
// tool 回显当初发起后台动作的原工具名，args 回显识别参数，result 是回执正文。
func toolReportPair(tool, args, result string) *PendingMsg {
	return &PendingMsg{Content: result, ToolName: tool, ToolArgs: args, Origin: originToolReport}
}

// startToolReportRound 把一条合成工具回执对投进会话并接上续跑轮（模板照
// startReportRound / deliverToSession，时机语义与派发回报完全一致）：空闲 =
// 落对并起轮（模型按工具结果续跑）；正在执行 = 插话注入它当前那一轮（模型
// 调用中立见打断重组重调，工具执行段宽限后打断/等下一步调用模型前注入）。多条回执同时
// 到达时，第一条起轮、其余自然插话进同一轮（pushPendingMsg 保序）。
// 事件分发必须与 executeRun 同一套（runEmitOf）：这种轮没有 HTTP 请求挂着流，
// 前端全靠广播的 session_updated 翻新并接上执行流——只 run.publish 不广播的
// 话，批准计划后的整个执行过程在前端不可见，直到跑完 done 才整包出现。
func (a *App) startToolReportRound(m *SessionMeta, pm *PendingMsg) {
	lock := a.sessLock(m.ID)
	lock.Lock()
	if a.IsRunning(m.ID) {
		a.pushPendingMsg(m.ID, "steer", pm)
		lock.Unlock()
		return
	}
	run, ok := a.beginRun(m.ID)
	if !ok { // 极小概率竞态：刚被别的入口占住，同样插话（注入它接下来的一步）
		a.pushPendingMsg(m.ID, "steer", pm)
		lock.Unlock()
		return
	}
	emit := a.runEmitOf(m, run)
	a.landToolPair(m, pm, emit)
	lock.Unlock()
	go func() {
		defer a.finishRunOf(m.ID, run)
		run.publish(Event{Type: "run_start"})
		err := a.runRoundsWithQueue(m, run, emit, true, a.queueAutoSendOn())
		if err == nil {
			run.markCleanEnd()
		}
		a.broadcast(Event{Type: "session_updated", SessionID: m.ID})
		a.broadcast(Event{Type: "done", SessionID: m.ID})
	}()
}

// deliverToolReportNoKick 是回执对的「投递但绝不拉起执行」变体（对齐
// deliverToSessionNoKick 的叫停纪律）：会话忙则照常插话进它正在执行的那一轮
// （不是我们拉起的）；空闲则只落对，不起轮——被终止的后台作业、超时未处理
// 的回执走这里，用户下次与它对话时自然看到（落库即完成，投递路径仍然唯一）。
func (a *App) deliverToolReportNoKick(m *SessionMeta, pm *PendingMsg) {
	lock := a.sessLock(m.ID)
	lock.Lock()
	defer lock.Unlock()
	if a.IsRunning(m.ID) {
		a.pushPendingMsg(m.ID, "steer", pm)
		return
	}
	a.landToolPair(m, pm, nil)
}

// subQueueNote 组织「目标会话正在执行，派发需求已插话」时回给模型的文案：
// 模型调用中插话会立即打断其当前输出、下一步就带着这句话重调；工具执行中
// 则宽限几秒，正常跑完就下一步注入，超时仍未结束会打断工具步再注入——两种情况
// 对方都立刻能看到。
func subQueueNote(sub *SessionMeta, note string) string {
	return fmt.Sprintf("已插话：目标会话正在执行——若它正在调用模型（思考/输出中），当前输出会立即被打断、下一步就带着这句话重新调模型；若在执行工具（命令等），会先宽限几秒让短命令正常跑完，仍未结束就打断当前工具步再注入。两种情况对方立刻都能看到（会话 %s「%s」）。%s本工具立即返回，不要等待；"+
		"被派发的会话完成后系统会自动收到压缩摘要并触发你处理回报。现在可以先回用户一句「已经安排」。",
		sub.ID, sub.Title, note)
}

// landUserSide 是「用户侧消息落库」的唯一收口：chat（真实用户发言）走
// appendMessage——锚定本轮环境时间、刷新会话活动时间，与用户自己发完全一致
// （chat 带 origin 时——如插话 origin=interject——按同口径落库，只是多存一个
// 来源标记）；aiuser（AI 发出的用户消息）与注入类（report 等）走 appendRow，
// 并按 AGENT.md 的约定显式刷新会话时间（touchesActivity 的口径不含这两类行，
// 不能去改它）。落库后广播同型 message 事件：emit 非空时走本轮订阅通道
// （执行体内部），否则走全局广播。
func (a *App) landUserSide(m *SessionMeta, content, kind, origin string, emit func(Event)) *StoredMessage {
	if kind == "" {
		kind = kindChat
	}
	// 用户消息里的图片信封拆出来（与 handleChat 同一口径）：消息文本只留文字，
	// 落库后紧跟一对自动注入的 read_image 工具调用（图片走工具结果链路）
	var imgEnvs []string
	if kind == kindChat || kind == kindAiUser {
		content, imgEnvs = splitUserImageEnvelopes(content)
	}
	var sm *StoredMessage
	if kind == kindChat && origin == "" {
		sm = a.appendMessage(m, TextMessage("user", content))
	} else if kind == kindChat {
		sm = &StoredMessage{Message: TextMessage("user", content), Kind: kindChat, Origin: origin, CreatedAt: now()}
		_ = a.Store.AppendRow(m.ID, sm)
		if sm.touchesActivity() {
			m.UpdatedAt = now()
		}
		_ = a.Store.TouchRunMeta(m) // 与 appendMessage 同口径回写运行列
	} else {
		sm = a.appendRow(m, StoredMessage{Message: TextMessage("user", content), Kind: kind, Origin: origin, CreatedAt: now()})
		m.UpdatedAt = now()
		_ = a.Store.SaveMeta(m)
	}
	ev := Event{Type: "message", Message: &sm.Message, Seq: sm.Seq, Kind: kind, Origin: origin}
	if emit != nil {
		emit(ev)
	} else {
		a.broadcast(ev)
	}
	a.landUserImageCalls(m, imgEnvs, emit)
	return sm
}

// bumpPendingLocked 前进会话的待生效队列版本号（必须在 pendMu 持有下调用）。
// 版本号随快照下发，是「快照取值时刻」的标记：插话排水极快（打断→注入可在
// 响应写回前完成），interject 响应/pending 广播在途时队列可能已排空，旧快照
// 晚到若被前端照画就是无人再摘的幽灵虚线框——前端按 ver 只接受更新的快照。
// 用「毫秒时间戳与历史最大值取大」而不是纯计数：进程重启后计数清零会回卷，
// 挂着的页面（手机端/多窗口）基线还在旧值，之后所有快照都被版本门拦掉，
// 同会话内插话/排队状态失明到切走重进；时间戳基底重启后继续增长，永不回卷
// （同毫秒连续变更用 +1 前进，保持严格单调）。
func (a *App) bumpPendingLocked(sessionID string) {
	if a.pendVer == nil { // 惰性建表：测试/非常规构造路径没走 initRuntime 也不炸
		a.pendVer = map[string]int64{}
	}
	v := time.Now().UnixMilli()
	if v <= a.pendVer[sessionID] {
		v = a.pendVer[sessionID] + 1
	}
	a.pendVer[sessionID] = v
}

// drainSteer 取走并清空会话的插话队列（agent 循环步间排水）。
func (a *App) drainSteer(sessionID string) []*PendingMsg {
	a.pendMu.Lock()
	q := a.pendingSteer[sessionID]
	delete(a.pendingSteer, sessionID)
	a.bumpPendingLocked(sessionID)
	a.pendMu.Unlock()
	return q
}

// popQueue 取走排队队列里的第一条（本轮结束后串行发送）。
func (a *App) popQueue(sessionID string) *PendingMsg {
	a.pendMu.Lock()
	defer a.pendMu.Unlock()
	q := a.pendingQueue[sessionID]
	if len(q) == 0 {
		return nil
	}
	first := q[0]
	if len(q) == 1 {
		delete(a.pendingQueue, sessionID)
	} else {
		a.pendingQueue[sessionID] = q[1:]
	}
	a.bumpPendingLocked(sessionID)
	return first
}

// requeueSteer 把本轮没来得及注入的插话转为排队（不丢消息，下一轮生效）。
func (a *App) requeueSteer(sessionID string) {
	left := a.drainSteer(sessionID)
	if len(left) == 0 {
		return
	}
	a.pendMu.Lock()
	a.pendingQueue[sessionID] = append(a.pendingQueue[sessionID], left...)
	a.bumpPendingLocked(sessionID)
	a.pendMu.Unlock()
	a.broadcastPending(sessionID)
}

// pendingOf 取会话当前的待生效消息快照（永不返回 nil，前端可直接取用）。
func (a *App) pendingOf(sessionID string) *PendingState {
	a.pendMu.Lock()
	defer a.pendMu.Unlock()
	st := &PendingState{Steer: []*PendingMsg{}, Queue: []*PendingMsg{}}
	st.Paused = a.queuePaused[sessionID]
	st.Ver = a.pendVer[sessionID]
	st.Steer = append(st.Steer, a.pendingSteer[sessionID]...)
	st.Queue = append(st.Queue, a.pendingQueue[sessionID]...)
	return st
}

// updatePending 处理排队坞上的操作：移除，或把排队项提前为插话。
func (a *App) updatePending(sessionID, msgID, action string) bool {
	a.pendMu.Lock()
	moved := (*PendingMsg)(nil)
	found := false
	for i, pm := range a.pendingQueue[sessionID] {
		if pm.ID != msgID {
			continue
		}
		found = true
		a.pendingQueue[sessionID] = append(a.pendingQueue[sessionID][:i], a.pendingQueue[sessionID][i+1:]...)
		if len(a.pendingQueue[sessionID]) == 0 {
			delete(a.pendingQueue, sessionID)
		}
		if action == "steer" {
			if pm.Origin == "" {
				pm.Origin = "interject" // 排队项提前为插话：同样打插话标记（派发注入的 origin 非空，不动）
			} else if pm.Origin == "share" {
				pm.Origin = "share-interject" // 分享访客排队项提前为插话：保留「访客」标记
			}
			moved = pm
		}
		break
	}
	if !found {
		for i, pm := range a.pendingSteer[sessionID] {
			if pm.ID != msgID {
				continue
			}
			found = true
			a.pendingSteer[sessionID] = append(a.pendingSteer[sessionID][:i], a.pendingSteer[sessionID][i+1:]...)
			if len(a.pendingSteer[sessionID]) == 0 {
				delete(a.pendingSteer, sessionID)
			}
			break
		}
	}
	if moved != nil {
		a.pendingSteer[sessionID] = append(a.pendingSteer[sessionID], moved)
	}
	if found {
		a.bumpPendingLocked(sessionID)
	}
	a.pendMu.Unlock()
	if found {
		a.broadcastPending(sessionID)
	}
	if moved != nil {
		a.kickForSteer(sessionID) // 提前为插话：与直接插话同款——模型调用中立见生效，工具执行中宽限后打断
	}
	return found
}

// movePending 拖拽排序：把排队项 id 移到 before 之前（before 空 = 移到队尾）。
// 只调整排队队列的内部顺序；id 或锚点不在队列里（可能刚被消费）返回 false，
// 顺序保持不动，由前端如实提示。
func (a *App) movePending(sessionID, id, before string) bool {
	a.pendMu.Lock()
	list := a.pendingQueue[sessionID]
	from := -1
	for i, pm := range list {
		if pm.ID == id {
			from = i
			break
		}
	}
	if from < 0 {
		a.pendMu.Unlock()
		return false
	}
	if before == id { // 放回原位：不动
		a.pendMu.Unlock()
		return true
	}
	to := len(list) // 默认队尾
	if before != "" {
		found := -1
		for i, pm := range list {
			if pm.ID == before {
				found = i
				break
			}
		}
		if found < 0 {
			a.pendMu.Unlock()
			return false
		}
		to = found
	}
	pm := list[from]
	list = append(list[:from], list[from+1:]...)
	if to > from {
		to-- // 挖掉自身后，其后的锚点下标前移一位
	}
	list = append(list[:to], append([]*PendingMsg{pm}, list[to:]...)...)
	a.pendingQueue[sessionID] = list
	a.bumpPendingLocked(sessionID)
	a.pendMu.Unlock()
	a.broadcastPending(sessionID)
	return true
}

// setQueuePaused 暂停/恢复会话队列的自动发送。暂停后本轮照常跑完，排队消息
// 保留不自动续发（新来且会话空闲的也只排队不拉起）；状态随 pending 快照广播。
func (a *App) setQueuePaused(sessionID string, paused bool) {
	a.pendMu.Lock()
	a.queuePaused[sessionID] = paused
	a.bumpPendingLocked(sessionID)
	a.pendMu.Unlock()
	a.broadcastPending(sessionID)
}

// queuePausedOf 会话队列当前是否暂停（排水循环每条消息前都来问一次，
// 暂停开关在执行中切换也能即时生效）。
func (a *App) queuePausedOf(sessionID string) bool {
	a.pendMu.Lock()
	defer a.pendMu.Unlock()
	return a.queuePaused[sessionID]
}

// dropPending 丢掉会话的全部待生效消息（插话与排队）并复位队列暂停标志，
// 随后广播一份空快照——前端排队坞立即清空。用于清空主对话（历史都没了，
// 挂在旧历史上下文上的待发消息也不该再发）。调用方须保证会话不在执行中。
func (a *App) dropPending(sessionID string) {
	a.pendMu.Lock()
	delete(a.pendingSteer, sessionID)
	delete(a.pendingQueue, sessionID)
	delete(a.queuePaused, sessionID)
	a.bumpPendingLocked(sessionID)
	a.pendMu.Unlock()
	a.broadcastPending(sessionID)
}

// broadcastPending 把待生效消息的最新快照推给所有在线前端（多窗口/刷新后一致）。
func (a *App) broadcastPending(sessionID string) {
	a.broadcast(Event{Type: "pending", SessionID: sessionID, Pending: a.pendingOf(sessionID)})
}

func (a *App) subscribe() (chan Event, func()) {
	ch := make(chan Event, 64)
	a.evtMu.Lock()
	a.subscribers[ch] = true
	a.evtMu.Unlock()
	return ch, func() {
		a.evtMu.Lock()
		delete(a.subscribers, ch)
		a.evtMu.Unlock()
	}
}

// maxQueueDrainRounds 是单次收尾里自动续发排队消息的条数上限（防循环风暴）：
// 排队消息每条只被消费一次，正常达不到这个数；真撞上了就停下，把剩下的留在
// 队列里由用户点「继续发送」（不静默丢消息）。
const maxQueueDrainRounds = 20

// hasQueued 会话排队队列里是否还有待发消息（拉起与收口兜底判定用）。
func (a *App) hasQueued(sessionID string) bool {
	a.pendMu.Lock()
	defer a.pendMu.Unlock()
	return len(a.pendingQueue[sessionID]) > 0
}

// markCleanEnd / endedCleanly 记「本轮是否正常收尾」（没出错、没被用户停止）：
// 收口（finishRun）据此决定要不要兜底续发队列——出错与用户停止后队列照旧保留，
// 留给用户处置（既有的明确口径，不改）。
func (r *sessionRun) markCleanEnd() {
	r.mu.Lock()
	r.cleanEnd = true
	r.mu.Unlock()
}

func (r *sessionRun) endedCleanly() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cleanEnd
}

// queueAutoSendOn 是「执行结束后自动续发排队消息」开关（设置·常规，默认开）。
// 关掉后本轮结束不自动发队列，排队坞给「继续发送」入口（点它照发）。
func (a *App) queueAutoSendOn() bool {
	return a.Cfg.queueAutoSendOn()
}

// drainQueue 是排队消息的统一续发口：**不分来源**——真人消息（chat）、派发
// 回报/派发需求（aiuser）、系统注入（report）走的是同一个队列、同一条规则。
// 会话被停止/出错、队列暂停、开关关闭都停下，剩下的留在队列里（前端排队坞给
// 「继续发送」入口）；auto=false 表示「用户显式要求把队列发完」（点继续发送、
// 空闲时新到消息的拉起），不受开关约束。
func (a *App) drainQueue(sess *SessionMeta, run *sessionRun, emit func(Event), auto bool) error {
	err := error(nil)
	for sent := 0; ; sent++ {
		// 步边界：上一轮刚收口、下一轮还没开始，撤回请求落在这个窗口——先消费它
		// （被撤的是插话就再跑一轮模型续上；是本轮开头那条则队列续发到此为止）
		if run.hasRetract() {
			if !a.applyRetract(sess, run, emit) {
				return errRetracted
			}
			if err = a.runGoalRounds(run.ctx, sess, emit); err != nil {
				return err
			}
		}
		if run.ctx.Err() != nil || a.queuePausedOf(sess.ID) {
			break
		}
		if auto && !a.queueAutoSendOn() {
			break // 开关关闭：本轮结束不自动续发，留给用户点「继续发送」
		}
		if sent >= maxQueueDrainRounds {
			log.Printf("[排队] 会话 %s 单次收尾已自动续发 %d 条，暂停自动推进（剩余消息留在队列里）", sess.ID, sent)
			break
		}
		pm := a.popQueue(sess.ID)
		if pm == nil {
			break
		}
		a.broadcastPending(sess.ID)
		if pm.ToolName != "" {
			// 合成工具回执对（后台回执被插话机制转到排队）：落 assistant+tool
			// 两行，模型按工具结果续跑——与 landUserSide 并列的另一个落库收口
			a.landToolPair(sess, pm, emit)
		} else {
			a.landUserSide(sess, pm.Content, pm.Kind, pm.Origin, emit)
		}
		if err = a.runGoalRounds(run.ctx, sess, emit); err != nil {
			break
		}
		a.requeueSteer(sess.ID) // 本轮没来得及注入的插话转为排队，接着发
	}
	a.broadcastPending(sess.ID)
	return err
}

// runRoundsWithQueue 是「一轮执行 + 排队续发」的统一收口：会话执行体
// （executeRun）与派发任务执行体（runSubAgent）共用，两条路径的续发口径因此
// 完全一致。opening=false 表示这次拉起没有新正文（空闲时把队列发起来，见
// kickQueue）：此时若队列里已有待发消息就直接续发——先空跑一轮模型调用既白花
// 一次调用，也不是用户点「继续发送」的意思。
func (a *App) runRoundsWithQueue(sess *SessionMeta, run *sessionRun, emit func(Event), opening, auto bool) error {
	if opening || !a.hasQueued(sess.ID) {
		err := a.runGoalRounds(run.ctx, sess, emit)
		a.requeueSteer(sess.ID) // 本轮结束仍没被注入的插话转为排队：作为独立一轮接着发
		if err != nil {
			a.broadcastPending(sess.ID)
			return err
		}
	}
	return a.drainQueue(sess, run, emit, auto)
}

// maxGoalRounds 是目标模式自动续跑的轮数上限（防止无限消耗）。
const maxGoalRounds = 8

// runGoalRounds 是目标模式的续跑驱动：跑一轮 RunAgent；轮末若目标仍
// active 且未达上限，注入一条 goal_round 消息自动开下一轮，直到模型调用
// update_goal 标记 complete/blocked、达到上限、出错或被取消。
// 未开目标模式时就是普通的一轮 RunAgent。
func (a *App) runGoalRounds(ctx context.Context, sess *SessionMeta, emit func(Event)) error {
	for round := 0; ; round++ {
		err := a.RunAgent(ctx, sess, emit)
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !sess.GoalMode || sess.GoalStatus != "active" {
			return nil
		}
		if round+1 >= maxGoalRounds {
			sm := a.appendRow(sess, StoredMessage{
				Message: TextMessage("user", "【目标续跑】已达到自动续跑上限（"+itoa(maxGoalRounds)+" 轮），暂停自动推进；目标尚未标记完成。可补充指示后继续。"),
				Kind:    kindReport, Origin: "goal", CreatedAt: now(),
			})
			emit(Event{Type: "message", Message: &sm.Message, Seq: sm.Seq, Kind: kindReport, Origin: "goal"})
			return nil
		}
		sm := a.appendRow(sess, StoredMessage{
			Message: TextMessage("user", "<goal_round> 继续推进当前目标（第 "+itoa(round+2)+" 轮）。若已达成或确认无法推进，调用 update_goal 汇报并写最终总结；否则继续执行下一步，保持进度、不要重复已完成的步骤。"),
			Kind:    kindReport, Origin: "goal", CreatedAt: now(),
		})
		emit(Event{Type: "message", Message: &sm.Message, Seq: sm.Seq, Kind: kindReport, Origin: "goal"})
	}
}

func itoa(n int) string {
	return fmt.Sprintf("%d", n)
}

// executeRun 是会话执行体（在独立 goroutine 里跑，与发起它的 HTTP 请求无关）：
// 先把 opening 事件发出去（用户消息/标题），再跑当前这一轮（含目标模式续跑），
// 然后把排队消息逐条作为独立一轮发出，最后给出明确的终态交代。
// 异常结束一律落一条可见记录并写日志——绝不出现「模型没输出、对话就停在
// 半路」的静默停止。
// runEmitOf 构造会话执行体的事件分发器：先发本轮订阅者（挂着的 SSE 请求
// 实时跟随），再按「消息级里程碑才进全局总线」的纪律广播——delta/reasoning
// 这类高频事件不广播（否则前端打出一串无效请求），message/tool_start 等广播
// session_updated（正看着会话的窗口据此翻新并接上执行流，见前端 loadSessionInto
// 的 attachRun），done/stopped 终态原样广播（点亮「完成未查看」绿点）。
// 用户发消息起的轮（executeRun）与后端拉起的轮（startToolReportRound：后台
// 计划批准/后台回执触发的续跑）必须用同一套分发——后端拉起的轮没有 HTTP 请求
// 挂着流，前端完全靠广播里的 session_updated 接上执行流；漏了广播执行过程就
// 整段不可见，直到 done 才一次性整包出现（2026-11-19 修，勿回退）。
func (a *App) runEmitOf(m *SessionMeta, run *sessionRun) func(Event) {
	return func(ev Event) {
		ev.SessionID = m.ID
		run.observe(ev)
		run.publish(ev)
		switch ev.Type {
		case "delta", "reasoning", "tool_start", "tool_end", "tool_wait", "resume", "pending", "retry", "auto_retry":
		case "done", "stopped":
			a.broadcast(ev)
		default:
			a.broadcast(Event{Type: "session_updated", SessionID: m.ID})
		}
	}
}

func (a *App) executeRun(m *SessionMeta, run *sessionRun, opening []Event) {
	// 记下本轮持有的会话对象：后台审批在别的协程里批准时，要把提权落到这个
	// 活对象上（工具执行时读的就是它，只改库里那份下一句仍按旧档走）。
	run.mu.Lock()
	run.sess = m
	run.mu.Unlock()
	defer a.finishRunOf(m.ID, run)
	emit := a.runEmitOf(m, run)
	defer func() { // 执行体自身出问题时也要留下痕迹，不能静默消失
		if p := recover(); p != nil {
			log.Printf("[对话] 会话 %s 执行体异常: %v", m.ID, p)
			emit(Event{Type: "error", Error: fmt.Sprintf("执行体异常: %v", p)})
			a.auditWrite(m, map[string]any{"type": "error", "error": fmt.Sprintf("执行体异常: %v", p)})
		}
	}()
	for _, ev := range opening {
		emit(ev)
	}

	// 本轮 + 排队续发（统一收口，见 runRoundsWithQueue）：opening 非空＝真人发
	// 消息/重试，这一轮收尾后的续发是「自动续发」，受设置开关约束；opening 为空
	// ＝空闲时把队列发起来（kickQueue：点「继续发送」/空闲时新到的消息），那是
	// 用户显式要求，发完为止，不看开关。排队消息**不分来源**（真人 / 派发回报 /
	// 系统注入）一律照发；停止、出错、队列暂停后余下的才留在队列里（留给用户处置）。
	err := a.runRoundsWithQueue(m, run, emit, len(opening) > 0, len(opening) > 0)
	if err == nil {
		run.markCleanEnd() // 正常收尾：收口时兜底续发窗口期内新挤进队列的消息
	}
	// 停止看门狗已强制终结过这一轮（执行体卡死、迟到才醒）：终态交代全部跳过
	// ——看门狗已代为收口（置空闲、广播停止事件），这里再写库/发事件只会污染
	// 可能已经开始的新一轮。留一行日志即可。
	if run.wasKilled() {
		log.Printf("[对话] 会话 %s 的执行体在硬终结后才醒来，终态交代由停止看门狗代完成，跳过", m.ID)
		return
	}

	// 终态：正常完成不往界面塞话；「继续」与「重试」按这一步有没有完整执行完分——
	// 没完整执行完（用户停止 / 传输中断）落中断卡片配「继续」（模型据此知道本轮是
	// 中途停止的）；完整执行完、下一次调用模型才出的问题（403/连不上/…）进报错区配
	// 「重试」（/retry 带原上下文重调，模型不知道中间报过错）；撤回本轮开头那条消息
	// 则安静结束。
	// 各终态都在审计日志留痕（导出日志时间线可见，不发给模型）；失败与传输中断同时
	// 给会话打上「异常中断」标记——左侧栏把时间位换成「⚠ 已中断」，用户没看着这个
	// 会话也能一眼发现这轮没跑完（打开会话不清，重跑一轮即清）。
	hookStatus, hookErr := "done", ""
	var cut *errStreamCut
	switch {
	case err == nil:
		_ = a.Store.SetLastStop(m.ID, "")
		emit(Event{Type: "done"})
	case errors.Is(err, errRetracted):
		// 本轮开头那条用户消息被整条撤回：那一轮已不存在，不是停止也不是报错
		log.Printf("[对话] 会话 %s 本轮消息已撤回，执行结束", m.ID)
		a.clearRunError(m.ID)
		_ = a.Store.SetLastStop(m.ID, "")
		a.auditWrite(m, map[string]any{"type": "retract_end"})
	case a.isStopped(run) || run.ctx.Err() != nil:
		hookStatus = "stopped"
		log.Printf("[对话] 会话 %s 已被用户停止", m.ID)
		a.clearRunError(m.ID)
		_ = a.Store.SetLastStop(m.ID, "") // 用户主动停止不算异常，不留标记
		a.auditWrite(m, map[string]any{"type": "stop"})
		// 中断卡片是历史最后一条：模型下次被调（用户点「继续」或另发消息）它就是尾巴
		a.landUserSide(m, stopCardText(a.stopRecordOf(m.ID), now()), kindReport, "interrupt", emit)
		emit(Event{Type: "stopped"})
	case errors.As(err, &cut):
		// 传输中断：模型输出到一半流断了、自动重试都没接上——这一步没有完整执行完，
		// 归「继续」（不是报错条的「重试」）：落中断卡片，原因写在首句；报错条不出
		hookStatus, hookErr = "error", err.Error()
		log.Printf("[对话] 会话 %s 模型输出传输中断: %v", m.ID, cut.err)
		a.clearRunError(m.ID)
		_ = a.Store.SetLastStop(m.ID, stopError) // 异常中断：侧栏留「⚠ 已中断」标记
		a.auditWrite(m, map[string]any{"type": "error", "kind": "stream_cut", "error": err.Error()})
		a.landUserSide(m, cutCardText(cut.err, now()), kindReport, "interrupt", emit)
		// stopped 事件：前端收尾（提示行用 error 字段的文案）、不算「完成未查看」
		emit(Event{Type: "stopped", Error: "模型输出传输中断，已自动停止"})
	default:
		hookStatus = "error"
		hookErr = err.Error()
		log.Printf("[对话] 会话 %s 本轮结束于错误: %v", m.ID, err)
		kind := runErrKindOf(err)
		a.setRunError(m.ID, err.Error(), kind)
		_ = a.Store.SetLastStop(m.ID, stopKindOf(err))
		a.auditWrite(m, map[string]any{"type": "error", "error": err.Error()})
		emit(Event{Type: "error", Error: err.Error(), ErrorKind: kind})
	}
	// 终态键释放兜底（2026-12-12 用户反馈「AI 操作过电脑就没法复制粘贴」）：
	// 一轮走到这里＝本会话不再操作电脑，把桌面连接器可能遗留的按下状态
	// （cua 的 SendInput 修饰键 / windows-mcp 的 keybd_event）抬掉。完成、
	// 停止、出错、传输中断全算——卡键恰恰出现在中断路径上。有别的桌面调用
	// 在跑则让路（见 keyrelease_windows.go），轮不到这里硬来。
	releaseStuckKeys("run_end")
	// 组件钩子通知：run.end（通知型）——一轮执行结束（含排队续跑全部完成），
	// 订阅组件的 worker 收到事件帧即止，主流程不等应答（emitComponentHooks）
	a.emitComponentHooks("run.end", map[string]any{
		"sessionID": m.ID,
		"status":    hookStatus,
		"error":     hookErr,
	})
	emit(Event{Type: "session_updated"})
}

// 报错条的错误类型码（前端据此给按钮命名）：conn=连接类（连不上/超时/流中断/
// 网关 5xx/限流——也就是会自动重试的那一类），按钮叫「重试连接」；other=其他
// （步数上限、只返回思考…），按钮叫「重试」。
const (
	runErrConn  = "conn"
	runErrOther = "other"
)

// runErr 是一条会话的最近失败原因：Text 进报错条，Kind 决定按钮文案。
// 落库（sessdata:runerror:<会话id>）是为了服务重启后报错条还在、按钮还能点——
// 自动重试耗尽往往是网络问题，用户常靠重启软件来恢复网络，回来时不能只剩
// 侧栏一个「⚠ 已中断」而没有重试入口。
type runErr struct {
	Text string `json:"text"`
	Kind string `json:"kind,omitempty"`
}

const runErrKey = "runerror"

// setRunError 记下最近一次失败原因（前端在输入框上方显示报错条 + 重试按钮）。
// 内存与 meta 表各一份：内存是缓存，meta 是重启后的来源。
func (a *App) setRunError(id, msg, kind string) {
	e := runErr{Text: msg, Kind: kind}
	a.errMu.Lock()
	a.runErrors[id] = e
	a.errMu.Unlock()
	if b, err := json.Marshal(e); err == nil {
		_ = a.Store.SetSessionData(id, runErrKey, string(b))
	}
}

// clearRunError 清掉报错（新一轮开始/重试成功即消失），内存与落库同清。
func (a *App) clearRunError(id string) {
	a.errMu.Lock()
	delete(a.runErrors, id)
	a.errMu.Unlock()
	_ = a.Store.SetSessionData(id, runErrKey, "")
}

// runError 取会话最近一次失败原因；没有则返回空串。内存里没有就查落库的那份
// （服务重启后内存是空的），查到回填缓存。
func (a *App) runError(id string) string {
	return a.runErrOf(id).Text
}

// runErrKind 取失败原因的类型码（conn/other；没有失败记录返回空）。
func (a *App) runErrKind(id string) string {
	return a.runErrOf(id).Kind
}

func (a *App) runErrOf(id string) runErr {
	a.errMu.Lock()
	e, ok := a.runErrors[id]
	a.errMu.Unlock()
	if ok {
		return e
	}
	raw := a.Store.GetSessionData(id, runErrKey)
	if raw == "" {
		return runErr{}
	}
	var persisted runErr
	if json.Unmarshal([]byte(raw), &persisted) != nil || persisted.Text == "" {
		return runErr{}
	}
	a.errMu.Lock()
	a.runErrors[id] = persisted
	a.errMu.Unlock()
	return persisted
}

// stopKindOf 把本轮失败归类成侧栏标记用的类型码（见 Store.SetLastStop）：
// 达到步数上限是「按规则自动收手」，与真正的执行失败（网关/网络/费用等）文案不同，
// 所以在这里分辨一次，前端只管按码取话术。
func stopKindOf(err error) string {
	var mse errMaxSteps
	if errors.As(err, &mse) {
		return stopMaxStep
	}
	return stopError
}

// runErrKindOf 把失败原因归类成报错条按钮的类型码：连接类（连不上/超时/流中断/
// 网关 5xx/限流——会自动重试的那一类，再试一次往往就通）叫「重试连接」，其余
// （步数上限、只返回思考、鉴权/余额…）叫「重试」。前两类是 harness 自身的
// 收尾错误，不走 isRetryableModelErr 的「未命中 4xx 即可重试」口径（那会误归
// conn，按钮变「重试连接」误导用户去查网络），按错误类型显式归 other。
func runErrKindOf(err error) string {
	var ec errContentless
	var mse errMaxSteps
	if errors.As(err, &ec) || errors.As(err, &mse) {
		return runErrOther
	}
	if isRetryableModelErr(err) || isConnFailure(err) {
		return runErrConn
	}
	return runErrOther
}

// isStopped 判断本次执行是否由用户显式停止。
func (a *App) isStopped(run *sessionRun) bool {
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.stopped
}

// markKilled 标记这一轮已被停止看门狗强制终结（幂等，返回是否首次标记）。
func (r *sessionRun) markKilled() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	first := !r.killed
	r.killed = true
	return first
}

// wasKilled 判断这一轮是否已被看门狗强制终结（执行体据此跳过迟到的终态交代）。
func (r *sessionRun) wasKilled() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.killed
}

// dispatchOwner 取会话的派发方（先看派发链 dispatched_by，退回父会话）：被派发
// 会话跑完要回报给它。重启恢复（runowner.go）与收口续发（server.go 的
// serveQueue）共用这一处口径，不各写一份。
func (a *App) dispatchOwner(s *SessionMeta) *SessionMeta {
	if s == nil {
		return nil
	}
	for _, id := range []string{s.DispatchedBy, s.ParentID} {
		if id == "" {
			continue
		}
		if m, err := a.Store.Get(id); err == nil {
			return m
		}
	}
	return nil
}

// runSubAgent 是派发子任务的后台执行体：执行 → 广播进度 → 回报主对话 →
// 主对话空闲时自动跑一轮面向用户的汇报。run 由派发方通过 beginRun 登记后传入。
func (a *App) runSubAgent(parent *SessionMeta, sub *SessionMeta, run *sessionRun) {
	defer a.finishRunOf(sub.ID, run)
	a.broadcast(Event{Type: "sub_start", SessionID: sub.ID, Title: sub.Title})
	emit := func(ev Event) {
		if ev.Type == "tool_start" || ev.Type == "tool_end" {
			a.broadcast(Event{Type: "sub_tool", SessionID: sub.ID, Name: ev.Name, Args: ev.Args, Output: ev.Output})
		}
		ev.SessionID = sub.ID
		run.observe(ev)
		run.publish(ev)
	}
	// 本轮 + 排队续发（统一收口）：任务会话执行期间收到的派发需求 / 用户消息
	// 与本轮跑完一起处理，同一个队列、同一条规则——不再有「排在队列里等用户
	// 点继续发送」这一说。
	err := a.runRoundsWithQueue(sub, run, emit, true, a.queueAutoSendOn())
	if err == nil {
		run.markCleanEnd() // 正常收尾：收口时兜底续发窗口期内新挤进队列的消息
	}
	// 硬终结后迟到醒来：不做任何交代（interrupt 报告、派发回报、sub_end 广播都
	// 不再发——那一刻可能已有新一轮在跑），收口已由停止看门狗代完成。
	if run.wasKilled() {
		log.Printf("[派发] 任务会话 %s 的执行体在硬终结后才醒来，跳过回报与交代", sub.ID)
		return
	}
	// 用户手动停止（POST /stop → stopRun 取消 ctx）与真实的执行失败要分开交代：
	// 停止不是异常——别把 "context canceled" 当错误抛给用户/模型，也别让 AI 助理主管
	// 以为任务是被意外打断的（那正是它自作主张重新派发/续跑的来源）。
	stopped := a.isStopped(run) || run.ctx.Err() != nil
	if err != nil {
		if stopped {
			// 触发者照落库的停止记录写：人工点按钮＝「用户点击停止按钮」，
			// AI 助理主管按用户指示代停＝「AI 助理主管按用户指示代停…」（见 stopRunBy）
			rec := a.Store.GetStopRecord(sub.ID)
			a.broadcast(Event{Type: "sub_end", SessionID: sub.ID, Error: "已由用户手动停止"})
			_ = a.Store.AppendRow(sub.ID, &StoredMessage{
				Message: TextMessage("user", "【执行中断】本轮已按用户要求停止（"+stopTriggerNote(rec.Actor)+"）。未完成的部分不会自动续跑，需要时发新消息即可接着做。"),
				Kind:    kindReport, Origin: "interrupt", CreatedAt: now(),
			})
		} else {
			a.broadcast(Event{Type: "sub_end", SessionID: sub.ID, Error: err.Error()})
			_ = a.Store.AppendRow(sub.ID, &StoredMessage{
				Message: TextMessage("user", "【执行中断】上一轮执行中断："+err.Error()+"。可发「继续」接续。"),
				Kind:    kindReport, Origin: "interrupt", CreatedAt: now(),
			})
		}
	} else {
		a.broadcast(Event{Type: "sub_end", SessionID: sub.ID})
	}
	a.broadcast(Event{Type: "session_updated", SessionID: sub.ID})
	if parent == nil {
		return
	}
	rows, _ := a.Store.MessagesWithSeq(sub.ID)
	summary := renderSummary(a, sub, rows, stopped || err != nil) // 回报体例：完整最终答复 + 结尾消息 + 折叠过程 + 核对过的改动文件
	// 回报指令按父会话形态分流：AI 助理主管向用户汇报；工作任务带着结果继续推进
	followUp := "请用用户听得懂的话汇报这件事的结果。"
	if parent.Mode != "assistant" {
		followUp = "请结合这个结果继续推进当前任务；若已全部完成，给出最终答复。"
	}
	// 回报首句 = 中断原因：用户停止与服务重启/故障中断必须一眼分得开（见
	// runowner.go 的重启回报，两处口径对齐）
	head := "【派发回报】任务会话「" + sub.Title + "」（" + sub.ID + "）本轮结束。"
	if stopped {
		rec := a.Store.GetStopRecord(sub.ID)
		at := strings.TrimSpace(rec.At)
		if at == "" {
			at = now()
		}
		// 进度与下方摘要同口径（同一批消息算出来的），所以两处数字必然一致。
		// 首句措辞（含触发者口径）由 stopReportHead 统一组织：人工点按钮与 AI 助理主管
		// 按用户指示代停都要写成「已由用户手动停止」——上游提示词与重启恢复都按这句
		// 话认「人为叫停」，不能被当成意外中断。
		rounds, steps := a.sessionProgress(sub.ID)
		head = stopReportHead(sub, rec, at, rounds, steps)
		followUp = "这是用户主动叫停，不是故障：不要再自动重新派发、续跑或补做这个任务，用一句话向用户确认已停止即可。"
	}
	reportText := head + "\n\n" + summary + "\n\n" + followUp
	// 桥派子任务（run_python 脚本经 jx.dispatch 派的）：回报定向存给脚本的
	// jx.wait 收取，不投父会话、不起汇报轮——脚本结束后统一经【后台脚本回报】
	// 或转交投递到达，主对话只被打扰一次（bridge.go）。
	if a.bridgeInterceptReport(sub, reportText) {
		a.broadcast(Event{Type: "session_updated", SessionID: sub.ID})
		return
	}
	// 回报的投递路径仍然统一在 deliverToSession 一族（按「用户侧消息」投，父会话
	// 空闲就落库并起汇报轮；正被占用就插话注入它正在执行的那一轮——AI 发话
	// 一律插话，不排队）：正常结束与失败都走 deliverToSession；唯一例外是人为
	// 叫停——改走 NoKick 变体（见下），差别只在「空闲时是否拉起汇报轮」，
	// 落库/插话的行为完全一致，不存在直写旁路。
	// 广播回报就绪：前端收到 report_ready 重查会话（正常路径投递即起轮，必见
	// running、能接上这轮流；叫停路径本轮不拉起，前端只会看到未读绿点）。

	// 投递方式按收尾形态分：人为叫停（stopped）走 deliverToSessionNoKick——回报
	// 落库/插话，但绝不自动拉起父会话那一轮（用户刚叫停，AI 助理主管被自动叫醒正是
	// 它自作主张的来源）；正常完成/失败仍走 deliverToSession，父空闲即起汇报轮。
	var d *delivery
	if stopped {
		a.deliverToSessionNoKick(parent, reportText, kindAiUser, "dispatch")
		d = &delivery{}
	} else {
		d = a.deliverToSession(parent, reportText, kindAiUser, "dispatch")
	}
	a.broadcast(Event{Type: "report_ready", SessionID: parent.ID, Title: sub.Title})
	if d.Started {
		go func() {
			prun := d.Run
			defer a.finishRunOf(parent.ID, prun)
			prun.publish(Event{Type: "run_start"})
			err := a.runRoundsWithQueue(parent, prun, func(ev Event) {
				ev.SessionID = parent.ID
				prun.observe(ev)
				prun.publish(ev)
			}, true, a.queueAutoSendOn())
			if err == nil {
				prun.markCleanEnd() // 正常收尾：收口时兜底续发窗口期内新挤进队列的消息
			}
			a.broadcast(Event{Type: "session_updated", SessionID: parent.ID})
			a.broadcast(Event{Type: "done", SessionID: parent.ID}) // 汇报轮结束：未查看的会话点亮绿点
		}()
	}
}

// repairDanglingToolCalls 扫描会话历史，为「assistant 发起了、但没有任何
// tool 结果」的悬空调用补一条合成结尾行（对齐 DSH 的「每个 tool_call 都必须
// 有结果，回放才不失效」）。正常运行路径上工具循环已保证每个调用都有结尾
// （含中断时刻的合成结尾）；这里兜底的是异常路径：进程崩溃/服务重启落在
// 「调用已落库、结果未落库」窗口的调用。幂等——已补齐的不再补。
// emit 可用时把补的行实时下发给前端；启动恢复等无前端场景传 nil。
func (a *App) repairDanglingToolCalls(sess *SessionMeta, emit func(Event)) {
	raw, err := a.Store.RawMessagesAll(sess.ID)
	if err != nil {
		return
	}
	answered := map[string]bool{}
	for _, m := range raw {
		if m.Role == "tool" && m.ToolCallID != "" {
			answered[m.ToolCallID] = true
		}
	}
	for _, m := range raw {
		if m.Role != "assistant" || len(m.ToolCalls) == 0 || m.Kind != kindChat {
			continue
		}
		for _, tc := range m.ToolCalls {
			if tc.ID == "" || answered[tc.ID] {
				continue
			}
			sm := a.appendRow(sess, StoredMessage{
				Message: Message{Role: "tool", Content: interruptNoteNotRun, ToolCallID: tc.ID},
				Kind:    kindChat, Origin: "interrupt", CreatedAt: now(),
			})
			answered[tc.ID] = true
			if emit != nil {
				emit(Event{Type: "message", Message: &sm.Message, Seq: sm.Seq, Kind: kindChat, Origin: "interrupt"})
			}
		}
	}
}

// recoverInterrupted 服务启动时的中断恢复：把重启前 running 的会话补一条
// 中断记录并置为空闲；被派发的子会话同时给主对话补中断回报。
func (a *App) recoverInterrupted() {
	sessions, err := a.Store.RunningSessions()
	if err != nil {
		return
	}
	for _, s := range sessions {
		// 会话可能正被「另一个活着的实例」执行（桌面版与控制台版共用同一 data
		// 目录是常态，单实例互斥体只挡桌面形态）：那种情况绝不能补中断——
		// 归属里记的 pid 还活着且心跳新鲜，就是别人正在跑，跳过
		if pid, live := a.otherInstanceRunning(s.ID); live {
			log.Printf("[恢复] 会话 %s 正由另一实例（pid %d）执行，跳过中断恢复", s.ID, pid)
			continue
		}
		a.reapInterruptedSession(s) // 收口逻辑收在 runowner.go，30s 补扫共用
	}
}
