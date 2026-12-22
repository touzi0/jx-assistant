package main

// 整条撤回 + 中断卡片 + 报错持久化的隔离验收（用户 2026-11-28 口径：调用模型重试
// 由 harness 执行而不是靠用户发话；不想打断模型却不小心发了插话，要能收回来，让
// 模型顺着之前的路继续调用——这次打扰等于没发生）。
//
// 撤回走真实链路：executeRun → RunAgent → StreamChat → httptest 假网关，撤回经
// handleRetract（与前端同一入口）。
//
//   1. 执行中撤回已落库的插话：请求 1 被插话掐断（半截落库、插话落库）→ 请求 2
//      正据插话行事时撤回 → 执行体步边界删库（连半截一起）→ 请求 3 带着插话前的
//      历史重调。验收：请求 3 不含插话与半截、含插话前的用户消息；库里没有插话 /
//      半截 / 对插话的回复；最终回复来自请求 3；无报错、无停止记录。
//   2. 插话在途撤回（「插话中」气泡上点撤回）：模型流被掐断时队列已空 → 半截作废、
//      本步从头重调。验收：库里没有半截也没有插话；请求 2 不含两者。
//   3. 用户停止落中断卡片：历史最后一条是【用户中断】（origin=interrupt），只说首句
//      （不再带「本轮在执行中途被打断……」那段统一尾注）；不留 lastStop。
//   4. 报错持久化：setRunError 后换一个 App（内存清空、同一库）仍读得到原因与类型码。
//   5. 空闲撤回：删 seq 起全部行；撤回点后有文件快照先 409，force 后照删。

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func retractTestApp(t *testing.T, srvURL string) (*App, *SessionMeta) {
	a := newCompactTestApp(t)
	a.initRuntime()
	a.sessLocks = map[string]*sync.Mutex{}
	a.Cfg.Workspace = t.TempDir()
	a.Cfg.Providers = []ProviderCfg{{ID: "fakep", Name: "假渠道", BaseURL: srvURL,
		Models: []ModelCfg{{ID: "fake-m"}}}}
	a.Components = &ComponentRegistry{}
	m := &SessionMeta{ID: newID(), Title: "撤回测试", Mode: "task",
		Workspace: a.Cfg.Workspace, CreatedAt: now(), UpdatedAt: now()}
	if err := a.Store.Create(m); err != nil {
		t.Fatalf("建会话失败: %v", err)
	}
	return a, m
}

// waitPartial 等执行体真正收到含 want 的半截正文（模型调用进行中的可靠信号）
func waitPartial(t *testing.T, run *sessionRun, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		run.mu.Lock()
		got := strings.Contains(run.partial, want)
		run.mu.Unlock()
		if got {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("客户端迟迟没收到半截正文 %q", want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func postRetract(t *testing.T, a *App, m *SessionMeta, body string) (int, map[string]any) {
	t.Helper()
	r := httptest.NewRequest("POST", "/", strings.NewReader(body))
	r.SetPathValue("id", m.ID)
	w := httptest.NewRecorder()
	a.handleRetract(w, r)
	var d map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &d)
	return w.Code, d
}

func rowTexts(a *App, id string) []string {
	all, err := a.Store.RawMessagesAll(id)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(all))
	for _, x := range all {
		s, _ := x.Content.(string)
		out = append(out, x.Role+"/"+x.Kind+"/"+x.Origin+": "+s)
	}
	return out
}

func hasRow(a *App, id, sub string) bool {
	for _, s := range rowTexts(a, id) {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// ① 执行中撤回已落库的插话 → 模型从插话前重新调。
func TestRetractInterjectionResumesFromBeforeCut(t *testing.T) {
	var mu sync.Mutex
	bodies := []string{}
	firstFlush := make(chan struct{})
	secondFlush := make(chan struct{})
	writeSSE := func(w http.ResponseWriter, txt string) {
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", txt)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		n := len(bodies)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		switch n {
		case 1: // 被插话掐断：流出半截后挂起到断开
			writeSSE(w, "半截正文：我正在慢慢")
			fl.Flush()
			close(firstFlush)
			<-r.Context().Done()
		case 2: // 据插话行事：回复流到一半时被撤回掐断
			writeSSE(w, "对插话的回复：好的我先停下")
			fl.Flush()
			close(secondFlush)
			<-r.Context().Done()
		default: // 撤回后带着插话前的历史重调
			writeSSE(w, "续跑后的回复")
			fmt.Fprint(w, "data: [DONE]\n\n")
			fl.Flush()
		}
	}))
	t.Cleanup(srv.Close)
	a, m := retractTestApp(t, srv.URL)
	a.appendMessage(m, TextMessage("user", "开始"))
	run, ok := a.beginRun(m.ID)
	if !ok {
		t.Fatal("beginRun 失败")
	}
	go a.executeRun(m, run, nil)
	<-firstFlush
	waitPartial(t, run, "半截正文")
	a.pushPending(m.ID, "steer", "插话：先停下，改听这句", kindChat, "interject") // 与 handleInterject 同一身份
	// 插话已落库、模型正据它行事
	<-secondFlush
	last, err := a.Store.LastUserChat(m.ID)
	if err != nil || last == nil || last.Origin != "interject" {
		t.Fatalf("插话应已落库: %+v %v", last, err)
	}
	code, d := postRetract(t, a, m, fmt.Sprintf(`{"seq":%d}`, last.Seq))
	if code != 200 || d["resumed"] != true {
		t.Fatalf("撤回应被接受并续跑: code=%d body=%v", code, d)
	}
	select {
	case <-run.done:
	case <-time.After(20 * time.Second):
		t.Fatal("执行体迟迟未收尾")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 3 {
		t.Fatalf("应有 3 次模型请求（掐断 / 据插话 / 续跑）, got %d", len(bodies))
	}
	if !strings.Contains(bodies[1], "插话：先停下") {
		t.Error("请求 2 应带着插话（否则撤回的前提不成立）")
	}
	third := bodies[2]
	if strings.Contains(third, "插话：先停下") || strings.Contains(third, "半截正文") || strings.Contains(third, "对插话的回复") {
		t.Errorf("续跑请求不该含插话、被打断的半截与对插话的回复: %.300s", third)
	}
	if !strings.Contains(third, "开始") {
		t.Error("续跑请求应含插话前的用户消息")
	}
	if hasRow(a, m.ID, "插话：先停下") || hasRow(a, m.ID, "半截正文") || hasRow(a, m.ID, "对插话的回复") {
		t.Errorf("库里不该残留插话 / 半截 / 对插话的回复:\n%s", strings.Join(rowTexts(a, m.ID), "\n"))
	}
	if !hasRow(a, m.ID, "续跑后的回复") {
		t.Errorf("最终回复应是续跑请求的输出:\n%s", strings.Join(rowTexts(a, m.ID), "\n"))
	}
	if a.runError(m.ID) != "" || a.Store.LastStops()[m.ID] != "" {
		t.Errorf("撤回续跑不是报错也不是停止: err=%q lastStop=%q", a.runError(m.ID), a.Store.LastStops()[m.ID])
	}
}

// ② 插话在途撤回：模型流被掐断时队列已空 → 半截作废、本步从头重调。
func TestRetractPendingSteerDiscardsCutOutput(t *testing.T) {
	var mu sync.Mutex
	bodies := []string{}
	firstFlush := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		n := len(bodies)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		if n == 1 {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"半截正文\"}}]}\n\n")
			fl.Flush()
			close(firstFlush)
			<-r.Context().Done()
			return
		}
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"重新生成的完整回复\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	t.Cleanup(srv.Close)
	a, m := retractTestApp(t, srv.URL)
	a.appendMessage(m, TextMessage("user", "开始"))
	run, ok := a.beginRun(m.ID)
	if !ok {
		t.Fatal("beginRun 失败")
	}
	go a.executeRun(m, run, nil)
	<-firstFlush
	waitPartial(t, run, "半截正文")
	// 与「插话入队 → 排水前被移出队列」的终态相同：流被掐断，但待生效队列是空的
	a.kickModelStream(m.ID)
	select {
	case <-run.done:
	case <-time.After(20 * time.Second):
		t.Fatal("执行体迟迟未收尾")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("应有 2 次模型请求, got %d", len(bodies))
	}
	if strings.Contains(bodies[1], "半截正文") || strings.Contains(bodies[1], "被插话打断") {
		t.Errorf("重调请求不该含作废的半截: %.300s", bodies[1])
	}
	if hasRow(a, m.ID, "半截正文") || hasRow(a, m.ID, "被插话打断") {
		t.Errorf("库里不该留下半截:\n%s", strings.Join(rowTexts(a, m.ID), "\n"))
	}
	if !hasRow(a, m.ID, "重新生成的完整回复") {
		t.Errorf("应有重调后的完整回复:\n%s", strings.Join(rowTexts(a, m.ID), "\n"))
	}
}

// ②b 上一轮已答完才落地的插话（排队 / 转排队的那种）：撤掉它只是把这一问去掉，
// 不续跑——否则模型会对着已答完的上下文再冒出一句。
func TestRetractInterjectionAfterFinishedRoundEndsRun(t *testing.T) {
	var mu sync.Mutex
	bodies := []string{}
	firstFlush := make(chan struct{})
	secondFlush := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		n := len(bodies)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		if n == 1 {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"第一轮答复\"}}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			fl.Flush()
			close(firstFlush)
			return
		}
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"对插话的回复\"}}]}\n\n")
		fl.Flush()
		close(secondFlush)
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	a, m := retractTestApp(t, srv.URL)
	a.appendMessage(m, TextMessage("user", "开始"))
	run, ok := a.beginRun(m.ID)
	if !ok {
		t.Fatal("beginRun 失败")
	}
	go a.executeRun(m, run, nil)
	<-firstFlush // 第一轮模型调用已建立
	// 执行中排队的消息带插话来源（requeueSteer 转排队的插话就是这种）：第一轮答完后
	// 由 drainQueue 作为独立一轮落地
	a.pushPending(m.ID, "queue", "上一轮答完才落地的那句", kindChat, "interject")
	select {
	case <-secondFlush:
	case <-time.After(20 * time.Second):
		t.Fatal("第二轮模型请求迟迟未建立")
	}
	waitPartial(t, run, "对插话的回复")
	last, _ := a.Store.LastUserChat(m.ID)
	code, d := postRetract(t, a, m, fmt.Sprintf(`{"seq":%d}`, last.Seq))
	if code != 200 || d["resumed"] != false {
		t.Fatalf("上一轮已答完：撤回后不该续跑: code=%d %v", code, d)
	}
	select {
	case <-run.done:
	case <-time.After(20 * time.Second):
		t.Fatal("执行体应随撤回结束")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("撤回后不该再调模型, got %d 次请求", len(bodies))
	}
	if !hasRow(a, m.ID, "第一轮答复") || hasRow(a, m.ID, "上一轮答完才落地的那句") || hasRow(a, m.ID, "对插话的回复") {
		t.Errorf("历史应停在第一轮答复:\n%s", strings.Join(rowTexts(a, m.ID), "\n"))
	}
	if a.runError(m.ID) != "" || a.Store.LastStops()[m.ID] != "" {
		t.Errorf("撤回收尾不是报错也不是停止: err=%q lastStop=%q", a.runError(m.ID), a.Store.LastStops()[m.ID])
	}
}

// ③ 用户停止：历史最后一条是中断卡片，模型据此知道这是中途停止、不是答完了。
func TestStopLandsInterruptCardTail(t *testing.T) {
	flushed := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"写到一半\"}}]}\n\n")
		w.(http.Flusher).Flush()
		close(flushed)
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	a, m := retractTestApp(t, srv.URL)
	a.appendMessage(m, TextMessage("user", "开始"))
	run, ok := a.beginRun(m.ID)
	if !ok {
		t.Fatal("beginRun 失败")
	}
	go a.executeRun(m, run, nil)
	<-flushed
	waitPartial(t, run, "写到一半")
	a.stopRun(m.ID)
	select {
	case <-run.done:
	case <-time.After(20 * time.Second):
		t.Fatal("停止后执行体迟迟未收尾")
	}
	all, err := a.Store.RawMessagesAll(m.ID)
	if err != nil || len(all) == 0 {
		t.Fatalf("读历史失败: %v", err)
	}
	last := all[len(all)-1]
	txt, _ := last.Content.(string)
	if last.Kind != kindReport || last.Origin != "interrupt" || !strings.HasPrefix(txt, "【用户中断】") {
		t.Fatalf("历史最后一条应是【用户中断】卡片, got %s/%s/%q", last.Kind, last.Origin, txt)
	}
	for _, want := range []string{"用户点击停止按钮"} {
		if !strings.Contains(txt, want) {
			t.Errorf("中断卡片缺少 %q: %q", want, txt)
		}
	}
	if strings.Contains(txt, "不是任务完成") || strings.Contains(txt, "被中止的半截") {
		t.Errorf("卡片不该再带「本轮在执行中途被打断……」那段尾注: %q", txt)
	}
	if strings.Contains(txt, "发「继续」") || strings.Contains(txt, "可发") || strings.Contains(txt, "选择") {
		t.Errorf("卡片只说事实，不该有对用户说话或条件指令的文案: %q", txt)
	}
	if a.Store.LastStops()[m.ID] != "" {
		t.Error("用户主动停止不留「⚠ 已中断」标记")
	}
	// 中断后带着卡片再调一次（= 「继续」按钮走的 POST /retry 同一条路）：模型收到
	// 的最后一条就是这张卡
	msgs := a.buildContext(m, "", 0)
	if lm := msgs[len(msgs)-1]; lm.Role != "user" || !strings.Contains(lm.Content.(string), "【用户中断】") {
		t.Errorf("组装后的最后一条应是中断卡片, got %+v", lm)
	}
}

// ④ 报错持久化：内存清空（服务重启）后仍读得到原因与类型码；清掉后两边都没了。
func TestRunErrorPersistsAcrossRestart(t *testing.T) {
	a, m := retractTestApp(t, "http://127.0.0.1:1")
	a.setRunError(m.ID, "无法连接模型服务", runErrConn)
	fresh := &App{Store: a.Store, Cfg: a.Cfg}
	fresh.initRuntime() // 重启后的新实例：内存里什么都没有
	if fresh.runError(m.ID) != "无法连接模型服务" || fresh.runErrKind(m.ID) != runErrConn {
		t.Fatalf("重启后应仍读得到报错与类型: %q %q", fresh.runError(m.ID), fresh.runErrKind(m.ID))
	}
	fresh.clearRunError(m.ID)
	if fresh.runError(m.ID) != "" || fresh.runErrKind(m.ID) != "" {
		t.Error("清掉后内存与落库都该没了")
	}
	// 落库的那份确实清了：再来一个空内存的实例也读不到
	third := &App{Store: a.Store, Cfg: a.Cfg}
	third.initRuntime()
	if third.runError(m.ID) != "" {
		t.Errorf("清掉后落库的报错也该没了, got %q", third.runError(m.ID))
	}
}

// ⑤ 空闲撤回：删 seq 起全部行（含时间提示词的派生依据）；撤回点后有文件快照先 409，
// force 后照删；非用户消息不可撤。
func TestRetractIdleAndBlockedByCheckpoints(t *testing.T) {
	a, m := retractTestApp(t, "http://127.0.0.1:1")
	um := a.appendMessage(m, TextMessage("user", "问一句"))
	sm := a.appendMessage(m, TextMessage("assistant", "答一句"))
	// AI 发的用户消息（派发指令）：不是用户能撤的
	aiRow := &StoredMessage{Message: TextMessage("user", "AI 发的话"), Kind: kindAiUser, Origin: "task", CreatedAt: now()}
	_ = a.Store.AppendRow(m.ID, aiRow)
	// 撤回点之后有文件快照：先 409
	if _, err := a.Store.AppendCheckpoint(&Checkpoint{SessionID: m.ID, Seq: sm.Seq, ToolName: "edit", Path: "a.txt", ExistedBefore: true}); err != nil {
		t.Fatalf("加快照失败: %v", err)
	}
	code, d := postRetract(t, a, m, fmt.Sprintf(`{"seq":%d}`, um.Seq))
	if code != 409 || d["blocked"] != true {
		t.Fatalf("有文件快照时应先 409 blocked: code=%d %v", code, d)
	}
	code, d = postRetract(t, a, m, fmt.Sprintf(`{"seq":%d,"force":true}`, um.Seq))
	if code != 200 || d["removed"].(float64) < 2 {
		t.Fatalf("force 后应删掉用户消息及其之后的记录: code=%d %v", code, d)
	}
	if n, _ := a.Store.MessageCount(m.ID); n != 1 {
		t.Errorf("空闲撤回后该会话应只剩 AI 发的那条, got %d", n)
	}
	if last, _ := a.Store.LastUserChat(m.ID); last != nil {
		t.Errorf("aiuser 不该被当成用户消息")
	}
	code, _ = postRetract(t, a, m, fmt.Sprintf(`{"seq":%d}`, aiRow.Seq))
	if code != 400 {
		t.Errorf("aiuser 不可撤, got %d", code)
	}
}
