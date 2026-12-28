package main

// adapter.go —— 平台适配层的公共契约与工具：五平台各实现 Adapter，
// Bridger 只认这个接口。公共工具（回声防护去重集、限流器、环形日志、
// 长文分段）也在这里，供各适配器与路由核共用。

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// PlatformIDs 五平台固定顺序（设置页展示顺序同此）。
var PlatformIDs = []string{"feishu", "wechat", "qq", "wework", "dingtalk"}

// PlatformName 平台显示名。
func PlatformName(id string) string {
	switch id {
	case "feishu":
		return "飞书"
	case "wechat":
		return "微信（iLink Bot）"
	case "qq":
		return "QQ 官方机器人"
	case "wework":
		return "企业微信"
	case "dingtalk":
		return "钉钉"
	}
	return id
}

// AdapterDeps 适配器的运行依赖（构造时注入）。
type AdapterDeps struct {
	OnMsg  func(InboundMsg)
	Log    *ringLog
	State  *State
}

// Adapter 一个平台通道。实现自带重连循环：Start 里 goroutine 起收发循环，
// 返回连接是否成功发起（不代表连上）；连接状态变化时回调 onState。
type Adapter interface {
	ID() string
	// Start 启动通道（内部 goroutine 维持连接，断线自愈）；凭据缺失/格式
	// 错误立刻返回 error。onState(state, detail) 在状态变化时回调。
	Start(ctx context.Context, onState func(state, detail string)) error
	// Stop 停止（cancel ctx 即可，接口方法留给需要额外收尾的实现）。
	Stop()
	// Status 当前连接状态（设置页轮询展示）。
	Status() (state, detail string)
	// SendText 向一个 chat 回发文本：实现内部处理平台回发上下文
	// （iLink 的 context_token、QQ 的 msg_id 窗口、钉钉的 sessionWebhook、
	// 飞书的 reply），窗口失效时返回可读错误（给用户如实提示）。
	SendText(ctx context.Context, chatID, text string) error
}

// ChatRef 简化：各平台 chat 标识统一为一个字符串（私聊=对方用户id，
// 群=群id），适配器自己知道怎么解释。
// （设计取舍：不为群/私聊建复杂模型——白名单与映射都以「平台:chatID」
// 为键，适配器在入站时把 chatID 定成「私聊=发送者ID、群=群ID」。）

// InboundMsg 平台入站消息的统一表示。
type InboundMsg struct {
	Platform string
	ChatID   string // 私聊=发送者平台ID；群=群ID
	ChatType string // p2p | group
	UserID   string // 发送者平台ID（群聊里是实际发言人）
	UserName string // 显示名
	Text     string
	MsgID    string // 平台消息ID（去重）
}

// ---------- 回声防护：最近见过的平台消息 ID 集合 ----------

type seenSet struct {
	mu   sync.Mutex
	keys map[string]time.Time
}

func newSeenSet() *seenSet { return &seenSet{keys: map[string]time.Time{}} }

// SeenIfAbsent 没见过则登记并返回 false；见过返回 true（重复消息，丢弃）。
func (s *seenSet) SeenIfAbsent(key string) bool {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	// 顺手清理过期（10 分钟）条目，防长期运行膨胀。
	if len(s.keys) > 4096 {
		for k, t := range s.keys {
			if now.Sub(t) > 10*time.Minute {
				delete(s.keys, k)
			}
		}
	}
	if _, ok := s.keys[key]; ok {
		return true
	}
	s.keys[key] = now
	return false
}

// ---------- 限流：每 chat 每分钟/每小时两档计数 ----------

type chatLimiter struct {
	mu    sync.Mutex
	min   map[string][]time.Time
	hour  map[string][]time.Time
	perMin, perHour int
}

func newChatLimiter(perMin, perHour int) *chatLimiter {
	return &chatLimiter{min: map[string][]time.Time{}, hour: map[string][]time.Time{}, perMin: perMin, perHour: perHour}
}

// Allow 记一次并判断是否放行（超限返回 false）。
func (l *chatLimiter) Allow(key string) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.min[key] = pruneTimes(l.min[key], now.Add(-time.Minute))
	l.hour[key] = pruneTimes(l.hour[key], now.Add(-time.Hour))
	if l.perMin > 0 && len(l.min[key]) >= l.perMin {
		return false
	}
	if l.perHour > 0 && len(l.hour[key]) >= l.perHour {
		return false
	}
	l.min[key] = append(l.min[key], now)
	l.hour[key] = append(l.hour[key], now)
	return true
}

func pruneTimes(ts []time.Time, before time.Time) []time.Time {
	out := ts[:0]
	for _, t := range ts {
		if t.After(before) {
			out = append(out, t)
		}
	}
	return out
}

// ---------- 环形日志：设置页展示最近事件 ----------

type ringLog struct {
	mu    sync.Mutex
	cap   int
	items []logItem
}

type logItem struct {
	At   int64  `json:"at"`
	Kind string `json:"kind"` // in|out|conn|pair|err|info
	Text string `json:"text"`
}

func newRingLog(cap int) *ringLog { return &ringLog{cap: cap} }

func (r *ringLog) Add(kind, format string, args ...any) {
	item := logItem{At: time.Now().Unix(), Kind: kind, Text: fmt.Sprintf(format, args...)}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items = append(r.items, item)
	if len(r.items) > r.cap {
		r.items = r.items[len(r.items)-r.cap:]
	}
}

// Snapshot 最新 N 条（旧的在前）。
func (r *ringLog) Snapshot(n int) []logItem {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n <= 0 || n > len(r.items) {
		n = len(r.items)
	}
	out := make([]logItem, n)
	copy(out, r.items[len(r.items)-n:])
	return out
}

// ---------- 长文分段：按段落聚合到平台单条上限（rune 计） ----------

// SplitText 把回复正文切成不超过 maxRunes 的段：优先按空行、其次按换行、
// 最后硬切。代码块跨段加 ``` 续接标记，保住可读性。
func SplitText(text string, maxRunes int) []string {
	text = strings.TrimRight(text, "\n ")
	if maxRunes <= 0 {
		maxRunes = 3000
	}
	if len([]rune(text)) <= maxRunes {
		return []string{text}
	}
	var parts []string
	// 先按空行切段，再聚合。
	paras := strings.Split(text, "\n\n")
	cur := ""
	flush := func() {
		if strings.TrimSpace(cur) != "" {
			parts = append(parts, cur)
		}
		cur = ""
	}
	for _, p := range paras {
		// 单段就超限：段内再按行细分。
		if len([]rune(p)) > maxRunes {
			for _, line := range strings.Split(p, "\n") {
				if len([]rune(cur))+len([]rune(line))+1 > maxRunes-8 {
					flush()
				}
				if cur != "" {
					cur += "\n"
				}
				cur += line
				// 单行仍超限：硬切。
				for len([]rune(cur)) > maxRunes {
					r := []rune(cur)
					parts = append(parts, string(r[:maxRunes-8])+"\n…（续）")
					cur = string(r[maxRunes-8:])
				}
			}
			continue
		}
		if len([]rune(cur))+len([]rune(p))+2 > maxRunes {
			flush()
		}
		if cur != "" {
			cur += "\n\n"
		}
		cur += p
	}
	flush()
	return parts
}
