package main

// driver.go —— 会话驱动：把 IM 消息注入助理会话，并把该轮产生的助手
// 正文自动回发给来源 IM（不需要 AI 手动指定回复去向）。
//
// 注入的两条通路（与前端/网页端完全同一批 HTTP API，行为天然一致）：
//   会话空闲 → POST /api/sessions/{id}/chat：请求本身就是 SSE 流，桥边发边
//              消费同一条流，done 后取最后一条 assistant 正文回发；
//   会话执行中 → POST /interject（steer=插话进当前轮，默认；queue=排队成
//   独立一轮，走系统排队坞），随后挂 /stream 跟到本轮收口，取正文回发。
//
// 回复归属：注入时登记 waiter（sessionID → 来源 chat），只有当前等待者收到
// 回复——桌面端自己发起的轮次没有 waiter，桥保持安静，不打扰。
// 执行体独立于请求：桥断线/重启不影响执行，重挂 /stream 即可续看。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)
// SendFunc 回发闭包：由路由核用平台适配器构造（内含分段与平台窗口处理）。
type SendFunc func(ctx context.Context, text string) error

type waiter struct {
	platform string
	chat     string
	send     SendFunc
	baseline int64   // 注入前会话里最大消息 seq：只回发其后产生的正文
	until    time.Time
	// consumeSSE 一边读一边记录的收集结果：
	text    string // 本轮最后一条 assistant 正文
	lastSeq int64  // 该正文的消息 seq
}

type Driver struct {
	mu       sync.Mutex
	state    *State
	hc       *http.Client
	waiters  map[string]*waiter
	mainID   string // 长期助理主对话（当前版本）缓存
	mainAt   time.Time
}

func NewDriver(state *State) *Driver {
	return &Driver{
		state:   state,
		hc:      &http.Client{}, // 不设总超时：SSE 长连接按请求控制
		waiters: map[string]*waiter{},
	}
}

// Base 主程序会话 API 的 base。
func (d *Driver) Base() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.state.Runtime.Base
}

// api 调主程序接口：method/path/body(JSON)。返回状态码与响应体。
func (d *Driver) api(ctx context.Context, method, path string, body any) (int, []byte, error) {
	base := d.Base()
	if base == "" {
		return 0, nil, fmt.Errorf("主程序地址未就绪（打开一次助理页面即可）")
	}
	var rd io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(base, "/")+path, rd)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := d.hc.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	return resp.StatusCode, data, err
}

// MainSession 长期助理主对话（当前版本）的 sessionID，30 秒缓存——用户新建/
// 切换版本后自动跟随。
func (d *Driver) MainSession(ctx context.Context) (string, error) {
	d.mu.Lock()
	if d.mainID != "" && time.Since(d.mainAt) < 30*time.Second {
		id := d.mainID
		d.mu.Unlock()
		return id, nil
	}
	d.mu.Unlock()
	code, data, err := d.api(ctx, "GET", "/api/assistant/versions", nil)
	if err != nil {
		return "", err
	}
	if code != 200 {
		return "", fmt.Errorf("读取助理主对话失败（HTTP %d）", code)
	}
	var resp struct {
		Current string `json:"current"`
	}
	if err := json.Unmarshal(data, &resp); err != nil || resp.Current == "" {
		return "", fmt.Errorf("助理主对话指针为空（先在客户端初始化数字助理）")
	}
	d.mu.Lock()
	d.mainID, d.mainAt = resp.Current, time.Now()
	d.mu.Unlock()
	return resp.Current, nil
}

// CreateSession 新建一个 assistant 会话（per-chat 模式建档案用）。
func (d *Driver) CreateSession(ctx context.Context, title string) (string, error) {
	code, data, err := d.api(ctx, "POST", "/api/sessions", map[string]any{
		"mode": "assistant", "title": title,
	})
	if err != nil {
		return "", err
	}
	if code != 200 {
		return "", fmt.Errorf("新建会话失败（HTTP %d）: %s", code, truncateStr(string(data), 200))
	}
	var resp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &resp); err != nil || resp.ID == "" {
		return "", fmt.Errorf("新建会话响应异常")
	}
	return resp.ID, nil
}

type sessionInfo struct {
	running  bool
	lastSeq  int64
	pending  int
	lastUser string // 最近一条用户消息文本（截断）
}

func (d *Driver) sessionInfo(ctx context.Context, id string) (*sessionInfo, error) {
	code, data, err := d.api(ctx, "GET", "/api/sessions/"+id+"?tail=1", nil)
	if err != nil {
		return nil, err
	}
	if code == 404 {
		return nil, fmt.Errorf("会话不存在（可能已被删除）")
	}
	if code != 200 {
		return nil, fmt.Errorf("读会话失败（HTTP %d）", code)
	}
	var resp struct {
		Running bool `json:"running"`
		Pending struct {
			Queue []any `json:"queue"`
		} `json:"pending"`
		Messages []struct {
			Seq     int64 `json:"seq"`
			Message struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"message"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	info := &sessionInfo{running: resp.Running, pending: len(resp.Pending.Queue)}
	for _, m := range resp.Messages {
		if m.Seq > info.lastSeq {
			info.lastSeq = m.Seq
		}
	}
	return info, nil
}

// StopSession /stop 指令用。
func (d *Driver) StopSession(ctx context.Context, id string) (bool, error) {
	code, _, err := d.api(ctx, "POST", "/api/sessions/"+id+"/stop", map[string]any{})
	if err != nil {
		return false, err
	}
	return code == 200, nil
}

// ---------- 注入 ----------

// Inject 注入一条消息并阻塞到本轮回复完成（回发由 send 完成）。阻塞期间
// 同 chat 的后续消息由调用方（路由核 per-chat 串行）排队——语义即
// 「助理一轮一轮处理，忙时新消息排队」。
func (d *Driver) Inject(ctx context.Context, platform, chat, sessionID, text string, send SendFunc) error {
	info, err := d.sessionInfo(ctx, sessionID)
	if err != nil {
		return err
	}
	w := &waiter{
		platform: platform, chat: chat, send: send,
		baseline: info.lastSeq,
		until:    time.Now().Add(2 * time.Hour),
	}
	d.mu.Lock()
	d.waiters[sessionID] = w
	d.mu.Unlock()
	// 登记「进行中的 IM 轮次」：worker 意外重启后据此恢复回复监听，不丢回发。
	d.state.SetLastTurn(platform, chat, sessionID, info.lastSeq)
	defer d.state.ClearLastTurn(sessionID)

	if info.running {
		// 忙时默认插话（steer，对齐长期助理 send_to_session 的默认语义：
		// 内容立即进当前轮）；配置显式 "queue" 才排队成独立一轮（进系统
		// 排队坞，前端可见可管理）。
		mode := "steer"
		if d.state != nil {
			d.state.mu.Lock()
			if d.state.Config.InterjectMode == "queue" {
				mode = "queue"
			}
			d.state.mu.Unlock()
		}
		code, data, err := d.api(ctx, "POST", "/api/sessions/"+sessionID+"/interject",
			map[string]any{"content": text, "mode": mode})
		if err != nil {
			d.clearWaiter(sessionID, w)
			return err
		}
		if code != 200 {
			d.clearWaiter(sessionID, w)
			return fmt.Errorf("注入失败（HTTP %d）: %s", code, truncateStr(string(data), 200))
		}
		return d.followLoop(ctx, sessionID, w)
	}

	// 空闲：chat 请求的 SSE 响应即本轮执行流，直接消费。
	code, body, err := d.postChat(ctx, sessionID, text)
	if err != nil {
		d.clearWaiter(sessionID, w)
		return err
	}
	if code == 409 {
		// 竞态：刚查完空闲就被别人占住（桌面端先发了一毫秒）——同样走
		// 配置语义（默认 steer 插话，queue 排队坞）。
		fallback := "steer"
		d.state.mu.Lock()
		if d.state.Config.InterjectMode == "queue" {
			fallback = "queue"
		}
		d.state.mu.Unlock()
		_, _, _ = d.api(ctx, "POST", "/api/sessions/"+sessionID+"/interject",
			map[string]any{"content": text, "mode": fallback})
		return d.followLoop(ctx, sessionID, w)
	}
	if code != 200 {
		errBytes, _ := io.ReadAll(io.LimitReader(body, 4096))
		body.Close()
		d.clearWaiter(sessionID, w)
		return fmt.Errorf("发送失败（HTTP %d）: %s", code, truncateStr(string(errBytes), 200))
	}
	outcome := d.consumeSSE(ctx, body, w)
	body.Close()
	if outcome.streamEnded {
		// 流断开（网络抖动）：执行体还在跑，转 followLoop 续看。
		if !outcome.done {
			return d.followLoop(ctx, sessionID, w)
		}
	}
	return d.deliver(ctx, sessionID, w, outcome)
}

// postChat 发起 chat 请求，返回未消费的响应体（SSE 流）。
func (d *Driver) postChat(ctx context.Context, sessionID, text string) (int, io.ReadCloser, error) {
	base := d.Base()
	if base == "" {
		return 0, nil, fmt.Errorf("主程序地址未就绪")
	}
	data, _ := json.Marshal(map[string]any{"content": text})
	req, err := http.NewRequestWithContext(ctx, "POST",
		strings.TrimRight(base, "/")+"/api/sessions/"+sessionID+"/chat",
		bytes.NewReader(data))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	resp, err := d.hc.Do(req)
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, resp.Body, nil
}

// getStream 挂上正在执行的会话流（未执行时立刻回一帧 done）。
func (d *Driver) getStream(ctx context.Context, sessionID string) (int, io.ReadCloser, error) {
	base := d.Base()
	if base == "" {
		return 0, nil, fmt.Errorf("主程序地址未就绪")
	}
	req, err := http.NewRequestWithContext(ctx, "GET",
		strings.TrimRight(base, "/")+"/api/sessions/"+sessionID+"/stream", nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := d.hc.Do(req)
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, resp.Body, nil
}

// sseOutcome 一轮流消费的结果。
type sseOutcome struct {
	done        bool   // 见到 done/stopped/error（本轮结束）
	stopped     bool
	streamEnded bool   // 流关闭（可能只是断流，执行还在跑）
	errText     string
}

// consumeSSE 读一条 SSE 流直到结束/断开，收集最后一条 assistant 正文存进
// w.text（ waiter 上动态字段，见 deliver）。
func (d *Driver) consumeSSE(ctx context.Context, body io.Reader, w *waiter) sseOutcome {
	out := sseOutcome{}
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 1<<16), 8<<20)
	var lastText string
	var lastSeq int64
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data:") {
			continue // 注释行（: ping）与空行
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		var ev struct {
			Type    string `json:"type"`
			Message *struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"message"`
			Seq   int64  `json:"seq"`
			Kind  string `json:"kind"`
			Error string `json:"error"`
		}
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			continue
		}
		switch ev.Type {
		case "message":
			// 正常轮次的助手正文（kind=chat）：content 为字符串；工具调用行
			// content 为 null——跳过。多步执行会发多条，取最后一条。
			if ev.Message != nil && ev.Message.Role == "assistant" && ev.Kind == "chat" {
				if s, ok := ev.Message.Content.(string); ok && strings.TrimSpace(s) != "" && ev.Seq > w.baseline {
					lastText = s
					lastSeq = ev.Seq
				}
			}
		case "done":
			out.done = true
			w.text, w.lastSeq = lastText, lastSeq
			return out
		case "stopped":
			out.done, out.stopped = true, true
			w.text, w.lastSeq = lastText, lastSeq
			return out
		case "error":
			out.done, out.errText = true, ev.Error
			return out
		}
	}
	out.streamEnded = true
	w.text, w.lastSeq = lastText, lastSeq
	return out
}

// followLoop 排队路径：循环挂 /stream 跟随执行，直到本轮 done 且无后续
// 排队（或超时/被新 waiter 替换）。
func (d *Driver) followLoop(ctx context.Context, sessionID string, w *waiter) error {
	backoff := time.Second
	for {
		if time.Now().After(w.until) {
			return fmt.Errorf("等待回复超时（2 小时）")
		}
		if !d.isWaiter(sessionID, w) {
			return nil // 被更新的 waiter 接管
		}
		code, body, err := d.getStream(ctx, sessionID)
		if err != nil {
			time.Sleep(backoff)
			if backoff < 10*time.Second {
				backoff *= 2
			}
			continue
		}
		if code != 200 {
			body.Close()
			time.Sleep(backoff)
			continue
		}
		out := d.consumeSSE(ctx, body, w)
		body.Close()
		if out.done {
			// 本轮结束：还有排队（同一 chat 或桌面端插的队）→ 继续跟下一轮。
			if info, err := d.sessionInfo(ctx, sessionID); err == nil && info.pending > 0 {
				continue
			}
			// 流上没拿到正文（挂晚了错过事件/流断续）→ 从会话消息补拉
			// baseline 之后的最后一条 assistant 正文，回复不因错过 SSE 而丢。
			if w.text == "" && !out.stopped && out.errText == "" {
				if text, seq := d.fetchAssistantAfter(ctx, sessionID, w.baseline); text != "" {
					w.text, w.lastSeq = text, seq
					out = sseOutcome{done: true}
				}
			}
			return d.deliver(ctx, sessionID, w, out)
		}
		// 立刻 done 后又断开/或纯断流：可能排队消息还没被拉起，退避重试。
		time.Sleep(backoff)
		if backoff < 5*time.Second {
			backoff *= 2
		}
	}
}

// FollowFrom 恢复入口（worker 重启后按 lastTurn 续上回复监听）：先补拉
// 会话是否已产生回复，再决定继续跟流还是直接回发。
func (d *Driver) FollowFrom(ctx context.Context, platform, chat, sessionID string, baseline int64, send SendFunc) {
	w := &waiter{
		platform: platform, chat: chat, send: send,
		baseline: baseline,
		until:    time.Now().Add(2 * time.Hour),
	}
	d.mu.Lock()
	d.waiters[sessionID] = w
	d.mu.Unlock()
	defer d.state.ClearLastTurn(sessionID)
	// 会话已空闲且 baseline 之后已有 assistant 正文 → 直接补发，不必挂流。
	if info, err := d.sessionInfo(ctx, sessionID); err == nil && !info.running && info.pending == 0 {
		if text, seq := d.fetchAssistantAfter(ctx, sessionID, baseline); text != "" {
			w.text, w.lastSeq = text, seq
			_ = d.deliver(ctx, sessionID, w, sseOutcome{done: true})
			return
		}
		// 没有新正文：注入可能还没生效或被丢弃，挂流等一小段再收尾。
	}
	_ = d.followLoop(ctx, sessionID, w)
}

// fetchAssistantAfter 补拉 baseline 之后的最后一条 assistant 正文（轻量
// messages 接口），返回正文与 seq。
func (d *Driver) fetchAssistantAfter(ctx context.Context, sessionID string, baseline int64) (string, int64) {
	code, data, err := d.api(ctx, "GET",
		"/api/sessions/"+sessionID+"/messages?role=assistant&limit=5", nil)
	if err != nil || code != 200 {
		return "", 0
	}
	var resp struct {
		Messages []struct {
			Seq  int64  `json:"seq"`
			Text string `json:"text"`
		} `json:"messages"`
	}
	if json.Unmarshal(data, &resp) != nil {
		return "", 0
	}
	for i := len(resp.Messages) - 1; i >= 0; i-- {
		m := resp.Messages[i]
		if m.Seq > baseline && strings.TrimSpace(m.Text) != "" {
			return m.Text, m.Seq
		}
	}
	return "", 0
}

// deliver 把收集到的正文回发给 waiter（并在会话侧注销等待）。
func (d *Driver) deliver(ctx context.Context, sessionID string, w *waiter, out sseOutcome) error {
	d.clearWaiter(sessionID, w)
	if w.send == nil {
		return nil
	}
	switch {
	case out.errText != "":
		return w.send(ctx, "执行出错了："+truncateStr(out.errText, 800))
	case w.text == "" && out.stopped:
		return nil // 空转停止：不打扰
	case w.text == "":
		return nil // 本轮没有正文（比如只有工具调用后被停止）：安静
	}
	text := w.text
	if out.stopped {
		text += "\n\n（本轮被停止）"
	}
	return w.send(ctx, text)
}

func (d *Driver) isWaiter(sessionID string, w *waiter) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.waiters[sessionID] == w
}

func (d *Driver) clearWaiter(sessionID string, w *waiter) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.waiters[sessionID] == w {
		delete(d.waiters, sessionID)
	}
}

// WaitingCount 当前等待回复的会话数（状态页展示）。
func (d *Driver) WaitingCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.waiters)
}

func truncateStr(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
