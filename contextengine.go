package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// 上下文引擎：会话上下文的唯一组装者 + 上下文事件总线。
//
// 设计契约（对齐 pi 的显式装配管线与 Reasonix 的 cache-first loop）：
//  1. 一切影响「发给模型什么」的材料——系统提示词（可被 data/prompts/<mode>.md
//     引用文件覆盖）、环境快照、工具目录、历史/摘要视图、视觉内联——都经
//     Assemble 组装成请求材料；开轮的 prompt 展示快照行同样经引擎落库
//     （OpenRound），工具目录有增删时开轮先落一条 origin=tools 的变更公告。
//     环境快照按**追加式**进上下文：首条整份、后续按行差分为短「环境更新」，
//     已发送的前缀绝不改写（前缀缓存命中的根基）。RunAgent 只做编排，
//     不触碰任何拼装函数。
//  2. 组装是确定性的：同样的会话状态与技能/提示词文件，重复组装得到逐字节
//     相同的请求材料（这是前缀缓存命中的根基；破坏确定性等于破坏缓存，
//     有测试看护，见 contextengine_test.go）。测量口径（token 估算与前缀
//     指纹）随 Assembly 一并产出，主循环不自算。
//  3. 一切会改变下一次组装结果的会话级事实（权限/模型/思考档位/计划目标/
//     工作区/远程挂载变更）经 Notify 进总线，统一落上下文事件日志
//     （audit type=ctx 行，导出时间线按发生位置呈现）；技能是全局资源，
//     其增减不走 Notify——由环境快照 diff 在受影响会话的尾部留痕
//     （maybeAppendEnvSnapshot 的技能变更行），同一事实不重复记账。
//  4. 主循环的模型调用由 RunAgent 经手发送——引擎产包（Assembly）、循环取包；
//     需要把上下文内容发给模型的侧路调用（模型摘要）则由引擎拼装并发送
//     （CallSummarizer），不存在绕过引擎的第二条拼装路径。插件/组件的自用
//     调用（如语音润色，不带会话前缀）豁免。引擎不执行工具、不做编排；
//     组装产出的快照留痕（env 行）与请求材料同源，日志天然对得上线上。
//  5. 引擎也是记录者与导出门面：组装/调用/请求/事件统一经它落日志
//     （本文件后段的 Journal/RecordCall/RecordRequest），发给模型的请求
//     只在内存里环形缓存最近 keepRequests 次（2026-12-04 起不落库，进程
//     退出即消失）；前端两类下载（运行日志 / 原始数据）统一经
//     ExportTimeline / ExportRawRequests 向引擎申请。
//  6. 「每轮发出去的材料（系统提示词 / 环境快照 / 工具定义）相对上一轮变了
//     什么、模型实际收到的文本是什么」只由引擎比对一次并随行记录：开轮快照行
//     带 chg（promptChange），env 行带 render（envRender，与组装同一次计算）。
//     接口下发与实时推送只按记录结果决定形态——没变化的轮次只给空壳 {}，系统
//     提示词与工具定义显示时永远给全文 + 变化摘要，环境快照给模型实际收到的
//     那条消息文本与形态；前端只接收与显示，不自己比对。两侧各比一次曾让分批
//     加载的会话在新一轮开头假报「系统提示词变更」（HTTP 下发瘦身、实时推送
//     不瘦身、前端接力基线丢失，三处口径不一）。
type ContextEngine struct {
	app *App
	// reqs 发给模型的请求的内存环形缓冲（每会话最近 keepRequests 次）。
	// 组装本身无状态（契约 2）；这是引擎唯一的运行期状态，不参与组装、
	// 不落库——重启即空，「导出原始数据」只反映本次运行期间。
	reqs requestRing
}

// ctxEngine 取上下文引擎：NewApp 已装配；测试等直接构造 App 的路径惰性
// 补一个（引擎的组装无状态，重复装配无害；唯一的运行期状态——请求环形
// 缓冲——随引擎实例走，同一 App 恒取同一实例）。
func (a *App) ctxEngine() *ContextEngine {
	if a.Ctx == nil {
		a.Ctx = &ContextEngine{app: a}
	}
	return a.Ctx
}

// Assembly 是一次组装的产物：一次模型调用请求的全部上下文材料与测量口径。
type Assembly struct {
	Sys       string    // 系统提示词（含版本与提示词来源标识）
	Env       string    // 环境快照（发给模型时作为尾部 user 消息）
	Tools     []ToolDef // 工具目录（请求体里平级发送的 JSON 数组）
	Msgs      []Message // 消息数组（压缩视图 + 环境快照尾消息 + 视觉内联）
	EstTokens int       // Msgs 的 token 估算（调用日志与请求缓存共用口径）
	SysHash   string    // 系统提示词指纹（变化=前缀缓存必断）
	EnvHash   string    // 环境快照指纹
}

// Assemble 为一步模型调用组装全部请求材料与测量口径，并完成环境快照留痕
// （内容有变化才落新快照行，见 maybeAppendEnvSnapshot；快照按追加式进上下文，
// 渲染逻辑在 buildContext）。RunAgent 每步调用一次。
func (e *ContextEngine) Assemble(sess *SessionMeta, emit func(Event)) *Assembly {
	sys, envRaw, tools := e.materials(sess)
	env := e.app.maybeAppendEnvSnapshot(sess, envRaw, emit)
	msgs := e.app.buildContext(sess, sys, 0)
	msgs = inlineImagesForRequest(e.app, msgs, e.app.resolveTarget(sess))
	return &Assembly{Sys: sys, Env: env, Tools: toolDefsOf(tools), Msgs: msgs,
		EstTokens: estimateTokens(msgs), SysHash: promptHash(sys), EnvHash: promptHash(env)}
}

// materials 计算 sys/env/tools 三样纯材料，无任何留痕副作用——Assemble
// （请求材料 + env 留痕）与 OpenRound（开轮快照行）共用同一计算口，
// 展示快照与请求材料天然同源，不会漂移。
func (e *ContextEngine) materials(sess *SessionMeta) (sys, env string, tools []Tool) {
	return e.app.systemPrompt(sess), e.app.envPrompt(sess), e.app.toolsFor(sess.Mode)
}

// toolDefsOf 把工具目录转成请求体形态的 JSON 数组（Assemble/OpenRound/
// contextStats 共用的唯一转换口）。
func toolDefsOf(tools []Tool) []ToolDef {
	defs := make([]ToolDef, len(tools))
	for i, tl := range tools {
		defs[i] = tl.Spec
	}
	return defs
}

// promptRec 是 kind=prompt 行正文的解析形态（OpenRound 落库）：sys/env/tools 是
// 本轮开轮时的材料原文，chg 是引擎比对好的「相对上一轮变了什么」。env 为原始
// 快照（不含技能变更补丁行），供导出运行日志交代拼装结构；前端的环境展示走
// env 行的 render。
type promptRec struct {
	Sys   string        `json:"sys"`
	Env   string        `json:"env"`
	Tools []ToolDef     `json:"tools"`
	Chg   *promptChange `json:"chg,omitempty"` // 老行（本字段出现前落的）为空，下发层按旧口径补判
}

// promptChange 是本轮材料相对上一条快照的变化摘要——引擎开轮时比对一次、随行
// 落库，下发与实时推送按它决定形态（无变化只给空壳 {}），前端据此画首见/变更
// 行。系统提示词与工具定义显示时永远给全文，这里只记摘要：变了没有、变化前
// 的系统提示词全文、新增/移除的工具名。
type promptChange struct {
	First    bool     `json:"first,omitempty"`    // 没有可比的上一条（本会话首条且父会话也没有）：前端按「首见」交代
	Sys      bool     `json:"sys,omitempty"`      // 系统提示词相对上一条有变化
	PrevSys  string   `json:"prevSys,omitempty"`  // sys 变化时的上一条全文（前端画变更 diff 用）
	ToolsAdd []string `json:"toolsAdd,omitempty"` // 本轮新增的工具名（已排序）
	ToolsDel []string `json:"toolsDel,omitempty"` // 本轮移除的工具名（已排序）
}

// changed 报告 sys/tools 任一有变化（false = 无变化，下发空壳）。
func (c promptChange) changed() bool {
	return c.First || c.Sys || len(c.ToolsAdd) > 0 || len(c.ToolsDel) > 0
}

// OpenRound 开轮留痕：组装本轮初始材料、与上一条快照比对出变化摘要，落
// kind=prompt 展示快照行（正文 {sys, env, tools, chg}），主循环每轮开始调用一次，
// 自己不再拼这条行。环境快照的落库 diff 仍由首步 Assemble 负责。工具目录相对
// 本会话上一轮有增删时，先落一条 kind=report（origin=tools）的变更公告——追加式
// 上下文里目录真变化本就断前缀，公告让模型明确知道增删了什么（能力开关不改编
// 目，走环境快照公告，见 suspendedInPlan）。实时推送与会话详情接口同一瘦身口径：
// 无变化只推空壳 {}。
func (e *ContextEngine) OpenRound(sess *SessionMeta, emit func(Event)) {
	sys, env, tools := e.materials(sess)
	defs := toolDefsOf(tools)
	chg, ownPrev := e.promptChangeOf(sess, sys, defs)
	// 模型侧的目录变更公告只认本会话的上一轮：子对话首轮的模型没见过父对话的
	// 工具目录（承接段不复制 prompt 行，见 prepareInheritedRows），没有「变更」可言
	if ownPrev {
		if note := toolsChangeNoteText(chg.ToolsAdd, chg.ToolsDel); note != "" {
			sm := e.app.appendRow(sess, StoredMessage{Message: TextMessage("user", note), Kind: kindReport, Origin: "tools", CreatedAt: now()})
			if emit != nil {
				emit(Event{Type: "message", Message: &sm.Message, Seq: sm.Seq, Kind: kindReport, Origin: "tools"})
			}
		}
	}
	pj, err := json.Marshal(promptRec{Sys: sys, Env: env, Tools: defs, Chg: &chg})
	if err != nil {
		return
	}
	sm := e.app.appendRow(sess, StoredMessage{Message: TextMessage("system", string(pj)), Kind: kindPrompt, CreatedAt: now()})
	if emit != nil {
		ev := sm.Message
		if !chg.changed() {
			ev.Content = "{}"
		}
		emit(Event{Type: "message", Message: &ev, Seq: sm.Seq, Kind: kindPrompt})
	}
}

// promptChangeOf 比对本轮 sys/tools 与可比的上一条快照，产出变化摘要。返回值
// 第二项报告上一条是否来自本会话（false = 取自父会话：子对话首轮的展示基线，
// 其模型侧没有上一轮）。首轮或无变化时各字段为零值；first 只在两边都没有可比
// 的上一条时置位。
func (e *ContextEngine) promptChangeOf(sess *SessionMeta, sys string, defs []ToolDef) (promptChange, bool) {
	prev, ok, own := e.prevPromptRow(sess)
	if !ok {
		return promptChange{First: true}, false
	}
	chg := promptChange{}
	if prev.Sys != sys {
		chg.Sys, chg.PrevSys = true, prev.Sys
	}
	chg.ToolsAdd, chg.ToolsDel = toolNameDiff(prev.Tools, defs)
	return chg, own
}

// prevPromptRow 取可比的上一条 prompt 快照行：本会话最近一条；本会话还没有
// （子对话首轮）则取父会话最近一条——子对话的 sys/tools 按自己的 mode 重建，
// 与父对话逐字节相同即视为无变化（父对话已交代过的不再重复显示）。
func (e *ContextEngine) prevPromptRow(sess *SessionMeta) (promptRec, bool, bool) {
	if raw, err := e.app.Store.RawMessagesAll(sess.ID); err == nil {
		if p, ok := lastPromptOf(raw); ok {
			return p, true, true
		}
	}
	if sess.ParentID != "" {
		if raw, err := e.app.Store.RawMessagesAll(sess.ParentID); err == nil {
			if p, ok := lastPromptOf(raw); ok {
				return p, true, false
			}
		}
	}
	return promptRec{}, false, false
}

// lastPromptOf 从后往前找最近一条可解析的 prompt 快照行。
func lastPromptOf(raw []*StoredMessage) (promptRec, bool) {
	for i := len(raw) - 1; i >= 0; i-- {
		if raw[i].Kind != kindPrompt {
			continue
		}
		var p promptRec
		if err := json.Unmarshal([]byte(raw[i].Text()), &p); err != nil {
			return promptRec{}, false
		}
		return p, true
	}
	return promptRec{}, false
}

// toolNameDiff 按工具名算目录增删（排序保证确定性）。
func toolNameDiff(prevTools, curTools []ToolDef) (added, removed []string) {
	oldNames := map[string]bool{}
	for _, t := range prevTools {
		oldNames[t.Function.Name] = true
	}
	newNames := map[string]bool{}
	for _, d := range curTools {
		newNames[d.Function.Name] = true
	}
	for n := range newNames {
		if !oldNames[n] {
			added = append(added, n)
		}
	}
	for n := range oldNames {
		if !newNames[n] {
			removed = append(removed, n)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	return added, removed
}

// toolsChangeNoteText 把目录增删渲染成给模型的「工具目录变更」公告；无增删返回空串。
func toolsChangeNoteText(added, removed []string) string {
	if len(added) == 0 && len(removed) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("【工具目录变更】")
	if len(added) > 0 {
		b.WriteString("\n- 新增工具：" + strings.Join(added, "、"))
	}
	if len(removed) > 0 {
		b.WriteString("\n- 移除工具（已停用）：" + strings.Join(removed, "、"))
	}
	b.WriteString("\n（工具目录已按上述变化更新，其余工具不变）")
	return b.String()
}

// ---------- 侧路模型调用：模型摘要 ----------
//
// 摘要生成要把对话历史发给模型——凡是「把上下文内容发给模型」的拼装与发送
// 都归引擎（压缩策略本身——压哪段、待压缩视图怎么渲染——仍在 context.go 的
// doSummarize，那是专门的程序）。留痕走 kind=audit（type=call、scope=summarize），
// 进导出时间线与文首调用表；不进 kind=request 环形缓存——那是主对话前缀
// 观察窗（相邻两两 diff），混入侧路调用会污染 diff 链；摘要本身另有 kind=summary
// 行可见。不计入会话用量统计（与主循环调用分列口径一致）。

// summarizerPrompt 已退役：摘要请求不再另起炉灶（专用系统提示词 + 转述文本），
// 而是与主循环同源的前缀 + 尾部压缩指令（见 CallSummarizer）——前缀缓存命中
// 的前提是请求开头逐字节一致，专用提示词恰恰是旧方案零命中的根源。

// CallSummarizer 发起摘要模型调用：请求 = doSummarize 组装好的「与主循环
// 同源的消息序列 + 尾部压缩指令」，tools/思考档位也与主循环同一请求信封
// （DSH 社区同思路实测：压缩调用继承会话请求信封，前缀缓存命中从 11.8% 提到
// 99.7%）——前缀命中意味着为摘要付出的增量 token 只有压缩指令那几百字，
// prefill 也几乎瞬时。流式收齐全文返回；模型若把压缩任务当成对话延续而调用
// 工具，合成拒绝响应并重申指令再跳一次（此时前缀已全部命中，第二跳增量只有
// 纠偏那几条），连续两次仍调用即报错。mock 目标（离线演示）直接给占位摘要，
// 不发请求也不落调用痕。审计行的 usage（hit/miss）直接反映缓存收益。
func (e *ContextEngine) CallSummarizer(sess *SessionMeta, msgs []Message, tools []ToolDef) (string, error) {
	target := e.app.resolveTarget(sess)
	if target.BaseURL == "mock" {
		return "（离线演示摘要：本段历史已完成创建演示文件并验证，细节见原始记录。）", nil
	}
	req := ChatRequest{Model: target.Model, Messages: msgs, Tools: tools}
	req.ApplyThinking(sess.Thinking) // 会话级思考档位，与主循环同款信封
	for hop := 0; ; hop++ {
		var sb strings.Builder
		var usage *Usage
		var calls []ToolCall
		start := time.Now()
		err := StreamChat(context.Background(), target, req, StreamCallbacks{
			OnText:     func(s string) { sb.WriteString(s) },
			OnToolCall: func(tc ToolCall) { calls = append(calls, tc) },
			OnUsage: func(u Usage) {
				uu := u
				usage = &uu
			},
		})
		p := map[string]any{"type": "call", "scope": "summarize", "model": target.AuditModel(),
			"msgs": len(req.Messages), "est": estimateTokens(req.Messages),
			"ms": time.Since(start).Milliseconds(), "text": len([]rune(sb.String()))}
		if hop > 0 {
			p["hop"] = hop // 第几跳：>0 说明第一跳调了工具、纠偏后重试
		}
		if len(calls) > 0 {
			p["tools"] = callNames(calls)
		}
		if usage != nil {
			p["usage"] = auditUsage{Prompt: usage.PromptTokens, Hit: usage.CacheHit(),
				Miss: usage.CacheMiss(), Completion: usage.CompletionTokens}
		}
		if err != nil {
			p["error"] = err.Error()
		}
		e.Journal(sess, p)
		if err != nil {
			return "", fmt.Errorf("摘要调用失败: %w", err)
		}
		if len(calls) == 0 {
			out := strings.TrimSpace(sb.String())
			if out == "" {
				return "", fmt.Errorf("摘要调用没有产出内容")
			}
			// fail-closed（DSH 同款）：异常短的输出大概率是被截断或模型答非
			// 所问——半截摘要比没有更危险（关键决定被截掉一半），宁可报错
			// 不落库，调用方保留原文可重试
			if len([]rune(out)) < 50 {
				return "", fmt.Errorf("摘要过短（%d 字，疑似截断），已放弃落库", len([]rune(out)))
			}
			return out, nil
		}
		if hop >= 1 {
			return "", fmt.Errorf("摘要模型连续两次调用工具（%s），压缩中止", callNames(calls))
		}
		// 纠偏跳：把模型刚才的工具调用如实回传并配「拒绝执行」的合成响应
		//（每个调用一条，保住工具配对协议；fillReasoningStub 会在 StreamChat
		// 里给这条合成的 assistant 补空思考字段防 400），再重申一次性任务令
		req.Messages = append(req.Messages, Message{Role: "assistant", ToolCalls: calls})
		for _, tc := range calls {
			req.Messages = append(req.Messages, Message{Role: "tool", ToolCallID: tc.ID,
				Content: "（错误：这是一次性压缩任务，不允许调用工具，本次调用不会执行。）"})
		}
		req.Messages = append(req.Messages, TextMessage("user",
			"以上工具调用已被拒绝且不会执行。这是一次性压缩任务：请思考后直接输出压缩摘要正文，不要再调用任何工具。"))
	}
}

// callNames 把工具调用列表折成简短名单（审计行用）。
func callNames(calls []ToolCall) string {
	names := make([]string, 0, len(calls))
	for _, c := range calls {
		names = append(names, c.Function.Name)
	}
	return strings.Join(names, ",")
}

// 上下文事件类型（Notify 的 kind）：每类都必然改变下一次组装的结果。
const (
	ctxPerm      = "perm_changed"      // 权限/能力开关变更
	ctxModel     = "model_changed"     // 提供方/模型变更
	ctxThinking  = "thinking_changed"  // 思考档位变更
	ctxMode      = "mode_flag_changed" // 计划/目标模式开关
	ctxWorkspace = "workspace_changed" // 工作目录变更
	ctxRemote    = "remote_changed"    // 远程工作区挂载/解除
)

// Notify 是上下文事件总线的唯一入口：kind 用上面的 ctxEvent 常量，detail
// 一句人话（含前后值），原样进导出时间线。在配置落库成功后调用。
func (e *ContextEngine) Notify(sess *SessionMeta, kind, detail string) {
	if sess == nil {
		return
	}
	e.app.auditWrite(sess, map[string]any{"type": "ctx", "kind": kind, "detail": detail})
}

// promptOverride 读 data/prompts/<mode>.md 引用文件（存在即覆盖该模式的基础
// 提示词）；不存在返回空串。文件缺失/读失败按无覆盖处理，不阻断组装。
func (a *App) promptOverride(mode string) string {
	if a.Cfg == nil || a.Cfg.DataDir == "" {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(a.Cfg.DataDir, "prompts", mode+".md"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// ---------- 导出门面：前端两类下载统一向引擎申请 ----------

// ExportTimeline 生成会话的运行日志 Markdown（排版实现在 export.go）。
func (e *ContextEngine) ExportTimeline(m *SessionMeta) string {
	return e.app.exportTimeline(m)
}

// ExportRawRequests 生成「导出原始数据」文档：本次运行期间最近 keepRequests 次
// 真正发给模型的请求体**原样数组**（旧→新，与线上发送逐字节同源），不带任何
// 导出侧附加的元数据——用户要看的就是纯原始数据；会话信息与调用统计在运行
// 日志（ExportTimeline）里。数据源是引擎的内存环形缓冲（不落库）：程序重启
// 后为空；没有记录时返回错误说明口径。
func (e *ContextEngine) ExportRawRequests(m *SessionMeta) ([]byte, error) {
	recs := e.RecentRequests(m)
	if len(recs) == 0 {
		return nil, fmt.Errorf("本次运行期间该会话还没有发给模型的请求（请求记录只保留在内存：程序重启后清空，每会话只留最近 %d 次；离线演示模式不产生请求）", keepRequests)
	}
	bodies := make([]json.RawMessage, 0, len(recs))
	for _, r := range recs {
		bodies = append(bodies, r.Body)
	}
	return json.MarshalIndent(bodies, "", "  ")
}

// ---------- 引擎日志与请求缓存（上下文引擎的记录半边） ----------
//
// 引擎收到什么、发出什么都从这里落库，前端两类导出（运行日志 / 原始数据）
// 统一经引擎申请。
//
// kind=audit 行（role=system，前端对话流、上下文组装、历史工具都跳过）记录
// 「不发给模型、但复盘对话演进必需」的事件——每次模型调用的请求规模/前缀
// 指纹/返回/用量（缓存命中）、运行中报错（含网关错误响应摘要）、用户停止、
// 上下文超限重试、规则压缩生效、上下文事件（Notify）；导出日志按时间线呈现。
//
// 发给模型的请求体（RecordRequest）**不落库**（2026-12-04 起；此前是
// kind=request 行，每会话留最近 3 条——本机实测 2,070 行占 1.3 GB、达 messages
// 表的 55%，而正文只有「导出原始数据」一处消费，搜索与上下文组装都不碰它），
// 只在内存里环形缓存最近 keepRequests 次，供「导出原始数据」观察相邻请求间的
// 变化与缓存影响；进程退出即消失，存量行由库迁移 0017 一次清掉。

// Journal 落一条引擎日志事件行；payload 至少带 type
// （call|error|stop|compact|overflow|ctx）。
func (e *ContextEngine) Journal(sess *SessionMeta, payload map[string]any) {
	if sess == nil {
		return
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_ = e.app.Store.AppendRow(sess.ID, &StoredMessage{
		Message: TextMessage("system", string(b)), Kind: kindAudit, CreatedAt: now(),
	})
}

// auditWrite 兼容入口：存量调用点（主循环报错/压缩/停止等）统一汇入引擎日志。
func (a *App) auditWrite(sess *SessionMeta, payload map[string]any) {
	a.ctxEngine().Journal(sess, payload)
}

// auditUsage 是一次模型调用的流尾用量（审计行里的精简形态）。
type auditUsage struct {
	Prompt     int `json:"prompt"`
	Hit        int `json:"hit"`
	Miss       int `json:"miss"`
	Completion int `json:"completion"`
}

// auditRow 是 kind=audit 行正文的解析形态；各 type 只用自己那几个字段。
type auditRow struct {
	Type    string      `json:"type"`
	Model   string      `json:"model,omitempty"` // call：本次请求实际使用的模型（provider/model；改动前的旧行留空）
	Scope   string      `json:"scope,omitempty"` // call：调用方域（summarize=引擎侧路摘要调用；空=主循环）
	Step    int         `json:"step"`            // call：本轮第几步（从 1 起）
	Msgs    int         `json:"msgs"`            // call：发送的消息条数
	Est     int         `json:"est"`             // call：发送前的 token 估算
	Ms      int64       `json:"ms"`              // call：耗时
	Text    int         `json:"text"`            // call：返回正文字数
	OutMs   int64       `json:"outMs,omitempty"` // call：输出窗口耗时（首末输出事件间，吐字速度分母）
	Tools   []string    `json:"tools"`           // call：返回的工具调用名
	Usage   *auditUsage `json:"usage"`
	Error   string      `json:"error"`             // call/error/overflow：错误原文（网关错误含响应摘要）
	SysHash string      `json:"sysHash,omitempty"` // call：本次系统提示词指纹（变化=前缀缓存必断）
	EnvHash string      `json:"envHash,omitempty"` // call：本次环境快照指纹
	Rounds  int         `json:"rounds"`            // compact：折叠的轮数
	From    int64       `json:"from"`              // compact：折叠区间起始 seq
	To      int64       `json:"to"`                // compact：折叠区间结束 seq
	Kind    string      `json:"kind"`              // ctx（上下文事件总线）：事件类别，见上文常量
	Detail  string      `json:"detail"`            // ctx：一句人话说明（含前后值）
}

// RecordCall 在一次模型调用返回后（无论成败）落引擎日志行：调用前后的关键
// 事实一次记全（含当次组装的前缀指纹——指纹变化即能解释缓存命中变化）。
// model 是本次请求实际使用的模型（provider/model，见 LLMTarget.AuditModel）——
// 按模型拆账靠它，历史旧行没有该字段、解析后为空即不补。
// outMs 是输出窗口（首末输出事件间）的时长，与厂家 usage 的 completion_tokens
// 相除即吐字速度；无输出（纯报错）的调用为 0。
func (e *ContextEngine) RecordCall(sess *SessionMeta, model string, step, msgs, est int, sysHash, envHash string, ms int64, usage *Usage, textRunes int, toolNames []string, callErr error, outMs int64) {
	p := map[string]any{
		"type": "call", "step": step, "msgs": msgs, "est": est, "ms": ms, "text": textRunes,
	}
	if model != "" {
		p["model"] = model
	}
	if outMs > 0 {
		p["outMs"] = outMs
	}
	if sysHash != "" {
		p["sysHash"] = sysHash
	}
	if envHash != "" {
		p["envHash"] = envHash
	}
	if len(toolNames) > 0 {
		p["tools"] = toolNames
	}
	if usage != nil {
		p["usage"] = auditUsage{Prompt: usage.PromptTokens, Hit: usage.CacheHit(),
			Miss: usage.CacheMiss(), Completion: usage.CompletionTokens}
	}
	if callErr != nil {
		p["error"] = callErr.Error()
	}
	e.Journal(sess, p)
}

// toolNamesOf 取一组工具调用的名字（审计行的返回摘要用）。
func toolNamesOf(calls []ToolCall) []string {
	names := make([]string, 0, len(calls))
	for _, tc := range calls {
		names = append(names, tc.Function.Name)
	}
	return names
}

// lastRequestRec 是一次发给模型的请求全量记录（只存内存，不落库）。
// Body 与线上逐字节同源（发送前捕获）；URL/Model 只记元信息，绝不含 API Key。
// Model 为 provider/model 形式（LLMTarget.AuditModel），与 call 审计行同口径。
// Sys/Env 指纹与 audit 行同源，导出对比用。
type lastRequestRec struct {
	URL       string          `json:"url"`
	Model     string          `json:"model"`
	Step      int             `json:"step"`
	MsgCount  int             `json:"msgs"`
	EstTokens int             `json:"estTokens"`
	SysHash   string          `json:"sysHash,omitempty"`
	EnvHash   string          `json:"envHash,omitempty"`
	Body      json.RawMessage `json:"body"`
}

// keepRequests 是每会话在内存里保留的模型请求记录条数：最近三次足够观察
// 相邻请求间的变化与缓存影响（按「每次模型发送」计——每一步、每次重试、
// 主备切换各算一次，与此前落库时的语义一致）；超出的顶掉最旧的，由 GC 回收。
const keepRequests = 3

// requestRing 每会话「最近发给模型的请求」的内存环形缓冲。只在进程内有效：
// 程序退出即消失；会话删除/清空时整段摘除（不留没有主人的大块内存）。
type requestRing struct {
	mu sync.Mutex
	by map[string][]lastRequestRec // 会话id → 旧→新，最多 keepRequests 条
}

func (r *requestRing) put(sessID string, rec lastRequestRec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.by == nil {
		r.by = map[string][]lastRequestRec{}
	}
	list := append(r.by[sessID], rec)
	if len(list) > keepRequests {
		list = list[len(list)-keepRequests:]
	}
	r.by[sessID] = list
}

// get 返回该会话的记录（旧→新）副本；没有记录给空切片。
func (r *requestRing) get(sessID string) []lastRequestRec {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]lastRequestRec(nil), r.by[sessID]...)
}

func (r *requestRing) drop(sessID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.by, sessID)
}

// RecordRequest 在请求发出前捕获，存进内存环形缓冲（每会话保留最近
// keepRequests 次）。不落库——理由见本节开头。
func (e *ContextEngine) RecordRequest(sess *SessionMeta, url, model string, step, msgs, est int, sysHash, envHash string, body []byte) {
	rec := lastRequestRec{URL: url, Model: model, Step: step, MsgCount: msgs, EstTokens: est,
		SysHash: sysHash, EnvHash: envHash, Body: append(json.RawMessage(nil), body...)}
	e.reqs.put(sess.ID, rec)
}

// RecentRequests 取本次运行期间最近发给模型的请求记录（旧→新，最多
// keepRequests 条；程序重启后为空）；供原始数据导出。
func (e *ContextEngine) RecentRequests(m *SessionMeta) []lastRequestRec {
	return e.reqs.get(m.ID)
}

// ForgetSession 会话删除/清空时摘掉它的请求缓冲。
func (e *ContextEngine) ForgetSession(sessID string) {
	e.reqs.drop(sessID)
}
