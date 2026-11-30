package main

// 分批加载（超长对话）的窗口验收测试：
//  1. 回合边界向前对齐：窗口起点落在回合中间时向前扩到回合起点，逐批加载
//     （before_seq 接力）并集 = 全量，无重复无遗漏（向右缩会让残段永远丢失）。
//     窗口按 seq 边界直接从库里取（SessionSeqAt/alignTurnStart/SessionWindow，
//     2026-11-30 起不再全量读整段历史），所以这一条走 HTTP 层断言；
//  2. 快照行瘦身只按引擎记录的 chg 决定（TestSlimRowsForUI）：无变化掏空、变化
//     全文、窗口内首条保留全文、老行逐字比较补判；
//  3. inherit 标记行不与后续首批拆开（HTTP 层）；envBoundary 取摘要覆盖边界最大值；
//  4. isTurnStartMsg 与前端 lastTurnStart 同口径（aiuser/chat 起点，report 与
//     旧库【前缀通知不算）；
//  5. HTTP 层：缺省 = 最近 sessionTailDefault 条（带 older，不再隐式全量）；tail=N
//     带 older；after_seq 只回增量；/run 运行态不带消息、带最后一条用户发言。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// sessionJSON 调一次会话详情接口并解出响应体（200 才通过）。
func sessionJSON(t *testing.T, a *App, id, q string) map[string]any {
	t.Helper()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "/api/sessions/"+id+q, nil)
	rec := httptest.NewRecorder()
	a.apiMuxOf().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("详情接口应 200：%d %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是合法 JSON：%v", err)
	}
	return body
}

// sessionRows 把详情响应里的 messages 还原成行对象（按响应顺序）。
func sessionRows(t *testing.T, body map[string]any) []*StoredMessage {
	t.Helper()
	b, err := json.Marshal(body["messages"])
	if err != nil {
		t.Fatal(err)
	}
	var out []*StoredMessage
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func olderCount(t *testing.T, body map[string]any) int {
	t.Helper()
	o, ok := body["older"].(map[string]any)
	if !ok {
		t.Fatalf("响应应带 older：%v", body["older"])
	}
	return int(o["count"].(float64))
}

// ① 逐批接力加载的完整性（走真实库的接口）：并集 = 全量、无重复无遗漏、每批从
// 回合起点开始。窗口现在按 seq 边界直接从库里取（见 alignTurnStart），所以这类
// 断言从 HTTP 层走——原来那种「内存里切数组」的纯函数已经不在了。
func TestSessionBatchRelayCoversAll(t *testing.T) {
	a, main := newDispatchTestApp(t)
	for i := 1; i <= 30; i++ { // 30 回合：user + assistant
		if err := a.Store.AppendRow(main.ID, &StoredMessage{Message: TextMessage("user", fmt.Sprintf("问题 %d", i)), Kind: "chat"}); err != nil {
			t.Fatal(err)
		}
		if err := a.Store.AppendRow(main.ID, &StoredMessage{Message: TextMessage("assistant", fmt.Sprintf("回答 %d", i)), Kind: "chat"}); err != nil {
			t.Fatal(err)
		}
	}
	// 首批 tail=13（落在回合中间）
	body := sessionJSON(t, a, main.ID, "?tail=13")
	first := sessionRows(t, body)
	if len(first) == 0 || first[0].Role != "user" || len(first)%2 != 0 {
		t.Fatalf("首批应从回合起点开始（向前对齐）: got %d 条, 首条 %+v", len(first), first[0])
	}
	got := append([]*StoredMessage{}, first...)
	older := olderCount(t, body)
	for older > 0 { // before_seq 接力取上一批
		b := sessionJSON(t, a, main.ID, fmt.Sprintf("?before_seq=%d&limit=13", got[0].Seq))
		win := sessionRows(t, b)
		if len(win) == 0 {
			t.Fatalf("上面还剩 %d 条，接力却取回空窗口", older)
		}
		if win[0].Role != "user" {
			t.Fatalf("接力批应从回合起点开始: 首条 %+v", win[0])
		}
		got = append(append([]*StoredMessage{}, win...), got...)
		older = olderCount(t, b)
	}
	if len(got) != 60 {
		t.Fatalf("逐批加载并集应覆盖全量: got %d want 60", len(got))
	}
	for i, m := range got {
		if m.Seq != int64(i+1) {
			t.Fatalf("并集应无重复无遗漏且有序: 位置 %d 期望 seq %d 实得 %d", i, i+1, m.Seq)
		}
	}
}

// ② 快照行瘦身按引擎记录的 chg 决定（这里不比对）：无变化 → 空壳；有变化 → 全文
// 带回 chg；窗口内第一条完整快照不论变没变都保留全文（前端据此交代首见）；
// 老行（无 chg）回退到与上一条逐字比较。
func TestSlimRowsForUI(t *testing.T) {
	row := func(seq int64, sys, chg string, tool string) *StoredMessage {
		if chg != "" {
			chg = `,"chg":` + chg
		}
		return &StoredMessage{Message: Message{Content: `{"sys":"` + sys + `","tools":[{"type":"function","function":{"name":"` + tool + `"}}]` + chg + `}`}, Seq: seq, Kind: "prompt"}
	}
	msgs := []*StoredMessage{
		{Message: TextMessage("user", "第一轮"), Seq: 1, Kind: "chat"},
		row(2, "A", `{"first":true}`, "a"),
		{Message: TextMessage("assistant", "答"), Seq: 3, Kind: "chat"},
		{Message: TextMessage("user", "第二轮"), Seq: 4, Kind: "chat"},
		row(5, "A", `{}`, "a"), // 无变化
		{Message: TextMessage("assistant", "答2"), Seq: 6, Kind: "chat"},
		{Message: TextMessage("user", "第三轮"), Seq: 7, Kind: "chat"},
		row(8, "B", `{"sys":true,"prevSys":"A","toolsDel":["a"],"toolsAdd":["b"]}`, "b"), // 有变化
		{Message: TextMessage("assistant", "答3"), Seq: 9, Kind: "chat"},
		{Message: TextMessage("user", "第四轮"), Seq: 10, Kind: "chat"},
		row(11, "B", `{}`, "b"), // 无变化
		{Message: TextMessage("assistant", "答4"), Seq: 12, Kind: "chat"},
		{Message: Message{Content: "摘要"}, Seq: 13, Kind: "summary", CoversUpTo: 6},
	}
	content := func(seq int64) any {
		for _, m := range msgs {
			if m.Seq == seq {
				return m.Content
			}
		}
		return nil
	}
	slimRowsForUI(msgs, 0, len(msgs)) // 全量：首条全文、无变化掏空、变化全文
	if content(2) == "{}" || content(5) != "{}" || content(8) == "{}" || content(11) != "{}" {
		t.Fatalf("全量瘦身形态不对: 2=%q 5=%q 8=%q 11=%q", content(2), content(5), content(8), content(11))
	}
	// 窗口从第三轮开始：窗口首条（seq 8，有变化）保留全文；之后无变化掏空
	msgs[4].Content = `{"sys":"A","tools":[{"type":"function","function":{"name":"a"}}],"chg":{}}`
	msgs[10].Content = `{"sys":"B","tools":[{"type":"function","function":{"name":"b"}}],"chg":{}}`
	slimRowsForUI(msgs, 6, len(msgs))
	if content(8) == "{}" || content(11) != "{}" {
		t.Fatalf("窗口首条应保留全文、其后无变化掏空: 8=%q 11=%q", content(8), content(11))
	}
	// 窗口首条是无变化行（seq 5）：同样保留全文（前端据此画首见）
	msgs[10].Content = `{"sys":"B","tools":[{"type":"function","function":{"name":"b"}}],"chg":{}}`
	slimRowsForUI(msgs, 3, 8)
	if content(5) == "{}" || content(8) == "{}" {
		t.Fatalf("窗口首条无变化也应保留全文: 5=%q 8=%q", content(5), content(8))
	}
	// 老行（无 chg）：与上一条逐字比较补判；窗口之前的行只作基线、不进响应
	legacy := []*StoredMessage{
		row(1, "A", "", "a"),
		row(2, "A", "", "a"),
		row(3, "B", "", "a"),
		row(4, "B", "", "b"),
	}
	slimRowsForUI(legacy, 0, len(legacy))
	if legacy[0].Content == "{}" || legacy[1].Content != "{}" || legacy[2].Content == "{}" || legacy[3].Content == "{}" {
		t.Fatal("老行应按逐字比较瘦身")
	}
	// 老行补判的结果补记进响应副本：前端拿到的形态与新行一致
	if c := legacy[2].Content.(string); !strings.Contains(c, `"sys":true`) || !strings.Contains(c, `"prevSys":"A"`) {
		t.Fatalf("老行 sys 变化应补记 chg.sys/prevSys: %s", c)
	}
	if c := legacy[3].Content.(string); !strings.Contains(c, `"toolsAdd":["b"]`) || !strings.Contains(c, `"toolsDel":["a"]`) {
		t.Fatalf("老行工具增删应补记 chg.toolsAdd/toolsDel: %s", c)
	}
	if c := legacy[0].Content.(string); !strings.Contains(c, `"first":true`) {
		t.Fatalf("老行首条应补记 chg.first: %s", c)
	}
	legacy = []*StoredMessage{
		row(1, "A", "", "a"),
		row(2, "A", "", "a"),
		row(3, "A", "", "a"),
	}
	slimRowsForUI(legacy, 1, len(legacy)) // 窗口 [1,3)：首条（与窗口前相同）保留全文，再后一条掏空
	if legacy[1].Content == "{}" || legacy[2].Content != "{}" {
		t.Fatalf("老行窗口首条保留全文: 2=%q 3=%q", legacy[1].Content, legacy[2].Content)
	}
}

// ③ inherit 标记行不拆开（HTTP 层）：切点正好停在标记行之后时并入本批。
func TestSessionInheritBatchMerge(t *testing.T) {
	a, main := newDispatchTestApp(t)
	app := func(kind, role, text string) {
		if err := a.Store.AppendRow(main.ID, &StoredMessage{Message: TextMessage(role, text), Kind: kind}); err != nil {
			t.Fatal(err)
		}
	}
	app("inherit", "user", `{"parent":"p","count":2}`)
	app("chat", "user", "克隆1")
	app("chat", "assistant", "克隆2")
	app("chat", "user", "第一轮")
	app("chat", "assistant", "答")
	app("chat", "user", "第二轮")
	app("chat", "assistant", "答2")
	body := sessionJSON(t, a, main.ID, "?tail=6") // 切点落在 seq 2（标记行之后）
	rows := sessionRows(t, body)
	if len(rows) == 0 || rows[0].Kind != "inherit" {
		t.Fatalf("切点贴着 inherit 行时应并入本批: 首条 %+v", rows[0])
	}
	if older := olderCount(t, body); older != 0 {
		t.Fatalf("并入后 older.count 应为 0: got %d", older)
	}
}

// ④ isTurnStartMsg 与前端 lastTurnStart 同口径。
func TestIsTurnStartMsg(t *testing.T) {
	cases := []struct {
		m    *StoredMessage
		want bool
	}{
		{&StoredMessage{Message: TextMessage("user", "普通发言"), Kind: "chat"}, true},
		{&StoredMessage{Message: TextMessage("user", "旧库无 kind 的普通发言")}, true},
		{&StoredMessage{Message: TextMessage("user", "AI 用户"), Kind: "aiuser"}, true},
		{&StoredMessage{Message: TextMessage("user", "【派发回报】xx"), Kind: "report"}, false},
		{&StoredMessage{Message: TextMessage("user", "【数字助理派发】xx")}, false}, // 旧库残留
		{&StoredMessage{Message: TextMessage("user", "<goal_round>x")}, false},
		{&StoredMessage{Message: TextMessage("assistant", "回答"), Kind: "chat"}, false},
		{&StoredMessage{Message: TextMessage("user", "环境快照"), Kind: "env"}, false},
	}
	for i, c := range cases {
		if got := isTurnStartMsg(c.m); got != c.want {
			t.Fatalf("用例 %d：isTurnStartMsg(%+v) = %v, want %v", i, c.m, got, c.want)
		}
	}
}

// ⑤ HTTP 层：缺省 = 最近 sessionTailDefault 条（不再隐式全量，带 older）；tail=N 返回
// older；after_seq 只回增量（无 older）；/run 运行态不带消息、带最后一条用户发言。
func TestHandleGetSessionTail(t *testing.T) {
	a, main := newDispatchTestApp(t)
	for i := 0; i < 20; i++ {
		if err := a.Store.AppendRow(main.ID, &StoredMessage{
			Message: TextMessage("user", fmt.Sprintf("第 %d 轮", i+1)), Kind: "chat",
		}); err != nil {
			t.Fatal(err)
		}
	}
	get := func(path string) (int, string, map[string]any) {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		a.apiMuxOf().ServeHTTP(rec, req)
		var body map[string]any
		if rec.Code == 200 {
			json.Unmarshal(rec.Body.Bytes(), &body)
		}
		return rec.Code, rec.Body.String(), body
	}
	detail := func(q string) (int, string, map[string]any) { return get("/api/sessions/" + main.ID + q) }
	// 缺省不再全量：超过 sessionTailDefault 的只回最近一批，older 报剩余。追加的
	// 1000 行按 user/assistant 交替（回合对齐最多多带 1 行，断言可写死）
	for i := 0; i < 500; i++ {
		if err := a.Store.AppendRow(main.ID, &StoredMessage{
			Message: TextMessage("user", fmt.Sprintf("追加轮 %d", i)), Kind: "chat",
		}); err != nil {
			t.Fatal(err)
		}
		if err := a.Store.AppendRow(main.ID, &StoredMessage{
			Message: TextMessage("assistant", "答"), Kind: "chat",
		}); err != nil {
			t.Fatal(err)
		}
	}
	code, raw, body := detail("")
	if code != 200 {
		t.Fatalf("缺省应 200: %d %s", code, raw)
	}
	if n := len(body["messages"].([]any)); n != sessionTailDefault {
		t.Fatalf("缺省应下发最近 %d 条（不再隐式全量）: got %d", sessionTailDefault, n)
	}
	if older := body["older"].(map[string]any); older["count"].(float64) != 20 {
		t.Fatalf("缺省 older.count 应为 20: got %v", older["count"])
	}
	code, raw, body = detail("?tail=7")
	if code != 200 {
		t.Fatalf("tail 应 200: %d %s", code, raw)
	}
	msgs := body["messages"].([]any)
	if len(msgs) != 8 { // 7 条窗口起点落在 assistant 行：向前对齐到回合起点多带 1 行
		t.Fatalf("tail=7 对齐后应下发 8 条: got %d", len(msgs))
	}
	first := msgs[0].(map[string]any)
	if first["content"] != "追加轮 496" {
		t.Fatalf("tail 窗口应从回合起点开始: 首条 %v", first["content"])
	}
	older := body["older"].(map[string]any)
	if older["count"].(float64) != 1012 {
		t.Fatalf("older.count 应为 1012: got %v", older["count"])
	}
	if _, has := older["sys"]; has {
		t.Fatal("older 不再携带 sys/tools 基线（快照形态由引擎记录的 chg 决定）")
	}
	// after_seq：只回 seq 大于它的行，无 older（增量补拉不接上翻）
	lastSeq, _ := a.Store.LastSeq(main.ID)
	code, raw, body = detail("?after_seq=" + fmt.Sprint(lastSeq-3))
	if code != 200 {
		t.Fatalf("after_seq 应 200: %d %s", code, raw)
	}
	if msgs = body["messages"].([]any); len(msgs) != 3 {
		t.Fatalf("after_seq 应只回 3 条增量: got %d", len(msgs))
	}
	if _, has := body["older"]; has {
		t.Fatal("after_seq 是增量：不应带 older")
	}
	if _, has := body["meta"]; !has {
		t.Fatal("after_seq 与 tail 同一份信封：meta/pending 等照常下发")
	}
	code, raw, body = detail("?after_seq=" + fmt.Sprint(lastSeq))
	if code != 200 || len(body["messages"].([]any)) != 0 {
		t.Fatalf("after_seq=末条 应 200 且 0 条: %d %s", code, raw)
	}
	// /run：运行态不带消息；最后一条用户发言按存储口径（role=user 且 kind=chat/空）
	code, raw, body = get("/api/sessions/" + main.ID + "/run")
	if code != 200 {
		t.Fatalf("/run 应 200: %d %s", code, raw)
	}
	if _, has := body["messages"]; has {
		t.Fatalf("/run 不带消息: %s", raw)
	}
	if body["running"] != false || body["pending"] == nil || body["error"] != "" {
		t.Fatalf("/run 字段形态不对: %s", raw)
	}
	lu := body["lastUserChat"].(map[string]any)
	if lu["content"] != "追加轮 499" || lu["seq"].(float64) != 1019 {
		t.Fatalf("lastUserChat 应是最后一条用户发言（追加轮 499）: %v", lu)
	}
	if err := a.Store.AppendRow(main.ID, &StoredMessage{Message: TextMessage("user", "【派发回报】xx"), Kind: "report"}); err != nil {
		t.Fatal(err)
	}
	_, raw, body = get("/api/sessions/" + main.ID + "/run")
	if lu = body["lastUserChat"].(map[string]any); lu["content"] != "追加轮 499" {
		t.Fatalf("注入回报行不算用户发言: %v", lu)
	}
}

// ⑥ HTTP 层：env 行附 render（与 buildContext 同一函数算出：首条整份、后续差分），
// prompt 行按 chg 瘦身且全文行带回 chg。
func TestHandleGetSessionEnvRender(t *testing.T) {
	a, main := newDispatchTestApp(t)
	app := func(m *StoredMessage) {
		if err := a.Store.AppendRow(main.ID, m); err != nil {
			t.Fatal(err)
		}
	}
	app(&StoredMessage{Message: TextMessage("user", "第一轮"), Kind: "chat"})
	app(&StoredMessage{Message: Message{Content: `{"sys":"A","tools":[],"chg":{"first":true}}`}, Kind: "prompt"})
	app(&StoredMessage{Message: TextMessage("system", "# 运行环境快照\n- 时间：10:00"), Kind: "env"})
	app(&StoredMessage{Message: TextMessage("user", "第二轮"), Kind: "chat"})
	app(&StoredMessage{Message: Message{Content: `{"sys":"A","tools":[],"chg":{}}`}, Kind: "prompt"})
	app(&StoredMessage{Message: TextMessage("system", "# 运行环境快照\n- 时间：10:00\n- 权限：只读"), Kind: "env"})
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "/api/sessions/"+main.ID, nil)
	rec := httptest.NewRecorder()
	a.apiMuxOf().ServeHTTP(rec, req)
	var body struct {
		Messages []struct {
			Kind    string `json:"kind"`
			Content string `json:"content"`
			Render  *struct {
				Mode string `json:"mode"`
				Text string `json:"text"`
			} `json:"render"`
		} `json:"messages"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
		t.Fatalf("应 200 且可解析: %d %s", rec.Code, rec.Body.String())
	}
	var prompts, envs int
	for _, m := range body.Messages {
		switch m.Kind {
		case "prompt":
			prompts++
			if prompts == 1 && (m.Content == "{}" || !strings.Contains(m.Content, `"first":true`)) {
				t.Fatalf("首条快照应全文且带 chg.first: %s", m.Content)
			}
			if prompts == 2 && m.Content != "{}" {
				t.Fatalf("无变化快照应掏成空壳: %s", m.Content)
			}
		case "env":
			envs++
			if m.Render == nil {
				t.Fatalf("env 行应附 render: %s", m.Content)
			}
			if envs == 1 && (m.Render.Mode != "full" || m.Render.Text != m.Content) {
				t.Fatalf("首条 env 应整份渲染: %+v", m.Render)
			}
			if envs == 2 && (m.Render.Mode != "diff" || !strings.Contains(m.Render.Text, "- 权限：只读")) {
				t.Fatalf("第二条 env 应差分渲染: %+v", m.Render)
			}
		}
	}
	if prompts != 2 || envs != 2 {
		t.Fatalf("应下发 2 条 prompt 与 2 条 env: got %d/%d", prompts, envs)
	}
}
