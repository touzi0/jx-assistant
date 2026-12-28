package main

// wechat.go —— 微信通道：官方 iLink Bot API（ClawBot）。扫码绑定个人微信
// → bot_token 长轮询收消息（35s hold）→ sendmessage 回发（必须带收到消息
// 的 context_token）。全程走腾讯官方服务器、免公网。
//
// 平台限制（如实提示）：context_token 关联对话窗口——回复必须带最近一条
// 收到消息的 token；窗口过后主动发消息会被平台拒绝，此时提示用户「先发
// 一条消息激活会话」。长轮询游标（get_updates_buf）必须持久化，丢了会
// 重收一段旧消息。

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	qrcode "github.com/skip2/go-qrcode"
)

const ilinkBase = "https://ilinkai.weixin.qq.com"

// ---------- iLink HTTP 客户端 ----------

func ilinkHeaders(token string) http.Header {
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set("AuthorizationType", "ilink_bot_token")
	// X-WECHAT-UIN：随机 uint32 十进制串再 base64（防重放设计，每次都变）。
	var n uint32
	if v, err := rand.Int(rand.Reader, big.NewInt(0xFFFFFFFF)); err == nil {
		n = uint32(v.Uint64())
	} else {
		n = uint32(time.Now().UnixNano())
	}
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], n)
	h.Set("X-WECHAT-UIN", base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("%d", n))))
	if token != "" {
		h.Set("Authorization", "Bearer "+token)
	}
	return h
}

func ilinkCall(ctx context.Context, hc *http.Client, token, method, path string, query url.Values, body any) (int, []byte, error) {
	u := ilinkBase + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var rd io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header = ilinkHeaders(token)
	resp, err := hc.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	return resp.StatusCode, data, err
}

// ---------- 扫码绑定流程（设置页驱动） ----------

type wechatBindSession struct {
	mu     sync.Mutex
	state  string // pendingScan | scanned | confirmed | error | cancelled
	QRCode string // 二维码内容（qrcode 字段，轮询凭据）
	QRImg  string // 平台给的二维码页面 URL（liteapp.weixin.qq.com/q/...）
	QRPNG  string // 由二维码页面 URL 生成的 PNG（base64）——设置页直接显示
	Token  string // 绑定成功后的 bot_token
	BotID  string // 平台返回的 bot 标识（若有）
	IlinkUserID string // 扫码授权的微信用户 id（探活 getconfig 用）
	Err    string
	stop   chan struct{}
	done   bool
}

// StartWechatBind 发起一次扫码绑定：拿二维码并轮询扫码状态（确认后回
// bot_token）。返回的会话供设置页轮询展示。
func StartWechatBind(deps *AdapterDeps) *wechatBindSession {
	s := &wechatBindSession{state: "pendingScan", stop: make(chan struct{})}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		hc := &http.Client{Timeout: 30 * time.Second}
		code, data, err := ilinkCall(ctx, hc, "", "GET", "/ilink/bot/get_bot_qrcode",
			url.Values{"bot_type": {"3"}}, nil)
		if err != nil || code != 200 {
			s.fail(fmt.Errorf("获取二维码失败（HTTP %d）: %v", code, err))
			return
		}
		var qr struct {
			Ret  int    `json:"ret"`
			Msg  string `json:"msg"`
			QR   string `json:"qrcode"`
			Img  string `json:"qrcode_img_content"`
		}
		if err := json.Unmarshal(data, &qr); err != nil || qr.QR == "" {
			s.fail(fmt.Errorf("二维码响应异常: %s", truncateStr(string(data), 200)))
			return
		}
		s.mu.Lock()
		s.QRCode, s.QRImg = qr.QR, qr.Img
		s.mu.Unlock()
		// 把二维码页面 URL 生成 PNG 内嵌给设置页：电脑上直接扫、手机远程
		// 截图后用微信「扫一扫·从相册选取」都行——不依赖跳转外部页面。
		if qr.Img != "" {
			if png, err := qrcode.Encode(qr.Img, qrcode.Medium, 420); err == nil {
				s.mu.Lock()
				s.QRPNG = base64.StdEncoding.EncodeToString(png)
				s.mu.Unlock()
			}
		}
		deps.Log.Add("conn", "[wechat] 绑定二维码已就绪，等待扫码")

		// 轮询扫码状态。
		for {
			select {
			case <-s.stop:
				return
			case <-ctx.Done():
				s.fail(fmt.Errorf("等待扫码超时（5 分钟）"))
				return
			default:
			}
			pollCtx, pcancel := context.WithTimeout(ctx, 20*time.Second)
			code, data, err := ilinkCall(pollCtx, hc, "", "GET", "/ilink/bot/get_qrcode_status",
				url.Values{"qrcode": {qr.QR}}, nil)
			pcancel()
			if err != nil || code != 200 {
				time.Sleep(2 * time.Second)
				continue
			}
			var st struct {
				Status   string `json:"status"`
				BotToken string `json:"bot_token"`
				IlinkUserID string `json:"ilink_user_id"`
				ErrMsg   string `json:"errmsg"`
			}
			if json.Unmarshal(data, &st) != nil {
				time.Sleep(2 * time.Second)
				continue
			}
			switch st.Status {
			case "scanned":
				s.mu.Lock()
				if s.state == "pendingScan" {
					s.state = "scanned"
				}
				s.mu.Unlock()
				time.Sleep(1 * time.Second)
			case "confirmed":
				if st.BotToken == "" {
					s.fail(fmt.Errorf("平台确认但未返回 bot_token"))
					return
				}
				s.mu.Lock()
				s.state, s.Token, s.IlinkUserID, s.done = "confirmed", st.BotToken, st.IlinkUserID, true
				s.mu.Unlock()
				deps.Log.Add("conn", "[wechat] 扫码绑定成功")
				return
			case "expired", "cancelled":
				s.fail(fmt.Errorf("二维码已失效（%s），请重新发起绑定", st.Status))
				return
			default:
				if st.ErrMsg != "" {
					s.fail(fmt.Errorf("绑定失败：%s", st.ErrMsg))
					return
				}
				time.Sleep(2 * time.Second)
			}
		}
	}()
	return s
}

func (s *wechatBindSession) fail(err error) {
	s.mu.Lock()
	s.state, s.Err, s.done = "error", err.Error(), true
	s.mu.Unlock()
}

func (s *wechatBindSession) Snapshot() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return map[string]any{
		"state": s.state, "qrcode": s.QRCode, "qrImg": s.QRImg, "qrPNG": s.QRPNG,
		"token": s.Token, "botID": s.BotID, "ilinkUserID": s.IlinkUserID, "err": s.Err, "done": s.done,
	}
}

func (s *wechatBindSession) Cancel() {
	select {
	case <-s.stop:
	default:
		close(s.stop)
	}
	s.mu.Lock()
	if !s.done {
		s.state, s.done = "cancelled", true
	}
	s.mu.Unlock()
}

// ---------- 长轮询适配器 ----------

type ilinkMessage struct {
	FromUserID    string `json:"from_user_id"`
	ToUserID      string `json:"to_user_id"`
	GroupID       string `json:"group_id"` // 群聊（能力边界待平台开放，预留）
	MessageType   int    `json:"message_type"` // 1=用户发；2=bot 发
	MessageState  int    `json:"message_state"`
	ContextToken  string `json:"context_token"`
	ItemList []struct {
		Type     int `json:"type"`
		TextItem struct {
			Text string `json:"text"`
		} `json:"text_item"`
	} `json:"item_list"`
}

type wechatAdapter struct {
	cfg  *WechatConfig
	deps *AdapterDeps
	ctx    context.Context
	cancel context.CancelFunc
	hc     *http.Client

	mu      sync.Mutex
	tokens  map[string]wechatReplyCtx // userID → 最近 context_token
	state   string
	detail  string
	onState func(state, detail string)
}

type wechatReplyCtx struct {
	Token string
	At    time.Time
}

func newWechat(cfg *WechatConfig, deps *AdapterDeps) Adapter {
	return &wechatAdapter{cfg: cfg, deps: deps, tokens: map[string]wechatReplyCtx{},
		hc: &http.Client{}}
}

func (a *wechatAdapter) ID() string { return "wechat" }

// Start 启动：先轻量探活（getconfig 秒回）把「已连接」立刻亮起来——不等
// 首轮 35 秒长轮询（没消息时服务器会 hold 满，用户会盯着「连接中」半分钟
// 以为卡死）；探活失败不阻断，长轮询照常兜底。
func (a *wechatAdapter) Start(ctx context.Context, onState func(state, detail string)) error {
	if a.cfg.BotToken == "" {
		return fmt.Errorf("尚未扫码绑定（先在设置页完成微信扫码绑定）")
	}
	mctx, cancel := context.WithCancel(context.Background())
	a.ctx, a.cancel = mctx, cancel
	a.onState = onState
	a.setState("connecting", "")
	go a.probeThenLoop(mctx)
	return nil
}

// probeThenLoop 探活后进长轮询主循环。
func (a *wechatAdapter) probeThenLoop(ctx context.Context) {
	if uid := a.cfg.IlinkUserID; uid != "" {
		pctx, pcancel := context.WithTimeout(ctx, 8*time.Second)
		code, data, err := ilinkCall(pctx, a.hc, a.cfg.BotToken, "POST", "/ilink/bot/getconfig", nil,
			map[string]any{
				"ilink_user_id": uid,
				"base_info":     map[string]any{"channel_version": "1.0.2"},
			})
		pcancel()
		if err == nil && code == 200 {
			var r struct {
				Ret int `json:"ret"`
			}
			if json.Unmarshal(data, &r) == nil && r.Ret == 0 {
				a.setState("connected", "通道就绪（长轮询已启动）")
			}
		}
	}
	a.loop(ctx)
}

func (a *wechatAdapter) Stop() {
	if a.cancel != nil {
		a.cancel()
	}
	a.setState("stopped", "")
}

func (a *wechatAdapter) setState(state, detail string) {
	a.mu.Lock()
	a.state, a.detail = state, detail
	a.mu.Unlock()
	if a.onState != nil {
		a.onState(state, detail)
	}
}

func (a *wechatAdapter) Status() (string, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.state, a.detail
}

// loop 长轮询主循环：getupdates（服务器 hold ~35s）→ 处理消息 → 继续。
// 游标（get_updates_buf）持久化到 runtime.json——worker 重启不重收。
func (a *wechatAdapter) loop(ctx context.Context) {
	cursor := a.deps.State.Runtime.WechatCursor
	backoff := time.Second
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		pollCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		code, data, err := ilinkCall(pollCtx, a.hc, a.cfg.BotToken, "POST", "/ilink/bot/getupdates", nil,
			map[string]any{
				"get_updates_buf": cursor,
				"base_info":       map[string]any{"channel_version": "1.0.2"},
			})
		cancel()
		if err != nil || code != 200 {
			// 网络错/token 失效：退避重试；token 失效时明确报告。
			if code == 401 || code == 403 {
				a.setState("error", "bot_token 已失效（可能重新扫码绑定过），请重新绑定")
				return
			}
			a.setState("connecting", fmt.Sprintf("长轮询断开重试中：%v", err))
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			if backoff < 30*time.Second {
				backoff *= 2
			}
			continue
		}
		backoff = time.Second
		var resp struct {
			Ret           int            `json:"ret"`
			Msgs          []ilinkMessage `json:"msgs"`
			GetUpdatesBuf string         `json:"get_updates_buf"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			a.setState("connecting", fmt.Sprintf("响应解析异常重试：%v", err))
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
			}
			continue
		}
		if resp.Ret != 0 {
			a.setState("error", fmt.Sprintf("getupdates 返回 ret=%d：%s", resp.Ret, truncateStr(string(data), 200)))
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
			continue
		}
		if resp.GetUpdatesBuf != "" && resp.GetUpdatesBuf != cursor {
			cursor = resp.GetUpdatesBuf
			a.deps.State.mu.Lock()
			a.deps.State.Runtime.WechatCursor = cursor
			a.deps.State.write("runtime.json", a.deps.State.Runtime)
			a.deps.State.mu.Unlock()
		}
		a.setState("connected", fmt.Sprintf("长轮询正常（最近活动 %s）", time.Now().Format("15:04:05")))
		for _, m := range resp.Msgs {
			a.dispatch(m)
		}
	}
}

func (a *wechatAdapter) dispatch(m ilinkMessage) {
	// 回填 IlinkUserID（旧版本绑定没存）：from_user_id 即扫码授权用户 id，
	// 有了它下次启动就能用 getconfig 秒级探活亮「已连接」（不等 35s 长轮询）。
	if a.cfg.IlinkUserID == "" && m.FromUserID != "" && strings.HasSuffix(m.FromUserID, "@im.wechat") {
		a.cfg.IlinkUserID = m.FromUserID
		a.deps.State.mu.Lock()
		a.deps.State.Config.Platforms.Wechat.IlinkUserID = m.FromUserID
		a.deps.State.SaveConfig()
		a.deps.State.mu.Unlock()
		a.deps.Log.Add("conn", "[wechat] 已记录授权用户 id（下次启动秒级亮已连接）")
	}
	defer func() {
		if r := recover(); r != nil {
			a.deps.Log.Add("err", "[wechat] 消息处理异常: %v", r)
		}
	}()
	// 只处理用户消息（message_type=1）；bot 自己发的（2）回声直接忽略。
	if m.MessageType != 1 {
		return
	}
	// 文本在 item_list 里取第一段文本项；非文本项（图片/语音/文件/视频）
	// 统计类型——当前桥不转发媒体，明确提示而不是静默丢。
	var sb strings.Builder
	mediaKinds := map[int]string{2: "图片", 3: "语音", 4: "文件", 5: "视频"}
	var mediaSeen []string
	for _, it := range m.ItemList {
		if it.Type == 1 && it.TextItem.Text != "" {
			if sb.Len() > 0 {
				sb.WriteString("\n")
			}
			sb.WriteString(it.TextItem.Text)
		}
		if k, ok := mediaKinds[it.Type]; ok {
			mediaSeen = append(mediaSeen, k)
			// 原始结构落日志：拿到真实字段后可评估 CDN 下载/解密支持。
			if raw, err := json.Marshal(it); err == nil {
				a.deps.Log.Add("media", "[wechat] 收到%s消息（暂不支持转发）：%s", k, truncateStr(string(raw), 400))
			}
		}
	}
	text := strings.TrimSpace(sb.String())
	// 记录回复上下文（context_token 与窗口时间）——即使非文本消息也记。
	if m.ContextToken != "" {
		a.mu.Lock()
		a.tokens[m.FromUserID] = wechatReplyCtx{Token: m.ContextToken, At: time.Now()}
		a.mu.Unlock()
	}
	chatID := m.FromUserID
	chatType := "p2p"
	if m.GroupID != "" {
		chatID = m.GroupID
		chatType = "group"
	}
	if text == "" {
		if len(mediaSeen) > 0 {
			// 纯媒体消息：立即明确告知不支持（趁回复窗口新鲜必达）。
			tip := fmt.Sprintf("📷 收到%s消息：当前桥暂不支持转发媒体内容，请改发文字～（已记录原始报文，后续版本支持）", strings.Join(dedup(mediaSeen), "、"))
			if err := a.SendText(a.ctx, chatID, tip); err != nil {
				a.deps.Log.Add("err", "[wechat] 媒体提示发送失败：%v", err)
			}
			return
		}
		return
	}
	if len(mediaSeen) > 0 {
		// 文本+媒体混合：文本照进主对话，媒体以占位标注让模型知情。
		text += fmt.Sprintf("\n（用户还随消息发来%s，桥暂不支持转发媒体，请提示用户改用文字描述）", strings.Join(dedup(mediaSeen), "、"))
	}
	msgID := m.ContextToken // 平台没给独立 msg_id，用 context_token 做去重键
	a.deps.OnMsg(InboundMsg{
		Platform: "wechat", ChatID: chatID, ChatType: chatType,
		UserID: m.FromUserID, Text: text, MsgID: "wx:" + msgID,
	})
}

func dedup(ss []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range ss {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// SendText 用最近的 context_token 回发。平台规则：token 关联对话窗口，
// 失效后主动消息会被拒——如实提示用户重新发一条消息激活窗口。
// body 三要素（协议规范 §3.2/§6.1/§6.6）：client_id 全局唯一（幂等锚点，
// 缺失会被服务端静默丢弃——HTTP 200 但消息不投递）、base_info 必带、
// from_user_id 空串占位。每个分片独立 client_id。
func (a *wechatAdapter) SendText(ctx context.Context, chatID, text string) error {
	a.mu.Lock()
	rc, ok := a.tokens[chatID]
	a.mu.Unlock()
	if !ok {
		return fmt.Errorf("微信会话窗口未建立（请先给机器人发一条消息）")
	}
	if time.Since(rc.At) > 24*time.Hour {
		return fmt.Errorf("微信回复窗口已超过 24 小时，请先发一条消息激活会话")
	}
	for _, seg := range SplitText(text, 1800) {
		body := map[string]any{
			"msg": map[string]any{
				"from_user_id":   "",
				"to_user_id":     chatID,
				"client_id":      newWechatClientID(),
				"message_type":   2,
				"message_state":  2,
				"context_token":  rc.Token,
				"item_list":      []any{map[string]any{"type": 1, "text_item": map[string]any{"text": seg}}},
			},
			"base_info": map[string]any{"channel_version": "1.0.2"},
		}
		code, data, err := ilinkCall(ctx, a.hc, a.cfg.BotToken, "POST", "/ilink/bot/sendmessage", nil, body)
		if err != nil {
			return fmt.Errorf("微信发送失败：%v", err)
		}
		if code != 200 {
			return fmt.Errorf("微信发送失败（HTTP %d）：%s", code, truncateStr(string(data), 200))
		}
		var r struct {
			Ret    int    `json:"ret"`
			Errcode int   `json:"errcode"`
			Errmsg string `json:"errmsg"`
		}
		_ = json.Unmarshal(data, &r)
		if r.Ret != 0 || r.Errcode != 0 {
			return fmt.Errorf("微信发送被平台拒绝（ret=%d errcode=%d %s）——可能回复窗口已失效，请先发一条消息", r.Ret, r.Errcode, firstNonEmpty(r.Errmsg, "prepare failed"))
		}
	}
	return nil
}

// newWechatClientID 每条出站消息的唯一 id（协议 §6.6：前缀+时间戳+随机）。
func newWechatClientID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("im-bridge:%d-%x", time.Now().UnixMilli(), b)
}

// LastChat 最近活跃的对话（自验送达用）：tokens 里 At 最新的 chatID。
func (a *wechatAdapter) LastChat() (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	best, bestAt := "", time.Time{}
	for id, rc := range a.tokens {
		if rc.At.After(bestAt) {
			best, bestAt = id, rc.At
		}
	}
	return best, best != ""
}
