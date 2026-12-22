package main

// 「继续」与「重试」判据的隔离验收（用户 2026-11-30 口径）：
//
//	判据 = 这一步有没有完整执行完。
//	  · 上一步完整（模型输出完、工具执行完），下一次调用模型时才出问题（403 积分不足、
//	    鉴权失败、连不上、限流、5xx…）→ 报错条「重试」：/retry 带原上下文重调，模型
//	    完全不需要知道中间报过错 → 报错条、不落卡片；
//	  · 传输中断 / 执行中断（流到一半断、工具跑到一半停，不论原因）→ 中断卡片「继续」：
//	    模型需要知道这是中途停的 → 落卡片、不出报错条。
//
// 四个分支各造一次，走真实链路 executeRun → RunAgent → StreamChat → httptest 假网关：
//   A. 403 积分不足（上一步带工具调用、完整执行完）→ 重试（kind=other），无卡片
//   B. 连不上（拒连，自动重试耗尽）→ 重试连接（kind=conn），无卡片
//   C. 流到一半断（已输出半截正文，自动重试耗尽）→ 继续卡片【执行中断】，无报错条，
//      半截带「（本轮输出中断）」标注落库
//   D. 流刚建立一个字没出就断（自动重试耗尽）→ 没有东西"传到一半"，归调用时失败 →
//      重试连接（kind=conn），无卡片
//   E. 用户停止落在流到一半 → 继续卡片【用户中断】（见 retract_test 的
//      TestStopLandsInterruptCardTail，这里不重复）

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// shortenRetries 把模型自动重试间隔压到毫秒级（测试不想等 10 秒），测试结束还原。
func shortenRetries(t *testing.T) {
	t.Helper()
	saved := modelRetryDelays
	modelRetryDelays = [modelTries - 1]time.Duration{}
	for i := range modelRetryDelays {
		modelRetryDelays[i] = 5 * time.Millisecond
	}
	t.Cleanup(func() { modelRetryDelays = saved })
}

// runToStop 跑一轮执行体直到收口
func runToStop(t *testing.T, a *App, m *SessionMeta) {
	t.Helper()
	a.appendMessage(m, TextMessage("user", "开始"))
	run, ok := a.beginRun(m.ID)
	if !ok {
		t.Fatalf("beginRun 失败（会话 %s 已在执行？）", m.ID)
	}
	go a.executeRun(m, run, nil)
	select {
	case <-run.done:
	case <-time.After(30 * time.Second):
		a.stopRunBy(m.ID, "test", "timeout")
		<-run.done
		t.Fatalf("执行体 30 秒未收口")
	}
}

// interruptCard 返回会话最后一张中断卡片正文（origin=interrupt 的 report 行）；没有返回空串
func interruptCard(a *App, id string) string {
	all, _ := a.Store.RawMessagesAll(id)
	last := ""
	for _, x := range all {
		if x.Origin == "interrupt" && x.Kind == kindReport {
			s, _ := x.Content.(string)
			last = s
		}
	}
	return last
}

// sseToolCall 第一步：模型发起一个 write 工具调用（上一步要"完整执行"就得有工具）
const sseToolCall = "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_w1\",\"type\":\"function\",\"function\":{\"name\":\"write\",\"arguments\":\"{\\\"path\\\":\\\"a.txt\\\",\\\"content\\\":\\\"x\\\"}\"}}]}}]}\n\n" +
	"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
	"data: [DONE]\n\n"

// A. 403 积分不足：上一步完整（模型发起 write、工具执行完），下一次调用模型被网关拒
func TestStopVsRetry_403AtNextCallGivesRetry(t *testing.T) {
	shortenRetries(t)
	var mu sync.Mutex
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		n := hits
		mu.Unlock()
		if n == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, sseToolCall)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"error":{"message":"用户积分不足，请充值后重试","type":"insufficient_quota","code":"403"}}`)
	}))
	t.Cleanup(srv.Close)
	a, m := retractTestApp(t, srv.URL)
	runToStop(t, a, m)
	// 上一步确实完整执行了（工具结果落库、无悬空调用）
	if !hasRow(a, m.ID, "tool/") || !hasRow(a, m.ID, "a.txt") {
		t.Errorf("第一步应完整执行（write 工具结果落库）:\n%s", strings.Join(rowTexts(a, m.ID), "\n"))
	}
	if !strings.Contains(a.runError(m.ID), "模型服务返回 403") || !strings.Contains(a.runError(m.ID), "积分不足") {
		t.Errorf("报错条应显示网关原因, got %q", a.runError(m.ID))
	}
	if a.runErrKind(m.ID) != runErrOther {
		t.Errorf("403 应归 other（按钮叫「重试」）, got %q", a.runErrKind(m.ID))
	}
	if card := interruptCard(a, m.ID); card != "" {
		t.Errorf("调用时报错不该落中断卡片（那是「继续」的入口）: %q", card)
	}
	if hasRow(a, m.ID, "stream_cut") {
		t.Errorf("403 不该记成传输中断")
	}
	if a.Store.LastStops()[m.ID] != stopError {
		t.Errorf("侧栏应留异常中断标记, got %q", a.Store.LastStops()[m.ID])
	}
	// 403 不自动重试：正好两次请求（第一步 + 被拒的那次）
	mu.Lock()
	defer mu.Unlock()
	if hits != 2 {
		t.Errorf("403 不该自动重试，期望 2 次请求, got %d", hits)
	}
}

// B. 连不上：拒连 → 自动重试耗尽 → 重试连接（kind=conn），无卡片
func TestStopVsRetry_ConnRefusedGivesRetryConn(t *testing.T) {
	shortenRetries(t)
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := dead.URL
	dead.Close() // 端口随即拒连
	a, m := retractTestApp(t, url)
	runToStop(t, a, m)
	if !strings.Contains(a.runError(m.ID), "无法连接模型服务") {
		t.Errorf("报错条应是连接失败, got %q", a.runError(m.ID))
	}
	if a.runErrKind(m.ID) != runErrConn {
		t.Errorf("连不上应归 conn（按钮叫「重试连接」）, got %q", a.runErrKind(m.ID))
	}
	if card := interruptCard(a, m.ID); card != "" {
		t.Errorf("调用时连不上不该落中断卡片: %q", card)
	}
}

// cutServer 流建立后写到一半（或一个字不写）就把连接硬掐断的假网关；body>0 时先吐半截正文
func cutServer(t *testing.T, body string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		if body != "" {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", body)
		}
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		// 硬掐：拿走底层连接直接关，客户端读到 unexpected EOF（分块流没正常收尾）
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("假网关不支持 Hijack")
			return
		}
		conn, _, _ := hj.Hijack()
		_ = conn.Close()
	}))
	t.Cleanup(srv.Close)
	return srv
}

// C. 流到一半断（已输出半截正文），自动重试耗尽 → 继续卡片【执行中断】，无报错条
func TestStopVsRetry_StreamCutGivesContinueCard(t *testing.T) {
	shortenRetries(t)
	srv := cutServer(t, "这是一段输出到一半的正文")
	a, m := retractTestApp(t, srv.URL)
	runToStop(t, a, m)
	if a.runError(m.ID) != "" || a.runErrKind(m.ID) != "" {
		t.Errorf("传输中断归「继续」，不该出报错条: %q / %q", a.runError(m.ID), a.runErrKind(m.ID))
	}
	if !hasRow(a, m.ID, "stream_cut") {
		t.Errorf("审计应记成传输中断（stream_cut）:\n%s", strings.Join(rowTexts(a, m.ID), "\n"))
	}
	card := interruptCard(a, m.ID)
	for _, want := range []string{"【执行中断】", "自动重试 " + itoa(modelTries) + " 次"} {
		if !strings.Contains(card, want) {
			t.Errorf("传输中断卡片缺少 %q: %q", want, card)
		}
	}
	if strings.Contains(card, "不是任务完成") || strings.Contains(card, "被中止的半截") {
		t.Errorf("传输中断卡片不该再带「本轮在执行中途被打断……」那段尾注: %q", card)
	}
	if strings.Contains(card, "重试连接") || strings.Contains(card, "可点") {
		t.Errorf("卡片只说事实，不该有对用户说话的文案: %q", card)
	}
	// 半截正文带标注落库（模型下次能看到自己被打断在哪）
	if !hasRow(a, m.ID, "（本轮输出中断）") {
		t.Errorf("半截正文应带「（本轮输出中断）」标注落库:\n%s", strings.Join(rowTexts(a, m.ID), "\n"))
	}
	if a.Store.LastStops()[m.ID] != stopError {
		t.Errorf("传输中断是异常中断，侧栏应留标记, got %q", a.Store.LastStops()[m.ID])
	}
	// 卡片必须是历史最后一条（「继续」按钮只挂尾部）
	all, _ := a.Store.RawMessagesAll(m.ID)
	if last := all[len(all)-1]; last.Origin != "interrupt" {
		t.Errorf("中断卡片应是历史最后一条, got %s/%s/%s", last.Role, last.Kind, last.Origin)
	}
}

// D. 流刚建立一个字没出就断：没有东西"传到一半"，归调用时失败 → 重试连接，无卡片
func TestStopVsRetry_CutBeforeAnyOutputGivesRetryConn(t *testing.T) {
	shortenRetries(t)
	srv := cutServer(t, "")
	a, m := retractTestApp(t, srv.URL)
	runToStop(t, a, m)
	if a.runError(m.ID) == "" {
		t.Fatal("本轮应以错误收口（报错条）")
	}
	if hasRow(a, m.ID, "stream_cut") {
		t.Errorf("一个字没出就断不该算传输中断:\n%s", strings.Join(rowTexts(a, m.ID), "\n"))
	}
	if a.runErrKind(m.ID) != runErrConn {
		t.Errorf("应归 conn（重试连接）, got %q（err=%q）", a.runErrKind(m.ID), a.runError(m.ID))
	}
	if card := interruptCard(a, m.ID); card != "" {
		t.Errorf("不该落中断卡片: %q", card)
	}
}
