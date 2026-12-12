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
