package main

// state.go —— 桥的配置、映射与运行时状态的持久化。
// 数据文件落在**数据目录**（见 DataDir）：内置组件随包分发后，组件目录
// 会被安装包升级与热更组件块「整目录替换」（清理清单 / replaceComponentDir），
// 组件目录里放数据会随升级丢失——所以数据目录默认取主程序数据目录下的
// im-bridge/ 子目录（组件桥 spawn worker 时注入 JX_DATA_DIR 环境变量），
// 拿不到 JX_DATA_DIR 时回退组件目录（市场版 0.1.1 / 独立运行的兼容口径）。
//   config.json   用户配置：绑定策略、各平台凭据、白名单（含明文凭据，
//                 与 mail-hub 技能同口径——本机私有数据，README 已提示）
//   mappings.json IM chat ↔ 助理会话 的映射（自动填充，可手改）
//   runtime.json  运行时记忆：主程序 baseURL、iLink 长轮询游标（worker
//                 重启后不丢，iLink 游标丢了会重收一段消息）

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// WhitelistEntry 白名单一条：一个平台用户。Role: admin（可批准配对/管理白名单）
// 或 user（可用助理）。
type WhitelistEntry struct {
	Platform string `json:"platform"`
	UserID   string `json:"userID"`
	Name     string `json:"name,omitempty"`
	Role     string `json:"role,omitempty"` // admin|user
	AddedAt  int64  `json:"addedAt,omitempty"`
}

// PairRequest 一个待批准的配对请求：陌生用户发来消息后登记，管理员在
// 设置页或 IM 里用配对码批准。
type PairRequest struct {
	Code     string `json:"code"`
	Platform string `json:"platform"`
	UserID   string `json:"userID"`
	Name     string `json:"name,omitempty"`
	ChatID   string `json:"chatID,omitempty"` // 发起配对时的会话（批准后通知到它）
	CreatedAt int64 `json:"createdAt"`
}

type FeishuConfig struct {
	Enabled  bool   `json:"enabled"`
	AppID    string `json:"appID"`
	AppSecret string `json:"appSecret"`
}

type WechatConfig struct {
	Enabled  bool   `json:"enabled"`
	BotToken string `json:"botToken"` // 扫码绑定后持久化；重扫码会换新
	BoundAt  int64  `json:"boundAt"`
	BotName  string `json:"botName,omitempty"`
	// IlinkUserID 扫码授权的微信用户 id（confirmed 响应）：启动时用
	// getconfig 轻量探活，秒级亮「已连接」——不等首轮 35s 长轮询。
	IlinkUserID string `json:"ilinkUserID,omitempty"`
}

type QQConfig struct {
	Enabled   bool   `json:"enabled"`
	AppID     string `json:"appID"`
	AppSecret string `json:"appSecret"`
	Sandbox   bool   `json:"sandbox"` // 沙箱环境（未发布机器人）
}

type WeworkConfig struct {
	Enabled        bool   `json:"enabled"`
	CorpID         string `json:"corpID"`
	AgentID        int64  `json:"agentID"`
	Secret         string `json:"secret"`
	CallbackToken  string `json:"callbackToken"`  // 回调配置的 Token（验签）
	CallbackAESKey string `json:"callbackAESKey"` // 回调配置的 EncodingAESKey
	ListenHost     string `json:"listenHost"`     // 回调监听地址（默认 127.0.0.1）
	ListenPort     int    `json:"listenPort"`     // 回调监听端口（默认 18086，需公网反代到此端口）
	PublicHint     string `json:"publicHint"`     // 公网回调地址登记提示（仅展示用）
}

type DingtalkConfig struct {
	Enabled      bool   `json:"enabled"`
	ClientID     string `json:"clientID"`
	ClientSecret string `json:"clientSecret"`
}

type LimitsConfig struct {
	PerChatPerMin  int `json:"perChatPerMin"`  // 每 chat 每分钟最多注入条数
	PerChatPerHour int `json:"perChatPerHour"` // 每 chat 每小时最多注入条数
}

type Config struct {
	Version         int    `json:"version"`
	SessionBinding  string `json:"sessionBinding"` // main=长期助理主对话（默认）| per-chat=每个 IM 会话独立
	InterjectMode   string `json:"interjectMode"`  // 会话忙时新消息 queue（默认）| steer
	AutoApproveFirst bool  `json:"autoApproveFirst"` // 首位发消息的用户自动加白并设为管理员
	Whitelist       []WhitelistEntry `json:"whitelist"`
	Platforms struct {
		Feishu   FeishuConfig   `json:"feishu"`
		Wechat   WechatConfig   `json:"wechat"`
		QQ       QQConfig       `json:"qq"`
		Wework   WeworkConfig   `json:"wework"`
		Dingtalk DingtalkConfig `json:"dingtalk"`
	} `json:"platforms"`
	Limits LimitsConfig `json:"limits"`
}

// Mapping 一个 IM chat 与助理会话的绑定（per-chat 模式自动建档；main 模式
// 不写映射，动态跟随 /api/assistant/versions 的当前版本）。
type Mapping struct {
	SessionID string `json:"sessionID"`
	Title     string `json:"title,omitempty"`
	CreatedAt int64  `json:"createdAt,omitempty"`
	LastActive int64 `json:"lastActive,omitempty"`
}

// LastTurnInfo 最近一次由 IM 发起的轮次（worker 意外重启后据此恢复回复
// 监听——执行体独立于桥，桥死了主对话照跑，重启后挂回流/补拉消息即可把
// 回复发出去，不丢最后一环）。
type LastTurnInfo struct {
	Platform  string `json:"platform"`
	ChatID    string `json:"chatID"`
	SessionID string `json:"sessionID"`
	Baseline  int64  `json:"baseline"` // 注入前最大 seq：只回发其后产生的正文
	Until     int64  `json:"until"`    // 恢复有效期（注入时间 + 2h）
	At        int64  `json:"at"`       // 注入时刻
}

// RuntimeState worker 的运行时记忆。
type RuntimeState struct {
	Base         string        `json:"base"`         // 主程序会话 API 的 base（http://127.0.0.1:port）
	WechatCursor string        `json:"wechatCursor"` // iLink get_updates_buf 长轮询游标
	LastTurn     *LastTurnInfo `json:"lastTurn,omitempty"`
	StartedAt    int64         `json:"startedAt"`
}

// State 三份数据文件的持有者，全部读写带锁。
type State struct {
	mu       sync.Mutex
	dir      string
	Config   Config
	Runtime  RuntimeState
	Mappings map[string]Mapping // key: platform + ":" + chatID
}

func defaultConfig() Config {
	c := Config{Version: 1, SessionBinding: "main", InterjectMode: "steer", AutoApproveFirst: true,
		Whitelist: []WhitelistEntry{}}
	c.Limits = LimitsConfig{PerChatPerMin: 10, PerChatPerHour: 120}
	return c
}

// DataDir 数据目录：优先主程序数据目录下的 im-bridge/（JX_DATA_DIR 由
// 组件桥 spawn worker 时注入，data\ 随程序走、不经安装包清理清单也不被
// 组件块整目录替换），拿不到时回退组件目录（市场版/独立运行兼容）。
func DataDir(componentDir string) string {
	if dd := os.Getenv("JX_DATA_DIR"); dd != "" {
		return filepath.Join(dd, "im-bridge")
	}
	return componentDir
}

// 数据文件三件套（迁移与清理共用）。
var dataFileNames = []string{"config.json", "mappings.json", "runtime.json"}

// migrateData 老位置数据一次性迁移：数据目录缺 config.json 时，依次探测
// ①组件目录（早期把数据随目录搬进内置区的口径）②组件/user/im-bridge
// （市场版 0.1.1 旧位置）——有数据就把三份文件搬进数据目录；组件目录内
// 的旧数据搬完即删（随包目录升级时会被整目录替换，留着只会丢）；旧用户
// 组件目录整体改名 im-bridge.migrated 留底（不硬删），主程序重扫后该
// 用户组件自然消失、内置版接管。失败不影响启动（按全新默认配置继续）。
func migrateData(componentDir, dataDir string) {
	if dataDir == componentDir {
		return // 回退模式：数据就在组件目录，无旧位置可迁
	}
	if st, err := os.Stat(filepath.Join(dataDir, "config.json")); err == nil && st.Mode().IsRegular() {
		return // 已有数据，不动
	}
	for _, src := range []string{componentDir, filepath.Join(filepath.Dir(componentDir), "user", "im-bridge")} {
		cfg := filepath.Join(src, "config.json")
		st, err := os.Stat(cfg)
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			log.Printf("[im-bridge] 迁移失败（建数据目录 %s）：%v", dataDir, err)
			return
		}
		for _, name := range dataFileNames {
			p := filepath.Join(src, name)
			if data, err := os.ReadFile(p); err == nil {
				if err := os.WriteFile(filepath.Join(dataDir, name), data, 0o644); err != nil {
					log.Printf("[im-bridge] 迁移失败（写 %s）：%v", name, err)
				}
			}
		}
		log.Printf("[im-bridge] 已把旧数据从 %s 迁到 %s", src, dataDir)
		if src == componentDir {
			for _, name := range dataFileNames {
				_ = os.Remove(filepath.Join(src, name))
			}
			return
		}
		aside := src + ".migrated"
		_ = os.RemoveAll(aside)
		if err := os.Rename(src, aside); err != nil {
			log.Printf("[im-bridge] 旧用户组件目录改名留底失败（不影响使用，可手工清理）：%v", err)
		} else {
			log.Printf("[im-bridge] 旧用户组件目录已改名留底：%s", aside)
		}
		return
	}
}

// LoadState 从数据目录读三份数据文件；缺失按默认处理。
func LoadState(dir string) *State {
	s := &State{dir: dir, Config: defaultConfig(), Mappings: map[string]Mapping{}}
	if data, err := os.ReadFile(filepath.Join(dir, "config.json")); err == nil {
		_ = json.Unmarshal(data, &s.Config)
	}
	if s.Config.SessionBinding != "per-chat" {
		s.Config.SessionBinding = "main"
	}
	if s.Config.InterjectMode != "steer" {
		s.Config.InterjectMode = "queue"
	}
	if data, err := os.ReadFile(filepath.Join(dir, "runtime.json")); err == nil {
		_ = json.Unmarshal(data, &s.Runtime)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "mappings.json")); err == nil {
		_ = json.Unmarshal(data, &s.Mappings)
	}
	return s
}

func (s *State) write(name string, v any) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(s.dir, name), data, 0o644)
}

// SaveConfig 落盘配置。
func (s *State) SaveConfig() { s.mu.Lock(); defer s.mu.Unlock(); s.write("config.json", s.Config) }

// SaveRuntime 落盘运行时记忆。
func (s *State) SaveRuntime() { s.mu.Lock(); defer s.mu.Unlock(); s.write("runtime.json", s.Runtime) }

// SaveMappings 落盘映射表。
func (s *State) SaveMappings() { s.mu.Lock(); defer s.mu.Unlock(); s.write("mappings.json", s.Mappings) }

// SetBase 更新主程序 base（前端每次调用端点都会带上；变了才落盘）。
func (s *State) SetBase(base string) {
	if base == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Runtime.Base != base {
		s.Runtime.Base = base
		s.write("runtime.json", s.Runtime)
	}
}

// SetLastTurn 登记「IM 发起的进行中轮次」（每次注入时覆盖，恢复窗口内有效）。
func (s *State) SetLastTurn(platform, chatID, sessionID string, baseline int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Runtime.LastTurn = &LastTurnInfo{
		Platform: platform, ChatID: chatID, SessionID: sessionID,
		Baseline: baseline, At: time.Now().Unix(), Until: time.Now().Add(2 * time.Hour).Unix(),
	}
	s.write("runtime.json", s.Runtime)
}

// ClearLastTurn 轮次完成（正文已回发）后清除登记。
func (s *State) ClearLastTurn(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Runtime.LastTurn != nil && s.Runtime.LastTurn.SessionID == sessionID {
		s.Runtime.LastTurn = nil
		s.write("runtime.json", s.Runtime)
	}
}

// GetLastTurn 读登记（无或已过期返回 nil）。
func (s *State) GetLastTurn() *LastTurnInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	lt := s.Runtime.LastTurn
	if lt == nil || time.Now().Unix() > lt.Until {
		return nil
	}
	return lt
}

// WhitelistLookup 查白名单（platform+userID）。返回条目与是否命中。
func (s *State) WhitelistLookup(platform, userID string) (WhitelistEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, w := range s.Config.Whitelist {
		if w.Platform == platform && w.UserID == userID {
			return w, true
		}
	}
	return WhitelistEntry{}, false
}

// WhitelistAdd 加白（已存在则更新名字/角色）。
func (s *State) WhitelistAdd(e WhitelistEntry) {
	e.AddedAt = time.Now().Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.Config.Whitelist {
		if s.Config.Whitelist[i].Platform == e.Platform && s.Config.Whitelist[i].UserID == e.UserID {
			s.Config.Whitelist[i].Name = e.Name
			if e.Role != "" {
				s.Config.Whitelist[i].Role = e.Role
			}
			s.write("config.json", s.Config)
			return
		}
	}
	if e.Role == "" {
		e.Role = "user"
	}
	s.Config.Whitelist = append(s.Config.Whitelist, e)
	s.write("config.json", s.Config)
}

// WhitelistRemove 移除白名单条目。
func (s *State) WhitelistRemove(platform, userID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.Config.Whitelist[:0]
	removed := false
	for _, w := range s.Config.Whitelist {
		if w.Platform == platform && w.UserID == userID {
			removed = true
			continue
		}
		out = append(out, w)
	}
	s.Config.Whitelist = out
	if removed {
		s.write("config.json", s.Config)
	}
	return removed
}

// MappingGet 查 chat 映射。
func (s *State) MappingGet(platform, chatID string) (Mapping, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.Mappings[platform+":"+chatID]
	return m, ok
}

// MappingSet 写 chat 映射并落盘。
func (s *State) MappingSet(platform, chatID string, m Mapping) {
	m.LastActive = time.Now().Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Mappings[platform+":"+chatID] = m
	s.write("mappings.json", s.Mappings)
}

// MappingDrop 删 chat 映射（/unbind、/new 用）。
func (s *State) MappingDrop(platform, chatID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.Mappings, platform+":"+chatID)
	s.write("mappings.json", s.Mappings)
}
