package main

// dingtalk.go —— 钉钉通道：官方 Stream 模式（WebSocket 长连接，免公网），
// 按公开协议自实现（不引 SDK）：先 POST /v1.0/gateway/connections/open 换
// endpoint+ticket（90 秒内一次性），连 WS 后收推送帧；机器人消息回调
// topic=/v1.0/im/bot/messages/get，回发用消息里附带的 sessionWebhook
// （有时效，如实提示）；系统 ping 回 opaque、disconnect 后重连。
//
// 凭据：钉钉开放平台（open-dev.dingtalk.com）创建企业内部应用 →「添加
// 机器人能力」→ 拿 Client ID（AppKey）与 Client Secret（无需配置回调）。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

type dingtalkAdapter struct {
	cfg  *DingtalkConfig
	deps *AdapterDeps
	ctx    context.Context
	cancel context.CancelFunc
	hc     *http.Client

	mu      sync.Mutex
	webhook map[string]dingWebhookCtx // conversationId → sessionWebhook
	state   string
	detail  string
	onState func(state, detail string)
}

type dingWebhookCtx struct {
	URL      string
	ExpireAt time.Time
}

func newDingtalk(cfg *DingtalkConfig, deps *AdapterDeps) Adapter {
	return &dingtalkAdapter{cfg: cfg, deps: deps, hc: &http.Client{Timeout: 20 * time.Second},
		webhook: map[string]dingWebhookCtx{}}
}

func (a *dingtalkAdapter) ID() string { return "dingtalk" }

func (a *dingtalkAdapter) Start(ctx context.Context, onState func(state, detail string)) error {
	if a.cfg.ClientID == "" || a.cfg.ClientSecret == "" {
		return fmt.Errorf("需要 Client ID 与 Client Secret（钉钉开放平台应用凭据）")
	}
	mctx, cancel := context.WithCancel(context.Background())
	a.ctx, a.cancel = mctx, cancel
	a.onState = onState
	go a.loop(mctx)
	return nil
}

func (a *dingtalkAdapter) Stop() {
	if a.cancel != nil {
		a.cancel()
	}
	a.setState("stopped", "")
}

func (a *dingtalkAdapter) setState(state, detail string) {
	a.mu.Lock()
	a.state, a.detail = state, detail
	a.mu.Unlock()
	if a.onState != nil {
		a.onState(state, detail)
	}
}

func (a *dingtalkAdapter) Status() (string, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.state, a.detail
}

// streamFrame Stream 协议推送帧。
type streamFrame struct {
	SpecVersion string `json:"specVersion"`
	Type        string `json:"type"` // SYSTEM|EVENT|CALLBACK
	Headers     struct {
		Topic       string `json:"topic"`
		MessageID   string `json:"messageId"`
		ContentType string `json:"contentType"`
	} `json:"headers"`
	Data string `json:"data"` // JSON 字符串
}

type streamAck struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Headers struct {
		ContentType string `json:"contentType"`
		MessageID   string `json:"messageId"`
	} `json:"headers"`
	Data string `json:"data"`
}

func (a *dingtalkAdapter) loop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		if err := a.runOnce(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			a.setState("connecting", fmt.Sprintf("重连中：%v", err))
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
		}
	}
}

// runOnce 一次完整的连接生命周期：换凭证 → 连 WS → 收发循环。
func (a *dingtalkAdapter) runOnce(ctx context.Context) error {
	body, _ := json.Marshal(map[string]any{
		"clientId":     a.cfg.ClientID,
		"clientSecret": a.cfg.ClientSecret,
		"subscriptions": []map[string]string{
			{"topic": "/v1.0/im/bot/messages/get", "type": "CALLBACK"},
		},
		"ua": "jx-im-bridge/0.1",
	})
	req, err := http.NewRequestWithContext(ctx, "POST",
		"https://api.dingtalk.com/v1.0/gateway/connections/open", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.hc.Do(req)
	if err != nil {
		return fmt.Errorf("换取接入凭证失败：%v", err)
	}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("换取接入凭证失败（HTTP %d）：%s", resp.StatusCode, truncateStr(string(data), 200))
	}
	var open struct {
		Endpoint string `json:"endpoint"`
		Ticket   string `json:"ticket"`
	}
	if err := json.Unmarshal(data, &open); err != nil || open.Endpoint == "" {
		return fmt.Errorf("接入凭证响应异常")
	}

	dialer := websocket.Dialer{HandshakeTimeout: 20 * time.Second}
	conn, _, err := dialer.DialContext(ctx, open.Endpoint+"?ticket="+open.Ticket, nil)
	if err != nil {
		return fmt.Errorf("WebSocket 连接失败：%v", err)
	}
	defer conn.Close()
	a.setState("connected", "Stream 长连接运行中")

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return fmt.Errorf("读取推送失败：%v", err)
		}
		var f streamFrame
		if err := json.Unmarshal(raw, &f); err != nil {
			continue
		}
		ack := streamAck{Code: 200, Message: "OK"}
		ack.Headers.ContentType = "application/json"
		ack.Headers.MessageID = f.Headers.MessageID
		switch {
		case f.Type == "SYSTEM" && f.Headers.Topic == "ping":
			var d struct {
				Opaque string `json:"opaque"`
			}
			_ = json.Unmarshal([]byte(f.Data), &d)
			ack.Data = fmt.Sprintf(`{"opaque":%q}`, d.Opaque)
		case f.Type == "SYSTEM" && f.Headers.Topic == "disconnect":
			_ = conn.Close()
			return fmt.Errorf("服务端要求断开（负载均衡），重连")
		case f.Type == "CALLBACK" && f.Headers.Topic == "/v1.0/im/bot/messages/get":
			ack.Data = `{"response":null}`
			a.onBotMessage(f.Data)
		default:
			ack.Data = `{"response":null}`
		}
		if b, err := json.Marshal(ack); err == nil {
			if err := conn.WriteMessage(websocket.TextMessage, b); err != nil {
				return fmt.Errorf("回 ACK 失败：%v", err)
			}
		}
	}
}

type dingBotMessage struct {
	ConversationID   string `json:"conversationId"`
	ConversationType string `json:"conversationType"` // 1=单聊 2=群聊
	SenderNick       string `json:"senderNick"`
	SenderStaffID    string `json:"senderStaffId"`
	SenderID         string `json:"senderId"`
	MsgID            string `json:"msgId"`
	SessionWebhook   string `json:"sessionWebhook"`
	SessionWebhookExpiredTime int64  `json:"sessionWebhookExpiredTime"`
	Text struct {
		Content string `json:"content"`
	} `json:"text"`
	MsgType string `json:"msgtype"`
	IsAdmin bool   `json:"isAdmin"`
}

func (a *dingtalkAdapter) onBotMessage(data string) {
	defer func() {
		if r := recover(); r != nil {
			a.deps.Log.Add("err", "[dingtalk] 消息处理异常: %v", r)
		}
	}()
	var m dingBotMessage
	if err := json.Unmarshal([]byte(data), &m); err != nil {
		return
	}
	if m.ConversationID == "" {
		return
	}
	// 记录回发 webhook（时效内有效）。
	if m.SessionWebhook != "" {
		exp := time.Now().Add(10 * time.Minute)
		if m.SessionWebhookExpiredTime > 0 {
			exp = time.UnixMilli(m.SessionWebhookExpiredTime)
		}
		a.mu.Lock()
		a.webhook[m.ConversationID] = dingWebhookCtx{URL: m.SessionWebhook, ExpireAt: exp}
		a.mu.Unlock()
	}
	if m.MsgType != "text" || strings.TrimSpace(m.Text.Content) == "" {
		return
	}
	chatType := "p2p"
	if m.ConversationType == "2" {
		chatType = "group"
	}
	userID := m.SenderStaffID
	if userID == "" {
		userID = m.SenderID
	}
	a.deps.OnMsg(InboundMsg{
		Platform: "dingtalk", ChatID: m.ConversationID, ChatType: chatType,
		UserID: userID, UserName: m.SenderNick,
		Text: strings.TrimSpace(m.Text.Content), MsgID: m.MsgID,
	})
}

// SendText 用 sessionWebhook 回发（钉钉给的临时回调口，有时效；过期如实提示）。
func (a *dingtalkAdapter) SendText(ctx context.Context, chatID, text string) error {
	a.mu.Lock()
	wh, ok := a.webhook[chatID]
	a.mu.Unlock()
	if !ok {
		return fmt.Errorf("没有可用的钉钉回复通道（请先给机器人发一条消息）")
	}
	if time.Now().After(wh.ExpireAt) {
		return fmt.Errorf("钉钉回复通道已过期，请重新发一条消息")
	}
	for _, seg := range SplitText(text, 3500) {
		body, _ := json.Marshal(map[string]any{
			"msgtype": "text",
			"text":    map[string]any{"content": seg},
		})
		req, err := http.NewRequestWithContext(ctx, "POST", wh.URL, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := a.hc.Do(req)
		if err != nil {
			return fmt.Errorf("钉钉发送失败：%v", err)
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		var r struct {
			ErrCode int    `json:"errcode"`
			ErrMsg  string `json:"errmsg"`
		}
		_ = json.Unmarshal(data, &r)
		if r.ErrCode != 0 {
			return fmt.Errorf("钉钉发送失败（%d）：%s", r.ErrCode, r.ErrMsg)
		}
	}
	return nil
}
