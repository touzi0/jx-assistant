package main

// qqbot.go —— QQ 官方机器人通道（q.qq.com 开放平台）：botgo SDK WebSocket
// 长连接收事件（免公网），群聊需 @ 机器人、单聊（C2C）直接收。
//
// 平台限制（如实提示）：群/C2C 以**被动回复**为主——回复必须带收到消息的
// msg_id，且同一 msg_id 有回复条数与时间窗限制；窗口过后无法主动推送，
// 提示用户「回复窗口已过期，请重新发一条消息」。openid 体系：用户在平台
// 侧只有 openid（非 QQ 号），白名单以 openid 记（首条消息引导用 /whoami 查）。

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/tencent-connect/botgo"
	"github.com/tencent-connect/botgo/dto"
	"github.com/tencent-connect/botgo/event"
	"github.com/tencent-connect/botgo/openapi"
	"github.com/tencent-connect/botgo/token"
)

type qqAdapter struct {
	cfg  *QQConfig
	deps *AdapterDeps
	api  openapi.OpenAPI

	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	reply   map[string]qqReplyCtx // chatID → 回复锚点（openid 或 group_openid）
	state   string
	detail  string
	onState func(state, detail string)
}

type qqReplyCtx struct {
	MsgID string
	Seq   int
	At    time.Time
}

func newQQ(cfg *QQConfig, deps *AdapterDeps) Adapter {
	return &qqAdapter{cfg: cfg, deps: deps, reply: map[string]qqReplyCtx{}}
}

func (a *qqAdapter) ID() string { return "qq" }

func (a *qqAdapter) Start(ctx context.Context, onState func(state, detail string)) error {
	if a.cfg.AppID == "" || a.cfg.AppSecret == "" {
		return fmt.Errorf("需要 App ID 与 App Secret（q.qq.com 机器人凭据）")
	}
	mctx, cancel := context.WithCancel(context.Background())
	a.ctx, a.cancel = mctx, cancel
	a.onState = onState

	// handler 是 SDK 的全局单例表：启动前注册（重复 Start 会覆盖，无碍）。
	event.DefaultHandlers.GroupATMessage = func(_ *dto.WSPayload, data *dto.WSGroupATMessageData) error {
		a.onGroupMessage(data)
		return nil
	}
	event.DefaultHandlers.C2CMessage = func(_ *dto.WSPayload, data *dto.WSC2CMessageData) error {
		a.onC2CMessage(data)
		return nil
	}

	ts := token.NewQQBotTokenSource(&token.QQBotCredentials{AppID: a.cfg.AppID, AppSecret: a.cfg.AppSecret})
	var api openapi.OpenAPI
	if a.cfg.Sandbox {
		api = botgo.NewSandboxOpenAPI(a.cfg.AppID, ts).WithTimeout(15 * time.Second)
	} else {
		api = botgo.NewOpenAPI(a.cfg.AppID, ts).WithTimeout(15 * time.Second)
	}
	a.api = api

	go func() {
		a.setState("connecting", "")
		ws, err := api.WS(mctx, map[string]string{}, "")
		if err != nil {
			a.setState("error", fmt.Sprintf("获取接入点失败：%v", err))
			return
		}
		intent := dto.IntentGroupMessages | dto.IntentGuildAtMessage | dto.IntentDirectMessages
		a.setState("connected", fmt.Sprintf("WS 接入（%d 分片）", ws.Shards))
		if err := botgo.NewSessionManager().Start(ws, ts, &intent); err != nil {
			if mctx.Err() == nil {
				a.setState("error", fmt.Sprintf("会话启动失败：%v", err))
			} else {
				a.setState("stopped", "")
			}
			return
		}
		a.setState("stopped", "连接结束")
	}()
	return nil
}

func (a *qqAdapter) Stop() {
	if a.cancel != nil {
		a.cancel()
	}
	a.setState("stopped", "")
}

func (a *qqAdapter) setState(state, detail string) {
	a.mu.Lock()
	a.state, a.detail = state, detail
	a.mu.Unlock()
	if a.onState != nil {
		a.onState(state, detail)
	}
}

func (a *qqAdapter) Status() (string, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.state, a.detail
}

func (a *qqAdapter) onGroupMessage(data *dto.WSGroupATMessageData) {
	defer func() {
		if r := recover(); r != nil {
			a.deps.Log.Add("err", "[qq] 群消息处理异常: %v", r)
		}
	}()
	if data == nil || data.GroupID == "" {
		return
	}
	userID := ""
	if data.Author != nil {
		userID = data.Author.ID
	}
	a.note(data.GroupID, data.ID)
	a.deps.OnMsg(InboundMsg{
		Platform: "qq", ChatID: data.GroupID, ChatType: "group",
		UserID: userID, Text: strings.TrimSpace(data.Content), MsgID: data.ID,
	})
}

func (a *qqAdapter) onC2CMessage(data *dto.WSC2CMessageData) {
	defer func() {
		if r := recover(); r != nil {
			a.deps.Log.Add("err", "[qq] C2C 消息处理异常: %v", r)
		}
	}()
	if data == nil || data.Author == nil || data.Author.ID == "" {
		return
	}
	a.note(data.Author.ID, data.ID)
	a.deps.OnMsg(InboundMsg{
		Platform: "qq", ChatID: data.Author.ID, ChatType: "p2p",
		UserID: data.Author.ID, Text: strings.TrimSpace(data.Content), MsgID: data.ID,
	})
}

func (a *qqAdapter) note(chatID, msgID string) {
	a.mu.Lock()
	a.reply[chatID] = qqReplyCtx{MsgID: msgID, At: time.Now()}
	a.mu.Unlock()
}

// SendText 被动回复：带 msg_id（窗口内有效，同一 msg_id 回复条数递增 msg_seq）。
func (a *qqAdapter) SendText(ctx context.Context, chatID, text string) error {
	a.mu.Lock()
	rc, ok := a.reply[chatID]
	a.mu.Unlock()
	if !ok {
		return fmt.Errorf("没有可回复的 QQ 消息（请先给机器人发消息）")
	}
	if time.Since(rc.At) > 5*time.Minute {
		return fmt.Errorf("QQ 回复窗口已过期（约 5 分钟），请重新发一条消息")
	}
	for _, seg := range SplitText(text, 1800) {
		rc.Seq++
		a.mu.Lock()
		a.reply[chatID] = rc
		a.mu.Unlock()
		msg := &dto.MessageToCreate{
			Content: seg,
			MsgType: dto.TextMsg,
			MsgID:   rc.MsgID,
			MsgSeq:  uint32(rc.Seq),
		}
		var err error
		if strings.HasPrefix(chatID, "g_") || isGroupOpenID(chatID) {
			_, err = a.api.PostGroupMessage(ctx, chatID, msg)
		} else {
			_, err = a.api.PostC2CMessage(ctx, chatID, msg)
		}
		if err != nil {
			return fmt.Errorf("QQ 回复失败：%v（可能超出被动回复窗口，请重新发一条消息）", err)
		}
	}
	return nil
}

// isGroupOpenID 群 openid 形如 "xxxxx_group_openid"（平台后缀约定），
// C2C 的 openid 形如 "xxxxx_openid"。按后缀区分两种回复接口。
func isGroupOpenID(id string) bool {
	return strings.HasSuffix(id, "_group_openid")
}
