package main

// im-bridge —— 「连接其他聊天软件」内置组件的后端 worker（帧协议）。
//
// 职责：五平台（飞书/微信 iLink/QQ 官方/企业微信/钉钉）收消息 → 安全
// 护栏（白名单+配对码+回声防护+限流）→ 经主程序会话 HTTP API 注入长期
// 助理主对话 → 回复正文自动回发来源 IM。
//
// 帧协议（组件桥）：stdin 逐行收
//   {"type":"req","id":..,"body":{..}}          端点调用（统一 rpc 端点）
//   {"type":"event","id":..,"event":..,"data"}  钩子事件（run.end：拉起保活用，忽略）
//   {"type":"hostres","id":..}                  反向调用应答（本 worker 直连
//                                               HTTP，host 帧仅作探活兜底）
// stdout 逐行发 {"type":"res","id":..,"body":{..}}。
//
// 常驻保活：订阅 run.end 让主程序每轮执行后拉起本 worker；前端设置页
// 每次调用 rpc 也拉起。主程序退出时本进程随之结束（kill-on-close）。
//
// 主程序地址：前端调用 rpc 时带 base（location.origin），worker 落盘
// runtime.json——被 run.end 拉起的冷启动也能直连会话 API。

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"sync"
	"time"
)

type frame struct {
	Type   string          `json:"type"`
	ID     string          `json:"id"`
	Event  string          `json:"event"`
	Body   json.RawMessage `json:"body"`
	Status int             `json:"status"`
}

var (
	outMu sync.Mutex
	bri   *Bridger
)

func sendFrame(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	outMu.Lock()
	defer outMu.Unlock()
	_, _ = os.Stdout.Write(append(b, '\n'))
}

func logf(format string, args ...any) {
	log.Printf("[im-bridge] "+format, args...)
}

// rpcRequest 前端统一的 RPC 请求体。
type rpcRequest struct {
	Action string `json:"action"`
	Base   string `json:"base"`

	// config.save
	Config *Config `json:"config,omitempty"`

	// pair.approve / pair.deny
	Code string `json:"code,omitempty"`

	// whitelist.add / remove
	Platform string `json:"platform,omitempty"`
	UserID   string `json:"userID,omitempty"`
	Name     string `json:"name,omitempty"`
}

func main() {
	log.SetFlags(log.LstdFlags)
	compDir := componentDir()
	dataDir := DataDir(compDir)
	migrateData(compDir, dataDir)
	bri = NewBridger(LoadState(dataDir))
	logf("worker 启动（组件目录 %s，数据目录 %s）", compDir, dataDir)
	// 冷启动：若有 base 记忆，直接按配置起通道。
	if base := bri.state.Runtime.Base; base != "" {
		bri.SetBase(base)
	}

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 32<<20)
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			continue
		}
		var f frame
		if err := json.Unmarshal([]byte(line), &f); err != nil || f.ID == "" {
			continue
		}
		switch f.Type {
		case "req":
			go handleRPC(f.ID, f.Body)
		case "event":
			// run.end 等：通知型，无需应答。它的实际作用是让桥拉起本 worker。
		case "hostres":
			// 直连 HTTP 为主，host 帧暂无等待者，忽略。
		}
	}
	logf("stdin 关闭，worker 退出")
	// 清理：停掉全部平台通道。
	for _, id := range PlatformIDs {
		if a := bri.adapterFor(id); a != nil {
			a.Stop()
		}
	}
	os.Exit(0)
}

// componentDir 组件目录：优先命令行参数 {dir}（manifest command 传的是
// 绝对路径 exe，工作目录即组件目录），兜底用 cwd。
func componentDir() string {
	if len(os.Args) > 1 {
		if st, err := os.Stat(os.Args[1]); err == nil && st.IsDir() {
			return os.Args[1]
		}
	}
	if wd, err := os.Getwd(); err == nil {
		return wd
	}
	return "."
}

func handleRPC(id string, body json.RawMessage) {
	var req rpcRequest
	if len(body) > 0 {
		_ = json.Unmarshal(body, &req)
	}
	defer func() {
		if r := recover(); r != nil {
			logf("rpc %s 异常: %v", req.Action, r)
			sendFrame(map[string]any{"type": "res", "id": id,
				"body": map[string]any{"ok": 0, "err": fmt.Sprintf("内部错误：%v", r)}})
		}
	}()
	// 每次调用都可能带最新的主程序地址。
	if req.Base != "" {
		bri.SetBase(req.Base)
	}
	var out map[string]any
	switch req.Action {
	case "status":
		out = rpcStatus()
	case "config.get":
		out = rpcConfigGet()
	case "config.save":
		out = rpcConfigSave(req)
	case "bind.start":
		out = rpcBindStart()
	case "bind.status":
		out = rpcBindStatus()
	case "bind.cancel":
		out = rpcBindCancel()
	case "pair.approve":
		ok, text := bri.pairApprove(req.Code)
		out = map[string]any{"ok": boolInt(ok), "text": text}
	case "pair.deny":
		ok, text := bri.pairDeny(req.Code)
		out = map[string]any{"ok": boolInt(ok), "text": text}
	case "whitelist.add":
		bri.state.WhitelistAdd(WhitelistEntry{Platform: req.Platform, UserID: req.UserID, Name: req.Name})
		out = map[string]any{"ok": 1, "text": "已加入白名单"}
	case "whitelist.remove":
		ok := bri.state.WhitelistRemove(req.Platform, req.UserID)
		out = map[string]any{"ok": boolInt(ok), "text": boolText(ok, "已移除", "未找到该条目")}
	case "platform.restart":
		bri.restartPlatform(req.Platform)
		out = map[string]any{"ok": 1, "text": "已重启"}
	case "send.test":
		out = rpcSendTest(body)
	default:
		out = map[string]any{"ok": 0, "err": "未知 action: " + req.Action}
	}
	sendFrame(map[string]any{"type": "res", "id": id, "body": out})
}

// rpcSendTest 自验送达：用微信通道最近活跃的会话发一条测试消息（带特征码），
// 返回发送结果——「API 成功≠微信送达」的现场验证用（真送达与否最终以用户
// 手机收到为准，接口返回给出平台侧响应）。
func rpcSendTest(body json.RawMessage) map[string]any {
	var req struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(body, &req)
	if req.Text == "" {
		req.Text = fmt.Sprintf("🔧 im-bridge 送达自检（特征码 %s）——收到请忽略", time.Now().Format("01-02 15:04:05"))
	}
	bri.mu.Lock()
	a := bri.adapters["wechat"]
	bri.mu.Unlock()
	wa, ok := a.(*wechatAdapter)
	if !ok {
		return map[string]any{"ok": 0, "err": "微信通道未运行"}
	}
	chat, has := wa.LastChat()
	if !has {
		return map[string]any{"ok": 0, "err": "没有活跃的微信会话（先给机器人发条消息）"}
	}
	err := wa.SendText(context.Background(), chat, req.Text)
	out := map[string]any{"ok": 1, "chat": chat, "text": req.Text}
	if err != nil {
		out["ok"] = 0
		out["err"] = err.Error()
	}
	return out
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func boolText(b bool, yes, no string) string {
	if b {
		return yes
	}
	return no
}

// rpcStatus 设置页主数据：平台状态/白名单/配对/映射/日志。
func rpcStatus() map[string]any {
	bri.state.mu.Lock()
	cfg := bri.state.Config
	base := bri.state.Runtime.Base
	bri.state.mu.Unlock()

	platforms := []map[string]any{}
	for _, pid := range PlatformIDs {
		a := bri.adapterFor(pid)
		st, detail := "off", ""
		if a != nil {
			st, detail = a.Status()
		} else if platformEnabled(&cfg, pid) {
			// 已启用但通道没起来：把最近一次启动失败原因亮在状态区，
			// 不让用户翻日志找「为什么显示未启用」。
			if errText := bri.startErrOf(pid); errText != "" {
				st, detail = "error", errText
			} else {
				st, detail = "error", "已启用但未运行（worker 刚重启？稍候自动重试）"
			}
		}
		platforms = append(platforms, map[string]any{
			"id": pid, "name": PlatformName(pid), "state": st, "detail": detail,
			"enabled": platformEnabled(&cfg, pid),
		})
	}
	bri.mu.Lock()
	pairs := make([]PairRequest, 0, len(bri.pairs))
	for _, p := range bri.pairs {
		pairs = append(pairs, p)
	}
	bri.mu.Unlock()
	maps := []map[string]any{}
	bri.state.mu.Lock()
	for k, m := range bri.state.Mappings {
		maps = append(maps, map[string]any{"key": k, "sessionID": m.SessionID, "title": m.Title, "lastActive": m.LastActive})
	}
	bri.state.mu.Unlock()
	return map[string]any{
		"ok": 1, "base": base,
		"sessionBinding": cfg.SessionBinding, "interjectMode": cfg.InterjectMode,
		"autoApproveFirst": cfg.AutoApproveFirst, "limits": cfg.Limits,
		"platforms": platforms, "whitelist": cfg.Whitelist,
		"pairs": pairs, "mappings": maps,
		"log": bri.log.Snapshot(40),
	}
}

func platformEnabled(cfg *Config, pid string) bool {
	switch pid {
	case "feishu":
		return cfg.Platforms.Feishu.Enabled
	case "wechat":
		return cfg.Platforms.Wechat.Enabled
	case "qq":
		return cfg.Platforms.QQ.Enabled
	case "wework":
		return cfg.Platforms.Wework.Enabled
	case "dingtalk":
		return cfg.Platforms.Dingtalk.Enabled
	}
	return false
}

// rpcConfigGet 配置返回（secret 掩码）。
func rpcConfigGet() map[string]any {
	bri.state.mu.Lock()
	c := deepCopyConfig(&bri.state.Config)
	bri.state.mu.Unlock()
	// 掩码：只给「是否已配置」不回明文（前端展示已配置状态即可）。
	c.Platforms.Feishu.AppSecret = maskSet(c.Platforms.Feishu.AppSecret)
	c.Platforms.Wechat.BotToken = maskSet(c.Platforms.Wechat.BotToken)
	c.Platforms.QQ.AppSecret = maskSet(c.Platforms.QQ.AppSecret)
	c.Platforms.Wework.Secret = maskSet(c.Platforms.Wework.Secret)
	c.Platforms.Wework.CallbackAESKey = maskSet(c.Platforms.Wework.CallbackAESKey)
	c.Platforms.Dingtalk.ClientSecret = maskSet(c.Platforms.Dingtalk.ClientSecret)
	return map[string]any{"ok": 1, "config": c}
}

// rpcConfigSave 保存配置：secret 字段为掩码占位时保留旧值（前端把没改的
// 密文原样传回）。保存后重启受影响的平台通道。
func rpcConfigSave(req rpcRequest) map[string]any {
	if req.Config == nil {
		return map[string]any{"ok": 0, "err": "缺少 config"}
	}
	incoming := req.Config
	bri.state.mu.Lock()
	old := bri.state.Config
	// 密钥掩码回填：前端改不了的密文占位沿用旧值。
	if isMask(incoming.Platforms.Feishu.AppSecret) {
		incoming.Platforms.Feishu.AppSecret = old.Platforms.Feishu.AppSecret
	}
	if isMask(incoming.Platforms.Wechat.BotToken) {
		incoming.Platforms.Wechat.BotToken = old.Platforms.Wechat.BotToken
		incoming.Platforms.Wechat.BoundAt = old.Platforms.Wechat.BoundAt
		incoming.Platforms.Wechat.BotName = old.Platforms.Wechat.BotName
	}
	if isMask(incoming.Platforms.QQ.AppSecret) {
		incoming.Platforms.QQ.AppSecret = old.Platforms.QQ.AppSecret
	}
	if isMask(incoming.Platforms.Wework.Secret) {
		incoming.Platforms.Wework.Secret = old.Platforms.Wework.Secret
	}
	if isMask(incoming.Platforms.Wework.CallbackAESKey) {
		incoming.Platforms.Wework.CallbackAESKey = old.Platforms.Wework.CallbackAESKey
	}
	if isMask(incoming.Platforms.Dingtalk.ClientSecret) {
		incoming.Platforms.Dingtalk.ClientSecret = old.Platforms.Dingtalk.ClientSecret
	}
	// 白名单/配对由专用端点管理，不随表单覆盖。
	incoming.Whitelist = old.Whitelist
	incoming.Version = old.Version
	// 微信绑定凭据（扫码绑定流程管理，表单里没有这些字段）：永远保留
	// 后端已有值——表单空值覆盖会把已绑定的 token 抹掉（踩过：用户扫码
	// 绑定后点一次「保存」，token 被清空，worker 重启后通道起不来）。
	incoming.Platforms.Wechat.BotToken = old.Platforms.Wechat.BotToken
	incoming.Platforms.Wechat.BoundAt = old.Platforms.Wechat.BoundAt
	incoming.Platforms.Wechat.BotName = old.Platforms.Wechat.BotName
	incoming.Platforms.Wechat.IlinkUserID = old.Platforms.Wechat.IlinkUserID
	if incoming.SessionBinding != "per-chat" {
		incoming.SessionBinding = "main"
	}
	if incoming.InterjectMode != "queue" {
		incoming.InterjectMode = "steer"
	}
	if incoming.Limits.PerChatPerMin <= 0 {
		incoming.Limits.PerChatPerMin = 10
	}
	if incoming.Limits.PerChatPerHour <= 0 {
		incoming.Limits.PerChatPerHour = 120
	}
	bri.state.Config = *incoming
	bri.state.mu.Unlock()
	bri.state.SaveConfig()
	bri.limiter.mu.Lock()
	bri.limiter.perMin = incoming.Limits.PerChatPerMin
	bri.limiter.perHour = incoming.Limits.PerChatPerHour
	bri.limiter.mu.Unlock()
	// 全量对账（启停/重启受影响通道）。
	for _, pid := range PlatformIDs {
		if platformEnabled(incoming, pid) != platformEnabled(&old, pid) ||
			(platformEnabled(incoming, pid) && platformCredsChanged(&old, incoming, pid)) {
			bri.restartPlatform(pid)
		}
	}
	bri.log.Add("info", "配置已保存并应用")
	return map[string]any{"ok": 1, "text": "配置已保存并应用"}
}

func platformCredsChanged(old, cur *Config, pid string) bool {
	switch pid {
	case "feishu":
		return old.Platforms.Feishu.AppID != cur.Platforms.Feishu.AppID || old.Platforms.Feishu.AppSecret != cur.Platforms.Feishu.AppSecret
	case "wechat":
		return old.Platforms.Wechat.BotToken != cur.Platforms.Wechat.BotToken
	case "qq":
		return old.Platforms.QQ.AppID != cur.Platforms.QQ.AppID || old.Platforms.QQ.AppSecret != cur.Platforms.QQ.AppSecret
	case "wework":
		return old.Platforms.Wework.CorpID != cur.Platforms.Wework.CorpID || old.Platforms.Wework.Secret != cur.Platforms.Wework.Secret ||
			old.Platforms.Wework.AgentID != cur.Platforms.Wework.AgentID || old.Platforms.Wework.CallbackToken != cur.Platforms.Wework.CallbackToken ||
			old.Platforms.Wework.CallbackAESKey != cur.Platforms.Wework.CallbackAESKey || old.Platforms.Wework.ListenPort != cur.Platforms.Wework.ListenPort
	case "dingtalk":
		return old.Platforms.Dingtalk.ClientID != cur.Platforms.Dingtalk.ClientID || old.Platforms.Dingtalk.ClientSecret != cur.Platforms.Dingtalk.ClientSecret
	}
	return false
}

func deepCopyConfig(c *Config) Config {
	out := *c
	return out
}

func maskSet(s string) string {
	if s == "" {
		return ""
	}
	return "******"
}

func isMask(s string) bool {
	return s == "******"
}

// ---------- 微信扫码绑定 ----------

func rpcBindStart() map[string]any {
	bri.mu.Lock()
	old := bri.wxBind
	bri.mu.Unlock()
	if old != nil {
		s := old.Snapshot()
		if done, _ := s["done"].(bool); !done {
			// 已有绑定在进行：等二维码就绪后返回（首次点按钮时 goroutine
			// 可能还没拿到码——不等待的话前端首屏就是空的）。
			waitQRReady(old)
			return map[string]any{"ok": 1, "bind": old.Snapshot()}
		}
		old.Cancel()
	}
	bri.mu.Lock()
	bri.wxBind = StartWechatBind(bri.deps)
	s := bri.wxBind
	bri.mu.Unlock()
	waitQRReady(s)
	return map[string]any{"ok": 1, "bind": s.Snapshot()}
}

// waitQRReady 等绑定会话的二维码就绪或结束（二维码获取通常 1~3 秒，
// 上限 10 秒——rpc 通道 180 秒超时，这里等得起；换来「点按钮立刻见码」）。
func waitQRReady(s *wechatBindSession) {
	for i := 0; i < 100; i++ {
		snap := s.Snapshot()
		if v, _ := snap["qrPNG"].(string); v != "" {
			return
		}
		if done, _ := snap["done"].(bool); done {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func rpcBindStatus() map[string]any {
	bri.mu.Lock()
	s := bri.wxBind
	bri.mu.Unlock()
	if s == nil {
		return map[string]any{"ok": 1, "bind": map[string]any{"state": "idle"}}
	}
	snap := s.Snapshot()
	// 绑定成功：落 token 进配置并启动通道（一次）。
	if st, _ := snap["state"].(string); st == "confirmed" {
		if tk, _ := snap["token"].(string); tk != "" {
			bri.state.mu.Lock()
			changed := bri.state.Config.Platforms.Wechat.BotToken != tk
			bri.state.Config.Platforms.Wechat.BotToken = tk
			bri.state.Config.Platforms.Wechat.BoundAt = time.Now().Unix()
			if uid, _ := snap["ilinkUserID"].(string); uid != "" {
				bri.state.Config.Platforms.Wechat.IlinkUserID = uid
			}
			// 换绑：清空长轮询游标（协议建议——旧游标属于旧 token，复用
			// 会拿到错误会话上下文）。
			if changed {
				bri.state.Runtime.WechatCursor = ""
				bri.state.write("runtime.json", bri.state.Runtime)
			}
			bri.state.mu.Unlock()
			if changed {
				bri.state.SaveConfig()
				bri.restartPlatform("wechat")
			}
		}
	}
	return map[string]any{"ok": 1, "bind": snap}
}

func rpcBindCancel() map[string]any {
	bri.mu.Lock()
	s := bri.wxBind
	bri.mu.Unlock()
	if s != nil {
		s.Cancel()
	}
	return map[string]any{"ok": 1}
}
