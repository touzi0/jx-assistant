package main

// 子对话身份提示的位置与形态契约（2026-12-20 用户最终口径）：
// 身份行走**环境快照管线**（env 行差分），与权限变更消息同一形态——模型以
// 「# 环境更新（新增条目……）- 本会话是子对话……」读到它，前端按环境快照
// 的既有折叠样式显示，随分支复制继承。位置铁律由**落库时机**保证：
// sessioncreate.go 在建会话事务里预落一条 env 快照行（内容＝子会话当前
// envPrompt，含身份行），排在承接段之后、任何用户消息之前——渲染出来身份
// 行恰在 KV 前缀断点（承接段结束处）之后、用户消息之前。绝不能等 Assemble
// 才落（追加式落库会排到用户消息之后——2026-12-20 之前的错误形态，模型分
// 不清父对话消息与子对话指令）。envPrompt 对子会话恒含身份行：Assemble 重
// 算与预落行一致即不落新行，身份行不会在后续轮次被差分【移除】漂走。
//
// 历史教训三则（都在这条链路上翻过车，钉死防回归）：
//   1. 身份行随 Assemble 落（2026-12-20 前）：排到首条用户消息**之后**；
//   2. 身份段拼进 systemPrompt（中间版）：sys 从第一条消息起与父对话分叉，
//      父对话的 KV 前缀缓存全部作废——断点必须在承接段**结束处**；
//   3. 组装期合成不落库（中间版）：前端看不到、不随分支复制、脱离 env 管线
//      ——载体必须走用户指定的环境快照差分形态。

import (
	"strings"
	"testing"
)

// 身份行指纹：envPrompt 里身份行的独有字样。
const subIdentityMark = "本会话是子对话"

// countIdentity 统计一次组装结果里身份行出现的次数（env 差分/整份渲染算一次）。
func countIdentity(msgs []Message) int {
	n := 0
	for _, m := range msgs {
		n += strings.Count(m.Text(), subIdentityMark)
	}
	return n
}

// identityAt 返回身份行所在消息的索引（-1 = 没有）。
func identityAt(msgs []Message) int {
	for i, m := range msgs {
		if strings.Contains(m.Text(), subIdentityMark) {
			return i
		}
	}
	return -1
}

// firstMsgWith 找第一条正文含指定文本的 user 消息索引。
func firstMsgWith(msgs []Message, text string) int {
	for i, m := range msgs {
		if m.Role == "user" && strings.Contains(m.Text(), text) {
			return i
		}
	}
	return -1
}

// clipMsg 失败信息用的消息摘要。
func clipMsg(m Message) string {
	s := m.Text()
	r := []rune(s)
	if len(r) > 50 {
		s = string(r[:50]) + "…"
	}
	return m.Role + "|" + strings.ReplaceAll(s, "\n", "⏎")
}

// briefSeq 整段序列的失败摘要。
func briefSeq(msgs []Message) string {
	var b strings.Builder
	for i, m := range msgs {
		if i > 0 {
			b.WriteString(" → ")
		}
		b.WriteString(clipMsg(m))
	}
	return b.String()
}

// subEnvRowCount 数库里 env 行（预落契约：继承的父 env 行之外恰多一条身份快照
// 行，Assemble 不再落新行）。
func subEnvRowCount(a *App, sid string) int {
	raw, err := a.Store.RawMessagesAll(sid)
	if err != nil {
		return -1
	}
	n := 0
	for _, x := range raw {
		if x.Kind == kindEnv {
			n++
		}
	}
	return n
}

// ① 手动克隆子对话（右栏「＋新建」，最吃 KV 前缀命中的形态）：完整跑
// OpenRound + Assemble（RunAgent 首步的同一组装管线）。断言——父对话下一
// 次请求的全部消息与子对话首轮请求的对应前缀**逐字节一致**（KV 前缀完整命
// 中，断点在承接段结束处）；断点后第一条新内容是「环境更新·新增条目」差分
// 消息且新增的恰是身份行；其后紧接子对话自己的用户消息。
func TestManualSubIdentityEnvDiffBeforeUserMsg(t *testing.T) {
	a, main := newDispatchTestApp(t)
	// 父会话跑过一轮：历史 + 真实 env 快照行（与真实路径同源）
	appendRowOf(t, a, main.ID, TextMessage("user", "父对话里用户的问题"), kindChat, "")
	appendRowOf(t, a, main.ID, TextMessage("assistant", "父对话的答复，第一轮完成"), kindChat, "")
	_ = a.ctxEngine().Assemble(main, nil)
	// 父对话「下一次请求」的形态 = KV 前缀基准
	a.ctxEngine().OpenRound(main, nil)
	parentMsgs := a.ctxEngine().Assemble(main, nil).Msgs
	if len(parentMsgs) == 0 || parentMsgs[0].Role != "system" {
		t.Fatalf("父对话组装异常：%s", briefSeq(parentMsgs))
	}

	sub, err := a.createSession(createSessionParams{ParentID: main.ID, CloneFromParent: true, CopyHistory: true})
	if err != nil {
		t.Fatal(err)
	}
	if a.systemPrompt(sub) != a.systemPrompt(main) {
		t.Fatal("子对话 systemPrompt 必须与父对话逐字节一致（同模式克隆，KV 前缀命中之根）")
	}
	const ownMsg = "用户给子对话发的第一条消息"
	appendRowOf(t, a, sub.ID, TextMessage("user", ownMsg), kindChat, "")
	a.ctxEngine().OpenRound(sub, nil)
	msgs := a.ctxEngine().Assemble(sub, nil).Msgs

	// 前缀逐字节一致：子对话前 len(parentMsgs) 条 == 父对话下一次请求的全部
	if len(msgs) <= len(parentMsgs) {
		t.Fatalf("子对话序列应长于父对话前缀：%d vs %d", len(msgs), len(parentMsgs))
	}
	for i := 0; i < len(parentMsgs); i++ {
		if msgs[i].Role != parentMsgs[i].Role || msgs[i].Text() != parentMsgs[i].Text() {
			t.Fatalf("KV 前缀在第 %d 条分叉（必须逐字节一致）：\n父: %s\n子: %s",
				i, clipMsg(parentMsgs[i]), clipMsg(msgs[i]))
		}
	}
	// 断点后第一条新内容 = 环境更新差分，新增条目恰为身份行
	cut := len(parentMsgs)
	diffMsg := msgs[cut]
	if diffMsg.Role != "user" || !strings.Contains(diffMsg.Text(), "# 环境更新") {
		t.Fatalf("断点后第一条新内容应是「环境更新」差分消息，实得: %s", clipMsg(diffMsg))
	}
	if !strings.Contains(diffMsg.Text(), subIdentityMark) {
		t.Fatalf("差分新增条目应含身份行，实得: %s", clipMsg(diffMsg))
	}
	if strings.Contains(diffMsg.Text(), "【移除】") {
		t.Fatalf("克隆瞬间的差分不应有移除条目（环境未变，只新增身份行）: %s", clipMsg(diffMsg))
	}
	// 其后紧接子对话自己的用户消息
	if firstMsgWith(msgs, ownMsg) != cut+1 {
		t.Fatalf("身份差分之后应紧接子对话用户消息（实得索引 %d）\n序列：%s",
			firstMsgWith(msgs, ownMsg), briefSeq(msgs))
	}
	if n := countIdentity(msgs); n != 1 {
		t.Fatalf("身份行应全序列仅一条，实得 %d 条", n)
	}
	// Assemble 不落新 env 行：库里 = 继承的父 env 行 + 预落身份快照行，恰 2 条
	if n := subEnvRowCount(a, sub.ID); n != 2 {
		t.Fatalf("子对话库里 env 行应恰 2 条（继承父快照 1 + 预落身份快照 1，Assemble 不落），实得 %d", n)
	}
}

// ② 子对话第二轮：身份差分位置固定在第一条自有用户消息之前、仍仅一条；
// 两轮之间前缀只追加（后续请求照常命中缓存）。
func TestSubIdentityStableAcrossRounds(t *testing.T) {
	a, main := newDispatchTestApp(t)
	appendRowOf(t, a, main.ID, TextMessage("user", "父对话的问题"), kindChat, "")
	appendRowOf(t, a, main.ID, TextMessage("assistant", "父对话的答复"), kindChat, "")
	_ = a.ctxEngine().Assemble(main, nil)
	sub, err := a.createSession(createSessionParams{ParentID: main.ID, CloneFromParent: true, CopyHistory: true})
	if err != nil {
		t.Fatal(err)
	}
	const ownMsg = "用户给子对话发的第一条消息"
	appendRowOf(t, a, sub.ID, TextMessage("user", ownMsg), kindChat, "")
	a.ctxEngine().OpenRound(sub, nil)
	first := a.ctxEngine().Assemble(sub, nil).Msgs

	// 第二轮：模型答复 + 用户再发一条
	appendRowOf(t, a, sub.ID, TextMessage("assistant", "子对话第一轮答复"), kindChat, "")
	appendRowOf(t, a, sub.ID, TextMessage("user", "用户给子对话发的第二条消息"), kindChat, "")
	second := a.ctxEngine().Assemble(sub, nil).Msgs

	for label, msgs := range map[string][]Message{"第一轮": first, "第二轮": second} {
		if n := countIdentity(msgs); n != 1 {
			t.Fatalf("%s：身份行应仅一条，实得 %d 条", label, n)
		}
		if id, own := identityAt(msgs), firstMsgWith(msgs, ownMsg); id < 0 || own < 0 || id > own {
			t.Fatalf("%s：身份行（%d）必须在第一条自有用户消息（%d）之前\n序列：%s",
				label, id, own, briefSeq(msgs))
		}
	}
	if len(second) < len(first) {
		t.Fatalf("第二轮应只追加: %d vs %d", len(second), len(first))
	}
	for i := 0; i < len(first); i++ {
		if second[i].Role != first[i].Role || second[i].Text() != first[i].Text() {
			t.Fatalf("第二轮在第 %d 条改写了第一轮内容（前缀必须稳定）:\n前: %s\n后: %s",
				i, clipMsg(first[i]), clipMsg(second[i]))
		}
	}
}

// ③ dispatch_sub 派发的子对话（无承接段）：身份快照行是首条 env 行，渲染为
// 整份快照（含身份行），在任务书之前、仅一条。
func TestDispatchedSubIdentityBeforeTaskBrief(t *testing.T) {
	a, main := newDispatchTestApp(t)
	sub, err := a.createSession(createSessionParams{Mode: "task", ParentID: main.ID})
	if err != nil {
		t.Fatal(err)
	}
	const brief = "【派发子对话】\n\n把 A 目录整理好"
	appendRowOf(t, a, sub.ID, TextMessage("user", brief), kindAiUser, "dispatch")
	a.ctxEngine().OpenRound(sub, nil)
	msgs := a.ctxEngine().Assemble(sub, nil).Msgs

	if n := countIdentity(msgs); n != 1 {
		t.Fatalf("派发子对话应恰有一条身份行，实得 %d 条", n)
	}
	id, briefAt := identityAt(msgs), firstMsgWith(msgs, brief)
	if id < 0 || briefAt < 0 || id > briefAt {
		t.Fatalf("身份行（%d）必须在任务书（%d）之前\n序列：%s", id, briefAt, briefSeq(msgs))
	}
	if id == 0 {
		t.Fatal("身份快照不该排到 system 之前（防御）")
	}
	if !strings.Contains(msgs[id].Text(), "# 运行环境快照") {
		t.Fatalf("无承接子对话的身份快照应渲染为首条整份快照，实得: %s", clipMsg(msgs[id]))
	}
	// Assemble 不落新行（envPrompt 重算与预落一致）
	if n := subEnvRowCount(a, sub.ID); n != 1 {
		t.Fatalf("派发子对话库里 env 行应恰 1 条（预落身份快照），实得 %d", n)
	}
}

// ④ 主对话（无父会话）不带身份行：envPrompt 与组装序列都不带。
func TestMainSessionHasNoSubIdentity(t *testing.T) {
	a, main := newDispatchTestApp(t)
	if strings.Contains(a.envPrompt(main), subIdentityMark) {
		t.Fatal("主对话 envPrompt 不该带身份行")
	}
	appendRowOf(t, a, main.ID, TextMessage("user", "主对话的用户消息"), kindChat, "")
	a.ctxEngine().OpenRound(main, nil)
	msgs := a.ctxEngine().Assemble(main, nil).Msgs
	if n := countIdentity(msgs); n != 0 {
		t.Fatalf("主对话请求不该出现身份行，实得 %d 条", n)
	}
}

// ⑤ 单元级：身份行只在 envPrompt（子会话），不进 systemPrompt（sys 与父对话
// 逐字节一致是 KV 命中之根）。
func TestSubIdentityOnlyInEnvPrompt(t *testing.T) {
	a, main := newDispatchTestApp(t)
	sub, err := a.createSession(createSessionParams{Mode: "task", ParentID: main.ID})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(a.envPrompt(sub), subIdentityMark) {
		t.Fatal("子对话 envPrompt 应含身份行（差分稳定的根）")
	}
	if strings.Contains(a.systemPrompt(sub), subIdentityMark) {
		t.Fatal("子对话 systemPrompt 不该带身份行（会从第一条消息起打断父对话 KV 前缀）")
	}
}

// ⑥ 建会话事务预落：库里 env 行含身份行、排在承接段之后、任何用户消息之前
//（不落库就等 Assemble 落——那会排到用户消息之后）。
func TestSubEnvRowPreseededInCreateTx(t *testing.T) {
	a, main := newDispatchTestApp(t)
	appendRowOf(t, a, main.ID, TextMessage("user", "父问题"), kindChat, "")
	appendRowOf(t, a, main.ID, TextMessage("assistant", "父答复"), kindChat, "")
	_ = a.ctxEngine().Assemble(main, nil)
	sub, err := a.createSession(createSessionParams{ParentID: main.ID, CloneFromParent: true, CopyHistory: true})
	if err != nil {
		t.Fatal(err)
	}
	// 建会话即落：库里最后一条是含身份行的 env 快照行（排在承接段之后，
	// 用户消息尚未存在）
	raw, err := a.Store.RawMessagesAll(sub.ID)
	if err != nil {
		t.Fatal(err)
	}
	if raw[len(raw)-1].Kind != kindEnv || !strings.Contains(raw[len(raw)-1].Text(), subIdentityMark) {
		t.Fatalf("建会话事务里应预落含身份行的 env 快照行（库里最后一条），实得 kind=%s", raw[len(raw)-1].Kind)
	}
	envIdx := len(raw) - 1
	// 落一条子对话**自有**用户消息，断言预落行排在它之前
	const ownMsg = "用户给子对话发的第一条消息"
	appendRowOf(t, a, sub.ID, TextMessage("user", ownMsg), kindChat, "")
	raw, err = a.Store.RawMessagesAll(sub.ID)
	if err != nil {
		t.Fatal(err)
	}
	ownIdx := -1
	for i, x := range raw {
		if x.Kind == kindChat && x.Role == "user" && strings.Contains(x.Text(), ownMsg) {
			ownIdx = i
		}
	}
	if ownIdx < 0 || envIdx >= ownIdx {
		t.Fatalf("预落身份快照行（%d）应排在子对话自有用户消息（%d）之前", envIdx, ownIdx)
	}
}
