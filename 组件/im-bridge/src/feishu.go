package main

// feishu.go —— 飞书通道：官方开放平台自建应用，WebSocket 长连接收事件
// （免公网 IP，出站连公网即可），回复走官方 Reply API（对收到的消息
// message_id 直接回复，私聊群聊通吃、无 24h 窗口限制）。
//
// 凭据：开放平台创建企业自建应用 → 开「机器人」能力 → 事件订阅选
// 「使用长连接接收事件」→ 订阅事件「接收消息 im.message.receive_v1」→
// 发布版本。权限：im:message（收发）、im:message.p2p_msg（私聊，需把
// 使用者加进应用可用范围）、群聊需把机器人拉进群。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkevent "github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
)

type feishuAdapter struct {
	cfg  *FeishuConfig
	deps *AdapterDeps
	ctx    context.Context
	cancel context.CancelFunc
	lcli   *lark.Client // 发消息 API 客户端（tenant_access_token 由 SDK 管理）

	mu      sync.Mutex
	replies map[string]string // chatID → 最近收到的 message_id（回复锚点）
	replyAt map[string]time.Time
	state   string
	detail  string
	onState func(state, detail string)
}

func newFeishu(cfg *FeishuConfig, deps *AdapterDeps) Adapter {
	return &feishuAdapter{
		cfg: cfg, deps: deps,
		replies: map[string]string{}, replyAt: map[string]time.Time{},
	}
}

func (a *feishuAdapter) ID() string { return "feishu" }

func (a *feishuAdapter) Start(ctx context.Context, onState func(state, detail string)) error {
	if a.cfg.AppID == "" || a.cfg.AppSecret == "" {
		return fmt.Errorf("需要 App ID 与 App Secret（开放平台自建应用凭据）")
	}
	mctx, cancel := context.WithCancel(context.Background())
	a.ctx, a.cancel = mctx, cancel
	a.onState = onState
	a.lcli = lark.NewClient(a.cfg.AppID, a.cfg.AppSecret)

	dispatcher := larkevent.NewEventDispatcher("", "").
		OnP2MessageReceiveV1(func(_ context.Context, e *larkim.P2MessageReceiveV1) error {
			a.handleEvent(e)
			return nil
		})
	cli := larkws.NewClient(a.cfg.AppID, a.cfg.AppSecret,
		larkws.WithEventHandler(dispatcher),
		larkws.WithLogLevel(larkcore.LogLevelError),
	)
	go func() {
		a.setState("connecting", "")
		err := cli.Start(mctx) // 阻塞至退出；断线自动重连由 SDK 负责
		if mctx.Err() != nil {
			a.setState("stopped", "")
			return
		}
		a.setState("error", fmt.Sprintf("长连接退出：%v", err))
	}()
	go func() { // 起跑观察窗：无报错即视为已连上（真伪由事件到位验证）
		time.Sleep(6 * time.Second)
		a.mu.Lock()
		st := a.state
		a.mu.Unlock()
		if st == "connecting" {
			a.setState("connected", "长连接运行中")
		}
	}()
	return nil
}

func (a *feishuAdapter) Stop() {
	if a.cancel != nil {
		a.cancel()
	}
	a.setState("stopped", "")
}

func (a *feishuAdapter) setState(state, detail string) {
	a.mu.Lock()
	a.state, a.detail = state, detail
	a.mu.Unlock()
	if a.onState != nil {
		a.onState(state, detail)
	}
}

func (a *feishuAdapter) Status() (string, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.state, a.detail
}

func (a *feishuAdapter) handleEvent(e *larkim.P2MessageReceiveV1) {
	defer func() {
		if r := recover(); r != nil {
			a.deps.Log.Add("err", "[feishu] 事件处理异常: %v", r)
		}
	}()
	if e.Event == nil || e.Event.Message == nil || e.Event.Sender == nil {
		return
	}
	msg := e.Event.Message
	// 回声防护：bot 自己发的消息（sender_type=bot）不进链路。
	if e.Event.Sender.SenderType != nil && *e.Event.Sender.SenderType == "bot" {
		return
	}
	msgID := deref(msg.MessageId)
	if msgID == "" {
		return
	}
	chatType := "p2p"
	if deref(msg.ChatType) == "group" {
		chatType = "group"
	}
	userID := ""
	if e.Event.Sender.SenderId != nil {
		userID = deref(e.Event.Sender.SenderId.OpenId)
	}
	chatID := userID
	if chatType == "group" {
		chatID = deref(msg.ChatId)
	}
	if userID == "" || chatID == "" {
		return
	}
	a.mu.Lock()
	a.replies[chatID] = msgID
	a.replyAt[chatID] = time.Now()
	a.mu.Unlock()

	if deref(msg.MessageType) != "text" {
		_ = a.replyText(a.ctx, msgID, "目前只支持文字消息哦（图片/文件先不处理）")
		return
	}
	// content 是 JSON 字符串：{"text":"..."}（群聊里被 @ 的文本不带 @ 段）
	text := ""
	if msg.Content != nil {
		var c struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal([]byte(*msg.Content), &c); err == nil {
			text = c.Text
		}
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	a.deps.OnMsg(InboundMsg{
		Platform: "feishu", ChatID: chatID, ChatType: chatType,
		UserID: userID, Text: text, MsgID: msgID,
	})
}

func (a *feishuAdapter) replyText(ctx context.Context, msgID, text string) error {
	for _, seg := range SplitText(text, 3800) {
		content, _ := json.Marshal(map[string]any{"text": seg})
		resp, err := a.lcli.Im.Message.Reply(ctx, larkim.NewReplyMessageReqBuilder().
			MessageId(msgID).
			Body(larkim.NewReplyMessageReqBodyBuilder().
				MsgType("text").Content(string(content)).Build()).
			Build())
		if err != nil {
			return fmt.Errorf("飞书回复失败：%v", err)
		}
		if !resp.Success() {
			return fmt.Errorf("飞书回复失败（%d）：%s", resp.Code, resp.Msg)
		}
	}
	return nil
}

// SendText 向 chat 回发：Reply 最近的用户消息（回复成串、无窗口限制）。
// 锚点太旧（>24h）时如实提示。
func (a *feishuAdapter) SendText(ctx context.Context, chatID, text string) error {
	a.mu.Lock()
	msgID, has := a.replies[chatID]
	at := a.replyAt[chatID]
	a.mu.Unlock()
	if !has {
		return fmt.Errorf("没有可回复的飞书消息（请先给机器人发一条消息）")
	}
	if time.Since(at) > 24*time.Hour {
		return fmt.Errorf("回复锚点已过期（超过 24 小时），请重新发一条消息")
	}
	return a.replyText(ctx, msgID, text)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
