package main

// 「只返回了思考 / 空响应」自动重试的隔离验收（2026-12-11 老板要求：
// 针对这类报错做自动重试，且重试要排除掉最后那条不完整信息）。
//
// 走真实链路 RunAgent → StreamChat → httptest 假网关，三个分支各造一次：
//   A. 第 1 次只返回思考、第 2 次全空、第 3 次正常作答 → 自动重试发生、本轮
//      成功；重试请求体里没有上一次的不完整思考（排除的直接证据），失败
//      尝试不落库；
//   B. 恒只返回思考 → 自动重试 2 次耗尽，errContentless 报错带重试次数、
//      归 other（按钮「重试」）；思考行落库给前端看，但 buildContext 不含
//      它——用户点「重试」或另发新消息，模型都见不到这段不完整思考；
//   C. 流到一半断 4 次、第 5 次完整输出 → 输出中断本就自动重试（网络类
//      isRetryableModelErr），断言重试请求不含半截正文、最终消息是完整
//      重答而不是拼接半截（老板口径：不是接着半截往下写）。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// thinkingTestApp 搭假渠道 App 与一条已落库用户消息的会话（重试请求是否
// 排除了不完整输出的断言要有稳定的前缀历史才有意义）。
func thinkingTestApp(t *testing.T, srvURL string) (*App, *SessionMeta) {
	t.Helper()
	a := newCompactTestApp(t)
	a.initRuntime()
	a.sessLocks = map[string]*sync.Mutex{}
	a.Cfg.Workspace = t.TempDir()
	a.Cfg.Providers = []ProviderCfg{{ID: "fakep", Name: "假渠道", BaseURL: srvURL,
		Models: []ModelCfg{{ID: "fake-m"}}}}
	a.Components = &ComponentRegistry{}
	m := &SessionMeta{ID: newID(), Title: "思考重试测试", Mode: "task",
		Workspace: a.Cfg.Workspace, CreatedAt: now(), UpdatedAt: now()}
	if err := a.Store.Create(m); err != nil {
		t.Fatalf("建会话失败: %v", err)
	}
	a.appendMessage(m, TextMessage("user", "请认真作答"))
	return a, m
}

// A. 只返回思考 → 空响应 → 正常作答：自动重试接上，且重试不带不完整思考
func TestThinkingOnlyAutoRetryRecovers(t *testing.T) {
	shortenRetries(t)
	var mu sync.Mutex
	hits := 0
	bodies := []string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		hits++
		n := hits
		bodies = append(bodies, string(body))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		switch n {
		case 1: // 老板截图里的报错形态：只吐思考就收尾
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"第一次尝试：只想不说的思考\"}}]}\n\n")
		case 2: // 全空响应：连思考都没有
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		default:
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"这是完整回答\"}}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	a, m := thinkingTestApp(t, srv.URL)

	events := []Event{} // RunAgent 同步执行，emit 与断言同 goroutine，无需加锁
	err := a.RunAgent(context.Background(), m, func(ev Event) { events = append(events, ev) })

	if err != nil {
		t.Fatalf("第三次拿到正文后本轮应成功, got %v", err)
	}
	mu.Lock()
	if hits != 1+thinkingRetries {
		mu.Unlock()
		t.Errorf("自动重试应发生：期望 %d 次请求（首次+重试）, got %d", 1+thinkingRetries, hits)
	}
	// ⭐ 重试请求必须排除上一次的不完整思考（老板的核心要求）
	for i, b := range bodies {
		if i == 0 {
			if !strings.Contains(b, "请认真作答") {
				t.Errorf("首次请求应带用户消息（断言前提失效）")
			}
			continue
		}
		if strings.Contains(b, "第一次尝试：只想不说的思考") {
			t.Errorf("第 %d 次重试请求不应带上一次的不完整思考（应排除）", i+1)
		}
	}
	mu.Unlock()
	// 提示条事件：两次「模型只返回了思考」提示 + 一次成功收尾清空
	hints := 0
	for _, ev := range events {
		if ev.Type == "auto_retry" {
			if strings.Contains(ev.Output, "只返回了思考") {
				hints++
			}
		}
	}
	if hints != thinkingRetries {
		t.Errorf("应出现 %d 条「只返回了思考」自动重试提示, got %d", thinkingRetries, hints)
	}
	// 失败尝试不落库：只有最终完整回答一条 assistant 行，没有空正文思考行
	if !hasRow(a, m.ID, "这是完整回答") {
		t.Errorf("最终回答应落库:\n%s", strings.Join(rowTexts(a, m.ID), "\n"))
	}
	all, _ := a.Store.RawMessagesAll(m.ID)
	for _, x := range all {
		if x.Role == "assistant" && x.Thinking != "" && strings.Contains(x.Thinking, "第一次尝试") {
			t.Errorf("重试成功的失败尝试不该落库:\n%s", strings.Join(rowTexts(a, m.ID), "\n"))
		}
	}
}

// B. 恒只返回思考：重试 2 次耗尽 → errContentless（带重试次数、归 other），
// 思考行落库给前端看，但组装上下文不含它（重试从干净上下文重新生成）
func TestThinkingOnlyRetryExhaustedKeepsContextClean(t *testing.T) {
	shortenRetries(t)
	var mu sync.Mutex
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"还是只想不说的思考\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	a, m := thinkingTestApp(t, srv.URL)

	err := a.RunAgent(context.Background(), m, func(Event) {})
	mu.Lock()
	defer mu.Unlock()
	if err == nil {
		t.Fatal("恒只返回思考应以错误收口")
	}
	var ec errContentless
	if !errors.As(err, &ec) || !ec.thinking {
		t.Fatalf("应收尾为 errContentless{thinking:true}, got %v", err)
	}
	if ec.retries != thinkingRetries {
		t.Errorf("报错应注明自动重试 %d 次, got %d", thinkingRetries, ec.retries)
	}
	if hits != 1+thinkingRetries {
		t.Errorf("期望 %d 次请求（首次+重试）, got %d", 1+thinkingRetries, hits)
	}
	// 报错条分类：不是连接问题，按钮叫「重试」
	if kind := runErrKindOf(err); kind != runErrOther {
		t.Errorf("只返回思考应归 other（按钮「重试」）, got %q", kind)
	}
	// 耗尽后思考原文恰好落一行（最后一次尝试的，给前端折叠展示）
	all, _ := a.Store.RawMessagesAll(m.ID)
	rows := 0
	for _, x := range all {
		if x.Role == "assistant" && strings.TrimSpace(x.Text()) == "" && x.Thinking != "" {
			rows++
		}
	}
	if rows != 1 {
		t.Errorf("耗尽后应恰好落一行空正文思考行, got %d", rows)
	}
	// ⭐ 组装出的上下文不含这段思考：手工「重试」与新消息同一条组装路径
	for _, msg := range a.buildContext(m, "", 0) {
		if strings.Contains(msg.Text(), "还是只想不说的思考") {
			t.Errorf("不完整思考不应进上下文正文: %q", msg.Text())
		}
		if msg.ReasoningContent != nil && strings.Contains(*msg.ReasoningContent, "还是只想不说的思考") {
			t.Errorf("不完整思考不应作为 ReasoningContent 回传")
		}
	}
}

// C. 流到一半断（输出中断）自动重试后完整重答：重试请求不带半截正文
func TestStreamCutAutoRetryRegeneratesFully(t *testing.T) {
	shortenRetries(t)
	var mu sync.Mutex
	hits := 0
	bodies := []string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		hits++
		n := hits
		bodies = append(bodies, string(body))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if n < modelTries { // 前 4 次：吐半截正文后硬掐连接（传输中断）
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"半截输出第" + fmt.Sprint(n) + "次\"}}]}\n\n")
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("假网关不支持 Hijack")
				return
			}
			conn, _, _ := hj.Hijack()
			_ = conn.Close()
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"完整重答的正文\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	a, m := thinkingTestApp(t, srv.URL)

	err := a.RunAgent(context.Background(), m, func(Event) {})

	if err != nil {
		t.Fatalf("第 %d 次尝试应完整成功, got %v", modelTries, err)
	}
	mu.Lock()
	if hits != modelTries {
		t.Errorf("输出中断应自动重试到第 %d 次, got %d", modelTries, hits)
	}
	// ⭐ 重试请求不带前面断掉的半截正文（不是接着半截往下写）
	for i, b := range bodies {
		if i > 0 && strings.Contains(b, "半截输出") {
			t.Errorf("第 %d 次重试请求不应带此前的半截正文（应排除）", i+1)
		}
	}
	mu.Unlock()
	// 最终消息是完整重答，没有拼接半截，也没有中断残留
	if !hasRow(a, m.ID, "完整重答的正文") || hasRow(a, m.ID, "半截输出") {
		t.Errorf("最终应只有完整重答落库（不拼接半截）:\n%s", strings.Join(rowTexts(a, m.ID), "\n"))
	}
	if card := interruptCard(a, m.ID); card != "" {
		t.Errorf("重试成功不该落中断卡片: %q", card)
	}
}

// D. 只有工具调用、没有正文：不算「只返回思考」异常，不重试（2026-12-12 老板
// 口径：工具调用是合理输出，真正的异常=既无正文也无工具调用）。
func TestContentlessRetryIgnoresToolCallOnlyResponse(t *testing.T) {
	shortenRetries(t)
	var mu sync.Mutex
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		n := hits
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		switch n {
		case 1: // 只发起工具调用（write），正文一个字没有——正常，执行工具
			fmt.Fprint(w, sseToolCall)
			return
		default: // 工具结果回填后正常收尾
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"工具后的正文\"}}]}\n\n")
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	a, m := thinkingTestApp(t, srv.URL)

	events := []Event{}
	err := a.RunAgent(context.Background(), m, func(ev Event) { events = append(events, ev) })

	if err != nil {
		t.Fatalf("工具调用是正常输出，本轮应成功, got %v", err)
	}
	// 每步正好一次调用（没有任何思考类重试）
	if hits != 2 {
		t.Errorf("只有工具调用不该触发思考重试：期望 2 次请求（每步一次）, got %d", hits)
	}
	for _, ev := range events {
		if ev.Type == "auto_retry" || ev.Type == "retry" {
			t.Errorf("不该出现重试事件: %+v", ev)
		}
	}
	if !hasRow(a, m.ID, "a.txt") {
		t.Errorf("第一步的 write 工具应已执行:\n%s", strings.Join(rowTexts(a, m.ID), "\n"))
	}
	if !hasRow(a, m.ID, "工具后的正文") {
		t.Errorf("最终正文应落库:\n%s", strings.Join(rowTexts(a, m.ID), "\n"))
	}
}

// E. 长思考不打断：流先吐思考、静默一段时间（真实场景=模型想几十秒；这里挂
// 2 秒，已远超缩短后的重试间隔与一切内部计时），正文之后才来——判定只看流
// 结束时有没有正文，与思考时长无关（2026-12-12 老板最在意的点：不能因为
// 「几秒没正文」就打断正在思考的模型）。
func TestContentlessRetryWaitsForLongThinking(t *testing.T) {
	shortenRetries(t)
	var mu sync.Mutex
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"长思考：先想一会儿……\"}}]}\n\n")
		fl.Flush() // 思考增量已到客户端，正文迟迟不来
		time.Sleep(2 * time.Second)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"想好了的正文\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	a, m := thinkingTestApp(t, srv.URL)

	events := []Event{}
	err := a.RunAgent(context.Background(), m, func(ev Event) { events = append(events, ev) })

	if err != nil {
		t.Fatalf("思考久但最终给了正文，本轮应成功, got %v", err)
	}
	// 只有一次请求：静默思考期间没有任何打断或重试
	if hits != 1 {
		t.Errorf("长思考期间不该被打断/重试：期望 1 次请求, got %d", hits)
	}
	for _, ev := range events {
		if ev.Type == "auto_retry" || ev.Type == "retry" || ev.Type == "error" {
			t.Errorf("长思考不该触发任何打断事件: %+v", ev)
		}
	}
	if !hasRow(a, m.ID, "想好了的正文") {
		t.Errorf("最终正文应落库:\n%s", strings.Join(rowTexts(a, m.ID), "\n"))
	}
}

// F. 记账成功清零：第 1 步失败一次后重试拿到工具调用（成功）→ 记账清零；
// 第 2 步再遇「只返回思考」仍应有两轮完整额度（再重试 2 次、第 3 次耗尽落
// 报错条）——2026-12-12 老板口径「只要他成功了一次，就清除掉这个小记账」。
func TestContentlessRetryStreakResetsOnSuccess(t *testing.T) {
	shortenRetries(t)
	var mu sync.Mutex
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		n := hits
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		switch n {
		case 1: // 第 1 步第 1 次：只返回思考 → 记账 1，重试
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"第一回合的思考\"}}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		case 2: // 第 1 步第 2 次：工具调用 → 成功（清零记账），执行 write
			fmt.Fprint(w, sseToolCall)
		default: // 第 2 步三次全只返回思考：额度应已恢复（1+2 次重试）后耗尽
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"第二回合的思考\"}}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}
	}))
	t.Cleanup(srv.Close)
	a, m := thinkingTestApp(t, srv.URL)

	events := []Event{}
	err := a.RunAgent(context.Background(), m, func(ev Event) { events = append(events, ev) })

	mu.Lock()
	if hits != 5 {
		mu.Unlock()
		t.Fatalf("成功清零后第 2 步应重新有两轮额度：期望共 5 次请求（1 失败+1 成功+3 失败）, got %d", hits)
	}
	mu.Unlock()
	var ec errContentless
	if !errors.As(err, &ec) || ec.retries != thinkingRetries {
		t.Fatalf("第 2 步应收尾为 errContentless{retries:%d}, got %v", thinkingRetries, err)
	}
	// 第 1 步的工具确实执行过（那一步成功了）
	if !hasRow(a, m.ID, "a.txt") {
		t.Errorf("第 1 步重试成功后 write 工具应已执行:\n%s", strings.Join(rowTexts(a, m.ID), "\n"))
	}
	// 提示条：第 1 步 1 次 + 第 2 步 2 次
	hints := 0
	for _, ev := range events {
		if ev.Type == "auto_retry" && strings.Contains(ev.Output, "只返回了思考") {
			hints++
		}
	}
	if hints != 1+thinkingRetries {
		t.Errorf("重试提示应出现 %d 次（成功清零后额度恢复）, got %d", 1+thinkingRetries, hints)
	}
}
