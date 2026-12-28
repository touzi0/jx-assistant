package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// AI 助理主管（assistant 模式）总控半球。设计参考 DSH 版数字助理插件：
// 总控不亲自读写文件、不执行命令，只做「看清需求 → 新建或复用任务会话 →
// 把需求交代清楚 → 等它做完 → 用压缩摘要向用户汇报」。

// 投递给其它会话的正文前缀。2026-12-22 起这个角色统一叫「AI 助理主管」（旧名
// 「长期助理」「数字助理」「数字经理」不再用），前缀随之一并改名；历史消息里的
// 旧前缀【长期助理派发】【长期助理转达】【数字助理派发】【数字助理转达】只保留在
// 前端与导出的旧库兼容清单里（export.go 与 web/app-chat.js 的 isSysNote），
// 新写入一律用下面这两个。
const (
	dispatchMsgHead = "【AI 助理主管派发】" // dispatch_task / jx.dispatch 派出的新工作任务
	relayMsgHead    = "【AI 助理主管转达】" // send_to_session 把话发给已有会话
	// relayMsgTail 是【AI 助理主管转达】末尾那句免责（2026-12-06 用户定稿、近乎逐字）：
	// AI 助理主管转达时会附上自己的理解与建议，被转达的会话要分得清哪句是用户原话、
	// 哪句只是 AI 助理主管的好意——建议不是命令，冲突时以用户原话为准。
	relayMsgTail = "\n\n（以上需求由 AI 助理主管转达。它额外提出的要求、路径与方法只是建议，不是强制命令；与用户原话冲突时，以用户原话为准——服务对象是用户。）"
)

// ---------- 工具集 ----------

func listSessionsTool() Tool {
	return Tool{
		Spec: toolSpec("list_sessions", "列出最近的任务会话（默认 12 条，最多 40 条）：id、标题、工作区、更新时间、是否在跑、是否由 AI 助理主管派生。用来判断新需求与哪个会话相关。",
			objSchema(map[string]any{
				"limit": intProp("返回条数，默认 12，上限 40"),
			})),
		Run: runListSessions,
	}
}

func runListSessions(t *toolContext, args json.RawMessage) (string, error) {
	var p struct {
		Limit int `json:"limit"`
	}
	if len(args) > 0 {
		_ = json.Unmarshal(args, &p)
	}
	limit := p.Limit
	if limit <= 0 {
		limit = 12
	}
	if limit > 40 {
		limit = 40
	}
	list, err := t.app.Store.List()
	if err != nil {
		return "", err
	}
	lines := []string{}
	for _, m := range list {
		if m.Mode == "assistant" || m.ID == t.sess.ID {
			continue
		}
		if len(lines) >= limit {
			break
		}
		running := ""
		if lock := t.app.sessLock(m.ID); lock.TryLock() {
			lock.Unlock()
		} else {
			running = "｜正在运行"
		}
		ws := m.Workspace
		if ws == "" {
			ws = t.app.Cfg.Workspace
		}
		origin := ""
		if m.ParentID != "" || m.DispatchedBy != "" {
			origin = "｜我派生的"
		}
		lines = append(lines, fmt.Sprintf("- %s｜id=%s｜工作区=%s｜更新 %s%s%s",
			m.Title, m.ID, ws, m.UpdatedAt, running, origin))
	}
	if len(lines) == 0 {
		return "（除主对话外还没有别的会话）", nil
	}
	return strings.Join(lines, "\n"), nil
}

func readSummaryTool() Tool {
	return Tool{
		Spec: toolSpec("read_session_summary", "读某个会话做过什么的摘要（轮数与步数、最终答复全文、最终答复之后的结尾消息、过程要点或中断断点附近的原文、与实际落盘核对过的改动文件清单）。不含工具参数细节。",
			objSchema(map[string]any{
				"session_id": strProp("目标会话 id，来自 list_sessions"),
			}, "session_id")),
		Run: runReadSummary,
	}
}

func runReadSummary(t *toolContext, args json.RawMessage) (string, error) {
	var p struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return "", err
	}
	sid := strings.TrimSpace(p.SessionID)
	if sid == "" {
		return "", fmt.Errorf("session_id 不能为空")
	}
	if sid == t.sess.ID {
		return "", fmt.Errorf("不能读主对话自己的摘要")
	}
	m, err := t.app.Store.Get(sid)
	if err != nil {
		return "", fmt.Errorf("会话 %s 不存在，先用 list_sessions 看看 id", sid)
	}
	rows, err := t.app.Store.MessagesWithSeq(sid)
	if err != nil {
		return "", err
	}
	return renderSummary(t.app, m, rows, sessionInterrupted(rows)), nil
}

func dispatchTaskTool() Tool {
	return Tool{
		Spec: toolSpec("dispatch_task", "新建一个工作任务会话并把需求交给它后台执行（它拥有读写文件与执行命令的全部工具）。本工具立即返回，任务完成后你会自动收到【派发回报】（含它的最终答复全文、轮数/步数、与实际落盘核对过的改动文件清单）。工作任务与我们的聊天记录完全隔离——你就像用户一样只给它发一段自足的消息：说清目标与已知背景（涉及的文件/目录给绝对路径）即可；怎么干、怎么验证交给它自己判断，不要替它列步骤清单和验收矩阵。可选参数与人工在界面新建工作任务一致：mode 选工作模式、plan_mode 让它以计划模式启动、attachments 给它带上现成文件、model 指定模型（providerId/modelId 完整格式）、permission 调它的权限档（只能同等或降权，绝不允许增权）、thinking 指定思考档位（enabled/disabled/low/medium/high/max，不传＝服务端默认）；unsandboxed / browser / computer 三个能力开关（允许使用其他软件 / 操作浏览器 / 操作电脑，字段名与权限芯片同一套）只能关、不能开：false＝强制关闭，true＝要求开启（前提是本会话自己实际开启了该能力，否则拒绝并报错，不能借派发参数提权），不传＝按模式默认能力。",
			objSchema(map[string]any{
				"task":        strProp("自足的任务描述：目标与已知背景（涉及的文件/目录给绝对路径）——工作任务看不到本对话的任何记录；不要替它列步骤清单和验收矩阵"),
				"title":       strProp("给新任务起的标题，可省略"),
				"workspace":   strProp("可选：工作任务的工作目录（绝对路径），默认沿用当前工作区；与 remote_workspace 互斥"),
				"remote_workspace": strProp("可选：工作任务使用的 SSH 远程工作区（本对话的二号工作区），取值照抄环境快照「可派发远程工作区」行里的完整地址（user@host:dir）。与 workspace 互斥；不填＝沿用当前环境（本会话挂了远程则继承同一远程）"),
				"model":       strProp("可选：任务会话使用的模型，格式 providerId/modelId（如 deepseek/deepseek-v4-pro）或纯 modelId；不填沿用默认"),
				"mode":        strProp("可选：工作模式，取值与人工新建会话的模式下拉同一份清单（" + chatModesDoc() + "）；按任务性质选——办公文档/表格/资料选 office，改代码/编译排障选 coding，用户不懂编程的编程需求选 beginner-coding，把做法沉淀成技能教程选 skill-create。不填＝通用工作任务（task，与改动前一致）"),
				"plan_mode":   boolProp("可选：true＝让新任务以计划模式启动（与人工建会话勾选「计划模式」一致）：它先只读调研、提交计划等用户批准后才动手；适合改动面大、跨多文件、有风险的任务"),
				"attachments": arrayProp("可选：附件文件路径列表（本机绝对路径，如 D:\\资料\\需求.docx）。文件会复制进新任务的工作区并登记为上传（交付时可在 deliver_result 的文件项填 upload 交回用户原处），与人工建会话上传附件完全一致；路径不存在、是目录，或新任务是远程工作区时，整个派发被拒绝并报错", strProp("本机文件绝对路径，如 D:\\资料\\需求.docx")),
				"permission":  strProp("可选：新任务的权限档，取值 read-only（全电脑只读）/ workspace-write（只改工作区）/ full（完全访问），与权限面板同一套档位。只能**同等或降权**——不得高于本会话（AI 助理主管）当前权限（见环境快照的「权限模式」行），超出即拒绝并报错（不静默钳制）。不填＝只改工作区（本会话权限更窄时取本会话权限）。要改文件、跑命令的任务别降档；全电脑只读调研/查看可降为 read-only"),
				"thinking":    strProp("可选：新任务的思考档位，取值 "+thinkingLevelsDoc+"（与设置里会话思考档位、PATCH 改会话设置的白名单同一套枚举）；不传＝服务端默认，与不引入本参数时的行为一致"),
				"unsandboxed": boolProp("可选：能力开关「允许使用其他软件」。只能关、不能开：false＝强制关闭；true＝要求开启，前提是本会话自己实际开启了该能力，否则拒绝并报错（不能借派发参数提权）；不传＝不动（按模式默认能力）。完全访问档下它与 browser/computer 同为捆绑能力，不可单独关闭"),
				"browser":     boolProp("可选：能力开关「操作浏览器」（browser_* 工具族）。只能关、不能开：false＝强制关闭（如把执行模式默认开启的浏览器操作收掉）；true＝要求开启，前提是本会话自己实际开启了该能力，否则拒绝并报错；不传＝不动（只改工作区档的执行模式默认开启它）"),
				"computer":    boolProp("可选：能力开关「操作电脑」（cua / windows-mcp 桌面操控）。只能关、不能开：false＝强制关闭；true＝要求开启，前提是本会话自己实际开启了该能力，否则拒绝并报错；不传＝不动（默认不开启）"),
			}, "task")),
		Run: runDispatchTask,
	}
}

// deliverSub 把派发需求投递进目标会话——走与用户发消息同一套投递（见 runtime.go
// 的 deliverToSession）：目标空闲=落库并起 runSubAgent；正在执行=一律插话
//（注入它当前这一轮，下一次调用模型就能看到——AI 发话不等排队）。
// dispatch_task / dispatch_sub 派发的是新会话、必然空闲；send_to_session 对已有
// 会话中途发话，插话正是它的语义。落库身份是 kind=aiuser（AI 发出的用户消息）：
// 系统按用户消息同等对待（开新回合、组装时后面跟一条时间提示词），前端是
// 右对齐偏白的「AI 用户」气泡。第二个返回值是投递开出的那一轮执行体（插话
// 时为 nil）——dispatch_task / send_to_session 拿它授予经理代批资格（轮次级
// 授权，mgrnotify.go 的 grantManagerTurn）。
func (t *toolContext) deliverSub(sub *SessionMeta, text, note string) (string, *sessionRun) {
	d := t.app.deliverToSession(sub, text, kindAiUser, "task")
	if !d.Started {
		return subQueueNote(sub, note), nil
	}
	// 当前主对话的 SSE 若还连着，先给它推一条派发确认
	t.emit(Event{Type: "sub_start", SessionID: sub.ID, Title: sub.Title})
	go t.app.runSubAgent(t.sess, sub, d.Run)
	return fmt.Sprintf("已派发后台执行：会话 %s「%s」。%s本工具立即返回，不要等待；"+
		"被派发的会话完成后系统会自动收到【派发回报】并触发你处理回报。现在可以先回用户一句「已经安排」。", sub.ID, sub.Title, note), d.Run
}

// dispatchModelChoice 解析派发工具的模型参数：先经 resolveDispatchModel 校验
//（裸模型名走错渠道在建会话之前被拒，见该函数注释），再返回应落到新会话上的
// (provider, model)。无参数时继承派发方会话手选的服务商/模型——用户在主对话
// 选了什么，派出去的子对话/工作任务就用什么；主会话跟着全局默认（未手选）
// 时返回空，子会话同样走全局默认。
func (t *toolContext) dispatchModelChoice(model string) (provider, mdl string, err error) {
	m, err := t.resolveDispatchModel(model)
	if err != nil {
		return "", "", err
	}
	if m != "" {
		provider, mdl = "", m
		if i := strings.Index(m, "/"); i > 0 {
			provider, mdl = m[:i], m[i+1:]
		}
		if t.app.providerByID(provider) != nil {
			return provider, mdl, nil
		}
		return "", mdl, nil // 完整格式但渠道未配置：模型名保留，渠道走会话默认
	}
	return t.sess.Provider, t.sess.Model, nil
}
// providerLabel 渠道的中文名（没配名字时回退 id）。
func providerLabel(a *App, id string) string {
	if a == nil || a.Cfg == nil {
		return id
	}
	if p := a.providerByID(id); p != nil && strings.TrimSpace(p.Name) != "" {
		return strings.TrimSpace(p.Name)
	}
	return id
}

// modelChannelsOf 查本地配置里哪些渠道提供这个模型名：返回「providerId/modelId
//（渠道名）」列表（按配置顺序全列——同一模型常由多个渠道提供，只列一个会误导）。
// 匹配 id 精确/大小写不敏感，也认渠道里配的中文显示名（模型可能拿显示名来问）。
func (a *App) modelChannelsOf(model string) []string {
	model = strings.TrimSpace(model)
	if model == "" || a == nil || a.Cfg == nil {
		return nil
	}
	out := []string{}
	for i := range a.Cfg.Providers {
		p := &a.Cfg.Providers[i]
		for _, mc := range p.Models {
			if mc.ID == model || strings.EqualFold(mc.ID, model) ||
				(strings.TrimSpace(mc.Name) != "" && strings.EqualFold(strings.TrimSpace(mc.Name), model)) {
				out = append(out, p.ID+"/"+mc.ID+"（"+providerLabel(a, p.ID)+"）")
				break
			}
		}
	}
	return out
}

// modelChannelHint 给「裸模型名走错了渠道」的场景拼提示：本地配置里这个模型名
// 确实存在、而本次调用的渠道不提供它时，把可用渠道全列出来并提示改用完整格式；
// 返回空串＝不提（名字没在任何渠道清单里，或本次渠道本身就提供它）。
func (a *App) modelChannelHint(model, curProviderID string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		return ""
	}
	chans := a.modelChannelsOf(model)
	if len(chans) == 0 {
		return ""
	}
	for _, c := range chans {
		if curProviderID != "" && strings.HasPrefix(c, curProviderID+"/") {
			return "" // 本次渠道就提供它：报错与渠道无关，不要误导
		}
	}
	cur := ""
	if curProviderID != "" {
		cur = "，本次调用走的是渠道「" + providerLabel(a, curProviderID) + "」（" + curProviderID + "）"
	}
	return "本地配置里模型名「" + model + "」存在于这些渠道：" + strings.Join(chans, "、") + cur +
		"；同一模型名可能在多个渠道提供，请用 providerId/modelId 完整格式指明渠道"
}

// resolveDispatchModel 校验并归一派发工具的 model 参数（dispatch_task / dispatch_sub
// 共用）。完整格式（providerId/modelId，且该 providerId 在本地配置里存在）原样
// 放行；裸模型名做一道**渠道兜底校验**：本地配置里存在这个名字、而本次派发实际
// 会用的渠道不提供它——立刻拒绝并列出全部可用渠道（报错发生在建会话之前，不留
// 半个空任务），提示改用完整格式。名字在哪个渠道都没配过（自建渠道的 ep- 接入点、
// 刚上线的新模型等）原样放行：那属于「用户/模型自己知道要什么」，不该由本地清单裁决。
func (t *toolContext) resolveDispatchModel(req string) (string, error) {
	m := strings.TrimSpace(req)
	if m == "" {
		return "", nil
	}
	if i := strings.Index(m, "/"); i > 0 && t.app.providerByID(m[:i]) != nil {
		return m, nil
	}
	// 本次派发实际会用的渠道：会话手选的渠道 > 全局默认（第一个可用渠道）
	cur := strings.TrimSpace(t.sess.Provider)
	if cur == "" {
		if p := t.app.firstSelectableProvider(); p != nil {
			cur = p.ID
		}
	}
	hint := t.app.modelChannelHint(m, cur)
	if hint == "" {
		return m, nil
	}
	curLabel := "全局默认渠道"
	if cur != "" {
		curLabel = "渠道「" + providerLabel(t.app, cur) + "」（" + cur + "）"
	}
	return "", fmt.Errorf("model=%q 是裸模型名，本次派发会走%s，而它的模型清单里没有这个名字：%s", m, curLabel, hint)
}

// resolveDispatchMode 解析 dispatch_task 的 mode 参数：不传＝通用工作任务
// （task，与改动前的默认一致）；传入的值必须落在「人工新建会话」的模式清单里
// （chatModes，见 chatmodes.go）——前端模式下拉与它同一份数据源。清单外的值
// （含 assistant / aux 这类内部模式）一律拒绝并列出可选值，让模型改口重试。
func resolveDispatchMode(req string) (string, error) {
	req = strings.TrimSpace(req)
	if req == "" {
		return "task", nil
	}
	if m := chatModeByValue(req); m != nil {
		return m.Value, nil
	}
	return "", fmt.Errorf("mode=%q 不是可选的工作模式：只能是 %s（与人工新建会话的模式下拉同一份清单）；不传＝通用工作任务（task）", req, chatModesDoc())
}

// dispatchPermission 解析派发工具的 permission 参数（dispatch_task / dispatch_sub
// 共用），返回被派发会话应使用的权限档。规则：只能派发**不高于**本会话权限的
// 会话——可同等、可削减，**绝不允许增权**（AI 助理主管不能借派发给自己或派出去
// 的会话提权）。超出即拒绝并给明确报错：不静默钳制——钳制会让模型以为已按请求
// 生效，报错才能让它改口，或先请用户把本会话权限调宽。
// 档位与权限面板同一套（read-only / workspace-write / full；danger-full-access
// 按别名折成 full，与 request_permission 同口径）。不传＝沿用「只改工作区」
// 这一既有默认，本会话权限更窄时取本会话权限（只降不升）。
func (t *toolContext) dispatchPermission(req string) (string, error) {
	cur := permModeOf(t.sess)
	req = strings.TrimSpace(req)
	if req == "danger-full-access" {
		req = permFull
	}
	if req == "" {
		if sandboxPolicyRank(cur) < sandboxPolicyRank(permWorkspace) {
			return cur, nil
		}
		return permWorkspace, nil
	}
	if req != permReadOnly && req != permWorkspace && req != permFull {
		return "", fmt.Errorf("permission=%q 不是有效档位：只能是 %s（全电脑只读）/ %s（只改工作区）/ %s（完全访问）", req, permReadOnly, permWorkspace, permFull)
	}
	if sandboxPolicyRank(req) > sandboxPolicyRank(cur) {
		return "", fmt.Errorf("permission=%s 超出本会话当前权限（%s）：派发只能同等或降权，绝不允许增权。请改为「%s」或更窄的档位重试；确需更宽权限时，先请用户把本会话（AI 助理主管）的权限调宽再派发",
			req, permModeLabel(cur), permModeLabel(cur))
	}
	return req, nil
}

// dispatchCaps 是派发工具（dispatch_task / send_to_session）的三个能力开关
// 参数。字段名照会话权限模型的真实现——SessionMeta.Tools 里的能力开关 id：
// unsandboxed＝允许使用其他软件、browser＝操作浏览器、computer＝操作电脑
//（见 perm.go 的 capUnsandboxed / capBrowser / capComputer 与权限芯片勾选，
// 两者写的是同一个字段）。三态指针：nil＝不传不动；false＝强制关闭；true＝
// 要求开启（先校验派发方自己实际拥有，见 applyDispatchCaps）。
type dispatchCaps struct {
	Unsandboxed *bool `json:"unsandboxed"`
	Browser     *bool `json:"browser"`
	Computer    *bool `json:"computer"`
}

// anySet 报告三个能力参数是否至少传了一个（都没传时派发路径完全走旧默认）。
func (c dispatchCaps) anySet() bool {
	return c.Unsandboxed != nil || c.Browser != nil || c.Computer != nil
}

// applyDispatchCaps 把三个能力开关参数套到 tools 上（tools 是目标会话在 perm
// 档位下的能力清单：dispatch_task 传模式默认能力，send_to_session 传该会话
// 现有 Tools）。语义「只能关、不能开」：
//   - false＝关掉该能力：收窄永远安全，无条件允许；
//   - true＝保持/要求开启，但前提是**派发方（本会话）自己实际拥有**该能力
//    （hasCapability：完全访问档的捆绑视为拥有）——没有就是借派发参数打开
//    自己没有的能力，属提权，拒绝并报错，不静默钳制；
//   - 目标为完全访问档时三项是捆绑能力（bundleFullAccessCaps 强制点亮、
//    权限面板不可单独关闭）：true 不产生变化（本来就在），false 拒绝并提示
//    改用降档——与人工面板同一套联动。
//
// 返回调整后的清单与给派发结果 note 用的人话变更列表；三个参数都没传时
// 原样返回（tools、changes 均为零值）。
func (t *toolContext) applyDispatchCaps(tools []string, perm string, c dispatchCaps) ([]string, []string, error) {
	if !c.anySet() {
		return tools, nil, nil
	}
	out := append([]string(nil), tools...)
	changes := []string{}
	items := []struct {
		id    string
		on    *bool
		label string
	}{
		{capUnsandboxed, c.Unsandboxed, "允许使用其他软件"},
		{capBrowser, c.Browser, "操作浏览器"},
		{capComputer, c.Computer, "操作电脑"},
	}
	for _, it := range items {
		if it.on == nil {
			continue
		}
		if *it.on {
			if !hasCapability(t.sess, it.id) {
				return nil, nil, fmt.Errorf("%s=true 超出本会话的实际能力：本会话（AI 助理主管）未开启「%s」（%s），不能借派发参数打开自己没有的能力（提权被拒，不做静默钳制）。请去掉该参数重试；确需该能力时先请用户在本会话的权限芯片里开启",
					it.id, it.label, it.id)
			}
			if perm == permFull {
				changes = append(changes, "完全访问档下「"+it.label+"」为捆绑能力，本就开启")
				continue
			}
			if !hasCapability(&SessionMeta{Permission: perm, Tools: out}, it.id) {
				out = append(out, it.id)
			}
			changes = append(changes, "开启「"+it.label+"」")
			continue
		}
		if perm == permFull {
			return nil, nil, fmt.Errorf("%s=false 无效：目标会话为完全访问档时「%s」（%s）是捆绑能力（权限面板强制点亮、不可单独关闭）。请把 permission 降为 workspace-write 等档位后再关，或不传该参数",
				it.id, it.label, it.id)
		}
		if hasCapability(&SessionMeta{Permission: perm, Tools: out}, it.id) {
			kept := out[:0]
			for _, x := range out {
				if x != it.id {
					kept = append(kept, x)
				}
			}
			out = kept
			changes = append(changes, "关闭「"+it.label+"」")
		} else {
			changes = append(changes, "「"+it.label+"」本就未开启")
		}
	}
	return out, changes, nil
}

// resolveDispatchThinking 校验派发工具的 thinking 参数（dispatch_task /
// send_to_session 共用）：合法值与 PATCH 改会话设置、人工建会话同一套枚举
//（validThinkingLevel 单源，即设置里思考档位那几个值），空串＝不干预（与
// 不传本参数时逐字节同行为）。非法值给人话报错并列出可选档位。
func resolveDispatchThinking(req string) (string, error) {
	t := strings.TrimSpace(req)
	if !validThinkingLevel(t) {
		return "", fmt.Errorf("thinking=%q 不是有效档位：只能是 %s 或空（不传＝沿用默认，行为与现在一致）", t, thinkingLevelsDoc)
	}
	return t, nil
}

// normalizeDispatchAttachments 归一化 dispatch_task 的 attachments 参数：去掉
// 空白项与重复项（同一次派发里同一个文件只登记一次）。只做形态归一——路径
// 是否存在、是不是文件、能不能复制，由 registerUploadPath 在建会话时按桌面端
// 上传同一套校验与文案报错。
func normalizeDispatchAttachments(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, raw := range in {
		p := strings.TrimSpace(raw)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// dispatchTaskNote 组织这次派发回给 AI 助理主管的一句补充说明（模式、计划模式、
// 附件、权限档、思考档位、能力开关——只讲与默认不同的点）。工具结果里带上它，
// 模型才知道这次派发实际按什么档跑起来的；都取默认值时返回空串，不啰嗦。
func dispatchTaskNote(mode, perm, reqPerm string, planMode bool, attached int, remoteDisplay, thinking string, capChanges []string) string {
	var parts []string
	if m := chatModeByValue(mode); m != nil {
		parts = append(parts, "模式：「"+m.Label+"」（"+mode+"）")
	}
	if planMode {
		parts = append(parts, "以计划模式启动（先调研出计划、经用户批准后再动手）")
	}
	if attached > 0 {
		parts = append(parts, fmt.Sprintf("已带上 %d 个附件（已进新任务工作区并登记为上传）", attached))
	}
	if strings.TrimSpace(reqPerm) != "" {
		parts = append(parts, "权限档：「"+permModeLabel(perm)+"」（"+perm+"）")
	} else if perm != permWorkspace {
		parts = append(parts, "权限档：「"+permModeLabel(perm)+"」（"+perm+"，随本会话权限，只降不升）")
	}
	if strings.TrimSpace(thinking) != "" {
		parts = append(parts, "思考档位："+strings.TrimSpace(thinking))
	}
	if len(capChanges) > 0 {
		parts = append(parts, "能力开关："+strings.Join(capChanges, "、"))
	}
	if remoteDisplay != "" {
		parts = append(parts, "在 SSH 远程工作区 "+remoteDisplay+" 中工作（文件走 SFTP、命令经 SSH）")
	}
	if len(parts) == 0 {
		return ""
	}
	return "（" + strings.Join(parts, "；") + "）"
}

// dispatchSubTool 构造 dispatch_sub 工具。描述是**纯静态文案**：内置两种模式
// 写死在说明里，自定义专家名单不嵌进来（嵌了会让 tools 数组随设置增删变化，
// 前缀缓存从最开头全断）——名单走常驻的 list_experts 工具按需查询，返回内容
// 作为工具结果落在上下文尾部。
func (a *App) dispatchSubTool() Tool {
	desc := "新建一个子对话（挂在本对话下，右栏可见），把一块自洽的子任务交给它后台执行（它拥有读写文件与执行命令的全部工具）。本工具立即返回，子对话完成后结果自动回报到本对话并触发你继续。子对话只有一级，不能再派发。专家预设是选模式的唯一方式：不传 expert 等同内置的「标准子对话」（自足任务、不继承上下文）；要继承本对话聊天记录就填内置的「继承上下文子对话」；自定义专家还有哪些是易变信息——先调用 list_experts 查名单，expert 必须与名单里的名字逐字一致。permission 参数可指定子对话的权限档，但只能同等或降权（绝不高于本会话权限）。"
	return Tool{
		Spec: toolSpec("dispatch_sub", desc,
			objSchema(map[string]any{
				"task":       strProp("完整子任务描述。未继承上下文的专家（如「标准子对话」）看不到本对话记录，task 必须自带全部上下文（目标、验收标准、涉及目录）；继承上下文的专家（如「继承上下文子对话」）能看到此前的聊天记录，task 只用写「接下来要做什么」"),
				"expert":     strProp("子对话专家名称：不传等同「标准子对话」；内置另有「继承上下文子对话」；自定义专家的名字与用途先用 list_experts 查询，必须与返回的清单逐字一致"),
				"title":      strProp("给子对话起的标题，可省略"),
				"workspace":  strProp("可选：子对话的工作目录（绝对路径），默认沿用当前工作区；与 remote_workspace 互斥"),
				"remote_workspace": strProp("可选：子对话使用的 SSH 远程工作区（本对话的二号工作区），取值照抄环境快照「可派发远程工作区」行里的完整地址（user@host:dir）。与 workspace 互斥；不填＝沿用当前环境（本会话挂了远程则继承同一远程）"),
				"model":      strProp("可选：覆盖专家预设的模型，格式 providerId/modelId（如 deepseek/deepseek-v4-pro）或纯 modelId；不填用预设默认模型或全局默认"),
				"permission": strProp("可选：子对话的权限档，取值 read-only（全电脑只读）/ workspace-write（只改工作区）/ full（完全访问）。只能**同等或降权**——不得高于本会话（AI 助理主管）当前权限，超出即拒绝并报错（不静默钳制）。不填＝只改工作区（本会话权限更窄时取本会话权限）"),
			}, "task")),
		Run: runDispatchSub,
	}
}

// runDispatchSub 派发子对话：被派发的是挂在当前会话下的 task 会话（右栏抽屉
// 可见），回报链就是 parent_id。主对话与工作任务（task/office）都可派；
// 子对话本身不能再派发（只有一级）。专家是唯一的模式选择路径：expert=名称
// 按预设派发（继承行为、默认模型、追加提示词都由预设决定），不传 expert
// 等同内置的「标准子对话」（自足任务、不带上下文）；model 参数可换模型。
// 子会话记下专家名（SessionMeta.Expert），提示词构建时按名解析追加。
func runDispatchSub(t *toolContext, args json.RawMessage) (string, error) {
	var p struct {
		Task           string `json:"task"`
		Expert         string `json:"expert"`
		Title          string `json:"title"`
		Workspace      string `json:"workspace"`
		RemoteWorkspace string `json:"remote_workspace"`
		Model          string `json:"model"`
		Permission     string `json:"permission"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return "", err
	}
	if strings.TrimSpace(p.Task) == "" {
		return "", fmt.Errorf("task 不能为空")
	}
	// 二号工作区参数（快速失败：互斥与登记校验都在建会话之前）
	if strings.TrimSpace(p.Workspace) != "" && strings.TrimSpace(p.RemoteWorkspace) != "" {
		return "", fmt.Errorf("workspace 与 remote_workspace 互斥：要本地目录用 workspace，要远程工作区用 remote_workspace")
	}
	dispRemote, err := t.app.resolveDispatchRemote(p.RemoteWorkspace)
	if err != nil {
		return "", err
	}
	// 工具按模式分发，但人工把会话克隆成子对话后模式照旧、工具还在手里，
	// 这里硬拦，保证子对话只有一级
	if t.sess.ParentID != "" {
		return "", fmt.Errorf("子对话不能再派发子对话（只有一级）；请把这块工作直接做掉")
	}
	// 专家解析：名字即参数，逐字匹配；不存在时把可用名单带回去让模型改
	var ex *ExpertCfg
	if name := strings.TrimSpace(p.Expert); name != "" {
		if ex = t.app.enabledExpertByName(name); ex == nil {
			names := []string{}
			for _, e := range t.app.enabledExperts() {
				names = append(names, "「"+strings.TrimSpace(e.Name)+"」")
			}
			return "", fmt.Errorf("子对话专家「%s」不存在（名称要与 list_experts 返回的清单逐字一致），可用：%s",
				name, strings.Join(names, "、"))
		}
	} else {
		// 不传 expert = 内置「标准子对话」（自足任务、不继承上下文）
		sys := systemExperts()
		ex = &sys[0]
	}
	// 权限档：与 dispatch_task 同一条规则——只能派发不高于本会话权限的子对话
	//（可同等、可降权，绝不允许增权；超出即报错）
	perm, err := t.dispatchPermission(p.Permission)
	if err != nil {
		return "", err
	}
	// 模型默认链：显式参数 > 专家预设 > 继承主会话手选 > 空（全局默认）
	model := strings.TrimSpace(p.Model)
	if model == "" {
		model = strings.TrimSpace(ex.Model)
	}
	provider, mdl, err := t.dispatchModelChoice(model)
	if err != nil {
		return "", err
	}
	ws := t.workspace()
	if dispRemote != nil {
		ws = "" // 二号工作区：环境由 remote_workspace 决定，不占本地 ws 字段
	} else if strings.TrimSpace(p.Workspace) != "" {
		ws = p.Workspace
	}
	title := strings.TrimSpace(p.Title)
	if title == "" {
		title = truncateRunes(p.Task, 20)
	}
	params := createSessionParams{
		Mode: "task", Title: title, Workspace: ws,
		ParentID:   t.sess.ID, // 子对话挂在当前会话下；回报链走 parent_id
		Permission: perm,      // 只能同等或降权，绝不允许增权（dispatchPermission）
		Expert:     strings.TrimSpace(ex.Name),
		Provider:   provider, Model: mdl,
		CopyHistory: ex.InheritContext, // 预设要继承时复制本会话完整历史（task 排在继承块之后）
	}
	switch {
	case dispRemote != nil:
		params.Remote = dispRemote // 显式二号工作区优先于父会话继承
	case t.sess.Remote != nil:
		r := *t.sess.Remote
		params.Remote = &r // 远程工作区继承：子对话默认同一远程环境
	}
	// 建会话收口在 createSession（sessioncreate.go）：能力默认、历史继承（失败
	// 自动回滚，不留半截子对话——旧实现在这里不回滚）与人工建会话同一处
	sub, err := t.app.createSession(params)
	if err != nil {
		return "", err
	}
	// 需求正文（【派发子对话】+ task）由 deliverSub 走统一投递落库——与用户发消息同路
	var hints []string
	if strings.TrimSpace(p.Permission) != "" {
		hints = append(hints, "权限档：「"+permModeLabel(perm)+"」（"+perm+"，只能同等或降权）")
	}
	if dispRemote != nil {
		hints = append(hints, "子对话在 SSH 远程工作区 "+dispRemote.Display()+" 中工作（文件走 SFTP、命令经 SSH）")
	}
	if strings.TrimSpace(ex.Prompt) != "" {
		hints = append(hints, fmt.Sprintf("已按专家预设「%s」派发，追加提示词已生效", sub.Expert))
	} else {
		hints = append(hints, fmt.Sprintf("已按「%s」模式派发", sub.Expert))
	}
	if ex.InheritContext {
		hints = append(hints, "已继承本会话上下文，子对话能看到此前的聊天记录")
	}
	note := ""
	if len(hints) > 0 {
		note = "（" + strings.Join(hints, "；") + "）"
	}
	n, _ := t.deliverSub(sub, "【派发子对话】\n\n"+p.Task, note) // 子对话不是经理派发（任何会话都能 dispatch_sub），无经理代批资格
	return n, nil
}
func runDispatchTask(t *toolContext, args json.RawMessage) (string, error) {
	var p struct {
		Task        string   `json:"task"`
		Title       string   `json:"title"`
		Workspace   string   `json:"workspace"`
		RemoteWorkspace string `json:"remote_workspace"`
		Model       string   `json:"model"`
		Mode        string   `json:"mode"`
		PlanMode    bool     `json:"plan_mode"`
		Attachments []string `json:"attachments"`
		Permission  string   `json:"permission"`
		Thinking    string   `json:"thinking"`
		// 能力开关三参数：嵌入（匿名字段）让 dispatchCaps 的 json 字段平铺到
		// 本层——命名字段会让 "browser" 等键解不进来
		dispatchCaps
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return "", err
	}
	if strings.TrimSpace(p.Task) == "" {
		return "", fmt.Errorf("task 不能为空")
	}
	// 子对话不能再派发子对话：编排工具只发给总控，但人工把总控克隆成子对话后，
	// 那个子会话手里也有这套工具，这里硬拦，保证只有一级子对话。
	if t.sess.ParentID != "" {
		return "", fmt.Errorf("子对话不能再派发子对话（本会话已是子对话，只有一级）；请把需求直接做掉，或让用户在主对话里派发")
	}
	// 二号工作区参数（快速失败：互斥与登记校验都在建会话之前）
	if strings.TrimSpace(p.Workspace) != "" && strings.TrimSpace(p.RemoteWorkspace) != "" {
		return "", fmt.Errorf("workspace 与 remote_workspace 互斥：要本地目录用 workspace，要远程工作区用 remote_workspace")
	}
	dispRemote, err := t.app.resolveDispatchRemote(p.RemoteWorkspace)
	if err != nil {
		return "", err
	}
	// 可选参数先全部解析校验（快速失败）：模式 / 权限 / 思考档位 / 能力开关 /
	// 模型 / 附件都可能被拒，拒绝必须发生在建出半个会话之前
	mode, err := resolveDispatchMode(p.Mode)
	if err != nil {
		return "", err
	}
	perm, err := t.dispatchPermission(p.Permission)
	if err != nil {
		return "", err
	}
	thinking, err := resolveDispatchThinking(p.Thinking)
	if err != nil {
		return "", err
	}
	// 能力开关：以模式默认能力为基准应用三个参数（只能关不能开，提权拒绝）。
	// 都没传时 caps 保持 nil——createSession 走既有默认策略，行为与改动前一致
	var caps []string
	var capChanges []string
	if p.dispatchCaps.anySet() {
		caps, capChanges, err = t.applyDispatchCaps(capDefaultsForMode(mode, perm), perm, p.dispatchCaps)
		if err != nil {
			return "", err
		}
	}
	provider, mdl, err := t.dispatchModelChoice(p.Model)
	if err != nil {
		return "", err
	}
	attPaths := normalizeDispatchAttachments(p.Attachments)
	if len(attPaths) > 0 && (t.sess.Remote != nil || dispRemote != nil) {
		return "", fmt.Errorf("附件不能带给远程工作区的新任务（本会话挂了远程或 remote_workspace 指定了远程）：本机文件路径在远程无从复制。请去掉附件，或让远程会话自己取文件")
	}
	for _, src := range attPaths {
		if _, _, _, err := resolveUploadSource(src); err != nil {
			return "", fmt.Errorf("附件 %s 不可用：%w", src, err)
		}
	}
	ws := t.workspace()
	if dispRemote != nil {
		ws = "" // 二号工作区：环境由 remote_workspace 决定，不占本地 ws 字段
	} else if strings.TrimSpace(p.Workspace) != "" {
		ws = p.Workspace
	}
	title := strings.TrimSpace(p.Title)
	if title == "" {
		title = truncateRunes(p.Task, 20)
	}
	params := createSessionParams{
		Mode:         mode, // 与人工新建会话同一份模式清单（resolveDispatchMode）
		Title:        title, Workspace: ws,
		Permission:   perm,       // 只能同等或降权，绝不允许增权（dispatchPermission）
		PlanMode:     p.PlanMode, // 与人工建会话勾选「计划模式」一致
		Thinking:     thinking,   // 思考档位（resolveDispatchThinking；空＝服务端默认）
		Tools:        caps,       // 能力开关（没传时为 nil＝走模式默认能力）
		DispatchedBy: t.sess.ID,  // 派发的是顶层工作任务（左侧列表可见）；回报链走 dispatched_by，不走 parent_id
		Provider:     provider, Model: mdl,
	}
	switch {
	case dispRemote != nil:
		params.Remote = dispRemote // 显式二号工作区优先于父会话继承
	case t.sess.Remote != nil:
		r := *t.sess.Remote
		params.Remote = &r // 远程工作区继承：新任务默认同一远程环境
	}
	// 建会话收口在 createSession（sessioncreate.go）：模式/权限/能力默认与落库
	// 和人工建会话同一处
	sub, err := t.app.createSession(params)
	if err != nil {
		return "", err
	}
	// 附件：与桌面端 /api/upload 的 JSON {path} 走同一套登记（registerUploadPath）
	// ——复制进新任务工作区 + 落 uploads 表。注记拼进任务消息开头的「用户附件：」
	// 块（与用户消息同形态），随任务描述一起到达——新任务开轮就知道有哪些现成
	// 文件、在哪、能当交付目标。
	attached := 0
	attNotes := make([]string, 0, len(attPaths))
	for _, src := range attPaths {
		_, note, err := t.app.registerUploadPath(sub, src)
		if err != nil {
			return "", fmt.Errorf("附件 %s 登记失败：%w", src, err)
		}
		attNotes = append(attNotes, note)
		attached++
	}
	// 工作任务永远不带上下文：像用户发消息一样，只收到一段自足的任务描述，
	// 与派发方的聊天记录完全隔离（要上下文的场景用 dispatch_sub 的继承模式）
	// 需求正文（dispatchMsgHead + task）由 deliverSub 走统一投递落库；带附件时
	// 正文最前是「用户附件：」块（注记逐字原样，模型收到的与用户消息同形态）
	remoteDisp := ""
	if dispRemote != nil {
		remoteDisp = dispRemote.Display()
	}
	taskMsg := dispatchMsgHead + "\n" + p.Task
	if len(attNotes) > 0 {
		taskMsg = ATTACH_HEAD + "\n" + strings.Join(attNotes, "\n") + "\n\n" + taskMsg
	}
	note, run := t.deliverSub(sub, taskMsg, dispatchTaskNote(mode, perm, p.Permission, p.PlanMode, attached, remoteDisp, thinking, capChanges))
	// 经理代批＝轮次级授权（mgrnotify.go）：投递开出的这一轮才可代决，轮收口
	// 或用户亲发消息即撤销——之后用户在这个会话自己干活的卡不再报给经理。
	t.app.grantManagerTurn(sub.ID, run)
	return note, nil
}
func sendToSessionTool() Tool {
	return Tool{
		Spec: toolSpec("send_to_session", "把话发给一个已有会话（新需求与该会话明显相关时优先用它，上下文连续效率最高）：对方**正在执行**时作为**插话**注入它当前这一轮——它下一次调用模型就能看到，当场生效（纠偏、答疑、补要求都直接发）；对方**空闲**时作为新需求直接开跑。本工具立即返回，它这一轮完成后你会自动收到【派发回报】；想等它干完当前活再派下一个任务的，就等回报来了再发，不要提前占位。可选 permission 指定这条需求用哪个权限档跑，只能同等或降权（绝不高于本会话权限，也不能给已有会话提权）。可选 thinking 换它的思考档位（enabled/disabled/low/medium/high/max；对方空闲则开出的新轮即按新档位跑，正在执行的那一轮不中途切换、下一轮起生效）。unsandboxed / browser / computer 三个能力开关（允许使用其他软件 / 操作浏览器 / 操作电脑，字段名与权限芯片同一套）只能关、不能开：false＝强制关闭，true＝要求开启（前提是本会话自己实际开启了该能力，否则拒绝并报错，不能借派发参数提权），不传＝不动该会话的现有能力。",
			objSchema(map[string]any{
				"session_id": strProp("目标会话 id，来自 list_sessions"),
				"task":       strProp("完整、自足的一段需求"),
				"permission": strProp("可选：这条新需求使用的权限档，取值 read-only（全电脑只读）/ workspace-write（只改工作区）/ full（完全访问）。只能**同等或降权**——不得高于本会话（AI 助理主管）当前权限，也不得高于该会话自己的当前权限（既有会话的档位不能被这条需求抬高），超出即拒绝并报错（不静默钳制）。不填＝沿用该会话当前的权限档，不做任何改动"),
				"thinking":   strProp("可选：把该会话的思考档位设为指定值，取值 "+thinkingLevelsDoc+"（与设置里会话思考档位、PATCH 改会话设置的白名单同一套枚举）；不传＝不动。写进会话配置并落库：对方空闲则投递开出的新轮即生效，正在执行的那一轮不中途切换（与人工改设置同款边界）"),
				"unsandboxed": boolProp("可选：能力开关「允许使用其他软件」。只能关、不能开：false＝强制关闭；true＝要求开启，前提是本会话自己实际开启了该能力，否则拒绝并报错（不能借派发参数提权）；不传＝不动该会话现有能力。完全访问档的会话该项为捆绑能力，不可单独关闭"),
				"browser":     boolProp("可选：能力开关「操作浏览器」（browser_* 工具族）。只能关、不能开：false＝强制关闭；true＝要求开启，前提是本会话自己实际开启了该能力，否则拒绝并报错；不传＝不动该会话现有能力"),
				"computer":    boolProp("可选：能力开关「操作电脑」（cua / windows-mcp 桌面操控）。只能关、不能开：false＝强制关闭；true＝要求开启，前提是本会话自己实际开启了该能力，否则拒绝并报错；不传＝不动该会话现有能力"),
			}, "session_id", "task")),
		Run: runSendToSession,
	}
}

// runSendToSession 把话发给已有会话，默认语义是**插话**：对方执行中就注入它
// 当前这一轮（等价 call_api 调 interject mode=steer），空闲则直接作为新需求开跑
// ——中途发话一律立即生效，不排队占位。权限档与 dispatch_task / dispatch_sub
// 同一套规则（只能同等或降权）。此处比派发工具多挡一道——已有会话**自己的**权限
// 也不能被这条需求抬高（那个会话可能本就比本会话更窄，比如只读调研会话）。不传
// permission 时原样沿用该会话的档位，不改动任何配置。
//
// thinking 与三个能力开关（unsandboxed/browser/computer，dispatchCaps）同样
// 写进该会话配置再投递：能力（Permission/Tools）由运行指针每步从库同步
//（syncRunPerms），对方正在执行时下一步即生效；思考档位不同步运行指针——正在
// 执行的那一轮不中途切换、下一轮起生效（与人工 PATCH 改设置同款边界）。三个
// 能力开关只能关不能开（applyDispatchCaps）：true 要先过「本会话自己拥有」
// 这道校验，没有就拒绝，绝不静默钳制。
func runSendToSession(t *toolContext, args json.RawMessage) (string, error) {
	var p struct {
		SessionID  string `json:"session_id"`
		Task       string `json:"task"`
		Permission string `json:"permission"`
		Thinking   string `json:"thinking"`
		// 能力开关三参数：嵌入（匿名字段）让 dispatchCaps 的 json 字段平铺到
		// 本层——命名字段会让 "browser" 等键解不进来
		dispatchCaps
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return "", err
	}
	sid := strings.TrimSpace(p.SessionID)
	if sid == "" || strings.TrimSpace(p.Task) == "" {
		return "", fmt.Errorf("session_id 与 task 不能为空")
	}
	if sid == t.sess.ID {
		return "", fmt.Errorf("不能把任务发回主对话自己")
	}
	m, err := t.app.Store.Get(sid)
	if err != nil {
		return "", fmt.Errorf("会话 %s 不存在，先用 list_sessions 看看 id", sid)
	}
	if m.Mode == "assistant" {
		return "", fmt.Errorf("目标会话是另一个总控会话，不能作为派发目标")
	}
	// 可选参数先全部解析并把变更攒在内存副本上（校验失败在落库之前返回，
	// 不留半截改动），全部通过后一次 SaveMeta
	var hints []string
	metaDirty := false
	if strings.TrimSpace(p.Permission) != "" {
		perm, perr := t.dispatchPermission(p.Permission)
		if perr != nil {
			return "", perr
		}
		cur := permModeOf(m)
		if sandboxPolicyRank(perm) > sandboxPolicyRank(cur) {
			return "", fmt.Errorf("不能给已有会话提权：会话 %s 当前权限是「%s」（%s），permission=%s 比它宽。这条需求只能用「%s」或更窄的档位，或先请用户在权限面板把这个会话调宽",
				m.ID, permModeLabel(cur), cur, perm, permModeLabel(cur))
		}
		if perm != cur {
			// 权限档落装与能力联动收口在 applyPermissionChange（与人工 PATCH 权限
			// 面板同一套）：降到完全访问以下时取消捆绑能力、补回默认——人工改档
			// 是什么效果，AI 传 permission 就是什么效果。
			applyPermissionChange(m, perm, false)
			metaDirty = true
		}
		hints = append(hints, "权限档：「"+permModeLabel(perm)+"」（"+perm+"，只能同等或降权）")
	}
	if strings.TrimSpace(p.Thinking) != "" {
		thinking, terr := resolveDispatchThinking(p.Thinking)
		if terr != nil {
			return "", terr
		}
		if m.Thinking != thinking {
			m.Thinking = thinking
			metaDirty = true
		}
		hints = append(hints, "思考档位："+thinking+"（正在执行的那一轮不中途切换，下一轮起生效）")
	}
	if p.dispatchCaps.anySet() {
		tools, changes, cerr := t.applyDispatchCaps(m.Tools, permModeOf(m), p.dispatchCaps)
		if cerr != nil {
			return "", cerr
		}
		if fmt.Sprint(tools) != fmt.Sprint(m.Tools) {
			m.Tools = tools
			metaDirty = true
		}
		hints = append(hints, "能力开关："+strings.Join(changes, "、"))
	}
	if metaDirty {
		if err := t.app.Store.SaveMeta(m); err != nil {
			return "", fmt.Errorf("保存会话 %s 的设置（权限/思考档位/能力开关）失败：%w", m.ID, err)
		}
	}
	note := ""
	if len(hints) > 0 {
		note = "（" + strings.Join(hints, "；") + "）"
	}
	// 需求正文（relayMsgHead + task + relayMsgTail）由 deliverSub 走统一投递落库：
	// 投递一律插话——目标执行中就注入它当前这一轮（下一次调用模型前生效），空闲则
	// 直接落库开跑（两种情况都立即生效，不排队占位）
	// 末尾的 relayMsgTail 是定稿的建议免责（用户原话）：转达的是 AI 助理主管的理解，
	// 它额外加的要求只是建议，冲突时以用户原话为准——只有「转达」这条通道加，
	// 新派发的工作任务看不到用户原话，那句提示没有比较对象。
	// 经理代批＝轮次级授权（mgrnotify.go）：目标空闲、投递开出新轮才授权；目标
	// 执行中是插话（run=nil）——那一轮不是经理发起的，不授权也不动既有授权。
	note, run := t.deliverSub(m, relayMsgHead+"\n"+p.Task+relayMsgTail, note)
	t.app.grantManagerTurn(m.ID, run)
	return note, nil
}

func stopSessionTool() Tool {
	return Tool{
		Spec: toolSpec("stop_session", "停掉一个正在执行的任务会话（等效人工点该会话上的「停止」按钮，走服务端同一套停止逻辑）。用户说「停掉 / 别查了 / 取消那个任务 / 让他停下」时用它，参数只要会话 id。停止是**分级**的：先协作式取消（模型流、工具执行与等待都会收到取消信号，当前这一步跑完即停）；若 3 秒后仍未收口（执行卡死不响应取消），停止看门狗会自动强制终结——断开模型流、终止子进程与后台作业、置为停止态，保证停止最终必然生效。调用刚返回时该会话可能还显示「正在运行」，稍候即收尾。**只在用户明确要求停止时调用**：不要自己去掐任务。停止后的【派发回报】首句会写「已由用户手动停止」（触发者标「AI 助理主管（受用户指示）」）——那是人为叫停、不是故障，**不要再重派、不要续跑**，回用户一句已停止即可。",
			objSchema(map[string]any{
				"session_id": strProp("要停止的会话 id，来自 list_sessions（列表里带「正在运行」标记的才是在跑的）"),
			}, "session_id")),
		Run: runStopSession,
	}
}

// runStopSession 停掉一个正在执行的任务会话：调用服务端**既有**的停止逻辑
//（App.stopRunBy，与人工点会话上「停止」按钮走同一个函数：协作式取消 ctx、
// 终止该会话全部后台作业、把停止原因落库），不另造一套。差别只在触发者——
// 人工点按钮记 user，本工具记 assistant（AI 助理主管受用户指示代停），因此停止
// 记录、重启恢复与【派发回报】的首句都分得清是谁停的（两者都算人为叫停：
// Kind 都是 stopByUser，不会被当成故障而重新派发）。
func runStopSession(t *toolContext, args json.RawMessage) (string, error) {
	var p struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return "", err
	}
	sid := strings.TrimSpace(p.SessionID)
	if sid == "" {
		return "", fmt.Errorf("session_id 不能为空")
	}
	// 停自己不成：本会话就是 AI 助理主管（你正在说话的这个），停它等于掐掉自己
	// 这一轮，连回报都无从说起
	if sid == t.sess.ID {
		return "", fmt.Errorf("不能停本会话（AI 助理主管主对话，就是你正在说话的这个）：那等于掐掉自己这一轮。请用 list_sessions 查用户指名的那个任务会话的 id")
	}
	m, err := t.app.Store.Get(sid)
	if err != nil {
		return "", fmt.Errorf("会话 %s 不存在（先用 list_sessions 核对 id；列表里带「正在运行」标记的才是在跑的）", sid)
	}
	if m.Mode == "assistant" {
		return "", fmt.Errorf("会话 %s 是另一个总控（AI 助理主管）会话，不是可停的任务会话", sid)
	}
	// 先看内存注册表（与「停止」按钮同一口径）再叫停：停止请求发出后是协作式收尾，
	// 但执行体的登记就在注册表里，所以能立刻分辨「在跑」与「本来就空闲」
	running := t.app.IsRunning(sid)
	if !t.app.stopRunBy(sid, stopActorAssistant, stopTriggerNote(stopActorAssistant)) {
		return fmt.Sprintf("会话 %s「%s」当前不在运行（没有在执行的动作，也没有在跑的后台作业），无需停止。", sid, m.Title), nil
	}
	if !running {
		return fmt.Sprintf("会话 %s「%s」没有在执行的动作，但它有后台作业在跑，已一并终止（作业不随会话空闲而自己停）。", sid, m.Title), nil
	}
	return fmt.Sprintf("已发出停止请求：会话 %s「%s」会在当前这一步跑完后停下——先走协作式停止（模型流、工具执行与等待都会收到取消信号）；若 %d 秒内没有收尾（执行卡死不响应取消），停止看门狗会自动强制终结（断模型流、终止子进程与后台作业），保证停止最终必然生效。它的后台作业已一并终止；停止原因按「%s」落库，所以给本对话的【派发回报】首句会写明这是人为叫停（不是故障）。**不要重派、不要续跑**：收到回报或直接回用户一句已停止即可。",
		sid, m.Title, int(t.app.stopWatchdog/time.Second), stopTriggerNote(stopActorAssistant)), nil
}

// sessionInterrupted 判断一份（读到末尾的）会话历史是不是以中断收尾：末尾几行里
// 有中断注记（【执行中断】/【系统中断】，kind=report origin=interrupt）就算，除非
// 之后又有真人消息（那说明用户已经接续、中断翻篇了）。回报有中断标记用不着它，
// 但 read_session_summary（读别人历史）没有标记，靠它区分「正常完成」与「中断」，
// 从而决定过程内容给「要点」还是给「断点附近的原文」。
func sessionInterrupted(rows []*StoredMessage) bool {
	for i := len(rows) - 1; i >= 0 && i >= len(rows)-8; i-- {
		r := rows[i]
		if r == nil {
			continue
		}
		if r.Kind == kindReport && r.Origin == "interrupt" {
			return true
		}
		if r.Role == "user" && r.Kind == kindChat {
			return false
		}
	}
	return false
}

// ---------- 压缩摘要（设计对齐 DSH 版 summary.ts，只留本栈有的字段） ----------
// 回报摘要的字段与渲染规则见下面 reportDigest/buildReportDigest。

// changedFile 是一条「改动文件」记录：Path/Op 来自工具调用参数，其余字段是
// **核对结果**——回报里的路径必须与实际落盘对得上（曾出现回报路径不存在：
// 报告实际在 .jxai\tmp\，记录里却写成 .jxai\tmp\patch\）。
type changedFile struct {
	Path     string // 工具记录里的路径
	Op       string // 新建或覆盖 / 修改
	Display  string // 回报里展示的路径（核对后的口径）
	Rel      bool   // Display 是相对工作区的路径（回报据此标注所属工作区）
	WS       string // 所属工作区（相对路径展示用）
	Exists   bool   // 磁盘上确实存在
	Resolved string // 实际落盘路径（存在时）
	Note     string // 核对结论：已核对落盘 / 记录与实际不一致 / 未找到 / 远程未核对
}

var writeTools = map[string]bool{"write": true, "edit": true} // 改动文件的来源工具

var resultFailedPrefixes = []string{"工具执行失败", "未知工具", "（用户中断"}

// countProgress 折出会话进度：轮 = 用户侧消息数，步 = 带工具调用的助手消息数。
// 回报与中断进度共用这一份口径（见 runowner.go 的 sessionProgress），改这里两处同时变。
// 用户发图的自动注入调用对（origin=userimage）不算一步：那不是模型的一次调用。
func countProgress(rows []*StoredMessage) (rounds, steps int) {
	for _, r := range rows {
		if r == nil {
			continue
		}
		switch r.Role {
		case "user":
			rounds++
		case "assistant":
			if len(r.ToolCalls) > 0 && r.Origin != originUserImage {
				steps++
			}
		}
	}
	return rounds, steps
}

// summarizeSession 是同一口径的 []Message 版本（会话进度展示用）。
func summarizeSession(msgs []Message) (rounds, steps int) {
	for _, m := range msgs {
		switch m.Role {
		case "user":
			rounds++
		case "assistant":
			if len(m.ToolCalls) > 0 {
				steps++
			}
		}
	}
	return rounds, steps
}

// reportDigest 是【派发回报】里那份压缩摘要的数据：只留对回报有用、且人读得懂
// 的东西——轮数与步数、完整最终答复、结尾消息、折叠后的过程、核对过的改动文件。
// **不收集工具调用统计**：run_command×12 这类数字对汇报没用，只挤占上下文。
type reportDigest struct {
	Rounds, Steps int
	Final         string // 最终答复正文（宁长勿截，reportFinalCap 只挡病态超长）
	FinalSeq      int64  // 最终答复所在的消息序号（截断时给「完整版为会话第 N 条」用）
	FinalTotal    int    // 最终答复总字数
	FinalClipped  bool   // 是否被 reportFinalCap 截断
	HasFinal      bool
	Process       []string      // 过程内容：正常完成=压成要点；中断=断点附近原文
	Tail          []string      // 最终答复之后的收尾消息（一行式）
	Interrupted   bool          // 本轮是否中断收尾（决定过程内容怎么处理）
	Files         []changedFile // 改动文件（已与实际落盘核对）
}

// 回报的可读性参数：最终答复宁长勿截（reportFinalCap 只是防病态超长的兜底，
// 真被截时明示「已截断，完整版为会话第 N 条」）。
const (
	reportFinalCap    = 20000 // 最终答复全文上限（字）
	reportTailMax     = 5     // 附带的结尾消息条数
	reportTailClip    = 400   // 结尾消息单条上限（字）
	reportProcessKeep = 2     // 过程内容保留条数（最后 1-2 条）
	reportProcessClip = 220   // 正常完成时的过程要点上限（字）
	reportBreakClip   = 600   // 中断时断点附近原文的上限（字）
)

// displayableRow 判断一条消息能不能进回报摘要：对话内容与系统通知（回报/
// 中断/上传注记）可以；上下文材料（环境快照/拼装快照/请求快照/审计行/摘要行）
// 不进——它们是组装材料，不是「这个会话做了什么」。用户发图的自动注入调用对
// （origin=userimage）同样不进：那是后端替用户图片补的机械行，不是会话动作。
func displayableRow(m *StoredMessage) bool {
	switch m.Kind {
	case kindEnv, kindPrompt, kindRequest, kindAudit, kindInherit, kindSummary:
		return false
	}
	if m.Origin == originUserImage {
		return false
	}
	return true
}

// buildReportDigest 把会话消息流折成回报摘要数据。interrupted 由调用方给出
//（它知道本轮是正常收尾还是中断收尾）：中断时过程内容保留断点附近的原文，
// 正常完成时只留一两句要点。
func buildReportDigest(a *App, m *SessionMeta, rows []*StoredMessage, interrupted bool) reportDigest {
	dg := reportDigest{Interrupted: interrupted}
	dg.Rounds, dg.Steps = countProgress(rows)
	calls := map[string]string{} // callID → 工具名
	paths := map[string]string{} // callID → 参数里的 path
	type textAt struct {
		idx   int    // 在 rows 里的下标
		seq   int64  // 消息序号
		text  string // 正文
		plain bool   // 只有正文、没有工具调用（收尾答复的典型形态）
	}
	texts := []textAt{}
	fileMap := map[string]string{}
	fileOrder := []string{}
	for i, r := range rows {
		if r == nil {
			continue
		}
		switch r.Role {
		case "assistant":
			for _, tc := range r.ToolCalls {
				calls[tc.ID] = tc.Function.Name
				var arg struct {
					Path string `json:"path"`
				}
				if json.Unmarshal([]byte(tc.Function.Arguments), &arg) == nil && arg.Path != "" {
					paths[tc.ID] = arg.Path
				}
			}
			if s := strings.TrimSpace(r.Text()); s != "" {
				texts = append(texts, textAt{idx: i, seq: r.Seq, text: s, plain: len(r.ToolCalls) == 0})
			}
		case "tool":
			name, p := calls[r.ToolCallID], paths[r.ToolCallID]
			if name == "" || !writeTools[name] || p == "" || failedToolResult(r.Text()) {
				continue
			}
			op := "新建或覆盖"
			if name == "edit" {
				op = "修改"
			}
			if _, ok := fileMap[p]; !ok {
				fileOrder = append(fileOrder, p)
			}
			fileMap[p] = op
		}
	}
	// 最终答复：优先取「只有正文、没有工具调用」的最后一段（那才是收尾答复）；
	// 一段都没有（执行中途被打断）就退回最后一段助手正文——比原先「一律取最后
	// 一段正文」更贴近「最终答复」四个字。
	finalAt := -1
	for i := len(texts) - 1; i >= 0; i-- {
		if texts[i].plain {
			finalAt = i
			break
		}
	}
	if finalAt < 0 && len(texts) > 0 {
		finalAt = len(texts) - 1
	}
	if finalAt >= 0 {
		dg.HasFinal = true
		dg.FinalSeq = texts[finalAt].seq
		body := texts[finalAt].text
		dg.FinalTotal = len([]rune(body))
		if r := []rune(body); len(r) > reportFinalCap {
			dg.Final = string(r[:reportFinalCap])
			dg.FinalClipped = true
		} else {
			dg.Final = body
		}
		// 过程内容＝最终答复之前的助手正文：正常完成压成要点（一两句），
		// 中断则保留断点附近的原文（格式留着，一眼看出中断前在干嘛）
		prev := texts[:finalAt]
		if len(prev) > reportProcessKeep {
			prev = prev[len(prev)-reportProcessKeep:]
		}
		for _, t := range prev {
			if dg.Interrupted {
				dg.Process = append(dg.Process, clipRunes(t.text, reportBreakClip))
			} else {
				dg.Process = append(dg.Process, clipText(t.text, reportProcessClip))
			}
		}
		// 结尾消息＝最终答复之后的收尾内容（交付结果/中断/上传等系统注记都在这里）
		for _, r := range rows[texts[finalAt].idx+1:] {
			if r == nil || !displayableRow(r) {
				continue
			}
			dg.Tail = append(dg.Tail, historyLine(r, reportTailClip))
		}
		if len(dg.Tail) > reportTailMax {
			dg.Tail = dg.Tail[len(dg.Tail)-reportTailMax:]
		}
	}
	for _, p := range fileOrder {
		dg.Files = append(dg.Files, resolveChangedFile(a, m, p, fileMap[p]))
	}
	return dg
}

// failedToolResult 判断一条工具结果是不是失败结尾（失败的不算「成功写入」）。
func failedToolResult(s string) bool {
	s = strings.TrimSpace(s)
	for _, pre := range resultFailedPrefixes {
		if strings.HasPrefix(s, pre) {
			return true
		}
	}
	return false
}

// ---------- 回报渲染 ----------

// roleLabel 给一条消息一个人类可读的身份标签（结尾消息/过程内容展示用）。
func roleLabel(m *StoredMessage) string {
	base := map[string]string{"user": "用户", "assistant": "助手", "tool": "工具"}[m.Role]
	if base == "" {
		base = m.Role
	}
	switch m.Kind {
	case kindReport:
		switch m.Origin {
		case "interrupt":
			base = "系统通知（中断）"
		case "upload":
			base = "系统通知（上传）"
		default:
			base = "系统通知"
		}
	case kindAiUser:
		base = "AI 用户消息"
	}
	return base
}

// historyLine 把一条消息渲染成回报里的「结尾消息」一行（压成单行、限长）。
func historyLine(m *StoredMessage, clip int) string {
	body := strings.TrimSpace(m.Text())
	if body == "" {
		if len(m.ToolCalls) > 0 {
			names := []string{}
			for _, tc := range m.ToolCalls {
				names = append(names, tc.Function.Name)
			}
			body = "（工具调用 " + strings.Join(names, "、") + "）"
		} else {
			body = "（无文本内容）"
		}
	}
	return fmt.Sprintf("[%d] %s：%s", m.Seq, roleLabel(m), clipText(body, clip))
}

// renderChangedFiles 渲染「改动文件」清单：路径按实际落盘核对后的口径展示，
// 相对路径标注所属工作区（AI 助理主管据此拼绝对路径做交付登记），核对结论
//（一致/不一致/找不到/远程未核对）一并写明。
func renderChangedFiles(files []changedFile) []string {
	if len(files) == 0 {
		return []string{"· 改动文件：无（未记录到成功的写文件动作）"}
	}
	out := []string{"· 改动文件："}
	for _, f := range files {
		meta := []string{f.Op}
		if f.Rel && f.WS != "" {
			meta = append(meta, "工作区 "+f.WS)
		}
		if f.Note != "" {
			meta = append(meta, f.Note)
		}
		out = append(out, "  - "+f.Display+"（"+strings.Join(meta, "；")+"）")
	}
	return out
}

// resolveChangedFile 核对一条改动记录与实际落盘：write/edit 的记录来自工具
// 参数，未必等于文件真正落地的位置（曾出现回报路径不存在：报告实际在
// .jxai\tmp\，记录里却写成 .jxai\tmp\patch\）。这里先按记录路径找一遍，找不到
// 再按文件名在工作区里找一遍，唯一命中即认定「实际落盘」并注明差异；确实
// 找不到的如实标出，不硬说文件在。
func resolveChangedFile(a *App, m *SessionMeta, path, op string) changedFile {
	ws := ""
	if m != nil {
		ws = m.Workspace
	}
	if ws == "" && a != nil && a.Cfg != nil {
		ws = a.Cfg.Workspace
	}
	cf := changedFile{Path: path, Op: op, Display: path, WS: ws}
	if m != nil && m.Remote != nil {
		cf.Note = "远程工作区（" + m.Remote.Dir + "），未在本机核对"
		return cf
	}
	if filepath.IsAbs(path) {
		if pathExists(path) {
			cf.Exists, cf.Resolved, cf.Note = true, path, "已核对落盘"
			return cf
		}
	} else {
		cf.Rel = true
		if ws != "" {
			if joined := filepath.Join(ws, path); pathExists(joined) {
				cf.Exists, cf.Resolved, cf.Note = true, joined, "已核对落盘"
				return cf
			}
		}
	}
	if ws != "" {
		if hit := findFileInWorkspace(ws, filepath.Base(path)); hit != "" {
			cf.Exists, cf.Resolved = true, hit
			// findFileInWorkspace 的 hit 来自磁盘列举（macOS 为 NFD 形态），与
			// 配置工作区（常为 NFC）字面 Rel 会误判工作区外——两侧过 canonicalFor
			if rel, err := filepath.Rel(canonicalFor(ws), canonicalFor(hit)); err == nil && !strings.HasPrefix(rel, "..") {
				cf.Display, cf.Rel = filepath.ToSlash(rel), true
			} else {
				cf.Display, cf.Rel = hit, false
			}
			cf.Note = "已核对：工具记录为 " + path + "，实际落盘 " + cf.Display
			return cf
		}
	}
	cf.Note = "未在磁盘上找到（可能已被移动、删除，或由外部程序产生）"
	return cf
}

// findFileInWorkspace 在工作区里按文件名找文件（核对路径用）：跳过 .git /
// 数据目录 / 快照正文等噪音，唯一命中才返回（多个同名文件时不敢乱认）。
func findFileInWorkspace(ws, base string) string {
	if base == "" || base == "." || base == "/" || base == "\\" {
		return ""
	}
	skipDirs := map[string]bool{".git": true, "node_modules": true, "data": true, "__pycache__": true}
	matches := []string{}
	budget := 20000 // 遍历上限：工作区再大也不为一次回报跑遍整棵树
	_ = filepath.WalkDir(ws, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if budget <= 0 || len(matches) > 1 {
			return fs.SkipAll
		}
		budget--
		if d.IsDir() {
			name := d.Name()
			if p != ws && (skipDirs[name] || (name == "snapshots" && filepath.Base(filepath.Dir(p)) == ".jxai")) {
				return fs.SkipDir
			}
			return nil
		}
		if d.Name() == base {
			matches = append(matches, p)
		}
		return nil
	})
	if len(matches) == 1 {
		return matches[0]
	}
	return ""
}

// pathExists 判断路径存在且是文件（目录不算「文件落盘了」）。
func pathExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

// clipText 压缩空白并按上限截断。
func clipText(s string, limit int) string {
	space := regexp.MustCompile(`\s+`)
	flat := strings.TrimSpace(space.ReplaceAllString(s, " "))
	r := []rune(flat)
	if len(r) <= limit {
		return flat
	}
	return string(r[:limit-1]) + "…"
}

// renderSummary 渲染【派发回报】里的压缩摘要：轮数/步数、最终答复全文、最终
// 答复之后的结尾消息、过程内容（正常完成=要点，中断=断点附近原文）、核对过的
// 改动文件清单。中断原因由调用方写在摘要之前（runtime.go 的 head），这里不重复。
func renderSummary(a *App, m *SessionMeta, rows []*StoredMessage, interrupted bool) string {
	dg := buildReportDigest(a, m, rows, interrupted)
	ws := m.Workspace
	if ws == "" && a != nil && a.Cfg != nil {
		ws = a.Cfg.Workspace
	}
	lines := []string{
		fmt.Sprintf("【会话 %s】%s —— 共 %d 轮 / %d 步", m.ID, m.Title, dg.Rounds, dg.Steps),
		"· 工作区：" + ws,
	}
	switch {
	case !dg.HasFinal:
		lines = append(lines, "· 最终答复：（本轮没有助手正文输出）")
	case dg.FinalClipped:
		lines = append(lines, fmt.Sprintf("· 最终答复（已截断：会话第 %d 条共 %d 字，此处显示前 %d 字；完整版为会话第 %d 条，用 read_session_messages(session_id=%s, seq=%d) 读全文）：\n%s",
			dg.FinalSeq, dg.FinalTotal, reportFinalCap, dg.FinalSeq, m.ID, dg.FinalSeq, dg.Final))
	default:
		lines = append(lines, fmt.Sprintf("· 最终答复全文（会话第 %d 条，共 %d 字）：\n%s", dg.FinalSeq, dg.FinalTotal, dg.Final))
	}
	if len(dg.Tail) > 0 {
		lines = append(lines, "· 结尾消息（最终答复之后的收尾内容）：\n  - "+strings.Join(dg.Tail, "\n  - "))
	}
	if len(dg.Process) > 0 {
		label := "· 过程要点（正常完成，只留要点）："
		if dg.Interrupted {
			label = "· 断点附近的过程内容（中断，保留原文）："
		}
		lines = append(lines, label+"\n  - "+strings.Join(dg.Process, "\n  - "))
	}
	lines = append(lines, renderChangedFiles(dg.Files)...)
	lines = append(lines, "（以上是压缩摘要：不含工具调用统计；需要工具参数细节可让用户点进该会话，或用 read_session_messages 翻原文。）")
	return strings.Join(lines, "\n")
}
