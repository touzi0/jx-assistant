package main

// 待审批计划的作废纪律（2026-12-07）：**用户亲口发话或点停止，挂着的待审批计划
// 一律作废**（不是批准）——普通计划（exit_plan_mode 同步等待）、后台计划
// （exit_plan_mode background）、重启遗留的（只剩库里那份）三种形态一起收。
// 背景：计划卡拦在前面时，模型已经输出完、用户直接发话，插话却排在它后面
// 到不了模型（普通计划把整轮卡在审批等待上），用户必须先手动点「取消计划」。
// 这里按四种组合各验一遍：普通/后台 × 插话/停止，外加「取消计划」按钮（同步
// 计划的那条分支曾是嵌在 __approve__ 里的死代码）与重启遗留的取消。

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// newVoidTestApp 与 newPlanTestApp 同一套最小内存结构，另把经理代批的两张表
// 建起来（handleInterject 的 revokeManagerTurn 会写它们）。
func newVoidTestApp(t *testing.T, st *Store) *App {
	t.Helper()
	a := newPlanTestApp(t, st)
	a.mgrTurns = map[string]mgrTurnGrant{}
	a.mgrTurnGen = map[string]int64{}
	a.stopWatchdog = time.Hour // 测试里不触发硬终结（真收口由测试自己 finishRun）
	return a
}

// waitPlanWaiter 等会话的普通计划审批等待者挂出来，返回它的提问 id。
func waitPlanWaiter(t *testing.T, a *App, sid string) string {
	t.Helper()
	for i := 0; i < 500; i++ {
		if id := a.planWaiterOf(sid); id != "" {
			return id
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("计划审批等待者没挂出来")
	return ""
}

// collectEvents 订阅全局事件并收进切片（has 回查某条广播发过没有）。
func collectEvents(a *App) (func(string, string) bool, func()) {
	ch, unsub := a.subscribe()
	var mu sync.Mutex
	var events []Event
	go func() {
		for ev := range ch {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		}
	}()
	has := func(typ, qid string) bool {
		time.Sleep(30 * time.Millisecond) // 放行广播
		mu.Lock()
		defer mu.Unlock()
		for _, ev := range events {
			if ev.Type == typ && (qid == "" || ev.QuestionID == qid) {
				return true
			}
		}
		return false
	}
	return has, unsub
}

// 工具结果措辞纪律：写「已取消」、交代用户直接发话，且不出现「批准了 / 已批准 /
// 已通过」（前端计划卡按这几个词亮「已通过」徽章），也不说成本轮被停止。
func checkVoidedByMessage(t *testing.T, s string) {
	t.Helper()
	if !strings.Contains(s, "已取消") || !strings.Contains(s, "直接发来了新消息") {
		t.Fatalf("工具结果应说明计划已取消、原因是用户直接发话，实际 %q", s)
	}
	for _, bad := range []string{"批准了", "已批准", "已通过", "被用户停止"} {
		if strings.Contains(s, bad) {
			t.Fatalf("作废说明不该出现 %q（不是批准、也不是停止），实际 %q", bad, s)
		}
	}
}

// 普通计划 + 插话：等待审批的 exit_plan_mode 被唤醒，工具结果说明「用户直接
// 发话、计划作废」；本轮不停（仍在计划模式、不置位步数重算），库里的记录与卡
// 都收掉，迟到的批准被拒。
func TestUserMessageVoidsSyncPlan(t *testing.T) {
	st := testPlanStore(t)
	a := newVoidTestApp(t, st)
	sess := createPlanSession(t, st, "s1", "会话一", true)
	has, unsub := collectEvents(a)
	defer unsub()

	var reset bool
	tc := &toolContext{ctx: context.Background(), app: a, sess: sess, planApproved: &reset}
	out := make(chan string, 1)
	go func() {
		s, err := runExitPlanMode(tc, json.RawMessage(`{"plan":"# 计划\n第一步 A，第二步 B"}`))
		if err != nil {
			out <- "err:" + err.Error()
			return
		}
		out <- s
	}()
	qid := waitPlanWaiter(t, a, "s1")

	// 用户插话（发消息）：作废
	if pairs := a.voidPendingPlans(sess, planVoidByMessage); len(pairs) != 0 {
		t.Fatalf("普通计划的作废由工具结果自带说明，不该再出回执对，实际 %+v", pairs)
	}
	select {
	case s := <-out:
		checkVoidedByMessage(t, s)
	case <-time.After(2 * time.Second):
		t.Fatal("用户发话后等待审批的 exit_plan_mode 没有返回（模型仍被计划卡拦着）")
	}
	if reset {
		t.Fatal("作废不是批准，不该置位步数重算信号")
	}
	if !sess.PlanMode {
		t.Fatal("作废不改会话模式：仍在计划模式（本轮带着新话继续）")
	}
	if a.planWaiterOf("s1") != "" {
		t.Fatal("作废后等待者应已摘掉")
	}
	if _, ok := st.PendingPlanOf("s1"); ok {
		t.Fatal("作废后库里的待审批记录应清掉")
	}
	for _, q := range a.pendingQuestions() {
		if q.Kind == askKindPlan {
			t.Fatalf("作废后兜底轮询不该再把它挂出来，实际 %+v", q)
		}
	}
	if !has("question_resolved", qid) {
		t.Fatal("作废后应广播 question_resolved（前端据此收掉审批卡）")
	}
	if err := a.resolveQuestion(qid, "__approve__"); err == nil {
		t.Fatal("已作废的审批请求不该再能批准")
	}
}

// 普通计划 + 插话（走 HTTP 入口）：计划卡拦着本轮、用户按默认「排队」设置发
// 消息——这条消息必须按插话注入（排队要等本轮结束，而本轮正卡在审批上），
// 审批等待随之被唤醒；回执顺序＝用户的话先入队、再作废。
func TestInterjectUnblocksSyncPlan(t *testing.T) {
	st := testPlanStore(t)
	a := newVoidTestApp(t, st)
	sess := createPlanSession(t, st, "s1", "会话一", true)
	run, ok := a.beginRun("s1") // 本轮在跑（卡在审批等待上）
	if !ok {
		t.Fatal("登记执行失败")
	}
	defer a.finishRun("s1")
	has, unsub := collectEvents(a)
	defer unsub()
	out := make(chan string, 1)
	go func() {
		s, err := runExitPlanMode(&toolContext{ctx: run.ctx, app: a, sess: sess},
			json.RawMessage(`{"plan":"# 计划"}`))
		if err != nil {
			out <- "err:" + err.Error()
			return
		}
		out <- s
	}()
	qid := waitPlanWaiter(t, a, "s1")

	req := httptest.NewRequest("POST", "/api/sessions/s1/interject",
		strings.NewReader(`{"content":"先别动计划，我补充一点","mode":"queue"}`))
	req.SetPathValue("id", "s1")
	w := httptest.NewRecorder()
	a.handleInterject(w, req)
	if w.Code != 200 {
		t.Fatalf("插话应被受理，实际 %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Accepted bool         `json:"accepted"`
		Mode     string       `json:"mode"`
		Pending  PendingState `json:"pending"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应解析失败: %v", err)
	}
	if !resp.Accepted || resp.Mode != "steer" {
		t.Fatalf("计划卡拦着本轮时，排队设置下的消息也要按插话注入，实际 accepted=%v mode=%q", resp.Accepted, resp.Mode)
	}
	select {
	case s := <-out:
		checkVoidedByMessage(t, s)
	case <-time.After(2 * time.Second):
		t.Fatal("插话后等待审批的 exit_plan_mode 没有返回")
	}
	if a.planWaiterOf("s1") != "" || run.ctx.Err() != nil {
		t.Fatalf("作废只结束审批等待，本轮不能被停：waiter=%q ctxErr=%v", a.planWaiterOf("s1"), run.ctx.Err())
	}
	if !has("question_resolved", qid) {
		t.Fatal("作废后应广播 question_resolved（前端据此收掉审批卡）")
	}
	ps := a.pendingOf("s1")
	if len(ps.Steer) != 1 || ps.Steer[0].Content != "先别动计划，我补充一点" || ps.Steer[0].Origin != "interject" {
		t.Fatalf("用户的话应作为插话在队列里等下一步注入，实际 %+v", ps.Steer)
	}
	// 没有计划卡拦着时，排队设置照旧排队（不因这次改动把所有人的排队改成插话）
	req2 := httptest.NewRequest("POST", "/api/sessions/s1/interject", strings.NewReader(`{"content":"第二条","mode":"queue"}`))
	req2.SetPathValue("id", "s1")
	w2 := httptest.NewRecorder()
	a.handleInterject(w2, req2)
	var resp2 struct {
		Mode string `json:"mode"`
	}
	_ = json.Unmarshal(w2.Body.Bytes(), &resp2)
	if resp2.Mode != "queue" {
		t.Fatalf("没有计划卡拦着时排队设置应照旧排队，实际 %q", resp2.Mode)
	}
}

// 后台计划 + 插话（执行中，插话模式）：后台条目标记已取消、卡收掉，回执对
// （当初那次 exit_plan_mode 的后续结果）与用户的话**一次入队**、只 kick 一次——
// 分两次 push 的话第一次的 kick 会在作废之前叫醒主循环排水，模型白跑一轮。
func TestInterjectVoidsBackgroundPlan(t *testing.T) {
	st := testPlanStore(t)
	a := newVoidTestApp(t, st)
	sess := createPlanSession(t, st, "s1", "会话一", false)
	run, ok := a.beginRun("s1")
	if !ok {
		t.Fatal("登记执行失败")
	}
	defer a.finishRun("s1")
	item, err := a.asyncAdd(asyncAsk{SessionID: "s1", Kind: asyncKindPlan, Plan: "# 后台计划\n第一步"})
	if err != nil {
		t.Fatalf("挂后台计划失败: %v", err)
	}
	has, unsub := collectEvents(a)
	defer unsub()
	snapCh, snapUnsub := a.subscribe()
	defer snapUnsub()

	req := httptest.NewRequest("POST", "/api/sessions/s1/interject", strings.NewReader(`{"content":"计划先放放","mode":"steer"}`))
	req.SetPathValue("id", "s1")
	w := httptest.NewRecorder()
	a.handleInterject(w, req)
	if w.Code != 200 {
		t.Fatalf("插话应被受理，实际 %d: %s", w.Code, w.Body.String())
	}
	// 一次入队只 kick 一次，但快照照常广播（两条都在队里那一次）
	time.Sleep(30 * time.Millisecond)
	snap := false
	for len(snapCh) > 0 {
		if ev := <-snapCh; ev.Type == "pending" && ev.SessionID == "s1" && len(ev.Pending.Steer) == 2 {
			snap = true
		}
	}
	if !snap {
		t.Fatal("批量入队后应广播带两条插话项的待生效快照（pending 事件）")
	}
	if list := a.asyncPendingOf("s1"); len(list) != 0 {
		t.Fatalf("用户发话后后台计划应作废（不再挂着等审批），实际 %+v", list)
	}
	if !has("question_resolved", item.ID) {
		t.Fatal("作废后应广播 question_resolved（前端据此收掉计划卡）")
	}
	ps := a.pendingOf("s1")
	if len(ps.Steer) != 2 {
		t.Fatalf("插话队列应是「作废回执对 + 用户的话」两条（一次入队只 kick 一次），实际 %+v", ps.Steer)
	}
	rp, um := ps.Steer[0], ps.Steer[1]
	if rp.ToolName != "exit_plan_mode" || rp.Origin != originToolReport || !strings.Contains(rp.Content, "【后台计划·已取消】") {
		t.Fatalf("作废回执应是 exit_plan_mode 的合成回执对，实际 tool=%q origin=%q content=%q", rp.ToolName, rp.Origin, rp.Content)
	}
	if um.Content != "计划先放放" || um.Origin != "interject" || um.ToolName != "" {
		t.Fatalf("用户的话应紧跟在回执对后面同一步到达模型，实际 %+v", um)
	}
	checkVoidedByMessage(t, rp.Content)
	var args struct {
		Plan       string `json:"plan"`
		Background bool   `json:"background"`
	}
	if err := json.Unmarshal([]byte(rp.ToolArgs), &args); err != nil || !args.Background || !strings.Contains(args.Plan, "后台计划") {
		t.Fatalf("回执参数应回显当初那次调用（后台计划、plan 全文），实际 %s", rp.ToolArgs)
	}
	if run.ctx.Err() != nil {
		t.Fatal("后台计划作废不停本轮")
	}
	// 后台询问不在纪律之内：用户发话不该把它带掉
	if _, err := a.asyncAdd(asyncAsk{SessionID: "s1", Kind: asyncKindAsk, Question: "选哪个？"}); err != nil {
		t.Fatalf("挂后台询问失败: %v", err)
	}
	if pairs := a.voidPendingPlans(sess, planVoidByMessage); len(pairs) != 0 {
		t.Fatalf("没有待审批计划时不该产出回执（后台询问不随用户发话作废），实际 %+v", pairs)
	}
	if list := a.asyncPendingOf("s1"); len(list) != 1 || list[0].Kind != asyncKindAsk {
		t.Fatalf("后台询问应仍在等回答，实际 %+v", list)
	}
}

// 后台计划 + 新消息（会话空闲）：回执对直接落库，不起轮、不进队列。
func TestIdleInterjectVoidsBackgroundPlan(t *testing.T) {
	st := testPlanStore(t)
	a := newVoidTestApp(t, st)
	createPlanSession(t, st, "s1", "会话一", false)
	a.setQueuePaused("s1", true) // 暂停队列：空闲时插话入口不拉起执行，只验作废与落库
	if _, err := a.asyncAdd(asyncAsk{SessionID: "s1", Kind: asyncKindPlan, Plan: "# 后台计划"}); err != nil {
		t.Fatalf("挂后台计划失败: %v", err)
	}
	req := httptest.NewRequest("POST", "/api/sessions/s1/interject", strings.NewReader(`{"content":"换个方向"}`))
	req.SetPathValue("id", "s1")
	w := httptest.NewRecorder()
	a.handleInterject(w, req)
	if w.Code != 200 {
		t.Fatalf("应被受理，实际 %d: %s", w.Code, w.Body.String())
	}
	if list := a.asyncPendingOf("s1"); len(list) != 0 {
		t.Fatalf("后台计划应已作废，实际 %+v", list)
	}
	rows, err := st.RawMessagesAll("s1")
	if err != nil {
		t.Fatalf("读会话失败: %v", err)
	}
	var got int
	for _, r := range rows {
		if r.Role == "tool" && r.Origin == originToolReport && strings.Contains(r.Text(), "已取消") {
			got++
		}
	}
	if got != 1 {
		t.Fatalf("作废回执对应直接落库（1 条 tool 行），实际 %d 条 / 共 %d 行", got, len(rows))
	}
	if ps := a.pendingOf("s1"); len(ps.Steer) != 0 || len(ps.Queue) != 1 {
		t.Fatalf("回执不该进插话/排队；队列里只有用户那条话，实际 %+v", ps)
	}
}

// 后台 + 停止（会话空闲）：后台计划随停止作废，回执只落库不叫醒；此前空闲
// 会话的停止一律回报「没在执行」，现在收掉了计划也算停止成功。
func TestStopVoidsBackgroundPlanIdle(t *testing.T) {
	st := testPlanStore(t)
	a := newVoidTestApp(t, st)
	sess := createPlanSession(t, st, "s1", "会话一", true)
	item, err := a.asyncAdd(asyncAsk{SessionID: "s1", Kind: asyncKindPlan, Plan: "# 后台计划"})
	if err != nil {
		t.Fatalf("挂后台计划失败: %v", err)
	}
	has, unsub := collectEvents(a)
	defer unsub()
	if a.IsRunning("s1") {
		t.Fatal("前置：会话应空闲")
	}
	if !a.stopRun("s1") {
		t.Fatal("空闲会话上停止应收掉挂着的待审批计划并算成功")
	}
	if list := a.asyncPendingOf("s1"); len(list) != 0 {
		t.Fatalf("停止后后台计划应作废，实际 %+v", list)
	}
	if !has("question_resolved", item.ID) {
		t.Fatal("停止作废后应广播 question_resolved（前端据此收掉计划卡）")
	}
	found := false
	for _, it := range a.asyncLoad("s1") {
		if it.ID == item.ID {
			found = true
			if it.Status != asyncCancelled || !strings.Contains(it.Answer, "用户停止了对话") {
				t.Fatalf("后台条目应标记已取消并记下原因，实际 %+v", it)
			}
		}
	}
	if !found {
		t.Fatal("后台条目应保留在清单里（状态已取消），不该被删掉")
	}
	rows, err := st.RawMessagesAll("s1")
	if err != nil {
		t.Fatalf("读会话失败: %v", err)
	}
	if len(rows) != 2 || rows[0].Role != "assistant" || rows[1].Role != "tool" {
		t.Fatalf("停止的作废回执应只落一对（不起轮），实际 %+v", rows)
	}
	if !strings.Contains(rows[1].Text(), "【后台计划·已取消】") || !strings.Contains(rows[1].Text(), "用户停止了对话") {
		t.Fatalf("回执正文不对: %q", rows[1].Text())
	}
	if ps := a.pendingOf("s1"); len(ps.Steer) != 0 || len(ps.Queue) != 0 {
		t.Fatalf("停止后的回执不进插话/排队，实际 %+v", ps)
	}
	if !sess.PlanMode {
		t.Fatal("停止作废的是审批请求，不改会话的计划模式")
	}
}

// 后台 + 停止（本轮在跑）：条目立即作废；回执等本轮收口后再落（不插进它正在
// 写的工具配对中间）。
func TestStopVoidsBackgroundPlanRunning(t *testing.T) {
	st := testPlanStore(t)
	a := newVoidTestApp(t, st)
	createPlanSession(t, st, "s1", "会话一", false)
	run, ok := a.beginRun("s1")
	if !ok {
		t.Fatal("登记执行失败")
	}
	if _, err := a.asyncAdd(asyncAsk{SessionID: "s1", Kind: asyncKindPlan, Plan: "# 后台计划"}); err != nil {
		t.Fatalf("挂后台计划失败: %v", err)
	}
	if !a.stopRun("s1") {
		t.Fatal("停止在跑的会话应成功")
	}
	if run.ctx.Err() == nil {
		t.Fatal("停止应取消本轮 ctx")
	}
	if list := a.asyncPendingOf("s1"); len(list) != 0 {
		t.Fatalf("停止请求一发出，后台计划就该立即作废（卡马上收掉），实际 %+v", list)
	}
	if rows, _ := st.RawMessagesAll("s1"); len(rows) != 0 {
		t.Fatalf("本轮收口前不该落回执，实际 %d 行", len(rows))
	}
	a.finishRun("s1") // 本轮收口
	deadline := time.Now().Add(2 * time.Second)
	for {
		rows, _ := st.RawMessagesAll("s1")
		if len(rows) == 2 {
			if !strings.Contains(rows[1].Text(), "用户停止了对话") {
				t.Fatalf("回执正文不对: %q", rows[1].Text())
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("本轮收口后作废回对应落库（2 行），实际 %d 行", len(rows))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// 普通 + 停止：等待审批的 exit_plan_mode 随 ctx 取消返回「已取消（作废）」的
// 说明，库里的记录清掉（既有语义，2026-11-08），停止入口不把它当「用户发话」。
func TestStopVoidsSyncPlan(t *testing.T) {
	st := testPlanStore(t)
	a := newVoidTestApp(t, st)
	sess := createPlanSession(t, st, "s1", "会话一", true)
	run, ok := a.beginRun("s1")
	if !ok {
		t.Fatal("登记执行失败")
	}
	defer a.finishRun("s1")
	out := make(chan string, 1)
	go func() {
		s, err := runExitPlanMode(&toolContext{ctx: run.ctx, app: a, sess: sess}, json.RawMessage(`{"plan":"# 计划"}`))
		if err != nil {
			out <- "err:" + err.Error()
			return
		}
		out <- s
	}()
	qid := waitPlanWaiter(t, a, "s1")
	has, unsub := collectEvents(a)
	defer unsub()

	if !a.stopRun("s1") {
		t.Fatal("停止在跑的会话应成功")
	}
	select {
	case s := <-out:
		if !strings.Contains(s, "已取消") || !strings.Contains(s, "被用户停止") || !strings.Contains(s, "作废") {
			t.Fatalf("停止后工具结果应说明计划随停止取消（作废），实际 %q", s)
		}
		if strings.Contains(s, "直接发来了新消息") {
			t.Fatalf("停止不是「用户发话」，口径不能串，实际 %q", s)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("停止后等待审批的 exit_plan_mode 没有返回")
	}
	if _, ok := st.PendingPlanOf("s1"); ok {
		t.Fatal("停止后待审批记录应清掉")
	}
	if !has("question_resolved", qid) {
		t.Fatal("停止后应广播 question_resolved")
	}
}

// 「取消计划」按钮（同步计划）：那条分支曾是嵌在 __approve__ 里的死代码——点了
// 实际按「未批准＋反馈」走，本轮不停、卡也收不掉。现在：记录清掉、卡收掉、
// 本轮停下（停止原因记「用户取消计划」），工具结果说明计划作废。
func TestCancelButtonStopsRunAndVoidsPlan(t *testing.T) {
	st := testPlanStore(t)
	a := newVoidTestApp(t, st)
	sess := createPlanSession(t, st, "s1", "会话一", true)
	run, ok := a.beginRun("s1")
	if !ok {
		t.Fatal("登记执行失败")
	}
	defer a.finishRun("s1")
	var reset bool
	out := make(chan string, 1)
	go func() {
		s, err := runExitPlanMode(&toolContext{ctx: run.ctx, app: a, sess: sess, planApproved: &reset},
			json.RawMessage(`{"plan":"# 计划"}`))
		if err != nil {
			out <- "err:" + err.Error()
			return
		}
		out <- s
	}()
	qid := waitPlanWaiter(t, a, "s1")
	has, unsub := collectEvents(a)
	defer unsub()

	if err := a.resolveQuestion(qid, "__ignore__"); err != nil {
		t.Fatalf("取消应成功: %v", err)
	}
	select {
	case s := <-out:
		if !strings.Contains(s, "已取消") || !strings.Contains(s, "本轮到此结束") || strings.Contains(s, "直接发来了新消息") {
			t.Fatalf("取消计划的工具结果不对，实际 %q", s)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("取消后 exit_plan_mode 没有返回")
	}
	if run.ctx.Err() == nil {
		t.Fatal("取消计划应把本轮停下（等同点「停止」）")
	}
	if reset || sess.PlanMode != true {
		t.Fatalf("取消计划不是批准：不该置位步数重算、不改会话模式（reset=%v planMode=%v）", reset, sess.PlanMode)
	}
	if _, ok := st.PendingPlanOf("s1"); ok {
		t.Fatal("取消后待审批记录应清掉")
	}
	if !has("question_resolved", qid) {
		t.Fatal("取消后应广播 question_resolved（卡收掉）")
	}
	if rec := st.GetStopRecord("s1"); rec.Note != "用户取消计划" {
		t.Fatalf("停止原因应记「用户取消计划」，实际 %+v", rec)
	}
}

// 重启遗留的计划：用户发话同样作废（回执对回给调用方落库），取消按钮则作废并
// 只落回执不起轮——此前「取消」后计划还留着继续等，卡一直挂着。
func TestVoidPersistedPlan(t *testing.T) {
	st := testPlanStore(t)
	sess := createPlanSession(t, st, "s1", "会话一", true)
	if err := st.SetPendingPlan(PendingPlan{ID: "q-4", SessionID: "s1", Plan: "# 遗留计划", CreatedAt: now()}); err != nil {
		t.Fatalf("落库失败: %v", err)
	}
	a := newVoidTestApp(t, st) // 重启：内存等待者没了
	pairs := a.voidPendingPlans(sess, planVoidByMessage)
	if len(pairs) != 1 || pairs[0].ToolName != "exit_plan_mode" || !strings.Contains(pairs[0].Content, "【计划·已取消】") {
		t.Fatalf("遗留计划应随用户发话作废并出 1 条回执对，实际 %+v", pairs)
	}
	checkVoidedByMessage(t, pairs[0].Content)
	if _, ok := st.PendingPlanOf("s1"); ok {
		t.Fatal("作废后库里的记录应清掉")
	}
	for _, q := range a.pendingQuestions() {
		if q.Kind == askKindPlan {
			t.Fatalf("作废后不该再挂在待办清单里，实际 %+v", q)
		}
	}

	// 取消按钮（重启遗留的）
	if err := st.SetPendingPlan(PendingPlan{ID: "q-5", SessionID: "s1", Plan: "# 遗留计划二", CreatedAt: now()}); err != nil {
		t.Fatalf("落库失败: %v", err)
	}
	has, unsub := collectEvents(a)
	defer unsub()
	if err := a.resolveQuestion("q-5", "__ignore__"); err != nil {
		t.Fatalf("取消应成功: %v", err)
	}
	if _, ok := st.PendingPlanOf("s1"); ok {
		t.Fatal("取消后计划应作废（不再留着等审批）")
	}
	if qs := a.pendingQuestions(); len(qs) != 0 {
		t.Fatalf("取消后它不该再挂在待办清单里，实际 %+v", qs)
	}
	m, _ := st.Get("s1")
	if !m.PlanMode {
		t.Fatal("取消不该改变计划模式状态")
	}
	if !has("question_resolved", "q-5") {
		t.Fatal("取消后应广播 question_resolved（卡收掉）")
	}
	rows, err := st.RawMessagesAll("s1")
	if err != nil {
		t.Fatalf("读会话失败: %v", err)
	}
	if len(rows) != 2 || !strings.Contains(rows[1].Text(), "已取消") || !strings.Contains(rows[1].Text(), "取消计划") {
		t.Fatalf("取消应落一对「已取消」回执且不起轮，实际 %+v", rows)
	}
	if ps := a.pendingOf("s1"); len(ps.Steer) != 0 || len(ps.Queue) != 0 {
		t.Fatalf("取消不该往队列里投东西，实际 %+v", ps)
	}
}

// 后台计划 + 排队模式的消息（执行中、用户没要打断输出）：后台计划照样作废，
// 回执对**跟排队**（排队的用户不希望打断输出，回执不能替它插话）且排在用户的话
// 前面——下一轮模型先看到「已取消」再看到用户的话。
func TestQueueModeInterjectVoidsBackgroundPlan(t *testing.T) {
	st := testPlanStore(t)
	a := newVoidTestApp(t, st)
	createPlanSession(t, st, "s1", "会话一", false)
	run, ok := a.beginRun("s1")
	if !ok {
		t.Fatal("登记执行失败")
	}
	defer a.finishRun("s1")
	if _, err := a.asyncAdd(asyncAsk{SessionID: "s1", Kind: asyncKindPlan, Plan: "# 后台计划"}); err != nil {
		t.Fatalf("挂后台计划失败: %v", err)
	}
	ch, unsub := a.subscribe()
	defer unsub()
	req := httptest.NewRequest("POST", "/api/sessions/s1/interject", strings.NewReader(`{"content":"等你说完再看这个","mode":"queue"}`))
	req.SetPathValue("id", "s1")
	w := httptest.NewRecorder()
	a.handleInterject(w, req)
	if w.Code != 200 {
		t.Fatalf("应被受理，实际 %d: %s", w.Code, w.Body.String())
	}
	// 待生效快照的广播不能丢：前端排队坞靠它刷新（两条都入队后应有一次 Queue=2 的快照）
	time.Sleep(30 * time.Millisecond)
	snap := false
	for len(ch) > 0 {
		if ev := <-ch; ev.Type == "pending" && ev.SessionID == "s1" && len(ev.Pending.Queue) == 2 {
			snap = true
		}
	}
	if !snap {
		t.Fatal("入队后应广播带两条排队项的待生效快照（pending 事件）")
	}
	if list := a.asyncPendingOf("s1"); len(list) != 0 {
		t.Fatalf("后台计划应已作废，实际 %+v", list)
	}
	ps := a.pendingOf("s1")
	if len(ps.Steer) != 0 || len(ps.Queue) != 2 {
		t.Fatalf("排队模式下不该有插话；队列应为「作废回执对 + 用户的话」两条，实际 steer=%+v queue=%+v", ps.Steer, ps.Queue)
	}
	rp, um := ps.Queue[0], ps.Queue[1]
	if rp.ToolName != "exit_plan_mode" || !strings.Contains(rp.Content, "【后台计划·已取消】") {
		t.Fatalf("队首应是作废回执对，实际 %+v", rp)
	}
	checkVoidedByMessage(t, rp.Content)
	if um.Content != "等你说完再看这个" || um.Origin != "" {
		t.Fatalf("用户的话排在其后（排队消息不带插话标记），实际 %+v", um)
	}
	if run.ctx.Err() != nil {
		t.Fatal("排队模式不该打断当前输出")
	}
}

// 普通计划的等待者与后台计划并存：库里那份待审批记录属于活着的等待者，由它
// 的工具结果交代——不出回执对；后台那份出一条。同一份计划不回执两遍。
func TestSyncWaiterPlusBackgroundPlanSingleReceipt(t *testing.T) {
	st := testPlanStore(t)
	a := newVoidTestApp(t, st)
	sess := createPlanSession(t, st, "s1", "会话一", true)
	var reset bool
	tc := &toolContext{ctx: context.Background(), app: a, sess: sess, planApproved: &reset}
	out := make(chan string, 1)
	go func() {
		s, err := runExitPlanMode(tc, json.RawMessage(`{"plan":"# 普通计划"}`))
		if err != nil {
			out <- "err:" + err.Error()
			return
		}
		out <- s
	}()
	qid := waitPlanWaiter(t, a, "s1")
	if pp, ok := st.PendingPlanOf("s1"); !ok || pp.ID != qid {
		t.Fatalf("库里的待审批记录应是活着那个等待者的，实际 %+v", pp)
	}
	has, unsub := collectEvents(a)
	defer unsub()
	bg, err := a.asyncAdd(asyncAsk{SessionID: "s1", Kind: asyncKindPlan, Plan: "# 后台计划"})
	if err != nil {
		t.Fatalf("挂后台计划失败: %v", err)
	}

	pairs := a.voidPendingPlans(sess, planVoidByMessage)
	if len(pairs) != 1 || !strings.Contains(pairs[0].Content, "【后台计划·已取消】") {
		t.Fatalf("只该出后台计划那一条回执（普通计划的由工具结果交代），实际 %+v", pairs)
	}
	select {
	case s := <-out:
		checkVoidedByMessage(t, s)
	case <-time.After(2 * time.Second):
		t.Fatal("普通计划的等待者没被唤醒")
	}
	if _, ok := st.PendingPlanOf("s1"); ok {
		t.Fatal("库里的记录应随等待者收尾清掉")
	}
	if list := a.asyncPendingOf("s1"); len(list) != 0 {
		t.Fatalf("后台计划应已作废，实际 %+v", list)
	}
	for _, id := range []string{qid, bg.ID} {
		if !has("question_resolved", id) {
			t.Fatalf("两张卡都该收掉（question_resolved %s）", id)
		}
	}
}
