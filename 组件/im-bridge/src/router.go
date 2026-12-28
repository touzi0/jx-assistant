package main

// router.go —— 桥的核心：入站消息的安全护栏与路由。
// 链路：平台消息 → 回声去重 → 白名单（陌生人走配对码，绝不让陌生
// 内容进模型）→ 指令本地处理 → 限流 → 会话绑定（main=长期助理主对话 /
// per-chat=独立会话）→ 注入并等待回复 → 回发来源 IM。
// 同一 chat 串行处理（助理一轮一轮来）；跨 chat 并行。

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"time"
)

type Bridger struct {
	mu       sync.Mutex
	state    *State
	driver   *Driver
	deps     *AdapterDeps
	adapters map[string]Adapter
	cancels  map[string]context.CancelFunc
	running  map[string]bool
	startErr map[string]string       // 平台最近一次启动失败原因（状态页展示）
	startLog map[string]time.Time    // 启动失败日志去重（同平台 60s 一条）
	seen     *seenSet
	limiter  *chatLimiter
	pairs    map[string]PairRequest // 配对码 → 请求
	pairOf   map[string]string      // platform:userID → 配对码（短时间去重）
	log      *ringLog
	wxBind   *wechatBindSession
	recovered bool // 启动恢复只做一次
}

func NewBridger(state *State) *Bridger {
	log := newRingLog(200)
	d := NewDriver(state)
	deps := &AdapterDeps{OnMsg: nil, Log: log, State: state}
	b := &Bridger{
		state: state, driver: d, deps: deps,
		adapters: map[string]Adapter{}, cancels: map[string]context.CancelFunc{},
		running: map[string]bool{},
		startErr: map[string]string{}, startLog: map[string]time.Time{},
		seen:    newSeenSet(),
		limiter: newChatLimiter(state.Config.Limits.PerChatPerMin, state.Config.Limits.PerChatPerHour),
		pairs:   map[string]PairRequest{}, pairOf: map[string]string{},
		log: log,
	}
	deps.OnMsg = b.handleInbound
	return b
}

// SetBase 前端每次调用端点都会带上主程序地址；就位后按配置启动平台，
// 并恢复 worker 重启前未完成的 IM 轮次回复监听（回发断链防御）。
func (b *Bridger) SetBase(base string) {
	if base == "" {
		return
	}
	b.state.SetBase(base)
	b.ApplyAdapters()
	b.RecoverLastTurn()
}

// RecoverLastTurn worker 意外重启后，把重启前进行中的 IM 轮次续上：
// 主对话的执行体独立于桥（桥死了它照跑），这里挂回流/补拉正文，
// 把回复发回来源 IM——不让「worker 重启」吞掉最后一环。
// 幂等：worker 生命周期内只恢复一次（后续的未完成轮次由当次 Inject 自己等）。
func (b *Bridger) RecoverLastTurn() {
	b.mu.Lock()
	if b.recovered {
		b.mu.Unlock()
		return
	}
	b.recovered = true
	b.mu.Unlock()
	lt := b.state.GetLastTurn()
	if lt == nil {
		return
	}
	a := b.adapterFor(lt.Platform)
	if a == nil {
		b.log.Add("err", "[%s] 恢复回复监听失败：平台通道未运行", lt.Platform)
		return
	}
	platform, chat, sid, baseline := lt.Platform, lt.ChatID, lt.SessionID, lt.Baseline
	send := b.sendWithLog(a, chat)
	go func() {
		b.log.Add("conn", "[%s] 恢复重启前轮次的回复监听（baseline=%d）", platform, baseline)
		b.driver.FollowFrom(context.Background(), platform, chat, sid, baseline, send)
	}()
}

// adapterFor 平台适配器（注入回发闭包用）。
func (b *Bridger) adapterFor(platform string) Adapter {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.adapters[platform]
}

// startErrOf 平台最近一次启动失败原因（无则空串）。
func (b *Bridger) startErrOf(platform string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.startErr[platform]
}

// ApplyAdapters 按配置与凭据启停平台通道（配置保存/绑定成功后调用）。
func (b *Bridger) ApplyAdapters() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state.mu.Lock()
	cfg := b.state.Config
	b.state.mu.Unlock()

	want := map[string]Adapter{}
	if cfg.Platforms.Feishu.Enabled {
		c := cfg.Platforms.Feishu
		want["feishu"] = newFeishu(&c, b.deps)
	}
	if cfg.Platforms.Wechat.Enabled && cfg.Platforms.Wechat.BotToken != "" {
		c := cfg.Platforms.Wechat
		want["wechat"] = newWechat(&c, b.deps)
	}
	if cfg.Platforms.QQ.Enabled {
		c := cfg.Platforms.QQ
		want["qq"] = newQQ(&c, b.deps)
	}
	if cfg.Platforms.Wework.Enabled {
		c := cfg.Platforms.Wework
		want["wework"] = newWework(&c, b.deps)
	}
	if cfg.Platforms.Dingtalk.Enabled {
		c := cfg.Platforms.Dingtalk
		want["dingtalk"] = newDingtalk(&c, b.deps)
	}

	// 停掉不再需要的。
	for id, cancel := range b.cancels {
		if _, ok := want[id]; !ok {
			cancel()
			if a := b.adapters[id]; a != nil {
				a.Stop()
			}
			delete(b.adapters, id)
			delete(b.cancels, id)
			delete(b.running, id)
			b.log.Add("conn", "[%s] 通道已停止", id)
		}
	}
	// 起需要起的（已运行的跳过；配置变化的先重启）。
	for id, fresh := range want {
		if b.running[id] {
			continue
		}
		a := fresh
		ctx, cancel := context.WithCancel(context.Background())
		onState := func(state, detail string) {
			if state != "" {
				b.log.Add("conn", "[%s] %s %s", id, state, detail)
			}
		}
		if err := a.Start(ctx, onState); err != nil {
			cancel()
			b.startErr[id] = err.Error()
			if t, ok := b.startLog[id]; !ok || time.Since(t) > time.Minute {
				b.startLog[id] = time.Now()
				b.log.Add("err", "[%s] 启动失败：%v", id, err)
			}
			continue
		}
		delete(b.startErr, id)
		b.adapters[id], b.cancels[id], b.running[id] = a, cancel, true
		b.log.Add("conn", "[%s] 通道启动", id)
	}
	// 停掉的清启动失败记录（不再是当前状态）。
	for id := range b.startErr {
		if _, ok := want[id]; !ok {
			delete(b.startErr, id)
		}
	}
}

// restartPlatform 重启一个平台（配置变化后）。
func (b *Bridger) restartPlatform(id string) {
	b.mu.Lock()
	if cancel, ok := b.cancels[id]; ok {
		cancel()
	}
	if a := b.adapters[id]; a != nil {
		a.Stop()
	}
	delete(b.adapters, id)
	delete(b.cancels, id)
	delete(b.running, id)
	b.mu.Unlock()
	b.ApplyAdapters()
}

// ---------- 入站处理 ----------

// sendWithLog 构造「回发正文到来源 IM」闭包（带日志与失败兜底提示）。
// processInbound 与 RecoverLastTurn 共用。
func (b *Bridger) sendWithLog(adapter Adapter, chatID string) SendFunc {
	platform := adapter.ID()
	return func(ctx context.Context, text string) error {
		b.log.Add("out", "[%s] → %s: %s", platform, chatID, truncateStr(text, 120))
		err := adapter.SendText(ctx, chatID, text)
		if err != nil {
			b.log.Add("err", "[%s] 回发失败：%v", platform, err)
			// 回发失败的兜底提示可能也发不出去，尽力一次。
			_ = adapter.SendText(ctx, chatID, "（回复发送失败："+err.Error()+"）")
		}
		return err
	}
}

// handleInbound 每条消息独立处理（不做桥内串行排队）：会话空闲走 chat、
// 执行中走系统的 interject 排队坞（前端可见可管理）；并发重复发送由主程序
// 的 409 兜底转排队——排队路径只有系统一条，桥不自搞隐藏队列。
func (b *Bridger) handleInbound(msg InboundMsg) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				b.log.Add("err", "[%s] 入站处理异常: %v", msg.Platform, r)
			}
		}()
		b.processInbound(msg)
	}()
}

func (b *Bridger) processInbound(msg InboundMsg) {
	// 1. 回声/重复去重。
	if msg.MsgID != "" && b.seen.SeenIfAbsent(msg.Platform+":"+msg.MsgID) {
		return
	}
	adapter := b.adapterFor(msg.Platform)
	if adapter == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour+time.Minute)
	defer cancel()
	sendText := func(text string) error { return adapter.SendText(ctx, msg.ChatID, text) }

	b.log.Add("in", "[%s] %s: %s", msg.Platform, msg.UserID, truncateStr(msg.Text, 120))

	// 2. 白名单。
	entry, ok := b.state.WhitelistLookup(msg.Platform, msg.UserID)
	if !ok {
		b.state.mu.Lock()
		auto := b.state.Config.AutoApproveFirst && len(b.state.Config.Whitelist) == 0
		b.state.mu.Unlock()
		if auto {
			b.state.WhitelistAdd(WhitelistEntry{
				Platform: msg.Platform, UserID: msg.UserID, Name: msg.UserName, Role: "admin",
			})
			b.log.Add("pair", "[%s] 首位用户 %s 自动加白并设为管理员", msg.Platform, msg.UserID)
			_ = sendText("✅ 已自动绑定为主人（首位联系人）。刚才这条用于建立绑定、不进入对话——现在再发一条就是直接吩咐助理了。发送 /help 可看指令。")
			return
		}
		b.startPairing(msg, sendText)
		return
	}
	isAdmin := entry.Role == "admin"

	// 3. 指令（本地处理，不进模型）。
	if cmd := strings.TrimSpace(msg.Text); strings.HasPrefix(cmd, "/") {
		if done := b.handleCommand(ctx, cmd, msg, isAdmin, sendText, adapter); done {
			return
		}
	}

	// 4. 限流。
	if !b.limiter.Allow(msg.Platform + ":" + msg.UserID) {
		_ = sendText("⏱️ 发得太快了，稍等一下再发。")
		return
	}

	// 5. 会话绑定。
	sessionID, err := b.resolveSession(ctx, msg, entry, sendText)
	if err != nil || sessionID == "" {
		return
	}

	// 6. 注入并等待回复（send 闭包把正文回发来源 IM）。
	send := b.sendWithLog(adapter, msg.ChatID)
	// 注入正文带来源标注：让模型知道消息来自哪个 IM 的谁（群聊带发言人）。
	injectText := msg.Text
	if msg.ChatType == "group" && msg.UserName != "" {
		injectText = fmt.Sprintf("%s: %s", msg.UserName, msg.Text)
	}
	if err := b.driver.Inject(ctx, msg.Platform, msg.ChatID, sessionID, injectText, send); err != nil {
		b.log.Add("err", "[%s] 注入失败：%v", msg.Platform, err)
		_ = sendText("⚠️ " + err.Error())
	}
}

// resolveSession 解析这条消息该进哪个会话。
func (b *Bridger) resolveSession(ctx context.Context, msg InboundMsg, entry WhitelistEntry, sendText func(string) error) (string, error) {
	b.state.mu.Lock()
	binding := b.state.Config.SessionBinding
	b.state.mu.Unlock()
	if binding == "per-chat" {
		if m, ok := b.state.MappingGet(msg.Platform, msg.ChatID); ok && m.SessionID != "" {
			return m.SessionID, nil
		}
		title := fmt.Sprintf("IM·%s·%s", PlatformName(msg.Platform), firstNonEmpty(msg.UserName, msg.UserID, msg.ChatID))
		sid, err := b.driver.CreateSession(ctx, title)
		if err != nil {
			_ = sendText("⚠️ 新建会话失败：" + err.Error())
			return "", err
		}
		b.state.MappingSet(msg.Platform, msg.ChatID, Mapping{SessionID: sid, Title: title, CreatedAt: time.Now().Unix()})
		b.log.Add("info", "[%s] 新建会话 %s（%s）", msg.Platform, sid, title)
		return sid, nil
	}
	// main：长期助理主对话（当前版本，自动跟随切换）。
	sid, err := b.driver.MainSession(ctx)
	if err != nil {
		_ = sendText("⚠️ " + err.Error())
	}
	return sid, err
}

// startPairing 陌生人配对：发配对码提示、登记待批准；同一用户 10 分钟内
// 复用同一个码（不刷屏）。陌生消息不进模型。
func (b *Bridger) startPairing(msg InboundMsg, sendText func(string) error) {
	key := msg.Platform + ":" + msg.UserID
	b.mu.Lock()
	if code, ok := b.pairOf[key]; ok {
		if pr, live := b.pairs[code]; live && time.Since(time.Unix(pr.CreatedAt, 0)) < 10*time.Minute {
			b.mu.Unlock()
			_ = sendText("⏳ 配对码 " + code + " 待管理员批准（10 分钟内有效）。")
			return
		}
	}
	code := fmt.Sprintf("%06d", rand.Intn(1000000))
	b.pairs[code] = PairRequest{
		Code: code, Platform: msg.Platform, UserID: msg.UserID,
		Name: msg.UserName, ChatID: msg.ChatID, CreatedAt: time.Now().Unix(),
	}
	b.pairOf[key] = code
	// 顺手清理过期配对。
	for c, pr := range b.pairs {
		if time.Since(time.Unix(pr.CreatedAt, 0)) > 30*time.Minute {
			delete(b.pairs, c)
			if b.pairOf[pr.Platform+":"+pr.UserID] == c {
				delete(b.pairOf, pr.Platform+":"+pr.UserID)
			}
		}
	}
	b.mu.Unlock()
	b.log.Add("pair", "[%s] 陌生人 %s(%s) 请求配对，配对码 %s", msg.Platform, msg.UserName, msg.UserID, code)
	_ = sendText("🔒 你不在白名单里。\n配对码：" + code + "\n请让管理员在助理设置页（或 IM 里 /pair approve " + code + "）批准。")
}

// ---------- 指令 ----------

func (b *Bridger) handleCommand(ctx context.Context, cmd string, msg InboundMsg, isAdmin bool, sendText func(string) error, adapter Adapter) bool {
	fields := strings.Fields(cmd)
	if len(fields) == 0 {
		return false
	}
	switch fields[0] {
	case "/help", "/？":
		_ = sendText("我是你的数字助理，在这里直接发消息就是吩咐助理干活。\n" +
			"/status 看连接与会话绑定\n/whoami 看你的平台标识\n/stop 停止当前这轮\n" +
			"/new 换一个新会话开始（需设置为 per-chat 绑定）\n/unbind 解绑当前会话")
		return true
	case "/whoami":
		_ = sendText(fmt.Sprintf("平台：%s\n用户标识：%s\n会话标识：%s（群聊时两者不同）",
			PlatformName(msg.Platform), msg.UserID, msg.ChatID))
		return true
	case "/status":
		_ = sendText(b.statusText(msg))
		return true
	case "/stop":
		sessionID, err := b.currentSessionFor(ctx, msg)
		if err != nil {
			_ = sendText("⚠️ " + err.Error())
			return true
		}
		stopped, err := b.driver.StopSession(ctx, sessionID)
		if err != nil {
			_ = sendText("⚠️ 停止失败：" + err.Error())
			return true
		}
		if stopped {
			_ = sendText("🛑 已停止当前执行。")
		} else {
			_ = sendText("当前没有在执行的任务。")
		}
		return true
	case "/new":
		b.state.mu.Lock()
		binding := b.state.Config.SessionBinding
		b.state.mu.Unlock()
		if binding != "per-chat" {
			_ = sendText("当前绑定模式是「长期助理主对话」，不支持 /new（在设置页改为 per-chat 后可用）。")
			return true
		}
		b.state.MappingDrop(msg.Platform, msg.ChatID)
		rest := strings.TrimSpace(strings.TrimPrefix(cmd, "/new"))
		if rest != "" {
			// 直接带着首条消息走正常注入（resolveSession 会新建）。
			b.processInboundMsg(InboundMsg{Platform: msg.Platform, ChatID: msg.ChatID, ChatType: msg.ChatType,
				UserID: msg.UserID, UserName: msg.UserName, Text: rest, MsgID: msg.MsgID + ":new"})
		} else {
			_ = sendText("已解绑。下一条消息将开启新会话。")
		}
		return true
	case "/unbind":
		b.state.MappingDrop(msg.Platform, msg.ChatID)
		_ = sendText("已解绑。下一条消息将重新绑定/新建会话。")
		return true
	case "/pair":
		if !isAdmin {
			_ = sendText("只有管理员可以处理配对。")
			return true
		}
		if len(fields) < 3 {
			_ = sendText("用法：/pair approve <配对码> 或 /pair deny <配对码>")
			return true
		}
		code := fields[2]
		ok, text := false, ""
		if fields[1] == "approve" {
			ok, text = b.pairApprove(code)
		} else if fields[1] == "deny" {
			ok, text = b.pairDeny(code)
		} else {
			_ = sendText("用法：/pair approve <配对码> 或 /pair deny <配对码>")
			return true
		}
		_ = sendText(text)
		if ok && fields[1] == "approve" {
			_ = text // 批准结果已回给管理员
		}
		return true
	case "/whitelist":
		if !isAdmin {
			_ = sendText("只有管理员可以管理白名单。")
			return true
		}
		b.state.mu.Lock()
		wl := append([]WhitelistEntry{}, b.state.Config.Whitelist...)
		b.state.mu.Unlock()
		var sb strings.Builder
		sb.WriteString("白名单：\n")
		for _, w := range wl {
			sb.WriteString(fmt.Sprintf("- %s %s%s\n", w.Platform, w.UserID, flagRole(w.Role)))
		}
		_ = sendText(sb.String())
		return true
	}
	_ = adapter
	return false
}

func flagRole(r string) string {
	if r == "admin" {
		return "（管理员）"
	}
	return ""
}

// processInboundMsg 供 /new 带？首条消息复用：按已加白身份直接走 5-6 步。
func (b *Bridger) processInboundMsg(msg InboundMsg) {
	adapter := b.adapterFor(msg.Platform)
	if adapter == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour+time.Minute)
	defer cancel()
	sessionID, err := b.resolveSession(ctx, msg, WhitelistEntry{Role: "admin"}, func(string) error { return nil })
	if err != nil || sessionID == "" {
		return
	}
	send := func(_ context.Context, text string) error {
		return adapter.SendText(ctx, msg.ChatID, text)
	}
	if err := b.driver.Inject(ctx, msg.Platform, msg.ChatID, sessionID, msg.Text, send); err != nil {
		_ = adapter.SendText(ctx, msg.ChatID, "⚠️ "+err.Error())
	}
}

func (b *Bridger) currentSessionFor(ctx context.Context, msg InboundMsg) (string, error) {
	b.state.mu.Lock()
	binding := b.state.Config.SessionBinding
	b.state.mu.Unlock()
	if binding == "per-chat" {
		if m, ok := b.state.MappingGet(msg.Platform, msg.ChatID); ok {
			return m.SessionID, nil
		}
		return "", fmt.Errorf("当前没有绑定会话")
	}
	return b.driver.MainSession(ctx)
}

func (b *Bridger) statusText(msg InboundMsg) string {
	var sb strings.Builder
	sb.WriteString("连接状态：\n")
	for _, id := range PlatformIDs {
		a := b.adapterFor(id)
		if a == nil {
			sb.WriteString(fmt.Sprintf("- %s：未启用\n", PlatformName(id)))
			continue
		}
		st, detail := a.Status()
		sb.WriteString(fmt.Sprintf("- %s：%s %s\n", PlatformName(id), st, detail))
	}
	if sid, err := b.currentSessionFor(context.Background(), msg); err == nil {
		sb.WriteString("绑定会话：" + sid)
	} else {
		sb.WriteString("绑定会话：" + err.Error())
	}
	return sb.String()
}

// pairApprove/pairDenie 配对处理（设置页与 IM 指令共用）。
func (b *Bridger) pairApprove(code string) (bool, string) {
	b.mu.Lock()
	pr, ok := b.pairs[code]
	if ok {
		delete(b.pairs, code)
		if b.pairOf[pr.Platform+":"+pr.UserID] == code {
			delete(b.pairOf, pr.Platform+":"+pr.UserID)
		}
	}
	b.mu.Unlock()
	if !ok {
		return false, "配对码不存在或已处理（可能已过期）"
	}
	b.state.WhitelistAdd(WhitelistEntry{Platform: pr.Platform, UserID: pr.UserID, Name: pr.Name, Role: "user"})
	b.log.Add("pair", "配对 %s 已批准：%s %s", code, pr.Platform, pr.UserID)
	// 批准通知发回发起的 chat（尽力而为）。
	if a := b.adapterFor(pr.Platform); a != nil && pr.ChatID != "" {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_ = a.SendText(ctx, pr.ChatID, "✅ 管理员已批准你的配对，现在可以直接吩咐助理了。")
		}()
	}
	return true, "已批准并加入白名单。"
}

func (b *Bridger) pairDeny(code string) (bool, string) {
	b.mu.Lock()
	pr, ok := b.pairs[code]
	if ok {
		delete(b.pairs, code)
		if b.pairOf[pr.Platform+":"+pr.UserID] == code {
			delete(b.pairOf, pr.Platform+":"+pr.UserID)
		}
	}
	b.mu.Unlock()
	if !ok {
		return false, "配对码不存在或已处理"
	}
	b.log.Add("pair", "配对 %s 已拒绝：%s %s", code, pr.Platform, pr.UserID)
	return true, "已拒绝该配对请求。"
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}
