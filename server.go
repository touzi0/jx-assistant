package main

import (
	"context"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web
var webFS embed.FS

var appVersion = "20261013-1" // 版本号体系：日期-序号（同日发多版用 -2 -3；旧写法 20261010V2 由 update.go 兼容识别）。打包脚本经 -X main.appVersion 注入实际版本，保证与安装包一致

// App 持有配置与会话存储，是所有 HTTP 处理器的宿主。
type App struct {
	Cfg              *Config
	CfgPath          string
	Store            *Store
	Ctx              *ContextEngine       // 上下文引擎：组装请求材料 + 上下文事件总线（contextengine.go）
	Plugins          *PluginRegistry      // DSH 插件兼容层实现（adapters.go：插件兼容层/ + adapter_*.go）
	Layers           *PluginLayerRegistry // 插件兼容层注册表：主体发现的全部插件体系（pluginlayers.go）
	Components       *ComponentRegistry
	SessionCX        *sessionCXRegistry  // 会话级组件/插件开关覆盖（sessioncx.go：优先于全局开关，按会话存）
	CCPlugins        *CCPluginRegistry   // Claude Code 插件兼容层实现（ccplugin*.go）
	MCPServers       *MCPServersRegistry // 独立 MCP 服务器注册表（mcpservers*.go）：用户直连 MCP 服务
	Todos            *todoScheduler      // 待办与定时任务：组件 组件/todo-scheduler 的宿主半边（todo.go）
	Bridge           *bridgeManager      // 声明式组件桥（componentbridge.go）：manifest workers 的通用宿主
	static           fs.FS               // 前端静态资源：发布用内嵌副本，开发（-webdir）指向磁盘目录
	apiMux           *http.ServeMux      // call_api 进程内直调用的完整路由缓存（callapi.go，懒建）
	apiMetas         []apiMeta           // 对 AI 开放的接口目录（注册顺序，callapi.go）
	apiMetaByPattern map[string]apiMeta  // pattern→ 元数据（callapi.go，与 apiMetas 同源）
	apiCatalogCache  string              // 完整目录文本的渲染缓存（注册表启动后不变，callapi.go）
	apiMetaMu        sync.Mutex          // 上述字段的锁（registerRoutes 期间不与 a.mu 互斥）

	mu                  sync.Mutex
	sessLocks           map[string]*sync.Mutex
	compactMu           sync.Mutex                   // 规则自动压缩的 token 用量基线锁（context.go）
	compactUsage        map[string]*compactUsageMark // 会话id → 最近 usage 与压缩基线（间隔制 token 模式的触发依据，context.go）
	compactRunMu        sync.Mutex                   // 手动模型摘要压缩的会话级互斥锁（server.go）
	compactRunning      map[string]bool              // 会话id → 后台模型摘要进行中（拦截重复点火；前端「后台压缩中」状态同源）
	runMu               sync.Mutex
	runners             map[string]*sessionRun  // 正在执行的会话（含后台派发）
	mgrTurns            map[string]mgrTurnGrant // 经理代批的轮次级授权（mgrnotify.go）：会话id → 授权的那一轮；runMu 保护
	mgrTurnGen          map[string]int64        // 经理代批授权的撤销代数（mgrnotify.go）：用户亲发消息递增，晚到的旧授权作废；runMu 保护
	permMu              sync.Mutex
	grants              map[string]*Grant        // 授权凭证（perm.go）
	approvals           map[string]*Approval     // 等待用户决定的越权审批（perm.go）
	permNotes           map[string]string        // 待落快照的「权限变更」注记（perm.go，env 通道）
	observedFiles       sync.Map                 // 会话内已观察文件集（观察策略，perm.go）
	skillGuideOnce      sync.Map                 // 会话内已随工具结果附带过 SKILL.md 指南的技能（key: 会话id\x00技能id，tool_docs.go 的 appendSkillGuide）
	questions           map[string]*UserQuestion // 等待用户回答的提问/计划审批（interact.go）
	jobsMu              sync.Mutex
	jobs                map[string]*jobRun // 会话内后台作业（jobs.go）
	bridgeMu            sync.Mutex
	bridgeTokens        map[string]*bridgeToken // run_python 工具桥的一次性凭证（bridge.go）
	bridgeWaits         map[string]*bridgeWait  // 桥派子任务的回报收集表（bridge.go）
	protectPaths        []string                // 助手自身配置/数据目录，任何模式禁访问
	skillsMu            sync.Mutex
	skillsReady         bool   // 技能目录首次解析后置位（SkillsDir，见 skills.go）
	skillsDirOurs       string // 已解析的可写技能主目录（App 级缓存，避免跨实例污染）
	skillsRODir         string // 只读技能源（包内随包分发的 技能/；仅安装目录只读时有值，见 skills.go）
	marketMu            sync.Mutex
	marketCache         marketCacheEntry // 市场清单拉取缓存（60s，见 market.go）
	remoteMu            sync.Mutex
	remotes             map[string]*remoteClient // SSH 远程连接池（remote.go）
	listenPort          int                      // 本机监听端口（远程中继的桥接目标，热重启连接用）
	remoteCtlMu         sync.Mutex
	remoteCtlCancel     context.CancelFunc // 中继连接存活句柄（nil=未运行，remoteaccess.go）
	shellEpochMu        sync.Mutex
	shellEpoch          int64 // 远程外壳版本代数：「关于」页一键清缓存按钮递增（remoteaccess.go，落盘 data/shell-epoch.json）
	evtMu               sync.Mutex
	subscribers         map[chan Event]bool // /api/events 的订阅者
	// 传输进度条（transfer.go）：当前传输会话与分段进度。下载热更分块、
	// 完整安装包、远程页面取文件都汇到这里，事件名统一 transfer。
	transferMu sync.Mutex
	transfer   *transferSession
	syncFailMu          sync.Mutex
	syncFails           int // 公司服务端连续失联轮数（sync.go：连续 2 轮自动停用公司通道）
	pendMu              sync.Mutex
	pendingSteer        map[string][]*PendingMsg // 执行中会话的插话（下一次调用模型前生效）
	pendingQueue        map[string][]*PendingMsg // 执行中会话的排队（本轮结束后作为独立一轮发送）
	queuePaused         map[string]bool          // 会话队列是否暂停（暂停后本轮结束不自动续发；恢复时空闲即接着发）
	pendVer             map[string]int64         // 会话待生效队列的变更版本号（锁内递增，随快照下发）：前端据此丢弃晚到的旧快照，防「插话已排水、旧快照回放又画出虚线框」
	errMu               sync.Mutex
	runErrors           map[string]runErr // 会话最近一次失败原因（前端输入框上方报错条 + 重试）；内存缓存，落库在 meta 表 sessdata:runerror:<id>
	stopWatchdog        time.Duration     // 停止看门狗：协作取消后等多久仍未收口就强制终结（runtime.go watchStop）
	steerToolWait       time.Duration     // 插话遇到工具执行：宽限这么久还没结束才取消工具步（runtime.go scheduleSteerAbort）
	steerToolKillWait   time.Duration     // 插话取消工具步后仍不返回的补刀等待（按 PID 强杀工具子进程）
	streamKillMu        sync.Mutex
	streamKills         map[string]func() // 会话 → 在跑模型流的强制断开器（llm.go 注册，停止看门狗硬终结时调用）
	osOnce              sync.Once
	osDesc              string // 环境快照用的系统描述（Windows 版本 + PowerShell 版本，探测一次缓存）
	selfOnce            sync.Once
	selfExe             string // 引擎程序绝对路径（os.Executable，探测一次缓存；系统提示词用）
	selfPromptMu        sync.Mutex
	skillRTPrompt       string // 内置技能运行时段（技能/_runtime/python 绝对路径，探测一次缓存；系统提示词用；runtime 块落地后可换，读写走 selfPromptMu）
	browserMu           sync.Mutex
	browsersEmbedded    map[string]*BrowserHost  // 无头 chromedp 宿主：网页形态的内嵌目标，按会话隔离（""=共享；browser_host.go，惰性创建）
	browsersHeaded      map[string]*BrowserHost  // 有头独立窗口宿主：按会话隔离（""=共享；browser_host.go，惰性创建）
	browserActive       map[string]browserTarget // 工具作用目标：每会话最近一次 browser_open 选定的实例（键=browserProfileKey）
	browserUserClosedAt map[string]time.Time     // 用户在右栏 ✕ 关闭浏览器页面的时刻，按会话记账（键=browserProfileKey，browserMu 保护）：browser_* 报「未在运行」时据此区分为用户主动关闭（非崩溃）；browserFor 重新打开时清零
	browserAIOpened    map[string]bool           // 该会话内嵌实例里当前的页面是 AI 用 browser_open 打开的（键=browserProfileKey，只有 AI 打开的会话在表里）：右栏 ✕ 只在此时向模型投【用户关闭浏览器】注记——用户自己打开/导航过的页面，关了也不关 AI 的事（userstops.go）；用户路径打开或任一方关闭内嵌实例即清

	// 原生桌面壳的会话面板集合：右栏浏览器每个会话
	// 一个独立 WebView2 实例与 profile（登录态/页面互不串台，与有头独立
	// 窗口的会话隔离同款约定）。panelDispatch/panelMainWnd 是当前前端窗口
	// 的 UI 线程投递与 HWND（每轮前端热重启时整体换新）；panelVisible 记
	// 当前显示中的面板键——同一时刻只显示一个会话的面板，其余收屏外。
	// 非桌面形态（网页/远程）这些字段全为零值，不参与路由。
	panelMu       sync.Mutex
	panelDispatch func(f func())
	panelMainWnd  uintptr
	panels        map[string]browserTarget // 键=browserProfileKey（""=共享面板，兼容无会话上下文的入口）
	panelVisible  string
	// panelOverlayYield HTML 浮层让位标记（atomic；handleBrowserPanelOverlay 写，
	// 面板 applyRectOnUI/reassertTopOnUI 读）：桌面壳里 HTML 无法浮于原生浏览器
	// 面板之上，设置等全屏 .modal 打开期间=1——面板 Z 序压到主 WebView2 之下，
	// 浮层完整显示；关闭恢复提顶。App 级而非面板级：浮层开着时才惰性创建的面板
	// 首次落位同样让位；前端热重启（panelFrontendReset）整体清零复位。
	panelOverlayYield int32

	// 远程帧镜像缓存（handleBrowserFrame）：右栏浏览器画面按会话缓存最后一帧
	// （内容指纹去重 + 最小间隔节流），远程端轮询命中缓存就不再截图。
	frameMu    sync.Mutex
	frameCache map[string]*browserFrameEntry // 键=browserProfileKey

	// 桌面壳（runDesktop）注入的右侧栏截图通道（panelshot_windows.go）：
	// shellEval 往主界面注入 JS、panelViewCh 收回右栏矩形回传，shellWnd 是
	// 主窗口 HWND（客户区原点换算屏幕坐标用）。非桌面形态全为零值。
	shellEval   func(string)
	shellWnd    uintptr
	panelViewCh chan panelViewReport
	// 桌面壳服务地址（http://127.0.0.1:端口）：独立窗口按它拼会话页地址
	// （desktop_popout_windows.go），非桌面形态为空。
	shellBaseURL string
}

func NewApp(cfg *Config, cfgPath, webDir string) (*App, error) {
	store, err := NewStore(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	static, err := fs.Sub(webFS, "web")
	if err != nil {
		return nil, err
	}
	if webDir != "" {
		if info, err := os.Stat(webDir); err != nil || !info.IsDir() {
			return nil, fmt.Errorf("webdir 不可用（需为存在的目录）: %s", webDir)
		}
		static = os.DirFS(webDir)
	}
	plugins := InitPlugins("插件兼容层", "插件", filepath.Join(cfg.DataDir, "plugins.json"))
	status := plugins.List()
	adapted := 0
	for _, s := range status {
		if s.Adapted {
			adapted++
		}
	}
	log.Printf("[插件] 适配器 %d 个（启用 %d），未适配原件 %d 个", adapted, len(plugins.Assets()), len(status)-adapted)
	components := InitComponents(componentsRootDir(cfg.DataDir), filepath.Join(cfg.DataDir, "components.json"))
	nComp := 0
	for _, c := range components.List() {
		if c.Enabled {
			nComp++
		}
	}
	log.Printf("[组件] 发现 %d 个（启用 %d）", len(components.List()), nComp)
	a := &App{Cfg: cfg, CfgPath: cfgPath, Store: store, Plugins: plugins, Components: components, static: static,
		sessLocks: map[string]*sync.Mutex{},
		grants:    map[string]*Grant{}, approvals: map[string]*Approval{},
		permNotes: map[string]string{},
		questions: map[string]*UserQuestion{}, jobs: map[string]*jobRun{},
		remotes: map[string]*remoteClient{}}
	// mac 权限引导的数据锚定 + 安装后首启标记结算（permguide_darwin.go；
	// 非 darwin 为空桩——见 sysperm_other.go）。放最前：下方任何组件启动
	// 都不依赖它，但 /api/status 一旦可查就要有确定值。
	if isDarwinRuntime {
		permGuideInit(cfg.DataDir)
	}
	// 启动先结算「上次运行中因文件被占用而暂存的组件包」：此刻还没有任何组件
	// worker / 语音输入法进程起来，组件目录没人占用，替换一次就成
	// （见 update_blocks.go 的 ApplyPendingComponentBlocks）。必须排在 Bridge
	// （worker 宿主）与 main 里的 spawnVoiceType 之前。
	a.ApplyPendingComponentBlocks()
	// 会话级组件/插件覆盖（sessioncx.go）：从各会话的附属数据载入
	a.SessionCX = loadSessionCX(store)
	a.Ctx = &ContextEngine{app: a} // 上下文引擎：所有会话经它组装与记事件
	// Claude Code 插件兼容层：加载已安装插件，后台连接 MCP 服务器、装载 mods
	// （失败记日志不阻断）
	a.CCPlugins = InitCCPlugins(a, cfg.DataDir)
	a.CCPlugins.MCPStartAll()
	a.CCPlugins.ModsStartAll()
	// 独立 MCP 服务器注册表（mcpservers*.go）：只载清单不连接——连接器
	// 懒启动，模型首次调用或用户显式测试/启用时才拉起进程（启动期零
	// MCP 进程；与技能同位而非与插件同位）
	a.MCPServers = InitMCPServers(a, cfg.DataDir)
	// 主体发现插件兼容层：各层（DSH、Claude Code…）经 registerPluginLayer
	// 自注册，主体只按 PluginLayer 契约调用——统一清单与总开关走 /api/plugins，
	// 主体不认识任何具体插件格式
	a.Layers = discoverPluginLayers(a)
	layerNames := []string{}
	for _, l := range a.Layers.Layers() {
		layerNames = append(layerNames, l.Info().Name)
	}
	log.Printf("[插件] 主体发现 %d 个插件兼容层：%s", len(layerNames), strings.Join(layerNames, "、"))
	// 受保护路径与各运行时注册表的初始化统一在 initRuntime（见 runtime.go）
	a.initRuntime()
	// 技能可见性全模式契约自检：任何模式丢了技能清单注入或 read_skill，
	// 直接拒绝启动（见 skill_manager.go 的 assertSkillVisibility）
	a.assertSkillVisibility()
	// 工作模式清单自检：chatModes（人工新建会话的可选模式）里每个值都必须
	// 是已知会话模式——前端下拉与 dispatch_task 的 mode 取值都照这份清单，
	// 出现建不出来的模式即拒绝启动（见 chatmodes.go 的 assertChatModes）
	assertChatModes()
	// 求助通道自检：request_manager 只挂执行模式，AI 助理主管/aux 不得有（见
	// requestmgr.go 的 assertManagerChannel）
	a.assertManagerChannel()
	// 迁移任务（Flyway 式账本）：一次性清理/搬家在这里跑，执行过记账不再跑
	a.runMigrations()
	// 用户入口自愈（后台、幂等）：桌面/开始菜单快捷方式不依赖安装形态补齐
	// （2026-11-20 换名事故：绿色目录机器换名后没有任何入口）
	go ensureProductShortcuts()
	a.recoverInterrupted()
	// 交付队列崩溃残留兜底：上一进程若死在执行中（running），复位回 pending
	// 并统一重放——登记过的交付不能因为重启就丢
	if n := a.Store.ResetStuckJobs(); n > 0 {
		log.Printf("[交付] 启动恢复：%d 条中断的交付作业已复位待执行", n)
	}
	go a.flushDeliveries("")
	// 待办与定时任务：载入清单并起调度循环（组件关掉时整拍跳过，见 todo.go）
	a.Todos = newTodoScheduler(a)
	// 声明式组件桥（componentbridge.go）：manifest 声明 workers 的组件后端通用宿主
	a.Bridge = newBridgeManager(a)
	// 演示记录器随录随转：把语音组件的本地识别 worker 接给录制器（voiceasr.go；
	// 组件停用时调用报错、优雅降级为纯录音）
	recorderASR = a.transcribeWavBytes
	// 停录后后台识别收尾（停录不等识别）：在途段转完后重建 INDEX.md（把字幕并进
	// 对照表）并广播 demo_record_transcribed——前端据此把输入框上方材料卡的
	// 「语音转写中」换成「字幕 n 段」，通知正文按最终实况重生成
	recorderASRDone = func(stats *recorderStats, cues int) {
		final := *stats
		final.ASRPending, final.Cues = false, cues
		_ = buildRecorderIndex(&final)
		a.broadcast(Event{Type: "demo_record_transcribed", Output: filepath.ToSlash(stats.Dir),
			Data: map[string]any{"cues": cues, "note": demoRecordStopNote(&final)}})
	}
	// 文件快照保留策略：按天超龄清理 + 按会话限量驱逐（见 snapshot.go）
	go a.snapshotJanitor()
	// 遗留键看门狗（keyrelease_windows.go）：AI 用过桌面连接器后的时间窗口内
	// 轮询修饰键/鼠标键的按下状态，判为遗留（按住超阈值）即自动抬起——
	// 四个粗粒度挂点之外的最后兜底，覆盖「挂点之间的间隙里卡键」的场景。
	// 同一周期顺带键账本轮询（keyheld.go：账本变化广播 keyboard_held）。
	a.startStuckKeyWatchdog()
	// 会话浏览器 profile 的按天回收（见 browser_cleanup.go）：启动先跑一轮，之后每天
	go a.browserProfileJanitor()
	// 公司接入自动同步（sync.go）：跟随服务端变化（模型/公司名/地址迁移）
	go startCompanySyncer(a)
	// 公司通道 内网/外网 状态翻转的通知（llm.go setAltPreferred）：广播 providers
	// 事件，模型菜单徽标与设置页状态即时刷新（不挂则要等前端下次拉取才跟上）。
	altPrefNotify = func(providerID string, preferAlt bool) {
		if providerID != wizardProviderID {
			return
		}
		a.broadcast(Event{Type: "providers"})
	}
	// 远程外壳版本代数恢复（一键清缓存的计数，remoteaccess.go）
	a.loadShellEpoch()
	return a, nil
}

// sessionModes 是会话模式全集（单一事实源）：建会话校验（handleCreateSession）
// 与启动自检（assertSkillVisibility）共用。新增模式必须加进本列表——自检会
// 逐模式强制「技能清单注入 + read_skill 在场」的全模式契约，漏加即启动炸响。
var sessionModes = []string{"assistant", "aux", "office", "coding", "beginner-coding", "task", "skill-create"}

// modeKnown 判断模式是否在 sessionModes 全集里。
func modeKnown(m string) bool {
	for _, x := range sessionModes {
		if x == m {
			return true
		}
	}
	return false
}

// sessLock 保证同一会话同一时刻只有一轮主循环在运行；
// 不同会话（含 AI 助理主管派发的子会话）互不阻塞。
func (a *App) sessLock(id string) *sync.Mutex {
	a.mu.Lock()
	defer a.mu.Unlock()
	l, ok := a.sessLocks[id]
	if !ok {
		l = &sync.Mutex{}
		a.sessLocks[id] = l
	}
	return l
}

func (a *App) Routes() http.Handler {
	mux := http.NewServeMux() // 前端每次新建；call_api 直调走 apiMuxOf 的缓存
	a.registerRoutes(mux)
	return mux
}

// registerRoutes 注册全部 HTTP 路由。前端（Routes，每次新建）与 call_api 的
// 进程内直调（apiMuxOf，缓存复用）共用同一份注册，行为完全一致；对 AI 开放
// 的接口用 a.apiRoute 带元数据注册（目录即注册的副产品，见 callapi.go）。
func (a *App) registerRoutes(mux *http.ServeMux) {
	// mux 由调用方传入：前端 Routes() 与 call_api 的 apiMuxOf() 共用本注册
	a.apiRoute(mux, "GET /api/status", a.handleStatus, apiMeta{Summary: "服务状态（版本、运行形态、远程接入、更新等）", Perm: permReadOnly})
	// 系统权限一键跳转（mac 专属）：打开系统设置的辅助功能/屏幕录制面板。
	// 仅 darwin 注册——非 darwin 平台的 call_api 目录与路由表都不出现这条
	//（Windows 的接口目录零变化）。
	if isDarwinRuntime {
		a.apiRoute(mux, "POST /api/sysperms/open", a.handleSysPermOpen, apiMeta{Summary: "打开系统设置的对应隐私面板（一键跳转授权）", Params: "target=accessibility|screencapture", Perm: permReadOnly})
		// 首启权限引导（permguide_darwin.go）：主动申请（触发系统弹窗——
		// 文件夹逐目录读 / CGRequestScreenCaptureAccess）与忽略标记。申请
		// 动作只弹窗不代改授权（点「允许」永远由用户亲手完成），弹窗本身
		// 显示在用户屏幕上、可拒绝——AI 经 call_api 调用也无破坏面，与
		// /open 同档（permReadOnly）。
		a.apiRoute(mux, "POST /api/sysperms/request", a.handleSysPermRequest, apiMeta{Summary: "主动申请系统权限（触发系统授权弹窗；仅 macOS）", Params: "target=folders|screencapture", Perm: permReadOnly})
		a.apiRoute(mux, "POST /api/sysperms/guide", a.handleSysPermGuide, apiMeta{Summary: "权限引导的忽略/重置标记（仅 macOS）", Params: "action=dismiss|reset；dismiss 带 missing=当前缺失项数组", Perm: permReadOnly})
	}
	mux.HandleFunc("GET /api/display-mode", a.handleGetDisplayMode)
	mux.HandleFunc("POST /api/display-mode", a.handleSetDisplayMode)
	a.apiRoute(mux, "GET /api/search/title", a.handleSearchTitle, apiMeta{Summary: "按标题搜会话", Params: "q=关键词；scope 可选范围", Perm: permReadOnly})
	a.apiRoute(mux, "GET /api/search/content", a.handleSearchContent, apiMeta{Summary: "按内容搜会话", Params: "q=关键词", Perm: permReadOnly})
	a.apiRoute(mux, "GET /api/config", a.handleGetConfig, apiMeta{Summary: "读全局配置（Key 已掩码）", Perm: permReadOnly})
	a.apiRoute(mux, "POST /api/config", a.handleSetConfig, apiMeta{Summary: "改全局配置", Params: "要改的字段（providers 之外的一般项）", Perm: permFull, Danger: "修改全局配置，影响所有会话"})
	// 语音输入法联动（voicetype_link.go）：把听写快捷键与主题色写进 voicetype.json，
	// 独立语音输入法（VoiceTypeGo）读它——它读不到本页 localStorage，也不该读 config.json。
	a.apiRoute(mux, "POST /api/voicetype/link", a.handleVoicetypeLink, apiMeta{Summary: "同步听写快捷键/主题色给独立语音输入法", Params: "main、sub（键名数组）、accentColor、textColor，均可选", Perm: permReadOnly})
	// 最近语音记录（voicetype_history.go）：输入法落档的原始语音+文字+结果，
	// 设置页「语音」底下展示，支持试听/复制/重新识别。
	a.apiRoute(mux, "GET /api/voicetype/history", a.handleVoicetypeHistory, apiMeta{Summary: "最近语音记录（独立输入法 history.json）", Perm: permReadOnly})
	a.apiRoute(mux, "GET /api/voicetype/history/wav", a.handleVoicetypeHistoryWav, apiMeta{Summary: "第 i 条记录的原始语音（wav，试听）", Params: "i=序号", Perm: permReadOnly})
	a.apiRoute(mux, "POST /api/voicetype/history/reidentify", a.handleVoicetypeHistoryReidentify, apiMeta{Summary: "重新识别第 i 条记录", Params: "i=序号；输入法在跑则交它做（走完整分发）", Perm: permReadOnly})
	a.apiRoute(mux, "GET /api/models", a.handleModels, apiMeta{Summary: "模型清单（全部渠道）", Perm: permReadOnly})
	// 用户记忆（组件 user-memory，usermemory.go）：设置页与 AI 助理主管（call_api
	// 整文件通道）共用；未启用时 404。
	a.apiRoute(mux, "GET /api/user-memory", a.handleUserMemoryGet, apiMeta{Summary: "读用户记忆（用户称呼/身份与喜好/AI 名字/AI 身份/对话气泡颜色）", Perm: permReadOnly})
	a.apiRoute(mux, "POST /api/user-memory", a.handleUserMemorySet, apiMeta{Summary: "按字段保存用户记忆（未给出的字段保持不变，各字段上限 1000 字自动截断）", Params: "userName、userMemory、aiName、aiIdentity、bubbleColor 均可选", Perm: permWorkspace})
	a.apiRoute(mux, "POST /api/llm/ask", a.handleLLMAsk, apiMeta{Summary: "独立单轮模型调用（一次请求一次输出，不进会话上下文）", Params: "system、user、session 可选（跟随该会话的模型）", Perm: permWorkspace})
	a.apiRoute(mux, "GET /api/modes", a.handleChatModes, apiMeta{Summary: "工作模式清单（新建会话可选的模式）", Perm: permReadOnly}) // 工作模式清单（chatmodes.go）：模式下拉与 dispatch_task 的 mode 参数同一数据源
	mux.HandleFunc("GET /api/tool-labels", a.handleToolLabels) // 工具显示名映射（toollabels.go）：前端取词的唯一出处，纯界面表、不进 apiRoute
	mux.HandleFunc("POST /api/providers", a.handleUpsertProvider)
	mux.HandleFunc("POST /api/providers/toggle", a.handleToggleProvider)
	mux.HandleFunc("POST /api/providers/delete", a.handleDeleteProvider)
	mux.HandleFunc("POST /api/providers/test", a.handleTestProvider)
	mux.HandleFunc("POST /api/providers/fetch", a.handleFetchModels)
	a.apiRoute(mux, "GET /api/sessions", a.handleListSessions, apiMeta{Summary: "会话列表", Params: "parent=按父会话查子对话", Perm: permReadOnly})
	a.apiRoute(mux, "POST /api/sessions", a.handleCreateSession, apiMeta{Summary: "新建会话", Params: "mode/workspace/title/provider/model/permission/planMode/quickChat/parent/inheritContext 等", Perm: permWorkspace})
	a.apiRoute(mux, "GET /api/sessions/{id}", a.handleGetSession, apiMeta{Summary: "会话详情（meta/消息/运行态/排队/最近错误）", Params: "tail=N 最近 N 条（缺省 1000，不再全量）；before_seq=S&limit=N 取更早一批；after_seq=S 只取增量", Perm: permReadOnly})
	a.apiRoute(mux, "GET /api/sessions/{id}/run", a.handleSessionRun, apiMeta{Summary: "会话运行态（轻量，不带消息）：是否在执行/排队/最近错误/最后一条用户发言", Perm: permReadOnly})
	a.apiRoute(mux, "GET /api/sessions/{id}/inherit", a.handleSessionInherit, apiMeta{Summary: "子对话承接段的更早历史（懒加载，只读）", Params: "before_seq=父会话游标、limit≤500（缺省 200）", Perm: permReadOnly})
	a.apiRoute(mux, "GET /api/sessions/{id}/messages", a.handleSessionMessages, apiMeta{Summary: "会话消息轻量文本列表", Params: "role 过滤（如 user）、limit 从最新往回收", Perm: permReadOnly})
	a.apiRoute(mux, "PATCH /api/sessions/{id}", a.handlePatchSession, apiMeta{Summary: "改会话设置", Params: "title/model/provider/permission/thinking/archived/unread 等", Perm: permWorkspace})
	a.apiRoute(mux, "DELETE /api/sessions/{id}", a.handleDeleteSession, apiMeta{Summary: "删除会话（历史不可恢复）", Perm: permWorkspace, Danger: "删除会话及其全部历史，不可恢复"})
	a.apiRoute(mux, "POST /api/sessions/{id}/chat", a.handleChat, apiMeta{Summary: "向会话发一条消息（异步执行）", Params: "content=正文", Perm: permWorkspace})
	mux.HandleFunc("GET /api/sessions/{id}/stream", a.handleSessionStream)
	a.apiRoute(mux, "POST /api/sessions/{id}/stop", a.handleStop, apiMeta{Summary: "停止会话当前执行（先协作取消，3 秒未收口自动强制终结）", Perm: permWorkspace})
	a.apiRoute(mux, "POST /api/sessions/{id}/retry", a.handleRetry, apiMeta{Summary: "失败后重试：不重复落库用户消息，带着当前上下文再跑一轮（报错条「重试 / 重试连接」）", Perm: permWorkspace})
	a.apiRoute(mux, "POST /api/sessions/{id}/retract", a.handleRetract, apiMeta{Summary: "整条撤回一条用户消息及其之后的记录（执行中撤回插话＝模型从插话前接着做）", Params: "seq、force", Perm: permWorkspace})
	a.apiRoute(mux, "POST /api/sessions/{id}/interject", a.handleInterject, apiMeta{Summary: "执行中发消息（插话/排队）", Params: "content、mode=steer|queue", Perm: permWorkspace})
	a.apiRoute(mux, "POST /api/sessions/{id}/pending", a.handlePending, apiMeta{Summary: "排队坞操作", Params: "action=remove|steer|move|pause|resume", Perm: permWorkspace})
	a.apiRoute(mux, "POST /api/sessions/{id}/compact", a.handleCompact, apiMeta{Summary: "手动压缩会话历史为摘要（模型摘要后台执行，立即返回）", Params: "upTo=压缩到哪条", Perm: permWorkspace})
	// 右键上下文菜单「提前自动压缩」：对当前会话手动点火一次自动压缩线路
	//（autoCompactKick，按设置的压缩方式选路），与上面的手动全量压缩是
	// 并存的两条线路。
	a.apiRoute(mux, "POST /api/sessions/{id}/autocompact", a.handleAutoCompact, apiMeta{Summary: "提前自动压缩：不等阈值到点，按设置的压缩方式与保留字数手动点火一次自动压缩线路", Perm: permWorkspace})
	// 设置 · 对话历史与压缩：AI 助理主管主对话按「版本」管理（见 assistant_versions.go）。
	// 当前是哪一版由库里的指针决定，前端只照版本清单显示与切换；压缩固定走
	// 模型摘要；清空只作用于当前这一版（设置页已换成「新建一版」，接口留着）。
	a.apiRoute(mux, "GET /api/assistant/versions", a.handleAssistantVersions, apiMeta{Summary: "AI 助理主管主对话的版本清单（当前版本/消息数/最后更新）", Perm: permReadOnly})
	a.apiRoute(mux, "POST /api/assistant/versions/new", a.handleAssistantVersionNew, apiMeta{Summary: "新建一版 AI 助理主管主对话（从零开始，老版本保留）", Perm: permWorkspace})
	a.apiRoute(mux, "POST /api/assistant/versions/switch", a.handleAssistantVersionSwitch, apiMeta{Summary: "切换 AI 助理主管主对话的当前版本", Params: "sessionId", Perm: permWorkspace})
	a.apiRoute(mux, "POST /api/assistant/compact", a.handleAssistantCompact, apiMeta{Summary: "压缩 AI 助理主管主对话当前版本的历史", Perm: permWorkspace})
	a.apiRoute(mux, "POST /api/assistant/clear", a.handleAssistantClear, apiMeta{Summary: "清空 AI 助理主管主对话当前版本的历史", Perm: permFull, Danger: "清空当前版本总控主对话的全部历史，不可恢复"})
	a.apiRoute(mux, "GET /api/sessions/{id}/progress", a.handleGetProgress, apiMeta{Summary: "会话进度清单", Perm: permReadOnly})
	a.apiRoute(mux, "POST /api/sessions/{id}/stop-child", a.handleStopChild, apiMeta{Summary: "停止会话的一个运行中程序（进度面板停止按钮）", Params: "id=程序 id（job-*/child-*）", Perm: permWorkspace})
	a.apiRoute(mux, "GET /api/sessions/{id}/plans", a.handleListPlans, apiMeta{Summary: "会话提交过的计划清单", Perm: permReadOnly})
	a.apiRoute(mux, "POST /api/sessions/{id}/plans/export", a.handleExportPlan, apiMeta{Summary: "把计划导出为工作区 md 文件", Params: "seq 可选", Perm: permWorkspace})
	a.apiRoute(mux, "GET /api/sessions/{id}/context", a.handleContextStats, apiMeta{Summary: "上下文用量统计", Perm: permReadOnly})
	mux.HandleFunc("GET /api/sessions/{id}/export", a.handleExport)
	mux.HandleFunc("POST /api/sessions/{id}/upload", a.handleUpload)
	mux.HandleFunc("GET /api/events", a.handleEvents)
	mux.HandleFunc("GET /api/p2p-shell", a.handleP2PShell)
	// 对话分享（shares.go）：/share/<对话号>/<短密钥> 访客页 + /api/share/<对话号>/<短密钥>/…
	// 访客作用域（只有这一撮路由存在——别的接口在分享作用域里根本不存在，404）。
	// 不进 apiRoute 目录（AI 的 call_api 调不到）；主人侧的分享管理接口同样不进。
	mux.HandleFunc("GET /share/{sid}/{secret}", a.handleSharePage)
	mux.HandleFunc("GET /api/share/{sid}/{secret}", a.handleShareInfo)
	mux.HandleFunc("GET /api/share/{sid}/{secret}/session", a.handleShareSession)
	mux.HandleFunc("GET /api/share/{sid}/{secret}/run", a.handleShareRun)
	mux.HandleFunc("GET /api/share/{sid}/{secret}/stream", a.handleShareStream)
	mux.HandleFunc("GET /api/share/{sid}/{secret}/events", a.handleShareEvents)
	mux.HandleFunc("POST /api/share/{sid}/{secret}/chat", a.handleShareChat)
	mux.HandleFunc("POST /api/share/{sid}/{secret}/interject", a.handleShareInterject)
	mux.HandleFunc("POST /api/share/{sid}/{secret}/stop", a.handleShareStop)
	mux.HandleFunc("GET /api/share/{sid}/{secret}/question", a.handleShareListQuestions)
	mux.HandleFunc("POST /api/share/{sid}/{secret}/question", a.handleShareResolveQuestion)
	mux.HandleFunc("GET /api/share/{sid}/{secret}/attachment", a.handleShareAttachment)
	mux.HandleFunc("GET /api/sessions/{id}/shares", a.handleListShares)
	mux.HandleFunc("POST /api/sessions/{id}/shares", a.handleCreateShare)
	mux.HandleFunc("POST /api/shares/revoke", a.handleRevokeShare)
	mux.HandleFunc("GET /api/shell-hash", a.handleShellHash)
	mux.HandleFunc("POST /api/shell-bump", a.handleShellBump)     // 远程端缓存兜底清零：外壳代数 +1（原「关于」页按钮已撤，接口留着给 call_api/排障用）
	mux.HandleFunc("POST /api/webrtc-offer", a.handleWebRTCOffer) // P2P 直连信令：SDP 换 answer（p2pdirect.go，DataChannel 鉴权另过 auth 帧）
	mux.HandleFunc("POST /api/feedback", a.handleFeedbackCreate)
	mux.HandleFunc("POST /api/open-folder", a.handleOpenFolder)
	// 把主窗口顶到用户眼前（提醒触发时后端已直接调用同一实现；这个入口给
	// 前端/自测用，flashOnly=true 只走任务栏闪烁 + 托盘通知那条兜底路径）
	mux.HandleFunc("POST /api/desktop/front", a.handleDesktopFront)
	mux.HandleFunc("POST /api/alert/screen", a.handleAlertScreenHide)
	mux.HandleFunc("GET /api/keyboard/held", a.handleKeyboardHeld)   // 当前被按住的键（AI 账本，keyheld.go）
	mux.HandleFunc("POST /api/keyboard/release", a.handleKeyboardRelease) // 一键释放 AI 按住的键
	mux.HandleFunc("GET /api/pick-folder", a.handlePickFolder)
	mux.HandleFunc("GET /api/pick-file", a.handlePickFile)
	a.apiRoute(mux, "POST /api/sessions/{id}/fork", a.handleFork, apiMeta{Summary: "从某条消息分支新会话", Params: "seq=分支点", Perm: permWorkspace})
	a.apiRoute(mux, "POST /api/sessions/{id}/edit", a.handleEdit, apiMeta{Summary: "改写某条用户消息并重跑", Params: "seq、content", Perm: permWorkspace})
	a.apiRoute(mux, "POST /api/sessions/{id}/file-rewind", a.handleFileRewind, apiMeta{Summary: "把文件回退到某个历史版本", Params: "path、seq", Perm: permWorkspace})
	a.apiRoute(mux, "GET /api/sessions/{id}/file-versions", a.handleFileVersions, apiMeta{Summary: "某文件的历史版本清单", Params: "path", Perm: permReadOnly})
	a.apiRoute(mux, "GET /api/sessions/{id}/file-version", a.handleFileVersion, apiMeta{Summary: "取某文件某个历史版本正文", Params: "path、seq", Perm: permReadOnly})
	// 右栏「文件」视图的编辑模式（fileedit.go）：用户手势直通，不进 call_api 目录
	//（写文件的能力留在人手——总控刻意不配写工具，不能从这里绕道拿到写入口）。
	mux.HandleFunc("GET /api/sessions/{id}/file", a.handleFileContent)
	mux.HandleFunc("POST /api/sessions/{id}/file", a.handleFileSave)
	mux.HandleFunc("POST /api/sessions/{id}/delivery/open", a.handleDeliveryOpenFile)
	mux.HandleFunc("POST /api/sessions/{id}/delivery/reveal", a.handleDeliveryReveal)
	mux.HandleFunc("GET /api/sessions/{id}/delivery/download", a.handleDeliveryDownload)
	// 桌面壳右键菜单的「在系统中打开/在文件夹中定位/在系统浏览器中打开」：
	// 用户手势链路一律直通（无工作区校验、无确认弹窗——这些路由不在
	// call_api 目录里，AI 调不到），仅保留「路径不存在」自然错误；
	// open-url 只放行 http(s)
	mux.HandleFunc("POST /api/open-url", a.handleOpenURL)
	mux.HandleFunc("POST /api/sessions/{id}/open-path", a.handleSessionOpenPath)
	mux.HandleFunc("POST /api/sessions/{id}/reveal-path", a.handleSessionRevealPath)
	// 读系统剪贴板（右键「粘贴」在桌面壳里的兜底路径：WebView2 里
	// readText 会永久挂起）。剪贴板是敏感数据：仅回环可达
	mux.HandleFunc("GET /api/clipboard", a.handleClipboardRead)
	// 前端诊断打点（见 handleDiag）：只写日志不回数据
	mux.HandleFunc("GET /api/diag", a.handleDiag)
	a.apiRoute(mux, "GET /api/approvals", a.handleListApprovals, apiMeta{Summary: "待决定的越权审批清单", Perm: permReadOnly})
	a.apiRoute(mux, "POST /api/approvals/{id}", a.handleResolveApproval, apiMeta{Summary: "审批决定", Params: "approved、always", Perm: permWorkspace})
	a.apiRoute(mux, "GET /api/questions", a.handleListQuestions, apiMeta{Summary: "待回答的提问/计划审批清单", Perm: permReadOnly})
	a.apiRoute(mux, "POST /api/questions/{id}", a.handleResolveQuestion, apiMeta{Summary: "回答提问/计划审批", Params: "answer（计划批准=__approve__、取消=__ignore__）", Perm: permWorkspace})
	a.apiRoute(mux, "POST /api/workspace/test", a.handleTestWorkspace, apiMeta{Summary: "测试 SSH 远程工作区连通性", Params: "remote 配置", Perm: permReadOnly})
	a.apiRoute(mux, "POST /api/workspace/ls", a.handleWorkspaceLs, apiMeta{Summary: "浏览远程工作区目录", Params: "remote、path", Perm: permReadOnly})
	// 已登记远程工作区（remotelist.go）：工作目录面板的远程条目
	a.apiRoute(mux, "GET /api/remotes", a.handleListRemotes, apiMeta{Summary: "已登记的 SSH 远程工作区清单（不含密码）", Perm: permReadOnly})
	a.apiRoute(mux, "POST /api/remotes", a.handleRegisterRemote, apiMeta{Summary: "登记/刷新一个 SSH 远程工作区", Params: "remote 配置", Perm: permWorkspace})
	a.apiRoute(mux, "POST /api/remotes/delete", a.handleDeleteRemote, apiMeta{Summary: "忘记一个已登记的远程工作区", Params: "key", Perm: permWorkspace})
	mux.HandleFunc("GET /attachments/", a.handleAttachment)
	mux.HandleFunc("GET /api/skills", a.handleListSkills)
	mux.HandleFunc("POST /api/skills/add", a.handleAddSkill)
	mux.HandleFunc("POST /api/skills/upload", a.handleUploadSkill)
	mux.HandleFunc("POST /api/skills/install-files", a.handleInstallSkillFiles) // 文件夹拖拽安装（multipart files+paths）
	mux.HandleFunc("POST /api/skills/toggle", a.handleToggleSkill)
	mux.HandleFunc("POST /api/skills/delete", a.handleDeleteSkill)
	a.apiRoute(mux, "GET /api/experts", a.handleListExperts, apiMeta{Summary: "子对话专家清单", Perm: permReadOnly})
	mux.HandleFunc("POST /api/experts", a.handleUpsertExpert)
	mux.HandleFunc("POST /api/experts/delete", a.handleDeleteExpert)
	a.apiRoute(mux, "POST /api/sessions/{id}/remote", a.handleSetSessionRemote, apiMeta{Summary: "设置/解除 SSH 远程工作区", Params: "remote 配置或 clear=true", Perm: permWorkspace})
	// 插件兼容层统一清单与总开关（pluginlayers.go 的各层注册）：与组件同口径
	// 开放给 call_api（?s= / session 的会话级覆盖一并可用）。
	a.apiRoute(mux, "GET /api/plugins", a.handleListPlugins, apiMeta{
		Summary: "插件清单（各兼容层的插件 + 层信息）；带 s=会话id 返回该会话的生效视图",
		Params:  "s 可选（会话id＝会话级生效视图）",
		Perm:    permReadOnly,
	})
	a.apiRoute(mux, "POST /api/plugins", a.handleSetPlugin, apiMeta{
		Summary: "开关插件（带 session＝只改该会话的覆盖，全局开关不动）",
		Params:  "id、enabled；layer 可选（层 id，缺省按 id 在全部层里唯一匹配）、session 可选（会话id＝会话级覆盖）",
		Perm:    permWorkspace,
	})
	mux.Handle("GET /_plugins/", http.HandlerFunc(a.handlePluginAsset))
	// Claude Code 插件兼容层（ccplugin*.go）：安装/开关/市场/命令清单
	mux.HandleFunc("GET /api/cc-plugins", a.handleListCCPlugins)
	mux.HandleFunc("POST /api/cc-plugins/toggle", a.handleSetCCPlugin)
	mux.HandleFunc("POST /api/cc-plugins/install", a.handleInstallCCPlugin)
	mux.HandleFunc("POST /api/cc-plugins/uninstall", a.handleUninstallCCPlugin)
	mux.HandleFunc("POST /api/cc-plugins/marketplace/add", a.handleCCMarketplaceAdd)
	mux.HandleFunc("GET /api/cc-plugins/marketplace/{id}", a.handleCCMarketplaceBrowse)
	mux.HandleFunc("GET /api/cc-plugins/commands", a.handleCCPluginCommands)
	// 独立 MCP 服务器（mcpservers*.go）：注册表；带文件的连接器包随市场安装落位（mcpinstall.go）
	mux.HandleFunc("GET /api/mcp", a.handleListMCPServers)
	mux.HandleFunc("POST /api/mcp", a.handleUpsertMCPServer)
	mux.HandleFunc("POST /api/mcp/delete", a.handleDeleteMCPServer)
	mux.HandleFunc("POST /api/mcp/test", a.handleTestMCPServer)
	mux.HandleFunc("POST /api/mcp/upload", a.handleUploadMCPServers)
	// 组件两档（内置 组件/ 与用户 组件/user/）同一套接口：清单、开关（含会话级
	// 覆盖 ?s= / session）、用户组件卸载。开放给 call_api 让 AI 助理主管能查能开关。
	a.apiRoute(mux, "GET /api/components", a.handleListComponents, apiMeta{
		Summary: "组件清单（内置组件 + 用户组件，builtin 标记归属）；带 s=会话id 返回该会话的生效视图",
		Params:  "s 可选（会话id＝会话级生效视图）；rescan=1 可选（先重扫组件目录：平时清单是纯读，重扫只挂在打开设置页）",
		Perm:    permReadOnly,
	})
	a.apiRoute(mux, "POST /api/components", a.handleSetComponent, apiMeta{
		Summary: "开关组件（带 session＝只改该会话的覆盖，全局开关不动）",
		Params:  "id、enabled；可选 session（会话id＝会话级覆盖）",
		Perm:    permWorkspace,
	})
	a.apiRoute(mux, "POST /api/components/delete", a.handleDeleteComponent, apiMeta{
		Summary: "卸载一个用户组件（组件/user/<id> 目录删除；内置组件拒绝，只能关开关）",
		Params:  "id",
		Perm:    permWorkspace,
		Danger:  "删除用户组件目录与设置，不可恢复（重装需走市场或手动放回组件/user/）",
	})
	// 会话级组件配置（合并层，见 sessioncx.go 文件头）：会话独立时组件的存储
	// 读写落在会话覆盖上，读取按「会话覆盖 > 全局值」合并——组件零改动。
	a.apiRoute(mux, "GET /api/components/cfg", a.handleComponentCfgGet, apiMeta{
		Summary: "某会话的组件配置视图（总开关 + 每组件「会话独立/跟随全局」与覆盖值）",
		Params:  "s=会话id（必填）",
		Perm:    permReadOnly,
	})
	a.apiRoute(mux, "POST /api/components/cfg", a.handleComponentCfgSet, apiMeta{
		Summary: "写/删一条会话级组件配置覆盖（组件需在该会话处于「会话独立」）",
		Params:  "session、id、key、value（缺省或 null＝删这条，回落到全局值）",
		Perm:    permWorkspace,
	})
	a.apiRoute(mux, "POST /api/components/cfg/mode", a.handleComponentCfgMode, apiMeta{
		Summary: "切换某组件在该会话是「会话独立」还是「跟随全局」（跟随＝删它的会话覆盖）",
		Params:  "session、id、on（true=会话独立 / false=跟随全局）",
		Perm:    permWorkspace,
	})
	a.apiRoute(mux, "POST /api/components/cfg/scope", a.handleComponentCfgScope, apiMeta{
		Summary: "会话级组件设置总开关（一键切全场）：开＝本对话独立，关＝清空覆盖回落全局",
		Params:  "session、on",
		Perm:    permWorkspace,
		Danger:  "关掉会清空该会话的全部组件配置覆盖（回落全局值），不可恢复",
	})
	// 组件浏览器半边资产挂在 /api/ 下（而非独立 /_components/ 前缀）：前端 cx.js
	// 统一用 fetch 拿资产，远程模式下 /api/ 前缀经 remote-boot 的 fetch 劫持自动
	// 走中继隧道——旧 /_components/ 标签相对网关 origin 解析必 404，远程组件全体消失
	mux.Handle("GET /api/components/", http.HandlerFunc(a.handleComponentAsset))
	// 市场（技能/组件/插件，见 market.go）：清单视图 + 一键安装/卸载；
	// 同样挂 /api/ 下让远程中继天然覆盖
	mux.HandleFunc("GET /api/market", a.handleMarketView)
	mux.HandleFunc("POST /api/market/install", a.handleMarketInstall)
	mux.HandleFunc("POST /api/market/uninstall", a.handleMarketUninstall)
	// 更新（update.go / update_blocks.go）：手动立即检查（不等每小时轮询）与
	// engine 交换后的立即重启（PowerShell 助手接力）；同样挂 /api/ 下远程中继天然覆盖
	mux.HandleFunc("POST /api/update/check", a.handleUpdateCheck)
	mux.HandleFunc("POST /api/update/restart", a.handleUpdateRestart)
	mux.HandleFunc("POST /api/update/installer", a.handleUpdateInstaller)
	mux.HandleFunc("GET /api/market/publish-meta", a.handleMarketPublishMeta) // 已装技能的发布元信息推导（弹层预填）
	mux.HandleFunc("POST /api/market/publish", a.handleMarketPublish)         // 发布已装技能到市场服务器：先装后传（market_publish.go）
	mux.HandleFunc("POST /api/market/unpublish", a.handleMarketUnpublish)     // 下架自己发布的市场条目（归属校验在服务端）
	// 企业小程序内嵌代理（sitesproxy.go）：路径与服务端平台页依赖一一对应，前端
	// iframe 加载本地同源 /sites——证书校验由 companyTransport 接管，浏览器/WebView
	// 自己的证书校验不再挡路（同企业技能市场的"前端不直连服务端"经验）。
	// 必须带方法限定注册：仓库里已有 "GET /"（静态前端），不带方法的模式会与其
	// 冲突（ServeMux 视为对 GET 请求的歧义匹配而 panic）；平台页用到 GET 与 POST。
	for _, m := range []string{"GET", "POST"} {
		mux.HandleFunc(m+" /sites", a.handleSitesProxy)
		mux.HandleFunc(m+" /sites-assets/", a.handleSitesProxy)
		mux.HandleFunc(m+" /s/", a.handleSitesProxy)
		mux.HandleFunc(m+" /api/sites/", a.handleSitesProxy)
		mux.HandleFunc(m+" /api/whoami", a.handleSitesProxy)
	}
	// 个人中心（充值门户，portalproxy.go）内嵌代理：充值组件（组件/portal）的浮窗
	// iframe 加载本地同源 /portal——路径与服务端门户一一对应（门户页自身就用
	// /portal 前缀，API 全在 /portal/api/*），证书校验由 companyTransport 接管。
	// 代理端点常驻主程序（组件开关只控制三处入口 UI，与 sites 代理同一口径）。
	for _, m := range []string{"GET", "POST"} {
		mux.HandleFunc(m+" /portal", a.handlePortalProxy)
		mux.HandleFunc(m+" /portal/", a.handlePortalProxy)
	}
	// 公司接入向导（wizard.go）：局域网发现 + 总服务器查询 + 一键应用配置
	mux.HandleFunc("POST /api/wizard/discover", a.handleWizardDiscover)
	mux.HandleFunc("POST /api/wizard/connect", a.handleWizardConnect)
	// 公司通道额度刷新（sync.go 的 companySyncOnce 复用）：设置页「刷新」按钮调它，
	// 重拉一次公告 → 额度/模型/地址一起跟上，不新开查询口子
	mux.HandleFunc("POST /api/company-sync", a.handleCompanySyncNow)
	// 语音组件（voice）宿主半边（voiceapi.go）：朗读走微软 Edge「大声朗读」
	// 免密钥通道；组件关掉时一并 404；同样挂 /api/ 下让远程中继天然覆盖
	mux.HandleFunc("GET /api/voice/voices", a.handleVoiceVoices)
	mux.HandleFunc("POST /api/voice/tts", a.handleVoiceTTS)
	// 演示记录器（创建技能模式）：录制归用户直控——输入框旁的按钮 POST 这里
	// 起录/停录，模型不持有录制工具，材料以【演示记录】系统通知进对话（recorder.go）
	mux.HandleFunc("POST /api/demo-record/start", a.handleDemoRecordStart)
	mux.HandleFunc("POST /api/demo-record/stop", a.handleDemoRecordStop)
	mux.HandleFunc("GET /api/demo-record/status", a.handleDemoRecordStatus)
	// 声明式组件桥（componentbridge.go）：组件自包含后端的统一端点前缀——
	// /api/c/<组件id>/<path> 按 manifest 的 workers 声明分发（call=HTTP 一行一答、
	// ws=WebSocket 哑转发）；组件未声明/未启用 404。挂 /api/ 下远程中继天然覆盖
	mux.HandleFunc("GET /api/c/{id}/{rest...}", a.handleComponentBridge)
	mux.HandleFunc("POST /api/c/{id}/{rest...}", a.handleComponentBridge)
	// 设备桥（device_bridge.go）：Kotlin 壳长轮询拿命令/回传结果；自检端点供
	// 本机 curl 一键诊断三件套链路。三端点仅回环可达（loopbackOnly 闸）
	mux.HandleFunc("GET /api/device/poll", a.handleDevicePoll)
	mux.HandleFunc("POST /api/device/result", a.handleDeviceResult)
	mux.HandleFunc("GET /api/device/selftest", a.handleDeviceSelftest)

	// run_python 工具桥（bridge.go）：脚本以本会话身份调本会话工具目录里的
	// 任意工具（同权限同能力）/派子任务。与设备桥同款回环闸（仅 127.0.0.1 可达，LAN/远程 403）。
	mux.HandleFunc("POST /api/bridge/tool", a.handleBridgeTool)
	// 浏览器（browser_host.go / browser_panel_windows.go）：桌面右栏是原生
	// WebView2 面板（前端经 panel-rect 上报占位区矩形），navigate/viewport/
	// state 面向内嵌形态目标；open-view/view 是聊天链接与 html 交付文件点开
	// 的入口（远程工作区的 html 经 view 流式渲染）。旧 MJPEG 帧流与输入镜像
	// 端点已随镜像方案移除
	mux.HandleFunc("POST /api/browser/panel-rect", a.handleBrowserPanelRect)
	mux.HandleFunc("POST /api/browser/panel-overlay", a.handleBrowserPanelOverlay)
	mux.HandleFunc("POST /api/browser/navigate", a.handleBrowserNavigate)
	mux.HandleFunc("POST /api/browser/viewport", a.handleBrowserViewport)
	mux.HandleFunc("GET /api/browser/state", a.handleBrowserState)
	mux.HandleFunc("GET /api/browser/frame", a.handleBrowserFrame)
	mux.HandleFunc("POST /api/browser/close", a.handleBrowserClose)
	mux.HandleFunc("POST /api/browser/open-view", a.handleBrowserOpenView)
	mux.HandleFunc("GET /api/browser/view", a.handleBrowserView)
	// 右栏 Markdown 渲染页（mdview.go）：复用 md-viewer 的渲染网页，路径形态的
	// 地址让 md 里的相对图片/链接天然解析到同一路由（用户手势链路，AI 调不到）
	mux.HandleFunc("GET /api/md/{sid}/{path...}", a.handleMDView)
	// 右侧栏截图（panelshot_windows.go）：panel_screenshot 工具注入主界面的
	// 探针 JS 把右栏矩形回传到这里
	mux.HandleFunc("POST /api/shell/panel-view", a.handleShellPanelView)
	// 在新窗口打开（桌面壳）：给会话再开一扇 WebView2 窗口（desktop_popout_windows.go）
	mux.HandleFunc("POST /api/shell/popout", a.handleShellPopout)
	// 待办与定时任务（组件 todo-scheduler 的宿主半边）：组件未启用时这些接口一律 404
	a.apiRoute(mux, "GET /api/todos", a.handleTodoList, apiMeta{Summary: "待办/定时任务清单", Perm: permReadOnly})
	a.apiRoute(mux, "POST /api/todos", a.handleTodoCreate, apiMeta{Summary: "新建待办/定时任务", Params: "title/description/schedule/executor 等", Perm: permWorkspace})
	a.apiRoute(mux, "POST /api/todos/update", a.handleTodoUpdate, apiMeta{Summary: "修改待办任务", Params: "id 与要改的字段", Perm: permWorkspace})
	a.apiRoute(mux, "POST /api/todos/delete", a.handleTodoDelete, apiMeta{Summary: "删除待办任务", Params: "id", Perm: permWorkspace, Danger: "删除待办任务，不可恢复"})
	a.apiRoute(mux, "POST /api/todos/run", a.handleTodoRun, apiMeta{Summary: "立即执行一条待办任务", Params: "id", Perm: permWorkspace, Danger: "立即触发任务执行（会真实运行命令或派发 AI）"})
	a.apiRoute(mux, "POST /api/todos/missed", a.handleTodoMissed, apiMeta{Summary: "处理错过的定时槽点", Params: "id、action=run|dismiss", Perm: permWorkspace})
	a.apiRoute(mux, "GET /api/todos/workspaces", a.handleTodoWorkspaces, apiMeta{Summary: "程序任务可选的工作目录", Perm: permReadOnly})
	// Git 面板（组件 git-panel 的宿主半边）：组件未启用时这些接口一律 404。
	// 读 status/diff/graph/commit/branches，写有 stage/unstage/untrack（移出
	// 跟踪变未跟踪）/commit/summarize（只生成提交信息不提交）/checkout（切
	// 本地分支）/sync（op=pull 拉取：fetch+快进或自动合并；op=push 推送：仅本地
	// 领先且远程无新提交；空=整套先拉后推；任何
	// 需要决策的情形原样退回）。不做 reset/revert/discard/stash/rebase。
	a.apiRoute(mux, "GET /api/git/status", a.handleGitStatus, apiMeta{Summary: "Git 工作区状态（porcelain）", Params: "repo 可选", Perm: permReadOnly})
	a.apiRoute(mux, "GET /api/git/diff", a.handleGitDiff, apiMeta{Summary: "文件 diff", Params: "repo、path 等", Perm: permReadOnly})
	a.apiRoute(mux, "GET /api/git/graph", a.handleGitGraph, apiMeta{Summary: "提交图谱数据", Params: "repo 可选", Perm: permReadOnly})
	a.apiRoute(mux, "GET /api/git/commit", a.handleGitCommitDetail, apiMeta{Summary: "提交详情", Params: "repo、hash", Perm: permReadOnly})
	a.apiRoute(mux, "GET /api/git/branches", a.handleGitBranches, apiMeta{Summary: "分支清单", Params: "repo 可选", Perm: permReadOnly})
	mux.HandleFunc("POST /api/git/stage", a.handleGitStage)
	mux.HandleFunc("POST /api/git/unstage", a.handleGitUnstage)
	mux.HandleFunc("POST /api/git/untrack", a.handleGitUntrack)
	mux.HandleFunc("POST /api/git/commit", a.handleGitCommitMsg)
	mux.HandleFunc("POST /api/git/summarize", a.handleGitSummarize)
	mux.HandleFunc("POST /api/git/checkout", a.handleGitCheckout)
	mux.HandleFunc("POST /api/git/sync", a.handleGitSync)
	a.Plugins.MountRoutes(a, mux)
	// 品牌下发（brand_sync.go）：前端启动拉一次文字配置，brand 事件到达时重拉
	mux.HandleFunc("GET /api/brand", a.handleBrand)
	// 关于页固定 LOGO（brand_sync.go）：只出内置默认图，不吃品牌缓存
	mux.HandleFunc("GET /logo-default.png", a.handleDefaultLogo)
	mux.HandleFunc("GET /", a.handleStatic)
}

// handleStatic 提供前端静态资源；入口页在返回前把已启用插件的
// 浏览器半边资产（css/js）注入 </body> 前。
func (a *App) handleStatic(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimPrefix(r.URL.Path, "/")
	if p == "" || p == "index.html" {
		data, err := fs.ReadFile(a.static, "index.html")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		html := string(data)
		if a.Plugins != nil {
			assets := a.Plugins.Assets()
			tags := []string{}
			for _, pl := range assets {
				if pl.CSS != "" {
					tags = append(tags, `<link rel="stylesheet" href="/_plugins/`+pl.ID+`/`+pl.CSS+`">`)
				}
			}
			for _, pl := range assets {
				if pl.JS != "" {
					tags = append(tags, `<script src="/_plugins/`+pl.ID+`/`+pl.JS+`" defer></script>`)
				}
			}
			if len(tags) > 0 && strings.Contains(html, "</body>") {
				html = strings.Replace(html, "</body>", strings.Join(tags, "\n")+"</body>", 1)
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(html))
		return
	}
	// 品牌下发（brand_sync.go）：服务端下发的 LOGO 缓存优先于 embed 默认图
	if r.URL.Path == "/logo.png" && a.serveBrandLogo(w, r) {
		return
	}
	// 静态子资源（app.js/style.css 等）一律 no-cache：embed FS 不带修改时间戳，
	// 浏览器会对无验证器的响应做启发式缓存，出现"前端改了、刷新不生效"；
	// 强制每次回源校验，本地服务开销可忽略
	w.Header().Set("Cache-Control", "no-cache")
	http.FileServer(http.FS(a.static)).ServeHTTP(w, r)
}

// ---------- 插件兼容层：统一清单与总开关（各层的注册表见 pluginlayers.go） ----------

func (a *App) handleListPlugins(w http.ResponseWriter, r *http.Request) {
	if a.Layers == nil {
		writeJSON(w, 200, map[string]any{"layers": []LayerInfo{}, "plugins": []LayerPlugin{}})
		return
	}
	// ?s=<会话id>：该会话的生效视图（会话覆盖优先于全局开关）+ sessionCustom 标记
	if sid := strings.TrimSpace(r.URL.Query().Get("s")); sid != "" {
		writeJSON(w, 200, map[string]any{
			"layers":        a.Layers.Infos(),
			"plugins":       a.cxoPluginList(sid),
			"sessionCustom": a.SessionCX.custom(sid),
		})
		return
	}
	writeJSON(w, 200, map[string]any{"layers": a.Layers.Infos(), "plugins": a.Layers.AllPlugins()})
}

func (a *App) handleSetPlugin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Layer   string `json:"layer"` // 来源体系（层 id；缺省=全部层里按 id 唯一匹配）
		ID      string `json:"id"`
		Enabled bool   `json:"enabled"`
		Session string `json:"session"` // 会话id：带它＝只改本会话的覆盖，全局开关不动
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.ID) == "" {
		writeErr(w, 400, "需要 id 与 enabled")
		return
	}
	if a.Layers == nil {
		writeErr(w, 500, "插件兼容层未初始化")
		return
	}
	// 会话级覆盖：写入前先按同款规则定位插件（不存在＝404），再落覆盖记录
	if sid := strings.TrimSpace(body.Session); sid != "" {
		if _, err := a.Store.Get(sid); err != nil {
			writeErr(w, 404, "会话不存在")
			return
		}
		if !a.pluginGlobalKnown(body.Layer, body.ID) {
			writeErr(w, 404, errPluginNotFound.Error())
			return
		}
		a.cxoSetPlugin(sid, body.Layer, body.ID, body.Enabled)
		writeJSON(w, 200, map[string]any{
			"ok": 1, "plugins": a.cxoPluginList(sid),
			"sessionCustom": a.SessionCX.custom(sid),
		})
		return
	}
	if err := a.Layers.SetEnabled(body.Layer, body.ID, body.Enabled); err != nil {
		if errors.Is(err, errLayerNotFound) || errors.Is(err, errPluginNotFound) {
			writeErr(w, 404, err.Error())
			return
		}
		writeErr(w, 500, "保存开关失败: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": 1, "refreshNeeded": true, "plugins": a.Layers.AllPlugins()})
}

// handlePluginAsset 提供适配器浏览器半边资产（仅平级文件，防目录穿越）。
func (a *App) handlePluginAsset(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/_plugins/")
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		http.NotFound(w, r)
		return
	}
	id, file := parts[0], parts[1]
	if strings.Contains(file, "..") || strings.ContainsAny(file, `\/`) {
		http.NotFound(w, r)
		return
	}
	m, ok := a.Plugins.Manifest(id)
	if !ok || !a.Plugins.IsEnabled(id) {
		http.NotFound(w, r)
		return
	}
	full := filepath.Join(a.Plugins.Dir(), id, file)
	if full != filepath.Join(filepath.Clean(full)) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	http.ServeFile(w, r, full)
	_ = m
}

// withCORS 同源校验 + 简要访问日志（P1-9）：去掉 Access-Control-Allow-Origin: *，
// Origin 与 Host 不符一律 403——堵死本机恶意网页跨域调用 /api/approvals（替用户
// 点「允许」）与 PATCH 会话权限（切 full 绕过整个沙箱体系）的 CSRF 面。
// 浏览器同源请求（本地 GUI）与无 Origin 的非浏览器客户端（curl/测试）不受影响。
// maskSharePath 日志掩码：分享路径里的短密钥只留前 3 位（免得日志外发时把链接的
// 钥匙完整带出去）。覆盖 /share/<sid>/<secret> 与 /api/share/<sid>/<secret>/…。
func maskSharePath(p string) string {
	for _, pfx := range []string{"/api/share/", "/share/"} {
		if !strings.HasPrefix(p, pfx) {
			continue
		}
		rest := p[len(pfx):]
		i := strings.IndexByte(rest, '/')
		if i < 0 {
			return p
		}
		sid, tail := rest[:i], rest[i+1:]
		j := strings.IndexByte(tail, '/')
		sec, after := tail, ""
		if j >= 0 {
			sec, after = tail[:j], tail[j:]
		}
		if len(sec) > 3 {
			sec = sec[:3] + "…"
		}
		return pfx + sid + "/" + sec + after
	}
	return p
}

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("%s %s from %s (%s)", r.Method, maskSharePath(r.URL.Path), r.RemoteAddr, r.Header.Get("User-Agent"))
		origin := r.Header.Get("Origin")
		if origin != "" && !sameOrigin(origin, r.Host) {
			writeErr(w, 403, "跨域请求被拒绝（同源策略）")
			return
		}
		w.Header().Set("Vary", "Origin")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE, OPTIONS")
		if origin != "" {
			w.Header().Set("Access-Control-Allow-Origin", origin)
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// sameOrigin 判断 Origin 头（scheme://host[:port]）与请求 Host 是否同源。
// Origin 缺省端口（http 80 / https 443）与显式端口等价。
func sameOrigin(origin, host string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	o := strings.ToLower(u.Host)
	h := strings.ToLower(host)
	if o == h {
		return true
	}
	// 端口缺省等价：http://x ≡ http://x:80，https://x ≡ https://x:443
	oh, hp := splitHostPort(o)
	hh, hpc := splitHostPort(h)
	if oh != hh {
		return false
	}
	if hp == "" {
		if u.Scheme == "https" {
			hp = "443"
		} else {
			hp = "80"
		}
	}
	if hpc == "" {
		hpc = hp
	}
	return hp == hpc
}

// splitHostPort 拆 host[:port]；IPv6 字面量 [::1]:8788 也覆盖。
func splitHostPort(hp string) (string, string) {
	if strings.HasPrefix(hp, "[") {
		if i := strings.LastIndex(hp, "]:"); i >= 0 {
			return hp[:i+1], hp[i+2:]
		}
		return hp, ""
	}
	if i := strings.LastIndex(hp, ":"); i >= 0 {
		return hp[:i], hp[i+1:]
	}
	return hp, ""
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func maskKey(k string) string {
	if k == "" {
		return ""
	}
	if len(k) <= 8 {
		return "****"
	}
	return k[:4] + "****" + k[len(k)-4:]
}

// likePattern 把用户输入转成逐字（字面）匹配的 LIKE 模式：
// % _ \ 全部转义，保证搜索词不会被当成通配符。
func likePattern(q string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(q) + "%"
}

// searchableBaseSQL 生成「可搜索的会话范围」基座：只排除**AI 助理主管主对话本体**
// （mode=assistant 且没有父）。不能按 mode 一刀切——子对话会继承父会话的 mode，
// 从 AI 助理主管克隆出来的子对话 mode 也是 assistant，那样它们归档后连回收站都搜
// 不到（2026-11-16 事故：4 条归档子对话既不在下拉、也不在回收站、还搜不到）。
// 「子会话只在回收站出现」这件事由 searchScopeWhere 按 bin 装配（正常视图追加
// parent_id = ''）。pfx 为列名前缀（内容搜索是 join 查询，要 "s."）。
func searchableBaseSQL(pfx string) string {
	return `NOT (` + pfx + `mode = 'assistant' AND ` + pfx + `parent_id = '')`
}

// searchScopeWhere 按请求参数组装会话范围条件（pfx 为列名前缀，如 "s."）：
//
//	bin=1 → 回收站：已归档，或其工作目录在回收列表 ws 里；
//	否则  → 正常工作区：未归档，且工作目录不在回收列表 ws 里。
//
// ws 为回收目录列表（JSON 数组，空串代表默认工作区）；keep 为已单独恢复的
// 会话 id 列表：正常侧豁免目录回收（照常可搜），回收站侧则排除（已不属于
// 回收站）。参数缺省或为空时按旧行为处理，两边搜索互不越界。
func searchScopeWhere(r *http.Request, pfx string) (string, []any) {
	bin := r.URL.Query().Get("bin") == "1"
	cond := pfx + "archived = 0"
	if bin {
		cond = pfx + "archived = 1"
	} else {
		// 正常视图只搜顶层会话：子会话（含继承 assistant 的子对话）挂在主对话的
		// 右栏里，归档后才在回收站那一侧出现（与左栏列表口径一致）。
		cond += " AND " + pfx + "parent_id = ''"
	}
	var args []any
	readList := func(key string) []string {
		raw := r.URL.Query().Get(key)
		if raw == "" {
			return nil
		}
		var out []string
		if json.Unmarshal([]byte(raw), &out) != nil {
			return nil
		}
		return out
	}
	placeholders := func(vals []string) string {
		ph := make([]string, len(vals))
		for i, v := range vals {
			ph[i] = "?"
			args = append(args, v)
		}
		return strings.Join(ph, ",")
	}
	wss, keeps := readList("ws"), readList("keep")
	if bin {
		if len(wss) > 0 {
			cond = "(" + pfx + "archived = 1 OR " + pfx + "workspace IN (" + placeholders(wss) + "))"
		}
		if len(keeps) > 0 {
			cond += " AND " + pfx + "id NOT IN (" + placeholders(keeps) + ")"
		}
	} else if len(wss) > 0 {
		inner := pfx + "workspace NOT IN (" + placeholders(wss) + ")"
		if len(keeps) > 0 {
			inner += " OR " + pfx + "id IN (" + placeholders(keeps) + ")"
		}
		cond += " AND (" + inner + ")"
	}
	return cond, args
}

// handleSearchTitle 按标题逐字搜索工作任务。走只读池 + QueryContext：与内容
// 搜索真正并行（不被秒级扫描堵在后面），用户改词即中断。
func (a *App) handleSearchTitle(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeJSON(w, 200, map[string]any{"hits": []any{}})
		return
	}
	scope, scopeArgs := searchScopeWhere(r, "")
	rows, err := a.Store.reader().QueryContext(r.Context(),
		`SELECT id, title, updated_at FROM sessions
		 WHERE `+searchableBaseSQL("")+` AND `+scope+` AND title LIKE ? ESCAPE '\'
		 ORDER BY updated_at DESC LIMIT 50`,
		append(scopeArgs, likePattern(q))...)
	if err != nil {
		searchErr(w, r, err)
		return
	}
	defer rows.Close()
	hits := []map[string]any{}
	for rows.Next() {
		var id, title, updated string
		if err := rows.Scan(&id, &title, &updated); err != nil {
			continue
		}
		hits = append(hits, map[string]any{"sessionId": id, "title": title, "updatedAt": updated})
	}
	if err := rows.Err(); err != nil {
		searchErr(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"hits": hits})
}

// handleSearchContent 按聊天记录逐字搜索：只搜用户消息与模型最终输出
// （无工具调用的 assistant 消息），忽略思考（本就不入库）、工具调用与
// 系统注入行。每条命中返回定位用 seq 与命中点附近的片段。
// 全表 LIKE 是秒级扫描：走只读池，不占主连接（拼装/写入照常）；带请求 ctx，
// 用户改词即中断，不再让作废的扫描排在队列里。
func (a *App) handleSearchContent(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeJSON(w, 200, map[string]any{"hits": []any{}})
		return
	}
	scope, scopeArgs := searchScopeWhere(r, "s.")
	rows, err := a.Store.reader().QueryContext(r.Context(),
		`SELECT m.session_id, s.title, m.seq, m.role, m.content, m.created_at
		 FROM messages m JOIN sessions s ON s.id = m.session_id
		 WHERE `+searchableBaseSQL("s.")+` AND `+scope+`
		   AND m.kind = 'chat' AND m.content IS NOT NULL
		   AND (m.role = 'user'
		        OR (m.role = 'assistant' AND (m.tool_calls IS NULL OR m.tool_calls = '')))
		   AND m.content LIKE ? ESCAPE '\'
		 ORDER BY s.updated_at DESC, m.seq ASC LIMIT 200`,
		append(scopeArgs, likePattern(q))...)
	if err != nil {
		searchErr(w, r, err)
		return
	}
	defer rows.Close()
	hits := []map[string]any{}
	for rows.Next() {
		var sid, title, role, content, created string
		var seq int64
		if err := rows.Scan(&sid, &title, &seq, &role, &content, &created); err != nil {
			continue
		}
		hits = append(hits, map[string]any{
			"sessionId": sid, "title": title, "seq": seq,
			"role": role, "snippet": searchSnippet(content, q), "createdAt": created,
		})
	}
	if err := rows.Err(); err != nil {
		searchErr(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"hits": hits})
}

// searchErr 收口两路搜索的出错路径：请求已被用户作废（改词、关搜索时前端
// abort 断连，r.Context() 随之取消）就直接结束，不回包不报错——驱动收到取消会
// 立刻中断正在跑的全表扫描；其他错误照常 500。
func searchErr(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		return
	}
	writeErr(w, 500, err.Error())
}

// searchSnippet 截取首个命中点前后各约 40 字的片段（前端负责高亮）。
func searchSnippet(content, q string) string {
	const radius = 40
	lowC, lowQ := strings.ToLower(content), strings.ToLower(q)
	at := strings.Index(lowC, lowQ)
	if at < 0 {
		at = 0
	}
	runes := []rune(content)
	atRune := len([]rune(content[:at]))
	lo := atRune - radius
	if lo < 0 {
		lo = 0
	}
	hi := atRune + len([]rune(q)) + radius
	if hi > len(runes) {
		hi = len(runes)
	}
	pre, suf := "", ""
	if lo > 0 {
		pre = "…"
	}
	if hi < len(runes) {
		suf = "…"
	}
	return pre + string(runes[lo:hi]) + suf
}

// handleGetDisplayMode 设置页「界面渲染」区块的数据源：当前渲染模式与来由
// （desktop_windows.go 实现；网页/手机模式 desktop=false，前端隐藏区块）。
func (a *App) handleGetDisplayMode(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.displayMode())
}

// handleSetDisplayMode 切换 GPU 渲染 / 兼容模式：写删兼容标记 + 前端热重启
// （后端不动，窗口约 1 秒后原位重开）。
func (a *App) handleSetDisplayMode(w http.ResponseWriter, r *http.Request) {
	var p struct {
		Software bool `json:"software"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		writeErr(w, http.StatusBadRequest, "参数解析失败: "+err.Error())
		return
	}
	if err := a.setDisplayMode(p.Software); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleShellPopout 「在新窗口打开」/ 把会话拖出主窗口：给会话开独立窗口（已开
// 则唤到前台）。x/y 是拖出松手处的屏幕坐标（CSS px，缺省居中），dpr 是前端的
// devicePixelRatio——Go 侧换算成像素落位。
func (a *App) handleShellPopout(w http.ResponseWriter, r *http.Request) {
	var p struct {
		Session string  `json:"session"`
		X       int     `json:"x"`
		Y       int     `json:"y"`
		Dpr     float64 `json:"dpr"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		writeErr(w, http.StatusBadRequest, "参数解析失败: "+err.Error())
		return
	}
	sid := strings.TrimSpace(p.Session)
	if sid == "" {
		writeErr(w, http.StatusBadRequest, "缺少会话 id")
		return
	}
	if err := a.openPopoutWindow(sid, p.X, p.Y, p.Dpr); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleStatus(w http.ResponseWriter, r *http.Request) {
	t := a.DefaultTarget()
	ra := a.Cfg.RemoteAccess
	writeJSON(w, 200, map[string]any{
		"name":       "坚祥数字助理",
		"version":    appVersion,
		"android":    isAndroidRuntime, // 前端按平台隐藏「操作手机」权限芯片
		"model":      t.Model,
		"hasKey":     t.APIKey != "",
		"wizardDone": a.Cfg.WizardDone || a.Cfg.CompanyLinkOff, // 首启向导（app-wizard.js 据此自动弹出）；公司接入停用也视为"不用弹"
		"mock":       t.BaseURL == "mock",
		"workspace":  a.Cfg.Workspace,
		"allowShell": a.Cfg.AllowShell,
		// 左下角手机图标的状态来源：正常态显示「可远程访问」，异常态回退告警胶囊
		"remote": map[string]any{
			"enabled":   ra.Enabled,
			"connected": remoteConnected.Load(),
		},
		// 更新横幅的数据源：客户端打开时先查这里（SSE 无回放，在线推送靠事件流）
		"update": updateSnapshot(),
		// 传输进度条的数据源（transfer.go）：SSE 无回放，页面刚打开时从这里
		// 恢复进行中的传输（分块热更/安装包下载）；null=无进行中的传输
		"transfer": a.transferSnapshot(),
		// 系统权限（mac 专属，sysperm_darwin.go）：辅助功能/屏幕录制的授权
		// 状态，设置页「系统权限」区块的数据源。新增字段不动已有字段名；
		// 非 darwin 为 null，前端按平台隐藏。
		"sysperms": sysPermStatus(),
	})
}

// updateSnapshot 当前更新检查状态（线程安全读）。
func updateSnapshot() UpdateState {
	updateMu.Lock()
	defer updateMu.Unlock()
	return updateState
}

// DefaultProviderID 返回全局默认提供方 id（第一个可用提供方；全停时回落
// providers[0]，与 firstSelectableProvider 同口径）。
func (a *App) DefaultProviderID() string {
	if p := a.firstSelectableProvider(); p != nil {
		return p.ID
	}
	return ""
}

// handleChatModes 返回「人工新建会话」可选的工作模式清单（chatmodes.go 的
// chatModes，单一事实源）：前端模式下拉启动时拉取它重建选项，值与
// dispatch_task 的 mode 参数同源——加模式只改后端一处，下拉与派发自然一致。
func (a *App) handleChatModes(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"modes": chatModes})
}

// handleModels 返回模型选择器用的扁平清单（含各提供方启停状态：停用的置灰展示）。
func (a *App) handleModels(w http.ResponseWriter, r *http.Request) {
	type modelItem struct {
		ProviderID      string   `json:"providerId"`
		ProviderName    string   `json:"providerName"`
		ModelID         string   `json:"modelId"`
		ModelName       string   `json:"modelName,omitempty"`
		ContextWindow   int      `json:"contextWindow,omitempty"`
		ReasoningLevels []string `json:"reasoningLevels,omitempty"`
		ProviderOff     bool     `json:"providerOff,omitempty"` // 所属提供方已停用（手动或自动）
		ProviderVia     string   `json:"providerVia,omitempty"` // 公司通道当前线路：lan=内网 / wan=外网（配了外网地址才有值）
	}
	items := []modelItem{}
	for _, p := range a.Cfg.Providers {
		via := ""
		if p.ID == wizardProviderID && p.PublicBaseURL != "" {
			if companyViaPublic() {
				via = "wan"
			} else {
				via = "lan"
			}
		}
		for _, m := range p.Models {
			// 存储的档位若是旧版推断写死的（无手工编辑入口），跟随新版本刷新
			//（推断按渠道协议+模型 ID，同一模型在不同协议下档位不同）
			levels := effectiveReasoningLevels(p.Protocol, m.ID, m.ReasoningLevels)
			items = append(items, modelItem{p.ID, p.Name, m.ID, m.Name, m.ContextWindow, levels, !p.IsSelectable(), via})
		}
	}
	t := a.DefaultTarget()
	writeJSON(w, 200, map[string]any{
		"models":          items,
		"defaultProvider": a.DefaultProviderID(),
		"defaultModel":    t.Model,
		// 公司通道额度快照（模型菜单顶部显示；服务端下发才有，私人通道场景为空）
		"companyQuota": a.Cfg.CompanyQuota,
		// 门户充值入口（2026-11-13 充值组件）：充值组件拿它判入口显隐（报错条
		//「去充值」等场景）；空=服务端没开门户，入口隐藏
		"portalURL": a.Cfg.PortalURL,
	})
}

// resolveProviderDraft 把请求里的 id/baseURL/apiKey/protocol 折算成一个可用的
// 提供方：没存过的 id（或新增卡片）直接用请求里带来的地址与密钥，便于未保存
// 先拉取/测试；预置模板的协议（如 Anthropic）在 id 命中预置时自动带上。
func (a *App) resolveProviderDraft(id, baseURL, apiKey, protocol string) (*ProviderCfg, error) {
	eff := &ProviderCfg{}
	if p := a.providerByID(strings.TrimSpace(id)); p != nil {
		*eff = *p
	} else if preset, ok := PresetByID(strings.TrimSpace(id)); ok {
		*eff = preset
	}
	if u := strings.TrimSpace(baseURL); u != "" {
		eff.BaseURL = u
	}
	if k := strings.TrimSpace(apiKey); k != "" {
		eff.APIKey = k
	}
	if v := strings.TrimSpace(protocol); v != "" {
		eff.Protocol = v
	}
	if strings.TrimSpace(eff.BaseURL) == "" {
		return nil, fmt.Errorf("缺少 API 地址")
	}
	return eff, nil
}

// handleFetchModels 从提供方服务拉取可用模型清单（服务端代理，避开浏览器跨域）。
func (a *App) handleFetchModels(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID       string `json:"id"`
		BaseURL  string `json:"baseURL"`
		APIKey   string `json:"apiKey"`
		Protocol string `json:"protocol"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "请求体不是合法 JSON")
		return
	}
	p, err := a.resolveProviderDraft(body.ID, body.BaseURL, body.APIKey, body.Protocol)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	models, err := a.FetchModels(p)
	if err != nil {
		writeErr(w, 502, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"models": models})
}

// handleUpsertProvider 新增或更新单个提供方（模型页卡片「保存」）。
func (a *App) handleUpsertProvider(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID       string     `json:"id"`
		Name     string     `json:"name"`
		BaseURL  string     `json:"baseURL"`
		APIKey   string     `json:"apiKey"` // 空串 = 沿用已保存的 key
		Protocol string     `json:"protocol"`
		Models   []ModelCfg `json:"models"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, 400, "请求体不是合法 JSON")
		return
	}
	id := strings.TrimSpace(in.ID)
	preset, isPreset := PresetByID(id)
	// 协议类型校验：空串＝OpenAI 兼容（默认），预置方跟随模板（如 Anthropic）
	protocol := strings.TrimSpace(in.Protocol)
	switch protocol {
	case "", "anthropic", "responses":
	default:
		writeErr(w, 400, "未知的渠道协议类型："+protocol)
		return
	}
	if protocol == "" && isPreset {
		protocol = preset.Protocol
	}
	baseURL := strings.TrimSpace(in.BaseURL)
	if baseURL == "" {
		if !isPreset {
			writeErr(w, 400, "自定义提供方必须填写 API 地址")
			return
		}
		baseURL = preset.BaseURL
	}
	if id == "" {
		id = fmt.Sprintf("custom-%d", time.Now().UnixMilli())
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		if isPreset {
			name = preset.Name
		} else {
			writeErr(w, 400, "名称不能为空")
			return
		}
	}
	models := []ModelCfg{}
	seen := map[string]bool{}
	for _, m := range in.Models {
		mid := strings.TrimSpace(m.ID)
		if mid == "" || seen[mid] {
			continue
		}
		seen[mid] = true
		m.ID = mid
		// 思考档位未配置时按协议+ID 自动推断（添加/编辑模型即自动带上）
		if len(m.ReasoningLevels) == 0 {
			m.ReasoningLevels = guessReasoningLevels(protocol, mid)
		}
		models = append(models, m)
	}
	// 预置提供方未带模型目录时回落到模板清单：套餐端点（智谱 Coding 等）
	// 不一定支持 /models 拉取，模板自带 glm-5.3 系才能开箱即用
	if isPreset && len(models) == 0 && len(preset.Models) > 0 {
		models = append(models, preset.Models...)
	}
	pc := ProviderCfg{ID: id, Name: name, BaseURL: baseURL, Protocol: protocol, Models: models}
	if key := strings.TrimSpace(in.APIKey); key != "" {
		pc.APIKey = key
	} else if old := a.providerByID(id); old != nil {
		pc.APIKey = old.APIKey
	}
	// 启停状态与外网通道不在编辑表单里：替换保存时沿用旧值（toggle 端点与公告同步才是它们的写入口）
	if old := a.providerByID(id); old != nil {
		pc.Enabled = old.Enabled
		pc.AutoDisabled = old.AutoDisabled
		pc.PublicBaseURL = old.PublicBaseURL
	}
	replaced := false
	for i := range a.Cfg.Providers {
		if a.Cfg.Providers[i].ID == id {
			a.Cfg.Providers[i] = pc
			replaced = true
			break
		}
	}
	if !replaced {
		a.Cfg.Providers = append(a.Cfg.Providers, pc)
	}
	a.Cfg.syncLegacyFields()
	if err := a.Cfg.Save(a.CfgPath); err != nil {
		writeErr(w, 500, "保存配置失败: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": 1, "id": id})
}

// handleToggleProvider 手动启停单个提供方（设置页卡片开关）。手动启用顺带清除
// 自动停用状态（自动恢复不动手动停用，但手动开启优先于一切）。
func (a *App) handleToggleProvider(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID      string `json:"id"`
		Enabled bool   `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || strings.TrimSpace(in.ID) == "" {
		writeErr(w, 400, "需要 provider id 与 enabled")
		return
	}
	p := a.providerByID(strings.TrimSpace(in.ID))
	if p == nil {
		writeErr(w, 404, "提供方不存在")
		return
	}
	e := in.Enabled
	p.Enabled = &e
	if in.Enabled {
		p.AutoDisabled = false
	}
	a.Cfg.syncLegacyFields()
	if err := a.Cfg.Save(a.CfgPath); err != nil {
		writeErr(w, 500, "保存配置失败: "+err.Error())
		return
	}
	a.broadcast(Event{Type: "providers"}) // 默认提供方可能变了：前端刷新模型菜单
	writeJSON(w, 200, map[string]any{"ok": 1})
}

// handleDeleteProvider 删除单个提供方（模型页卡片「删除提供方」）。
func (a *App) handleDeleteProvider(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || strings.TrimSpace(in.ID) == "" {
		writeErr(w, 400, "需要 provider id")
		return
	}
	id := strings.TrimSpace(in.ID)
	kept := make([]ProviderCfg, 0, len(a.Cfg.Providers))
	for _, p := range a.Cfg.Providers {
		if p.ID != id {
			kept = append(kept, p)
		}
	}
	a.Cfg.Providers = kept
	a.Cfg.syncLegacyFields()
	if err := a.Cfg.Save(a.CfgPath); err != nil {
		writeErr(w, 500, "保存配置失败: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": 1})
}

// handleTestProvider 对提供方目录里的所有模型做连通性测试（极小请求，限并发）。
func (a *App) handleTestProvider(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID       string   `json:"id"`
		BaseURL  string   `json:"baseURL"`
		APIKey   string   `json:"apiKey"`
		Protocol string   `json:"protocol"`
		Models   []string `json:"models"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, 400, "请求体不是合法 JSON")
		return
	}
	p, err := a.resolveProviderDraft(in.ID, in.BaseURL, in.APIKey, in.Protocol)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"results": TestProviderModels(p, in.Models)})
}

func (a *App) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	type providerView struct {
		ID            string     `json:"id"`
		Name          string     `json:"name"`
		BaseURL       string     `json:"baseURL"`
		Protocol      string     `json:"protocol,omitempty"` // 渠道协议：空＝OpenAI 兼容、anthropic、responses
		APIKeyMasked  string     `json:"apiKeyMasked"`
		Preset        bool       `json:"preset"`
		PresetURL     string     `json:"presetURL,omitempty"`
		Models        []ModelCfg `json:"models"`
		Enabled       bool       `json:"enabled"`                 // 手动启停（解析后：nil=开）
		AutoDisabled  bool       `json:"autoDisabled,omitempty"`  // 公司通道自动停用（连不上服务端）
		Company       bool       `json:"company,omitempty"`       // 公司内部通道（wizardProviderID）
		PublicBaseURL string     `json:"publicBaseURL,omitempty"` // 外网备用地址（公司通道由服务端下发，只读展示）
		Via           string     `json:"via,omitempty"`           // 公司通道当前线路：lan/wan（配了外网地址才有值）
		// Quota 公司通道的额度快照（服务端随公告下发；老服务端/私人通道为空）
		Quota *CompanyQuotaCfg `json:"quota,omitempty"`
		// PortalURL 门户充值入口（2026-11-13 充值组件，服务端 portal 启用才下发）：
		// 公司通道卡片的「充值」按钮靠它显隐（组件/portal 读卡片挂载点的 dataset）。
		PortalURL string `json:"portalURL,omitempty"`
	}
	providers := []providerView{}
	for _, p := range a.Cfg.Providers {
		pv := providerView{
			ID: p.ID, Name: p.Name, BaseURL: p.BaseURL, Protocol: p.Protocol,
			APIKeyMasked: maskKey(p.APIKey), Models: p.Models,
			Enabled: p.Enabled == nil || *p.Enabled, AutoDisabled: p.AutoDisabled,
			Company: p.ID == wizardProviderID, PublicBaseURL: p.PublicBaseURL,
		}
		if pv.Company && p.PublicBaseURL != "" {
			if companyViaPublic() {
				pv.Via = "wan"
			} else {
				pv.Via = "lan"
			}
		}
		if pv.Company {
			pv.Quota = a.Cfg.CompanyQuota // 额度快照只在公司通道上展示
			pv.PortalURL = a.Cfg.PortalURL
		}
		if tpl, ok := PresetByID(p.ID); ok {
			pv.Preset = true
			pv.PresetURL = tpl.BaseURL
		}
		providers = append(providers, pv)
	}
	type presetView struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		BaseURL  string `json:"baseURL"`
		Protocol string `json:"protocol,omitempty"`
		Note     string `json:"note,omitempty"`
	}
	presets := []presetView{}
	for _, p := range DefaultProviders() {
		presets = append(presets, presetView{ID: p.ID, Name: p.Name, BaseURL: p.BaseURL, Protocol: p.Protocol, Note: p.Note})
	}
	t := a.DefaultTarget()
	// 搜索服务的「当前生效地址」：交给前端原样显示（空/报错即「还打不出去」）
	searchBase, searchBaseErr := a.searchEndpointBase()
	searchBaseErrText := ""
	if searchBaseErr != nil {
		searchBaseErrText = searchBaseErr.Error()
	}
	writeJSON(w, 200, map[string]any{
		"baseURL":       t.BaseURL,
		"apiKeyMasked":  maskKey(t.APIKey),
		"model":         t.Model,
		"providers":     providers,
		"presets":       presets,
		"workspace":     a.Cfg.Workspace,
		"allowShell":    a.Cfg.AllowShell,
		"bindHost":      a.Cfg.BindHost,
		"lanIPs":        lanIPv4s(),
		"remoteAccess":  remoteStatus(a.Cfg.RemoteAccess),
		"marketURL":     a.Cfg.MarketURL,
		"publisherName": a.Cfg.PublisherName,
		// 搜索服务（web_search）：searchURL 填了就用它，空则跟随市场同源。
		// endpoint 是后端此刻真正会打的那个 base（含上面的回退结果），设置页
		// 直接把它显示给用户——「现在搜索走哪」一眼可见，不用自己推。
		"searchURL":         a.Cfg.SearchURL,
		"searchEndpoint":    searchBase,
		"searchEndpointErr": searchBaseErrText,
		// 公司接入的「身份三件套」：只用于向导表单预填（重跑接入向导、以及新版
		// 一次性重新接入失败时弹出的向导），不含任何密钥
		"wizardCompany":   a.Cfg.WizardCompany,
		"wizardServer":    a.Cfg.WizardServer,
		"wizardDone":      a.Cfg.WizardDone,
		"companyLinkOff":  a.Cfg.CompanyLinkOff, // 公司接入停用（设置·网络访问开关）：true=不弹向导、不连公司服务端
		"registryURL":     a.Cfg.RegistryURL,
		"updateURL":       a.Cfg.UpdateURL,
		"maxSteps":        a.Cfg.MaxSteps,
		"compactMode":     a.Cfg.CompactMode,
		"keepChars":       a.Cfg.KeepChars,
		"compactInterval": a.Cfg.CompactInterval,
		"compactUnit":     a.Cfg.CompactUnit,
		"compactLlmPct":   a.Cfg.CompactLlmPct,
		"snapshotEnabled": a.snapshotsEnabled(),
		"snapshotDays":    a.Cfg.SnapshotDays,
		// 会话浏览器 profile 保留天数（下发解析后的生效值：nil=默认 3）
		"browserProfileDays": a.browserProfileRetentionDays(),
		"compactThreshold":   a.Cfg.CompactThreshold,
		"accentColor":        a.Cfg.AccentColor,
		// 询问提醒（设置·常规）：下发解析后的生效值（enabled 已按 nil=开解析）
		"askAlert": map[string]any{
			"enabled":  a.Cfg.askAlertOn(),
			"afterSec": a.Cfg.askAlertAfterSec(),
			"text":     a.Cfg.askAlertText(),
		},
		// 排队消息自动续发（设置·常规）：下发解析后的生效值（nil=开）
		"queueAutoSend": a.Cfg.queueAutoSendOn(),
		// 关闭窗口驻留托盘（设置·常规，仅桌面版消费）：下发解析后的生效值（nil=开）
		"closeToTray": a.Cfg.closeToTrayOn(),
	})
}

func (a *App) handleSetConfig(w http.ResponseWriter, r *http.Request) {
	var body struct {
		BaseURL            *string `json:"baseURL"`
		APIKey             *string `json:"apiKey"` // 空串表示保持不变
		Model              *string `json:"model"`
		Workspace          *string `json:"workspace"`
		BindHost           *string `json:"bindHost"`
		RemoteEnabled      *bool   `json:"remoteEnabled"`  // 远程接入（公网中继）总开关，即时生效（保存即热启停）
		RemoteMyID         *string `json:"remoteMyId"`     // 远程接入设备号（手机入口 /a/<设备号>）
		RemotePairKey      *string `json:"remotePairKey"`  // 远程接入配对密钥（端到端加密密钥的种子）
		RemoteHost         *string `json:"remoteHost"`     // 中继网关地址（域名或 IP，不带协议与端口）
		RemotePort         *int    `json:"remotePort"`     // 中继网关端口
		MarketURL          *string `json:"marketURL"`      // 市场（技能/组件/插件）服务器清单地址
		SearchURL          *string `json:"searchURL"`      // 搜索服务地址（web_search 的 /api/search 网关；空=跟随市场同源）
		PublisherName      *string `json:"publisherName"`  // 发布者姓名（市场条目归属名；发布/删除自己条目时用）
		WizardDone         *bool   `json:"wizardDone"`     // 首启向导：完成/跳过（不再自动弹）
		CompanyLinkOff     *bool   `json:"companyLinkOff"` // 公司接入停用（设置·网络访问开关）：不弹向导、向导接口拒绝、同步器停转
		RegistryURL        *string `json:"registryURL"`    // 总服务器地址（向导发现不到公司时的查询兜底）
		UpdateURL          *string `json:"updateURL"`      // 更新检查发布源（"off"/空串关闭）
		UpdateMode         *string `json:"updateMode"`     // 更新方式：auto=分块静默（默认）/manual=仅提醒
		AllowShell         *bool   `json:"allowShell"`
		MaxSteps           *int    `json:"maxSteps"`
		SnapshotEnabled    *bool   `json:"snapshotEnabled"`    // 文件备份总开关（常规页）
		SnapshotDays       *int    `json:"snapshotDays"`       // 快照自动清理天数（-1=永不过期）
		BrowserProfileDays *int    `json:"browserProfileDays"` // 会话浏览器 profile 保留天数（0=不清理；nil=不改）
		Compact            *struct {
			Mode      string  `json:"mode"`
			KeepChars *int    `json:"keepChars"`
			Threshold float64 `json:"threshold"` // 旧字段（0.8/0.9）：兼容旧页面提交仍接受，新逻辑不读
			Interval  *int    `json:"interval"`  // 规则自动压缩间隔（0=关闭）
			Unit      string  `json:"unit"`      // 间隔计量单位：chars | tokens
			LlmPct    *int    `json:"llmPct"`    // 模型自动压缩阈值（0-100，0=关闭）
		} `json:"compact"`
		AccentColor *string `json:"accentColor"` // 主题色（#rrggbb）：设置页换点缀色时同步写进来
		AskAlert    *struct {
			Enabled  *bool   `json:"enabled"`  // 询问提醒开关（nil=不改；存 nil 时表示默认开）
			AfterSec *int    `json:"afterSec"` // 触发秒数（30-600，钳制后存）
			Text     *string `json:"text"`     // 朗读文案（空串=恢复默认）
		} `json:"askAlert"` // 询问提醒三键，嵌套部分合并：只传变的键
		QueueAutoSend *bool `json:"queueAutoSend"` // 排队消息自动续发（nil=不改；false=本轮结束后不自动发队列，排队坞给「继续发送」）
		CloseToTray   *bool `json:"closeToTray"`   // 关闭窗口驻留托盘（nil=不改；false=关窗即退出。仅桌面版消费，见 desktop_windows.go 关窗分支）
		Providers     *[]struct {
			ID      string     `json:"id"`
			Name    string     `json:"name"`
			BaseURL string     `json:"baseURL"`
			APIKey  string     `json:"apiKey"` // 空串表示沿用已保存的 key
			Models  []ModelCfg `json:"models"`
		} `json:"providers"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "请求体不是合法 JSON")
		return
	}
	if body.BaseURL != nil {
		a.Cfg.BaseURL = strings.TrimSpace(*body.BaseURL)
	}
	if body.APIKey != nil && *body.APIKey != "" {
		a.Cfg.APIKey = strings.TrimSpace(*body.APIKey)
	}
	if body.Model != nil {
		a.Cfg.Model = strings.TrimSpace(*body.Model)
	}
	if body.Providers != nil {
		merged := []ProviderCfg{}
		for _, in := range *body.Providers {
			pc := ProviderCfg{
				ID:      strings.TrimSpace(in.ID),
				Name:    strings.TrimSpace(in.Name),
				BaseURL: strings.TrimSpace(in.BaseURL),
				Models:  in.Models,
			}
			if pc.ID == "" || pc.BaseURL == "" {
				continue
			}
			if in.APIKey != "" {
				pc.APIKey = strings.TrimSpace(in.APIKey)
			} else if old := a.providerByID(in.ID); old != nil {
				pc.APIKey = old.APIKey // 前端回传空 key = 保持不变
			}
			merged = append(merged, pc)
		}
		if len(merged) > 0 {
			a.Cfg.Providers = merged
		}
	}
	if body.Workspace != nil {
		a.Cfg.Workspace = strings.TrimSpace(*body.Workspace)
	}
	if body.BindHost != nil {
		bh := strings.TrimSpace(*body.BindHost)
		// 只收 localhost 或 IP 字面量（含 0.0.0.0 / :: 通配），防设置页
		// 误传垃圾值把下次启动的监听地址写坏。
		if bh != "localhost" && bh != "0.0.0.0" && bh != "::" && net.ParseIP(bh) == nil {
			writeErr(w, 400, "bindHost 只能是 localhost 或 IP 地址")
			return
		}
		a.Cfg.BindHost = bh
	}
	oldRA := a.Cfg.RemoteAccess // 保存后比对：远程接入字段有变则热生效
	if body.RemoteEnabled != nil {
		a.Cfg.RemoteAccess.Enabled = *body.RemoteEnabled
	}
	// 远程访问身份（设备名/配对密钥）：网关确认制——中继开启且网关在线时，先在
	// 当前已注册连接上凭旧凭据完成网关侧改名/改密（防本地先改导致登记簿凭据
	// 脱节把自己锁死），成功才落盘；中继未启用时本地直改（无网关身份要同步）。
	var nextID, nextPK string
	var wantChange bool
	if v := body.RemoteMyID; v != nil {
		id := strings.TrimSpace(*v)
		if !validRemoteID(id) {
			writeErr(w, 400, "设备号需为 2~32 位字母/数字/中划线/下划线")
			return
		}
		nextID = id
		wantChange = true
	}
	if v := body.RemotePairKey; v != nil {
		pk := strings.TrimSpace(*v)
		if len(pk) < 8 || len(pk) > 64 || strings.ContainsFunc(pk, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			writeErr(w, 400, "配对密钥需为 8~64 位可打印字符")
			return
		}
		nextPK = pk
		wantChange = true
	}
	if wantChange {
		cur := a.Cfg.RemoteAccess
		if nextID == "" {
			nextID = cur.MyID
		}
		if nextPK == "" {
			nextPK = cur.PairKey
		}
		if (nextID != cur.MyID || nextPK != cur.PairKey) && cur.Enabled && cur.Host != "" {
			if err := a.requestHubUpdate(nextID, nextPK); err != nil {
				writeErr(w, 409, "网关未确认身份修改："+err.Error())
				return
			}
		}
		a.Cfg.RemoteAccess.MyID = nextID
		a.Cfg.RemoteAccess.PairKey = nextPK
	}
	if v := body.RemoteHost; v != nil {
		h := strings.TrimSpace(*v)
		if h != "" && !validRemoteHost(h) {
			writeErr(w, 400, "网关地址需为域名或 IP（不带 http:// 前缀与端口）")
			return
		}
		a.Cfg.RemoteAccess.Host = h
	}
	if v := body.RemotePort; v != nil {
		if *v < 1 || *v > 65535 {
			writeErr(w, 400, "网关端口需在 1~65535 之间")
			return
		}
		a.Cfg.RemoteAccess.Port = *v
	}
	if v := body.MarketURL; v != nil {
		u := strings.TrimSpace(*v)
		if u != "" && !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			writeErr(w, 400, "企业技能库 / AI 标准流程 / 企业小程序地址需为 http(s) 的服务器地址（如 https://jxaizz.com:2227，清单路径后缀自动拼）")
			return
		}
		a.Cfg.MarketURL = u
		a.marketMu.Lock()
		a.marketCache = marketCacheEntry{} // 换市场源：缓存作废
		a.marketMu.Unlock()
	}
	// 搜索服务地址：留空 = 跟随市场同源（searchEndpointBase 的回退链不动），
	// 填了必须能解析出 http(s) 的 origin——保存时就拦住，不让它拖到用户搜
	// 索时才报错。错误口径与 web_search 运行期一致（searchURL 不合法）。
	if v := body.SearchURL; v != nil {
		u := strings.TrimSpace(*v)
		if u != "" {
			if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
				writeErr(w, 400, "searchURL 不合法: "+u+"（需为 http(s) 地址，如 https://search.example.com；留空则跟随市场服务器同源）")
				return
			}
			if _, err := marketOrigin(u); err != nil {
				writeErr(w, 400, "searchURL 不合法: "+u)
				return
			}
		}
		a.Cfg.SearchURL = u
	}
	if v := body.PublisherName; v != nil {
		name := strings.TrimSpace(*v)
		if len([]rune(name)) > 32 {
			writeErr(w, 400, "发布者姓名最长 32 字")
			return
		}
		a.Cfg.PublisherName = name
	}
	if v := body.WizardDone; v != nil {
		a.Cfg.WizardDone = *v
	}
	if v := body.CompanyLinkOff; v != nil {
		a.Cfg.CompanyLinkOff = *v
	}
	if v := body.RegistryURL; v != nil {
		u := strings.TrimSpace(*v)
		if u != "" && !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			writeErr(w, 400, "总服务器地址需为 http(s)（jxai-server 的地址）")
			return
		}
		a.Cfg.RegistryURL = u
	}
	if v := body.UpdateURL; v != nil {
		u := strings.TrimSpace(*v)
		if u != "" && u != "off" && !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			writeErr(w, 400, "发布源需为 http(s) 地址，或 off 关闭检查")
			return
		}
		a.Cfg.UpdateURL = u // "off" 落盘成字面量，加载时转成关闭
	}
	if v := body.UpdateMode; v != nil {
		m := strings.TrimSpace(*v)
		if m == "" {
			m = "auto"
		}
		if m != "auto" && m != "manual" {
			writeErr(w, 400, "更新方式只支持 auto（分块静默）或 manual（仅提醒）")
			return
		}
		a.Cfg.UpdateMode = m
	}
	if body.AllowShell != nil {
		a.Cfg.AllowShell = *body.AllowShell
	}
	// 步数上限：<=0 = 不限制（设置页「不限制」勾上时前端就发 0）；>0 = 手填的上限
	if body.MaxSteps != nil {
		if *body.MaxSteps > 0 {
			a.Cfg.MaxSteps = *body.MaxSteps
		} else {
			a.Cfg.MaxSteps = 0
		}
	}
	if body.SnapshotEnabled != nil {
		a.Cfg.SnapshotEnabled = body.SnapshotEnabled
	}
	if body.AccentColor != nil {
		c := strings.TrimSpace(*body.AccentColor)
		if c != "" && !strings.HasPrefix(c, "#") && len(c) == 7 {
			c = "#" + c // 容错：色板值一般带 #，裸值补上
		}
		a.Cfg.AccentColor = c
	}
	if body.SnapshotDays != nil && (*body.SnapshotDays > 0 || *body.SnapshotDays == -1) {
		a.Cfg.SnapshotDays = *body.SnapshotDays
	}
	if body.BrowserProfileDays != nil && *body.BrowserProfileDays >= 0 {
		a.Cfg.BrowserProfileDays = body.BrowserProfileDays
	}
	if body.Compact != nil {
		if body.Compact.Mode == "rule" || body.Compact.Mode == "llm" {
			a.Cfg.CompactMode = body.Compact.Mode // off 不再是合法值（自动压缩开关由两个阈值表达）
		}
		if body.Compact.KeepChars != nil && *body.Compact.KeepChars >= 0 {
			a.Cfg.KeepChars = *body.Compact.KeepChars // 0 合法：连最近一轮也不保留的全压语义
		}
		if body.Compact.Threshold > 0.5 && body.Compact.Threshold < 1 {
			a.Cfg.CompactThreshold = body.Compact.Threshold
		}
		clampPct := func(v int) int {
			if v < 0 {
				return 0
			}
			if v > 100 {
				return 100
			}
			return v
		}
		if body.Compact.Interval != nil {
			v := *body.Compact.Interval
			if v < 0 {
				v = 0
			}
			a.Cfg.CompactInterval = v
		}
		if body.Compact.Unit == "chars" || body.Compact.Unit == "tokens" {
			a.Cfg.CompactUnit = body.Compact.Unit
		}
		if body.Compact.LlmPct != nil {
			a.Cfg.CompactLlmPct = clampPct(*body.Compact.LlmPct)
		}
	}
	// 询问提醒三键合并（只传变的键）：afterSec 钳 30-600；text 去空白，空串
	// 存空（askAlertText 读取时回默认）。开关原样存（nil=默认开的语义在读取侧）。
	if body.AskAlert != nil {
		if body.AskAlert.Enabled != nil {
			a.Cfg.AskAlert.Enabled = body.AskAlert.Enabled
		}
		if body.AskAlert.AfterSec != nil {
			v := *body.AskAlert.AfterSec
			if v < 30 {
				v = 30
			}
			if v > 600 {
				v = 600
			}
			a.Cfg.AskAlert.AfterSec = v
		}
		if body.AskAlert.Text != nil {
			a.Cfg.AskAlert.Text = strings.TrimSpace(*body.AskAlert.Text)
		}
	}
	// 排队消息自动续发开关：原样存（读侧按「nil=默认开」解析，见 queueAutoSendOn）。
	// 关掉后本轮结束不自动发队列，排队坞给「继续发送」入口。
	if body.QueueAutoSend != nil {
		v := *body.QueueAutoSend
		a.Cfg.QueueAutoSend = &v
	}
	// 关闭窗口驻留托盘开关：原样存（读侧按「nil=默认开」解析，见 closeToTrayOn）。
	// 关掉后桌面版关窗即真正退出；改动即时生效，无需重启。
	if body.CloseToTray != nil {
		v := *body.CloseToTray
		a.Cfg.CloseToTray = &v
	}
	a.Cfg.syncLegacyFields()
	if err := a.Cfg.Save(a.CfgPath); err != nil {
		writeErr(w, 500, "保存配置失败: "+err.Error())
		return
	}
	// 点缀色有变：顺手同步给语音输入法的联动文件（输入法胶囊底色跟着主题走）
	if body.AccentColor != nil {
		if err := a.writeVoicetypeLink(nil, nil, "", a.Cfg.AccentColor, ""); err != nil {
			log.Printf("[voicetype-link] 同步点缀色失败: %v", err)
		}
	}
	// 远程接入字段有变（开关/设备号/密钥/网关）：立即热启停，无需重启进程
	if a.Cfg.RemoteAccess != oldRA {
		a.syncRemoteAccess()
	}
	a.handleGetConfig(w, r)
}

// ---------- 演示记录器端点（用户直控：输入框旁的录制按钮，见 recorder.go） ----------

// demoRecordBody 起录/停录请求体：session 可选——在会话里点按钮时带上（材料落进
// 该会话的工作区，停录广播也标上会话）；首页（还没开会话）录制时不带，材料照常
// 落全局默认工作区，建会话时由清单通知兜底。workspace 仅首页起录的兜底路径用。
type demoRecordBody struct {
	Session   string `json:"session"`
	Workspace string `json:"workspace"`
}

// demoRecordSession 解析可选的 session 参数并做守卫（存在、本地）；没带 session 时
// 返回 (nil, nil) 表示首页起录。任何模式的本地会话都可录（创建技能专用按钮与其余
// 模式的录制胶囊走同一端点），不再限定创建技能模式。
func (a *App) demoRecordSession(id string) (*SessionMeta, error) {
	if id == "" {
		return nil, nil
	}
	m, err := a.Store.Get(id)
	if err != nil {
		return nil, fmt.Errorf("会话不存在：%s", id)
	}
	if m.Remote != nil {
		return nil, fmt.Errorf("演示记录器仅支持本地会话（当前挂载的是 SSH 远程工作区）")
	}
	return m, nil
}

// handleDemoRecordStart 用户点录制按钮起录。用户主动操作与文件上传同哲学，
// 不走模型权限审批；首页也允许（没开会话时材料落全局默认工作区）。
func (a *App) handleDemoRecordStart(w http.ResponseWriter, r *http.Request) {
	var body demoRecordBody
	_ = json.NewDecoder(r.Body).Decode(&body) // 允许空请求体
	if !recorderSupported() {
		writeErr(w, 400, "演示记录器仅支持 Windows/macOS 桌面（当前平台或构建不支持）")
		return
	}
	sess, err := a.demoRecordSession(body.Session)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	ws := ""
	if sess != nil {
		ws = sess.Workspace
	}
	if ws == "" {
		ws = body.Workspace
	}
	if ws == "" {
		ws = a.Cfg.Workspace
	}
	dir := filepath.Join(ws, recorderBaseDir, recorderDirPrefix+time.Now().Format("20060102-150405"))
	if err := os.MkdirAll(dir, 0755); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if err := recorderStart(dir); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	a.broadcast(Event{Type: "demo_record_started", Output: filepath.ToSlash(dir)})
	writeJSON(w, 200, map[string]any{"ok": 1, "dir": filepath.ToSlash(dir)})
}

// handleDemoRecordStop 停录并收录材料（停钩子、停采集、写 audio.wav，**不等语音
// 识别**——在途段后台转完再重建 INDEX.md 并广播 demo_record_transcribed），把
// 【演示记录】通知正文随响应返回：前端把材料作为一张卡挂进输入框上方的附件区，
// 随用户下一条消息的「用户附件：」块发给模型（首页没开会话时录的也走得通；
// 旧版往会话里落一行注记——折叠成一行没人看见，首页更是无处可落）。
// asrPending=true 时通知里字幕写「后台识别中」，材料卡副标带「语音转写中」。
func (a *App) handleDemoRecordStop(w http.ResponseWriter, r *http.Request) {
	var body demoRecordBody
	_ = json.NewDecoder(r.Body).Decode(&body)
	sess, err := a.demoRecordSession(body.Session)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	stats, err := recorderStop()
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	// INDEX.md 先按当前材料生成一份（停录不等识别：在途字幕段还没有），后台识别
	// 收尾时再重建一次把字幕并进去（recorderASRDone）
	if err := buildRecorderIndex(stats); err != nil {
		log.Printf("演示记录 INDEX.md 生成失败：%v（%s 的 events.jsonl 仍可直接读）", err, stats.Dir)
	}
	ev := Event{Type: "demo_record_stopped", Output: filepath.ToSlash(stats.Dir)}
	if sess != nil {
		ev.SessionID = sess.ID
	}
	a.broadcast(ev)
	writeJSON(w, 200, map[string]any{"ok": 1, "dir": filepath.ToSlash(stats.Dir),
		"ms": stats.MS, "events": stats.Events, "shots": stats.Shots, "audio": stats.AudioOK,
		"asrPending": stats.ASRPending, "cues": stats.Cues,
		"note": demoRecordStopNote(stats)})
}

// handleDemoRecordStatus 录制按钮的初始态/恢复态查询：supported 决定按钮是否
// 可用，active+dir 决定显示 ▶（起录）还是 ■（停止收录）。
func (a *App) handleDemoRecordStatus(w http.ResponseWriter, r *http.Request) {
	active, dir := recorderActiveInfo()
	writeJSON(w, 200, map[string]any{"supported": recorderSupported(), "active": active, "dir": dir, "text": recorderStatusText()})
}

func (a *App) handleListSessions(w http.ResponseWriter, r *http.Request) {
	if parent := r.URL.Query().Get("parent"); parent != "" {
		list, err := a.Store.Children(parent)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		stops := a.Store.LastStops() // 异常中断标记（空=正常收口，见 Store.SetLastStop）
		pins := a.Store.PinnedTitles()
		for _, m := range list {
			m.LastStop = stops[m.ID]
			m.TitlePinned = pins[m.ID]
			if a.IsRunning(m.ID) {
				m.Status = "running"
			}
		}
		writeJSON(w, 200, map[string]any{"sessions": list})
		return
	}
	list, err := a.Store.List()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	// 执行状态以内存注册表为准：数据库那列只用于服务重启后的中断恢复；
	// 异常中断标记（侧栏「⚠ 已中断」）同理不读会话表，一次取齐后按 id 分发
	stops := a.Store.LastStops()
	pins := a.Store.PinnedTitles() // 标题钉住标记（右键「恢复自动命名」按它显隐）
	for _, m := range list {
		m.LastStop = stops[m.ID]
		m.TitlePinned = pins[m.ID]
		if m.Status != "running" && a.IsRunning(m.ID) {
			m.Status = "running"
		}
	}
	writeJSON(w, 200, map[string]any{"sessions": list})
}

func (a *App) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Mode           string           `json:"mode"`
		Workspace      string           `json:"workspace"`
		Title          string           `json:"title"`
		ParentID       string           `json:"parent"`
		Provider       string           `json:"provider"`
		Model          string           `json:"model"`
		Permission     string           `json:"permission"`
		Thinking       string           `json:"thinking"`
		PlanMode       bool             `json:"planMode"`
		GoalMode       bool             `json:"goalMode"`
		QuickChat      bool             `json:"quickChat"`
		GoalText       string           `json:"goalText"`
		Tools          []string         `json:"tools"`
		Remote         *RemoteWorkspace `json:"remote"`
		InheritContext bool             `json:"inheritContext"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body) // 允许空请求体
	// 建会话全部收口在 createSession（sessioncreate.go）：字段构造、权限默认、
	// 能力默认、分支克隆、历史继承、演示材料兜底——HTTP 人工建会话与
	// dispatch_task / dispatch_sub 派发建会话走同一处，「人工是什么效果，
	// 派发就是什么效果」。
	m, err := a.createSession(createSessionParams{
		Mode: body.Mode, Workspace: body.Workspace, Title: body.Title,
		ParentID: body.ParentID, Provider: body.Provider, Model: body.Model,
		Permission: body.Permission, Thinking: body.Thinking,
		PlanMode: body.PlanMode, GoalMode: body.GoalMode, GoalText: body.GoalText,
		QuickChat: body.QuickChat,
		Tools:     body.Tools, Remote: body.Remote,
		CloneFromParent: body.InheritContext, CopyHistory: body.InheritContext,
	})
	if err != nil {
		writeErr(w, createSessionErrCode(err), err.Error())
		return
	}
	writeJSON(w, 200, m)
}
func (a *App) sessionFromPath(w http.ResponseWriter, r *http.Request) *SessionMeta {
	m, err := a.Store.Get(r.PathValue("id"))
	if err != nil {
		writeErr(w, 404, "会话不存在")
		return nil
	}
	return m
}

// slimRowsForUI 对下发前端的消息副本做瘦身（只改本次响应的内存对象，库内原样）：
//   - request/audit 是审计工件：前端不展示（导出走 /api/sessions/{id}/export
//     服务端直读），正文不下发——与 checkpoint 的 Before 不下发同一思路；
//   - prompt 拼装快照「相对上一条无变化」→ 只发空壳 {}，前端跳过空壳、只见
//     变化行（规范 §4「只讲变化」）；有变化才完整下发（sys/tools 全文 + 引擎
//     记录的 chg）。变化与否**不在这里比对**——上下文引擎开轮时已算好记在行里
//     （promptChange，见 ContextEngine 契约 6），这里只按记录决定形态；老行
//     （chg 字段出现前落的）按 sys/tools 与上一条逐字比较补判，仅作历史库兼容。
//
// [lo, hi) 是本次下发的窗口（不分批即全量）：窗口内第一条完整快照保留全文——
// 不论它相对上一条变没变——前端据此交代「系统提示词已拼装 / 工具定义」的首见
// 形态；之后的无变化行才掏空。实时推送（OpenRound）与这里同一口径：无变化只推
// 空壳。比对基于原始正文（上一条 prompt 的原始 sys/tools），空壳不参与比较。
func slimRowsForUI(all []*StoredMessage, lo, hi int) {
	var last *promptRec
	sawFull := false
	for i := 0; i < hi && i < len(all); i++ {
		m := all[i]
		switch m.Kind {
		case kindRequest, kindAudit:
			m.Content = ""
		case kindPrompt:
			var cur promptRec
			if json.Unmarshal([]byte(m.Text()), &cur) != nil {
				continue // 坏行原样下发（前端同样忽略坏行）
			}
			legacy := cur.Chg == nil
			if legacy {
				// 老行：按旧口径（与上一条 sys/tools 逐字比较）补判，并把结果补记进
				// 响应副本——前端拿到的形态与新行一致，不必再分辨新老行
				chg := promptChange{First: last == nil}
				if last != nil {
					if last.Sys != cur.Sys {
						chg.Sys, chg.PrevSys = true, last.Sys
					}
					chg.ToolsAdd, chg.ToolsDel = toolNameDiff(last.Tools, cur.Tools)
				}
				cur.Chg = &chg
			}
			unchanged := !cur.Chg.changed()
			cur.Tools = append([]ToolDef(nil), cur.Tools...) // 自持副本，别引用解码缓冲
			last = &cur
			if i < lo {
				continue // 窗口之前：只作老行比较的基线，不在本次响应里
			}
			if unchanged && sawFull {
				m.Content = "{}"
				continue
			}
			sawFull = true
			if legacy {
				if b, err := json.Marshal(cur); err == nil {
					m.Content = string(b)
				}
			}
		}
	}
}

// attachEnvRenders 给一批行里的 env 行附上 render（模型实际收到的消息文本与形态，
// 见 context.go renderEnvRows）：renders 由会话全量原始行算出，rows 里不在其中
// 的 env 行不附——那条模型看不到（摘要已覆盖 / 规则压缩整行省略），前端同样不显示。
func attachEnvRenders(rows []*StoredMessage, renders map[int64]envRender) {
	for _, m := range rows {
		if m.Kind != kindEnv {
			continue
		}
		if r, ok := renders[m.Seq]; ok {
			r := r
			m.Render = &r
		}
	}
}

// sessionTailDefault 会话详情不带分页参数时的缺省窗口（条）：与前端 LOAD_BATCH
// 同口径。详情接口不再有「不带参数 = 全量」的形态（见 handleGetSession）。
const sessionTailDefault = 1000

// olderInfo 是分批加载时「切点之前还有多少没下发」。
type olderInfo struct {
	Count int `json:"count"`
}

// isTurnStartMsg 判断某行是否回合起点（真实用户发言 / AI 发出的用户消息），
// 口径与前端 lastTurnStart 一致。旧库残留的注入通知曾是 kind 空的 user 行，
// 只能按正文前缀识别（规范 §5）——【 开头或 <goal_round> 的按通知处理，
// 不作为回合边界。
func isTurnStartMsg(m *StoredMessage) bool {
	if m.Role != "user" {
		return false
	}
	if m.Kind == "aiuser" {
		return true
	}
	if m.Kind != "" && m.Kind != "chat" {
		return false
	}
	txt := m.Text()
	return !strings.HasPrefix(txt, "【") && !strings.HasPrefix(txt, "<goal_round>")
}

// tailCut 算出「最近 n 条」这批的窗口起点 seq（回合对齐后）与切点前剩余条数。
func (a *App) tailCut(id string, n int) (int64, *olderInfo, error) {
	var cut int64
	if seq, ok, err := a.Store.SessionSeqAt(id, 0, n); err != nil {
		return 0, nil, err
	} else if ok {
		cut = seq
	}
	cut = a.alignTurnStart(id, cut)
	cnt, err := a.Store.SessionCountBefore(id, cut)
	if err != nil {
		return 0, nil, err
	}
	return cut, &olderInfo{Count: cnt}, nil
}

// alignTurnStart 把批次窗口的起点向前对齐到回合起点（口径与前端 lastTurnStart 一致，
// 见 isTurnStartMsg）：起点落在回合中间时**向前**扩到含完整回合——若向右缩，起点之前
// 的残段会被后续批次的对齐再次跳过，永远不被渲染。另：切点正好落在 inherit 标记行
// 之后时把标记行并入本批（继承段与其克隆历史不拆开），即起点回到会话开头。
func (a *App) alignTurnStart(id string, cut int64) int64 {
	if cut <= 0 {
		return cut // 0 = 从头取，没有更早的残段要对齐
	}
	if ts, err := a.Store.SessionTurnStartBefore(id, cut); err == nil && ts > 0 {
		cut = ts
	}
	if n, err := a.Store.SessionCountBefore(id, cut); err == nil && n == 1 {
		if k, err := a.Store.SessionFirstKind(id); err == nil && k == inheritKind {
			return 0
		}
	}
	return cut
}

// handleSessionInherit 是子对话「承接自 <父标题> · 更早 N 条」的只读数据源：按
// 承接锚点回父会话里取更早的一批历史（懒加载），不复制、不写库。
//
// 接口契约（前端与验收都按这份走）：
//
//	GET /api/sessions/{id}/inherit?before_seq=<父会话 seq>&limit=<n，缺省 200，上限 500>
//	200 {"parentId":"…","parentTitle":"…",
//	     "messages":[ {seq,role,kind,content,toolCalls?,createdAt,…}, …按 seq 升序 ],
//	     "older":{"count": <这条批之前还剩多少条>}}
//	400 该会话没有承接锚点（旧版子对话：完整历史本来就在会话里，没有更早的可加载）
//	404 会话不存在；500 读库失败
func (a *App) handleSessionInherit(w http.ResponseWriter, r *http.Request) {
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	raw, err := a.Store.InheritMark(m.ID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	var mark inheritMark
	if x := strings.TrimSpace(raw); x != "" {
		_ = json.Unmarshal([]byte(x), &mark)
	}
	if mark.Parent == "" || mark.From == 0 {
		writeErr(w, 400, "该会话没有承接锚点：旧版子对话的完整历史已在会话内，没有更早的可加载")
		return
	}
	before := mark.From
	if v, perr := strconv.ParseInt(r.URL.Query().Get("before_seq"), 10, 64); perr == nil && v > 0 {
		before = v
	}
	limit := 200
	if v, perr := strconv.Atoi(r.URL.Query().Get("limit")); perr == nil && v > 0 {
		limit = v
	}
	if limit > 500 {
		limit = 500
	}
	rows, left, err := a.Store.InheritRowsBefore(mark.Parent, before, limit)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	slimRowsForUI(rows, 0, len(rows)) // 下发瘦身：库内原样，只削响应副本（同会话详情）
	// 继承段里的 env 行同样附 render：按父会话自身的快照序列渲染（历史视角——
	// 这些行当时就是按那个序列发给父对话模型的）
	if parentRaw, perr := a.Store.RawMessagesAll(mark.Parent); perr == nil {
		attachEnvRenders(rows, renderEnvRows(parentRaw, 0))
	}
	title := mark.Title
	if title == "" {
		if p, perr := a.Store.Get(mark.Parent); perr == nil {
			title = p.Title
		}
	}
	writeJSON(w, 200, map[string]any{
		"parentId": mark.Parent, "parentTitle": title,
		"messages": rows, "older": map[string]any{"count": left},
	})
}

func (a *App) handleGetSession(w http.ResponseWriter, r *http.Request) {
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	// 消息窗口由查询参数选，三种口径，**没有隐式全量**（2026-11-27 起缺省也按
	// sessionTailDefault 取最近一批）：此前不带参数 = 整段历史全量下发，而前端
	// 「后端还在跑吗」的探测（每轮收尾 / 切回前台 / 流看门狗 / 刷新按钮）正是
	// 不带参数调的详情——超长对话几 MB，远程手机上切回前台一次就是几 MB 下载，
	// 把同一条中继通道上的对话流挤成假死。要更早的历史显式 before_seq 接力；
	// 真要全量的只有导出（/export）与历史读取工具，它们直读库、不走这里。
	//   tail=N        最近 N 条（回合对齐，见 alignTurnStart），older 携带切点前剩余条数
	//   before_seq=S  切点之前一批（limit 可选），同样回合对齐——前端上翻接力
	//   after_seq=S   只取 seq 大于 S 的增量（流断线补拉：已加载的一条不重传），无 older
	//
	// 2026-11-30：窗口按 seq 边界**直接取库里那一段**（SessionWindow），不再先把
	// 整段历史读出来再切片——库到 2 GB 后页冷时那次全量读要几十秒（实测最大会话
	// 9177 条、全库扫描 43 s），而这里一次只看最近一批。
	q := r.URL.Query()
	after, _ := strconv.ParseInt(q.Get("after_seq"), 10, 64)
	var cut, hi int64
	var olderPtr *olderInfo
	if n, terr := strconv.Atoi(q.Get("tail")); terr == nil && n > 0 {
		var err error
		if cut, olderPtr, err = a.tailCut(m.ID, n); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
	} else if bs, berr := strconv.ParseInt(q.Get("before_seq"), 10, 64); berr == nil && bs > 0 {
		lim := 0
		if v, lerr := strconv.Atoi(q.Get("limit")); lerr == nil && v > 0 {
			lim = v
		}
		hi = bs
		if lim > 0 {
			start, ok, err := a.Store.SessionSeqAt(m.ID, bs, lim)
			if err != nil {
				writeErr(w, 500, err.Error())
				return
			}
			if ok {
				cut = start
			}
			cut = a.alignTurnStart(m.ID, cut)
			cnt, err := a.Store.SessionCountBefore(m.ID, cut)
			if err != nil {
				writeErr(w, 500, err.Error())
				return
			}
			olderPtr = &olderInfo{Count: cnt}
		} else {
			// 不带 limit：空窗口 + 报总条数（与旧口径一致：前端上翻一律带 limit）
			cnt, err := a.Store.MessageCount(m.ID)
			if err != nil {
				writeErr(w, 500, err.Error())
				return
			}
			olderPtr = &olderInfo{Count: cnt}
		}
	} else if after > 0 {
		cut = after + 1
	} else {
		var err error
		if cut, olderPtr, err = a.tailCut(m.ID, sessionTailDefault); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
	}
	msgs, err := a.Store.SessionWindow(m.ID, cut, hi)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	// 压缩摘要行并入下发副本（按 seq 归位到发生位置）：前端把每次模型摘要压缩
	// 显示为一枚常显卡片（覆盖到哪一条 + 点开看完整摘要）。MessagesWithSeq 的
	// 过滤口径不动（历史读取工具等仍拿不到摘要行），只补界面这一份；窗口外的
	// 摘要行不下发（与切片的旧口径一致）。
	// env 行的 render（模型实际收到的消息文本与形态）同样只需 env 与摘要两类行，
	// 按组装口径从它们算出（与 buildContext 同一函数，边界同为生效摘要的覆盖边界）。
	metaRows, err := a.Store.MessagesOfKinds(m.ID, kindEnv, kindSummary)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	boundary := int64(0)
	for _, s := range activeSummaries(metaRows) {
		if s.CoversUpTo > boundary {
			boundary = s.CoversUpTo
		}
	}
	envRenders := renderEnvRows(metaRows, boundary)
	for _, s := range metaRows {
		if s.Kind != kindSummary {
			continue
		}
		if s.Seq < cut || (hi > 0 && s.Seq >= hi) {
			continue
		}
		msgs = append(msgs, s)
	}
	sort.Slice(msgs, func(i, j int) bool { return msgs[i].Seq < msgs[j].Seq })
	// 下发瘦身：库内原样，只削响应副本（见函数注释）。窗口内首条快照的形态取决
	// 于它与窗口前最后一条快照的差异，所以把那条基线一起喂进去（lo 之前只作基线）
	slimAll := msgs
	slimLo := 0
	if base, berr := a.Store.LastPromptBefore(m.ID, cut); berr != nil {
		writeErr(w, 500, berr.Error())
		return
	} else if base != nil {
		slimAll = append([]*StoredMessage{base}, msgs...)
		slimLo = 1
	}
	slimRowsForUI(slimAll, slimLo, len(slimAll))
	attachEnvRenders(msgs, envRenders)
	// running 与 pending 以内存运行时为准：刷新页面后据此自动接上执行流、
	// 恢复「已插话/已排队」的显示，不依赖刷新前的页面状态
	cps, err := a.Store.CheckpointsAfter(m.ID, 0) // seq 从 1 起，>0 即全部
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	for _, cp := range cps {
		cp.Before = nil // 正文不下发，前端只做清单展示
	}
	dvs, err := a.Store.DeliveriesFor(m.ID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	// meta 一并带上钉住标记：title_worker 的预检读 meta.titlePinned——此前只有
	// 顶层字段，预检永远落空，钉住会话每个节奏轮都白调一次模型再吃 409
	m.TitlePinned = a.titlePinned(m.ID)
	// 运行态与 /run 轻接口同一份（sessionRunState）：详情 = 运行态 + 数据（meta/消息窗口/
	// 检查点/交付），/run = 运行态 + 最后一条用户发言；两处口径不可能分叉
	resp := a.sessionRunState(m)
	resp["meta"] = m
	resp["messages"] = msgs
	resp["checkpoints"] = cps
	resp["deliveries"] = dvs
	// meta 一并带上钉住标记：title_worker 的预检读 meta.titlePinned——此前只有
	// 顶层字段，预检永远落空，钉住会话每个节奏轮都白调一次模型再吃 409
	resp["titlePinned"] = m.TitlePinned // 手动命名钉住：AI 自动标题（组件 session-title）停改
	if olderPtr != nil {
		resp["older"] = *olderPtr // 分批加载：上面未下发的条数（无此字段 = 增量/无更早）
	}
	writeJSON(w, 200, resp)
}

// sessionRunState 会话运行态（以内存运行时为准）：是否在执行、库里的状态列、待生效
// 队列（插话/排队/暂停）、最近一次失败原因。会话详情与 /run 轻接口共用这一份——
// 「打开会话」连消息一起拿，「后端还在跑吗」的探测只要这一份，两处口径不可能分叉。
// 响应键：running / status / pending / error / errorKind
func (a *App) sessionRunState(m *SessionMeta) map[string]any {
	return map[string]any{
		"running":   a.IsRunning(m.ID),
		"status":    m.Status,
		"pending":   a.pendingOf(m.ID),
		"error":     a.runError(m.ID),   // 最近一次失败原因（输入框上方报错条 + 重试）；服务重启后从 meta 回读
		"errorKind": a.runErrKind(m.ID), // conn=连接类（按钮叫「重试连接」）/ other
	}
}

// handleSessionRun 会话运行态（轻量，**不带消息**）= sessionRunState + 最后一条用户
// 发言。前端「后端还在跑吗」的探测——每轮收尾（endTurn）、切回前台（visibilitychange）、
// 流看门狗重建、壳的刷新按钮、发送断连兜底——全走这里。此前它们调会话详情且不带
// 分页参数，等于整段历史全量下发：超长对话几 MB，远程手机上切回前台一次就是几 MB
// 下载，与同一通道上的对话流抢带宽（2026-11-27 用户报「退到别处再回来就几兆每秒
// 加载、半天加载不完」的根源之一）。
// 响应：{running, status, pending, error, lastUserChat:{seq,content}|null}
func (a *App) handleSessionRun(w http.ResponseWriter, r *http.Request) {
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	resp := a.sessionRunState(m)
	// 发送断连兜底要判「刚才那条消息服务端收下了没」（前端 userChatLanded）：
	// 只需最后一条用户发言，带在运行态里一并回，省掉一次消息拉取
	resp["lastUserChat"] = nil
	if last, err := a.Store.LastUserChat(m.ID); err == nil && last != nil {
		if s, ok := last.Content.(string); ok {
			resp["lastUserChat"] = map[string]any{"seq": last.Seq, "content": s}
		}
	}
	writeJSON(w, 200, resp)
}

// messageTextOf 把消息正文文本化（轻量列表用）：字符串直取；分块数组拼 text 块；
// 其余罕见形态按 JSON 短打。完整原文仍以 GET /api/sessions/{id} 的渲染口径为准。
func messageTextOf(m Message) string {
	switch c := m.Content.(type) {
	case string:
		return c
	case []any:
		var sb strings.Builder
		for _, blk := range c {
			bm, _ := blk.(map[string]any)
			if t, _ := bm["text"].(string); t != "" {
				if sb.Len() > 0 {
					sb.WriteString("\n")
				}
				sb.WriteString(t)
			}
		}
		return sb.String()
	default:
		raw, _ := json.Marshal(m.Content)
		return string(raw)
	}
}

// handleSessionMessages 会话消息的轻量文本列表（组件/辅助生成场景）：只回
// seq/role/text/origin，支持 role 过滤（如 ?role=user——prompt/request 等系统
// 行天然排除）与 limit（从最新往回收）。插话消息（origin=interject，执行中
// 插入的用户发言）默认排除——辅助场景按「正常轮次」计数时不应把插话算进去。
// 完整渲染口径仍是 GET /api/sessions/{id}，导出仍是 /export。
func (a *App) handleSessionMessages(w http.ResponseWriter, r *http.Request) {
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	role := strings.TrimSpace(r.URL.Query().Get("role"))
	limit := 0
	if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v > 0 {
		limit = v
	}
	msgs, err := a.Store.MessagesWithSeq(m.ID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	out := []map[string]any{}
	for _, sm := range msgs {
		if role != "" && sm.Role != role {
			continue
		}
		if sm.Origin == "interject" || sm.Origin == "share-interject" {
			continue // 插话不计入轮次类场景（AI 自动标题的口径）
		}
		text := messageTextOf(sm.Message)
		if strings.TrimSpace(text) == "" {
			continue // 附件注记/控制行等无文本行不占列表
		}
		out = append(out, map[string]any{"seq": sm.Seq, "role": sm.Role, "text": text, "origin": sm.Origin})
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	writeJSON(w, 200, map[string]any{"messages": out})
}

func (a *App) handlePatchSession(w http.ResponseWriter, r *http.Request) {
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	var body struct {
		Title      *string   `json:"title"`
		Workspace  *string   `json:"workspace"`
		Provider   *string   `json:"provider"`
		Model      *string   `json:"model"`
		Permission *string   `json:"permission"`
		Thinking   *string   `json:"thinking"`
		PlanMode   *bool     `json:"planMode"`
		GoalMode   *bool     `json:"goalMode"`
		QuickChat  *bool     `json:"quickChat"`
		GoalText   *string   `json:"goalText"`
		Tools      *[]string `json:"tools"`
		Archived   *bool     `json:"archived"`
		Unread     *bool     `json:"unread"`
		// AI 自动标题（组件 session-title）的通道语义：autoTitle=true 是组件改
		// 标题——会话被手动命名（钉住）时 409 拒绝，成功也不打钉；autoTitleUnpin
		// =true 解除钉住（恢复自动改名）。不带这两项的普通 title 修改视为用户
		// 手动命名，改完即钉住（对齐老 DSH「user 来源标题钉住」的决策）。
		AutoTitle      *bool `json:"autoTitle"`
		AutoTitleUnpin *bool `json:"autoTitleUnpin"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "请求体不是合法 JSON")
		return
	}
	// 上下文事件收集：字段有实际变化才记，落库成功后经总线 Notify（导出时间线呈现）
	type ctxNote struct{ kind, detail string }
	var notes []ctxNote
	titleWas := m.Title // 标题是否真的被改：落库后广播 title 事件（前端侧栏/顶栏跟进）
	if body.AutoTitleUnpin != nil && *body.AutoTitleUnpin {
		_ = a.Store.SetSessionData(m.ID, titlePinKey, "")
	}
	if body.Title != nil {
		// 60 字：标题结构是「核心段（8-12 字）：完整描述」，描述几十字方便
		// 搜索与悬停阅读（侧栏列表本身按宽度省略号截断显示，长标题不影响列表）。
		title := truncateRunes(*body.Title, 60)
		if body.AutoTitle != nil && *body.AutoTitle {
			if a.titlePinned(m.ID) {
				writeErr(w, 409, "标题已被用户手动命名（钉住），自动改名停用；可右键该会话选「恢复自动命名」")
				return
			}
			m.Title = title
		} else {
			m.Title = title
			if strings.TrimSpace(title) != "" {
				_ = a.Store.SetSessionData(m.ID, titlePinKey, "1") // 手动命名即钉住
			}
		}
	}
	if body.Workspace != nil {
		oldWS := m.Workspace
		m.Workspace = strings.TrimSpace(*body.Workspace)
		if oldWS != m.Workspace {
			notes = append(notes, ctxNote{ctxWorkspace, "工作目录：" + oldWS + " → " + m.Workspace})
			defer a.scheduleResidualCleanup(oldWS) // 工作区切换：清旧工作区残留
		}
	}
	if body.Provider != nil {
		old := m.Provider
		m.Provider = strings.TrimSpace(*body.Provider)
		if old != m.Provider {
			notes = append(notes, ctxNote{ctxModel, "提供方：" + old + " → " + m.Provider})
		}
	}
	if body.Model != nil {
		old := m.Model
		m.Model = strings.TrimSpace(*body.Model)
		if old != m.Model {
			notes = append(notes, ctxNote{ctxModel, "模型：" + old + " → " + m.Model})
		}
	}
	permWas := permModeOf(m)                          // 权限旧值：SaveMeta 后生成【权限变更】注入用
	permWasTools := append([]string(nil), m.Tools...) //（须在 Permission/Tools 两个分支改动之前捕获）
	if body.Permission != nil {
		was := permModeOf(m)
		wasTools := m.Tools
		// 权限档落装与能力联动收口在 applyPermissionChange（sessioncreate.go），
		// 与 send_to_session 的 permission 参数同一套；这里只补 HTTP 侧的
		// 上下文事件记录。
		capsChanged := applyPermissionChange(m, *body.Permission, body.Tools != nil)
		if was != permModeOf(m) {
			notes = append(notes, ctxNote{ctxPerm, "权限模式：" + was + " → " + permModeOf(m)})
		} else if capsChanged && body.Tools == nil {
			notes = append(notes, ctxNote{ctxPerm, "能力开关随权限联动：" + toolIDsOf(wasTools) + " → " + toolIDsOf(m.Tools)})
		}
	}
	if body.Thinking != nil {
		// 合法档位枚举单源在 validThinkingLevel（sessioncreate.go）：PATCH 改设置、
		// 派发工具的 thinking 参数、人工建会话三处同一套（同一档位串在不同协议
		// 渠道由协议层各自映射，见 llmproto.go）
		t := strings.TrimSpace(*body.Thinking)
		if !validThinkingLevel(t) {
			writeErr(w, 400, "thinking 档位必须是 "+thinkingLevelsDoc+" 或空")
			return
		}
		old := m.Thinking
		m.Thinking = t
		if old != t {
			notes = append(notes, ctxNote{ctxThinking, "思考档位：" + old + " → " + t})
		}
	}
	if body.PlanMode != nil {
		old := m.PlanMode
		m.PlanMode = *body.PlanMode
		if old != m.PlanMode {
			notes = append(notes, ctxNote{ctxMode, "计划模式：" + boolZh(old) + " → " + boolZh(m.PlanMode)})
		}
	}
	if body.QuickChat != nil {
		// 快速问答（2026-12-23 起名「快速聊天」，2026-12-28 更名）：轻量问答档
		// 开关。不改权限、不改工具目录；注记走 ctxMode → 触发环境快照即时重发
		// （快照里增删「快速问答」两行）。
		old := m.QuickChat
		m.QuickChat = *body.QuickChat
		if old != m.QuickChat {
			notes = append(notes, ctxNote{ctxMode, "快速问答：" + boolZh(old) + " → " + boolZh(m.QuickChat)})
		}
	}
	if body.GoalText != nil {
		m.GoalText = truncateRunes(*body.GoalText, 2000)
	}
	if body.GoalMode != nil {
		old := m.GoalMode
		m.GoalMode = *body.GoalMode
		if old != m.GoalMode {
			notes = append(notes, ctxNote{ctxMode, "目标模式：" + boolZh(old) + " → " + boolZh(m.GoalMode)})
		}
		// 开启/重开目标模式：状态归位 active；关闭时清状态（目标文本保留备查）
		if m.GoalMode {
			m.GoalStatus = "active"
		} else {
			m.GoalStatus = ""
		}
	}
	if body.Archived != nil {
		m.Archived = *body.Archived
	}
	if body.Unread != nil {
		m.Unread = *body.Unread
	}
	if body.Tools != nil {
		old := m.Tools
		m.Tools = *body.Tools
		if fmt.Sprint(old) != fmt.Sprint(m.Tools) {
			notes = append(notes, ctxNote{ctxPerm, "能力开关：" + toolIDsOf(old) + " → " + toolIDsOf(m.Tools)})
		}
	}
	if err := a.Store.SaveMeta(m); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	for _, n := range notes {
		a.ctxEngine().Notify(m, n.kind, n.detail)
	}
	// 标题被改（AI 自动命名组件晚到落库 / 别处窗口手动改名）：广播给所有在线
	// 前端翻新侧栏与顶栏。不加这条的话，组件的改名常在流结束数秒后才落库，而
	// 侧栏只在流结束那一刻刷新一次——用户当面永远看不到标题变化，误以为自动
	// 命名从未生效（10-21 实测排查的根因）。
	if m.Title != titleWas {
		a.broadcast(Event{Type: "title", SessionID: m.ID, Title: m.Title})
	}
	// 环境快照正管的条目（权限/能力/计划目标/工作目录）在 PATCH 落库后立即
	// 重算并按需落新快照——变更瞬间即进时间线与下一次组装的上下文，不等下一
	// 次模型调用；下一次组装做等值比较，不会重复落。env「变化驱动」约束的是
	// 发给模型的差分重发，不约束落库时机。权限变更注记随这份快照落库；
	// emit 广播带 SessionID：空闲会话的前端也能实时翻新「运行环境更新」。
	envTouched, permTouched := false, false
	for _, n := range notes {
		if n.kind == ctxPerm || n.kind == ctxMode || n.kind == ctxWorkspace {
			envTouched = true
		}
		if n.kind == ctxPerm {
			permTouched = true
		}
	}
	if permTouched {
		// 权限档/能力开关变了：补广播一条自带新值的 session_updated。此前 PATCH
		// 只有 env 行一条通道，前端要靠「事件→再拉列表」取数，而列表请求有防抖
		// 合并，流式执行中事件密集时别处窗口拿到旧列表——权限胶囊停在旧档
		// （多窗口权限互不同步的根因）。
		a.broadcast(Event{Type: "session_updated", SessionID: m.ID, Permission: permModeOf(m), Tools: m.Tools})
	}
	if envTouched {
		if note := permChangeNote(permSrcPanel, permWas, permWasTools, m); note != "" {
			a.stashPermNote(m.ID, note)
		}
		// 环境快照行同时进「全局广播」与「本会话执行流」：空闲会话靠前者翻新，
		// 运行中的会话靠后者把「运行环境更新」行实时推进流式视图——只广播的话
		// 流式中的前端会跳过刷新（msgs 数组里没有这行），权限变更提示就看不见
		emit := func(ev Event) {
			ev.SessionID = m.ID
			if r := a.runOf(m.ID); r != nil {
				r.observe(ev)
				r.publish(ev)
			}
			a.broadcast(ev)
		}
		a.maybeAppendEnvSnapshot(m, a.envPrompt(m), emit)
	}
	writeJSON(w, 200, m)
}

// toolIDsOf / boolZh 是上下文事件说明的小格式化辅助（人读一句话进时间线）。
func toolIDsOf(ids []string) string {
	if len(ids) == 0 {
		return "（无）"
	}
	return strings.Join(ids, ",")
}
func boolZh(b bool) string {
	if b {
		return "开"
	}
	return "关"
}

func (a *App) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	oldWS := ""
	if m, err := a.Store.Get(id); err == nil {
		oldWS = m.Workspace
	}
	// 正在执行的会话先停：否则删掉行之后运行协程还在往这个 id 写消息/广播事件，
	// 既留下没有主人的行，也让前端收到指向已删会话的流式帧（2026-11-16 事故的
	// 排查里实测到「删了还能继续对话」的表层观感之一）。停止走与「停止」按钮
	// 同一套分级收口；随后最多等 3 秒让执行体真的收口再删，收不口就按强制终结
	// 处理（forceStopRun 会把注册表摘掉，之后的写入由 wasKilled 拦住）。
	if r0 := a.runOf(id); r0 != nil {
		a.stopRunBy(id, stopActorUser, "会话已被删除")
		deadline := time.Now().Add(stopWatchdogDefault + 2*time.Second)
		for a.IsRunning(id) && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
	}
	a.closeRemoteSession(id) // 断开该会话的 SSH 连接
	if err := a.Store.Delete(id); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	a.ctxEngine().ForgetSession(id) // 内存里的请求缓冲一并摘掉（会话没了，不留死数据）
	a.SessionCX.forget(id) // 会话没了：它的组件/插件覆盖记录一并摘除
	// 上传登记与待执行交付一并清掉：用户删会话即放弃这些（done/failed 的
	// 历史作业行留着无妨，量小且可追溯）
	_ = a.Store.DeleteUploadsForSession(id)
	_ = a.Store.DeletePendingJobsForSession(id)
	// 本会话的 run_python 脚本目录一并回收（.jxai/tmp/<会话id>/，见 run_python.go；
	// 会话没专属工作区时脚本落在全局配置工作区）
	pyWs := oldWS
	if strings.TrimSpace(pyWs) == "" {
		pyWs = a.Cfg.Workspace
	}
	_ = os.RemoveAll(filepath.Join(pyWs, ".jxai", "tmp", id))
	a.scheduleResidualCleanup(oldWS) // 会话结束：清本产品的常驻授权残留
	writeJSON(w, 200, map[string]string{"ok": "1"})
}

// scheduleResidualCleanup 异步清理旧工作区上本产品的沙箱常驻授权残留
// （S-1-80-* 合成 ACE 与 Low 标签）。仅当没有任何会话仍引用该工作区时执行
// （常驻授权是跨会话复用缓存，有人用就留着）；DSH 官方 S-1-4-* 旧残留属
// 用户确认范畴（sandbox acl-audit --revoke）。失败不影响主流程。
func (a *App) scheduleResidualCleanup(workspace string) {
	ws := strings.TrimSpace(workspace)
	if ws == "" {
		return
	}
	go func() {
		sessions, err := a.Store.List()
		if err != nil {
			return
		}
		for _, s := range sessions {
			if s.Workspace == ws {
				return // 仍有会话引用，保留常驻授权
			}
		}
		if n, err := cleanupResidualGrants([]string{ws}); err == nil && n > 0 {
			log.Printf("已清理工作区 %s 的 %d 项沙箱残留授权", ws, n)
		}
	}()
}

// startupIntegrityLabelRestore 启动期把历史密级沙箱（机制已撤除）打在
// 工作区上的常驻 Low 完整性标签还原为 Medium。收集配置工作区与全部会话
// 工作区，异步执行、失败只记日志（WO 引导三步见 restoreStaleIntegrityLabels）。
func (a *App) startupIntegrityLabelRestore(primary string) {
	roots := map[string]bool{}
	if p := strings.TrimSpace(primary); p != "" {
		roots[p] = true
	}
	if a.Store != nil {
		if ss, err := a.Store.List(); err == nil {
			for _, s := range ss {
				if p := strings.TrimSpace(s.Workspace); p != "" {
					roots[p] = true
				}
			}
		}
	}
	if len(roots) == 0 {
		return
	}
	list := make([]string, 0, len(roots))
	for p := range roots {
		list = append(list, p)
	}
	n, err := restoreStaleIntegrityLabels(list)
	switch {
	case err != nil:
		log.Printf("还原历史 Low 完整性标签：完成 %d 个工作区后部分失败: %v", n, err)
	case n > 0:
		log.Printf("已还原历史密级沙箱残留的 Low 完整性标签（%d 个工作区: %v）", n, list)
	}
}

// handleCompact 手动压缩：按按钮位置（body.upTo）压缩该回合及更早的内容。
// CompactMode（设置页「压缩方式」）决定走哪条路：rule 即时规则折叠（零模型
// 调用，毫秒级）；llm 生成覆盖到该轮的摘要。空请求体时按自动压缩的同一
// 字数预算划保留范围。已有摘要永不重压，多次叠加。
func (a *App) handleCompact(w http.ResponseWriter, r *http.Request) {
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	if a.IsRunning(m.ID) {
		writeErr(w, 409, "该会话正在执行，稍后再压缩")
		return
	}
	// Claude Code 插件：PreCompact hook（阻断即取消本次压缩）
	if a.CCPlugins != nil && a.CCPlugins.hasAnyHooks() {
		if oc := a.ccEmitHookEvent(r.Context(), m, "PreCompact", "", nil, nil); oc.Block {
			writeErr(w, 403, "压缩被插件 hook 拒绝："+oc.Reason)
			return
		}
	}
	var body struct {
		UpTo int64 `json:"upTo"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if a.Cfg.CompactMode == "rule" {
		folded, err := 0, error(nil)
		if body.UpTo > 0 {
			folded, err = a.ruleCompactTo(m, body.UpTo)
		} else if folded = a.ruleCompactAuto(m, -1); folded == 0 {
			err = fmt.Errorf("没有可折叠的回合（保留最近约 %d 字）", a.Cfg.KeepChars)
		}
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		a.broadcast(Event{Type: "session_updated", SessionID: m.ID})
		writeJSON(w, 200, map[string]any{"ok": 1, "folded": folded})
		return
	}
	// 模型摘要走后台：大历史的摘要要等模型流式输出一两分钟，挂在 HTTP 请求上
	// 会把按钮吊在「压缩中…」（切走对话回来状态全丢，只能再点一次——又撞上
	// 「该范围已压缩过」）。这里同步做完预检（点错位置/已压过立即报错）就返回
	// 202，模型调用放 goroutine 悄悄跑，完成与失败都经 session_updated 广播，
	// 前端不等待、切走对话不影响（CallSummarizer 本就用独立 context）。
	if a.compactBusyOf(m.ID) {
		writeErr(w, 409, "该会话正在后台压缩，完成或失败会自动通知")
		return
	}
	raw, err := a.Store.RawMessagesAll(m.ID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if _, _, _, err := a.summarizePlan(raw, -1, body.UpTo); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	a.setCompactBusy(m.ID, true)
	a.summarizeAsync(m, "manual", -1, body.UpTo)
	writeJSON(w, 202, map[string]any{"ok": 1, "async": true})
}

// compactBusyOf / setCompactBusy 手动模型摘要压缩的会话级进行中标记：摘要走
// 后台 goroutine，这里挡住同一会话的重复点火——连点两次不会并发跑两个摘要
// 调用（第二个请求直接 409「正在后台压缩」）。
func (a *App) compactBusyOf(id string) bool {
	a.compactRunMu.Lock()
	defer a.compactRunMu.Unlock()
	return a.compactRunning[id]
}

func (a *App) setCompactBusy(id string, on bool) {
	a.compactRunMu.Lock()
	defer a.compactRunMu.Unlock()
	if a.compactRunning == nil {
		a.compactRunning = map[string]bool{}
	}
	if on {
		a.compactRunning[id] = true
	} else {
		delete(a.compactRunning, id)
	}
}

// summarizeAsync 把一次模型摘要放到后台执行（手动压缩的「悄悄压缩」形态）：
// 先广播 compact_started 让前端进入「后台压缩中」状态，goroutine 里完成摘要
// 与落库（doSummarize 成功时自带 reason=compact 广播）；失败广播 compact_failed。
// 调用方必须已置位 compactRunning（先 set 再调，防两个请求同时穿过忙检查）。
func (a *App) summarizeAsync(sess *SessionMeta, origin string, keepTail int, upTo int64) {
	a.broadcast(Event{Type: "session_updated", SessionID: sess.ID, Data: map[string]any{"reason": "compact_started"}})
	go func() {
		defer a.setCompactBusy(sess.ID, false)
		if _, err := a.doSummarize(sess, origin, keepTail, upTo); err != nil {
			a.broadcast(Event{Type: "session_updated", SessionID: sess.ID, Data: map[string]any{"reason": "compact_failed", "error": err.Error()}})
		}
	}()
}

// handleAutoCompact 右键上下文菜单「提前自动压缩」：对当前会话手动点火一次
// **自动压缩线路**（autoCompactKick）——按设置的保留字数从最新一轮往前数、
// 装得下的整轮保留，更早的压缩；规则折叠还是模型摘要按当前配置选路。与
// 消息操作条上的「压缩」（handleCompact 手动全量：从指定轮往上全压）和设置页
// 「压缩 AI 助理主管主对话」（固定模型摘要）是三个并存、各自明确的入口。
// 执行中拒绝（409）；PreCompact 插件 hook 与其他压缩入口同一口径（可被阻断）。
func (a *App) handleAutoCompact(w http.ResponseWriter, r *http.Request) {
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	if a.IsRunning(m.ID) {
		writeErr(w, 409, "该会话正在执行，稍后再压缩")
		return
	}
	if a.CCPlugins != nil && a.CCPlugins.hasAnyHooks() {
		if oc := a.ccEmitHookEvent(r.Context(), m, "PreCompact", "", nil, nil); oc.Block {
			writeErr(w, 403, "压缩被插件 hook 拒绝："+oc.Reason)
			return
		}
	}
	folded, async, err := a.autoCompactKick(m)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if async { // 模型摘要放后台（同 handleCompact：立即返回，事件驱动刷新）
		writeJSON(w, 202, map[string]any{"ok": 1, "scope": "auto", "async": true})
		return
	}
	a.broadcast(Event{Type: "session_updated", SessionID: m.ID})
	writeJSON(w, 200, map[string]any{"ok": 1, "scope": "auto", "folded": folded})
}

// autoCompactKick 提前点火一次自动压缩线路，按设置的压缩方式（CompactMode）
// 选路——与 maybeAutoCompact 自动触发同一选路（2026-12-10 用户口径：设置
// 「模型摘要」时这条线路不再被规则通道抢跑）：llm 直接走模型摘要（CompactLlmPct
// 只管自动触发的时机，「提前」点火不受阈值挡）；rule 保持规则通道优先，折无可
// 折回落摘要兜底。规则通道零模型调用、同步折完即返回；模型摘要通道返回
// async=true 由调用方放后台（同一会话级互斥与事件通知，见 summarizeAsync）。
// 规则通道折到内容即止（与自动线路同样提前返回，不再试摘要）；rule 模式下
// 两个通道都没启用时报错，通道启用但预算内没东西可压的报错由下层透传
//（没有可折叠的回合 / 没有可压缩的区间）。
func (a *App) autoCompactKick(m *SessionMeta) (folded int, async bool, err error) {
	if a.Cfg.CompactMode != "rule" {
		// llm（模型摘要）：直接走摘要线路；llm 模式下规则间隔不参与提前点火
	} else if a.Cfg.CompactInterval > 0 {
		if folded = a.ruleCompactAuto(m, -1); folded > 0 {
			return folded, false, nil
		}
		if a.Cfg.CompactLlmPct <= 0 {
			return 0, false, fmt.Errorf("没有可折叠的回合（保留最近约 %d 字）", a.Cfg.KeepChars)
		}
	} else if a.Cfg.CompactLlmPct <= 0 {
		return 0, false, fmt.Errorf("自动压缩未启用：在 设置 · 对话历史与压缩 里把「规则压缩间隔」或「模型摘要阈值」设为大于 0")
	}
	if a.compactBusyOf(m.ID) {
		return 0, false, fmt.Errorf("该会话正在后台压缩，完成或失败会自动通知")
	}
	raw, err := a.Store.RawMessagesAll(m.ID)
	if err != nil {
		return 0, false, err
	}
	if _, _, _, err := a.summarizePlan(raw, -1, 0); err != nil {
		return 0, false, err
	}
	a.setCompactBusy(m.ID, true)
	a.summarizeAsync(m, "auto", -1, 0)
	return 0, true, nil
}

// AI 助理主管主对话现在有多个「版本」（设置 · 对话历史与压缩），当前是哪一版
// AI 助理主管主对话现在有多个「版本」（设置 · 对话历史与压缩），当前是哪一版
// 由库里的指针说了算——a.currentAssistant()，见 assistant_versions.go。
// 以前这里是「会话列表按更新时间倒序取第一个」，多版本下会错位（切回老版本
// 聊一句，它就成了「最近更新的那个」），已彻底收敛到那个唯一口径。

// lastManualSummaryCover 返回会话里「手动」摘要覆盖到的最远 seq（没有则 0）。
// 设置页的压缩按钮要在对话区留一条系统通知，文案里要有「这次压到哪一条」——
// 摘要行本身只带 covers_up_to（见 doSummarize），这里读出来供注记使用。
func (a *App) lastManualSummaryCover(sessionID string) int64 {
	raw, err := a.Store.RawMessagesAll(sessionID)
	if err != nil {
		return 0
	}
	cover := int64(0)
	for _, m := range raw {
		if m.Kind == kindSummary && m.Origin == "manual" && m.CoversUpTo > cover {
			cover = m.CoversUpTo
		}
	}
	return cover
}

// handleAssistantClear 清空 AI 助理主管主对话**当前这一版**的历史（接口保留，
// 设置页已不再提供按钮——那里换成了「新建一版」，见 assistant_versions.go）。
// 服务端只做真活：消息与随消息产生的工件（文件快照登记与正文文件、交付登记、
// 上传登记、待执行交付作业）全部清掉、会话运行态归零（status=idle/未读/用量），
// 并丢掉待生效的插话与排队——清完这一版就是一个全新的同一个对话（会话 id、
// 标题、工作目录、权限、模型、版本号不动，子会话与待办记录也不受影响，别的
// 版本更是一点不碰）。执行中一律拒绝（409）：正在跑的一轮会继续往历史里写，
// 清了也会立刻被冲回来。
func (a *App) handleAssistantClear(w http.ResponseWriter, r *http.Request) {
	m := a.currentAssistant()
	if m == nil {
		writeErr(w, 404, "还没有 AI 助理主管主对话，无需清空")
		return
	}
	if a.IsRunning(m.ID) {
		writeErr(w, 409, "AI 助理主管主对话正在执行，等这一轮跑完再清空")
		return
	}
	// 快照正文文件要按 id 删（行删掉后就查不到 id 了），先取清单
	cps, _ := a.Store.CheckpointsAfter(m.ID, 0)
	ids := make([]int64, 0, len(cps))
	for _, cp := range cps {
		ids = append(ids, cp.ID)
	}
	n, err := a.Store.ClearSession(m.ID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	a.ctxEngine().ForgetSession(m.ID) // 内存里的请求缓冲一并摘掉（历史清空，它也该清）
	if len(ids) > 0 { // .jxai/snapshots/<会话id>/ 下的正文文件随行删除，不留孤儿
		(&toolContext{app: a, sess: m}).deleteSnapshotFiles(ids)
	}
	a.dropPending(m.ID)   // 待生效的插话/排队一并丢弃（界面上的排队坞随之清空）
	a.clearRunError(m.ID) // 输入框上方的报错条也随历史一起消失
	a.broadcast(Event{Type: "session_updated", SessionID: m.ID})
	log.Printf("[设置] 已清空 AI 助理主管主对话 %s（%d 条消息）", m.ID, n)
	writeJSON(w, 200, map[string]any{"ok": 1, "sessionId": m.ID, "cleared": n})
}

// handleAssistantCompact 立即压缩 AI 助理主管主对话**当前这一版**（设置 · 对话历史
// 与压缩 · 压缩按钮）。固定走上下文压缩里「AI 模型压缩」那条路（doSummarize）：无视
// Cfg.CompactMode（规则/关闭都不看），保留窗口与区间划分原样沿用现有实现
// （keepRoundsByBudget：从最近一轮往上数，保留「保留字数」预算内装得下的
// 完整轮；最近一轮自身超预算时摘要覆盖全部历史，不硬保这一轮）。
// 设计目的：AI 助理主管主对话平时也会自动压缩，默认走规则引擎（规则折叠）；等
// 规则引擎也压不动、上下文仍然过长时，用户才会来点这个按钮——所以这里到点
// 一定是模型压缩。origin=manual 与对话里消息级「压缩」按钮的 llm 分支同款
// （独立叠加、永不重压）；没东西可压时透传现有错误文案，不另造话术。
// 执行中拒绝（409）；PreCompact 插件 hook 与手动压缩同一口径（可被阻断）。
// 压完在对话区补一条【已压缩】系统通知：摘要行只是上下文材料、不进普通
// 消息流，用户在对话里见不到它（通知同时是模型可见的 user 消息，下一轮模型
// 自然知道历史已被压缩，与消息级「已折叠」边界提示同一口径）。
func (a *App) handleAssistantCompact(w http.ResponseWriter, r *http.Request) {
	m := a.currentAssistant()
	if m == nil {
		writeErr(w, 404, "还没有 AI 助理主管主对话，没有可压缩的历史")
		return
	}
	if a.IsRunning(m.ID) {
		writeErr(w, 409, "AI 助理主管主对话正在执行，等这一轮跑完再压缩")
		return
	}
	if a.CCPlugins != nil && a.CCPlugins.hasAnyHooks() {
		if oc := a.ccEmitHookEvent(r.Context(), m, "PreCompact", "", nil, nil); oc.Block {
			writeErr(w, 403, "压缩被插件 hook 拒绝："+oc.Reason)
			return
		}
	}
	summary, err := a.doSummarize(m, "manual", -1, 0) // 与 llm 模式自动/手动压缩同一函数、同一保留窗口
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	a.landUserSide(m, fmt.Sprintf(
		"【已压缩】AI 助理主管主对话已用模型摘要压缩：覆盖至第 %d 条历史，摘要 %d 字。摘要开头：%s",
		a.lastManualSummaryCover(m.ID), len([]rune(summary)), clipText(summary, 200)),
		kindReport, "compact", nil)
	a.broadcast(Event{Type: "session_updated", SessionID: m.ID})
	log.Printf("[设置] 已压缩 AI 助理主管主对话 %s（模型摘要 %d 字）", m.ID, len([]rune(summary)))
	writeJSON(w, 200, map[string]any{"ok": 1, "sessionId": m.ID, "strategy": "llm",
		"summary": truncateRunes(summary, 300)})
}

// handleExport 导出两类审计材料，统一向上下文引擎申请（引擎是记录者）：
//
//	?format=md（默认）——运行日志：从会话创建起的完整时间线（上下文组装、
//	  环境快照更新、用户消息、每次模型调用的前缀指纹/用量/缓存命中、模型逐步
//	  输出、报错/停止/压缩/上下文事件等未发给模型的事件）；
//	?format=json ——原始数据：引擎在内存里缓存的本次运行期间最近三次真正发给
//	  模型的完整请求体（与线上发送逐字节同源）+ 相邻两两对比（消息条数/token
//	  估算/工具目录指纹/首条变化消息位置），用于核对到底给模型发了什么、缓存
//	  为何变化。不落库：程序重启后为空（2026-12-04 起）。
//
// 运行日志取自 messages 表原始历史；原始数据取自引擎内存。都只导出当前会话
// （子会话各自单独导出）。
func (a *App) handleExport(w http.ResponseWriter, r *http.Request) {
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	stamp := time.Now().Format("20060102-150405")
	base := strings.ReplaceAll(truncateRunes(m.Title, 30), " ", "_") + "_" + stamp
	if r.URL.Query().Get("format") == "json" {
		data, err := a.ctxEngine().ExportRawRequests(m)
		if err != nil {
			writeErr(w, 404, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(base+"_模型请求.json"))
		_, _ = w.Write(data)
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(base+"_运行日志.md"))
	_, _ = w.Write([]byte(a.ctxEngine().ExportTimeline(m)))
}

func wsOr(a *App, m *SessionMeta) string {
	if m.Workspace != "" {
		return m.Workspace
	}
	return a.Cfg.Workspace
}

// handleUpload 接收文件上传：保存进会话工作区，注记文本随响应返回——由调用方
// 拼进用户消息开头的「用户附件：」块（ATTACH_HEAD），随用户消息一起被模型看到。
// 两种载荷：multipart（浏览器/手机，只复制字节，原件路径拿不到）与
// JSON {path}（桌面端经 /api/pick-file 采集到的本机真实路径，会登记
// uploads 表并告知模型该路径可用作交付目标，见 handleUploadByPath）。
func (a *App) handleUpload(w http.ResponseWriter, r *http.Request) {
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	if strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		a.handleUploadByPath(w, r, m)
		return
	}
	// 256MB：办公 PPT 常带大媒体轻松超 32MB，旧上限会把大文件静默截断成坏文件
	// （LimitReader 截到 32MB 照写不报错）。回环/局域网传 256MB 是用户自己的选择。
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		writeErr(w, 400, "上传解析失败: "+err.Error())
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeErr(w, 400, "缺少 file 字段")
		return
	}
	defer file.Close()
	name := filepath.Base(header.Filename)
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `\/`) {
		writeErr(w, 400, "非法文件名")
		return
	}
	tctx := &toolContext{app: a, sess: m}
	data, err := io.ReadAll(io.LimitReader(file, 256<<20))
	if err != nil {
		writeErr(w, 500, "读取上传内容失败: "+err.Error())
		return
	}
	// 判重与落位和桌面端路径上传（registerUploadPath）同一套规矩：内容一致的
	// 重传当成功处理、不重复落盘；同名不同内容顺延 -2/-3；统一存 .jxai/uploads
	// （不占工作区根目录），永不覆盖任何现有文件。
	uploadsDir, err := tctx.uploadsDirOf()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	dup := tctx.findUploadDuplicate(uploadsDir, fingerprintBytes(data))
	storedName := name
	if dup == "" {
		storedName = tctx.allocUploadName(uploadsDir, name)
		// 用户主动上传不走模型权限审批，直接写（本地或远程 SFTP）；目标永远是
		// 空闲的新名字，覆盖动作不存在
		if err := tctx.envWriteFile(tctx.envPathJoin(uploadsDir, storedName), data); err != nil {
			writeErr(w, 500, "写入工作区失败: "+err.Error())
			return
		}
	}
	dst := dup
	if dst == "" {
		dst = tctx.envPathJoin(uploadsDir, storedName)
	}
	// multipart 也登记 uploads 表（orig_path 留空——交付工具只认登记了原件
	// 路径的记录，无副作用），会话内上传台账与注记口径统一
	u := &Upload{SessionID: m.ID, OrigPath: "", CopyPath: dst, Name: name, Size: int64(len(data)), CreatedAt: now()}
	if err := a.Store.AddUpload(u); err != nil {
		writeErr(w, 500, "上传登记落库失败: "+err.Error())
		return
	}
	var lead string
	switch {
	case dup != "":
		ref := ""
		if uid := a.uploadDupRef(m, dup); uid != "" {
			ref = "（即 " + uid + " 那次上传的文件）"
		}
		lead = fmt.Sprintf("【文件上传】《%s》（%d 字节）：与工作区已有文件 %s 内容完全一致（大小与逐字节哈希比对通过）%s，当上传成功处理，没有重复复制。",
			name, len(data), filepath.ToSlash(dup), ref)
	case storedName != name:
		lead = fmt.Sprintf("【文件上传】《%s》（%d 字节）：工作区里已有同名的其他内容，这份存成了 %s（原有文件未被动过）；已保存到工作区 %s（用户上传的文件统一存放在 .jxai/uploads，不占工作区根目录）。",
			name, len(data), storedName, filepath.ToSlash(dst))
	default:
		lead = fmt.Sprintf("【文件上传】用户上传了文件 %s（%d 字节），已保存到工作区（用户上传的文件统一存放在 .jxai/uploads，不占工作区根目录）；需要了解内容时可用只读工具查看。",
			filepath.ToSlash(dst), len(data))
	}
	note := lead +
		"这次上传没有登记原件路径（浏览器、手机、远程、粘贴只送文件内容，拿不到本机路径），交付工具（deliver_file）无法把成品送回原处；" +
		"确实要交回原位置时，请让用户在桌面端把原文件直接拖进输入框、或用「＋→文件上传」选一次（那条路会登记原件位置）。"
	// 图片附件：入附件库（入库即体检——闸门铁律），注记追加信封行。用户消息
	// 落库时信封被拆成一对自动注入的 read_image 工具调用（见 userimage.go）：
	// 图片走工具结果链路进上下文，支持视觉的模型直接看到图（不必再调
	// read_image）；纯文本模型由 inlineImagesForRequest 把信封换成「路径 +
	// 看不了图」说明。入库失败（格式不受支持/超上限）静默降级为普通文件注记，
	// read_image 仍是兜底路径——上传本身不能因图片体检失败而失败。
	if mt := sniffImageMediaType(data); mt != "" {
		if att, err := a.storeAttachment(data, mt); err == nil {
			note += "\n" + userUploadImageEnvelope(att, filepath.ToSlash(dst))
		}
	}
	// 注记不独立落库：随响应交回，由前端拼进用户消息的「用户附件：」块
	writeJSON(w, 200, map[string]any{"ok": 1, "path": filepath.ToSlash(dst), "size": len(data), "note": note})
}

// handleUploadByPath 桌面端路径上传：前端经 /api/pick-file 拿到本机真实
// 路径后送到这里。与 multipart 不同的是原件路径被登记进 uploads 表——
// 它是 deliver_file 的交付目标来源，注记里会向模型说明这一点。
// 原件就在工作区内时不做复制（避免自己覆盖自己），只登记。
// 具体动作在 registerUploadPath（uploadpath.go）：AI 助理主管派发的附件
// （dispatch_task 的 attachments）复用同一份实现，人工上传与派发附件效果
// 完全一致。
func (a *App) handleUploadByPath(w http.ResponseWriter, r *http.Request, m *SessionMeta) {
	var p struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&p); err != nil {
		writeErr(w, 400, "请求体解析失败: "+err.Error())
		return
	}
	u, note, err := a.registerUploadPath(m, p.Path)
	if err != nil {
		writeErr(w, uploadErrCode(err), err.Error())
		return
	}
	// 注记不独立落库：随响应交回，由前端拼进用户消息的「用户附件：」块
	writeJSON(w, 200, map[string]any{"ok": 1, "path": filepath.ToSlash(u.CopyPath), "orig": filepath.ToSlash(u.OrigPath), "uid": u.UID, "size": u.Size, "note": note})
}

// handleOpenFolder 在系统资源管理器中打开一个目录（工作区行的快捷入口）。
func (a *App) handleOpenFolder(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "请求体不是合法 JSON")
		return
	}
	path := strings.TrimSpace(body.Path)
	if path == "" {
		writeErr(w, 400, "需要 path")
		return
	}
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		writeErr(w, 400, "目录不存在: "+path)
		return
	}
	if err := exec.Command("explorer", path).Start(); err != nil {
		writeErr(w, 500, "打开失败: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"ok": "1"})
}

// handlePickFolder 弹出系统原生“选择文件夹”对话框（与浏览器目录选择器同款），
// 阻塞至用户关闭后返回所选目录绝对路径；用户取消时 path 为空串。
// 浏览器端拿不到绝对路径，而本服务运行在用户本机，由后端弹框是唯一可靠途径。
func (a *App) handlePickFolder(w http.ResponseWriter, r *http.Request) {
	start := strings.TrimSpace(r.URL.Query().Get("start"))
	if start == "" {
		start = a.Cfg.Workspace
	}
	title := strings.TrimSpace(r.URL.Query().Get("title"))
	if title == "" {
		title = "选择工作目录" // 兼容旧调用方；同时也是找对话框窗口用的标题
	}
	path, err := pickFolderSerialized(start, title)
	if err != nil {
		writeErr(w, 500, "无法打开文件夹选择框: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"path": path})
}

// handlePickFile 同款系统原生对话框，但选择文件。默认过滤器限定 *.zip 与
// *.md（技能安装文件，设置页「添加技能」在用）；query 加 filter=all 时不设
// 过滤器（任意文件，聊天上传采集原件真实路径用），multi=1 允许多选。用户
// 取消时 paths 为空数组；返回体保留 path 字段（首个）兼容旧调用方。
func (a *App) handlePickFile(w http.ResponseWriter, r *http.Request) {
	start := strings.TrimSpace(r.URL.Query().Get("start"))
	if start == "" {
		start = a.Cfg.Workspace
	}
	title := strings.TrimSpace(r.URL.Query().Get("title"))
	if title == "" {
		title = "选择文件"
	}
	allFilter := r.URL.Query().Get("filter") == "all"
	multi := r.URL.Query().Get("multi") == "1" || r.URL.Query().Get("multi") == "true"
	log.Printf("[pick-file] 打开原生文件选择框（filter=all:%v multi:%v，阻塞至用户关闭）", allFilter, multi)
	paths, err := pickFileSerialized(start, title, allFilter, multi)
	if err != nil {
		log.Printf("[pick-file] 失败: %v", err)
		writeErr(w, 500, "无法打开文件选择框: "+err.Error())
		return
	}
	log.Printf("[pick-file] 返回 %d 个路径", len(paths))
	first := ""
	if len(paths) > 0 {
		first = paths[0]
	}
	writeJSON(w, 200, map[string]any{"path": first, "paths": paths})
}

// handleInterject 对话中途发消息。
// mode=steer（插话）：排进插话队列；模型调用中（思考/正文输出）会立即打断
// 当前模型流、下一步带着插话重新调模型（kickForSteer → kickModelStream）；
// 工具执行中则宽限 5 秒（steerToolWaitDefault）——命令正常跑完就等下一步
// 调用模型前注入，宽限到点仍未结束就取消当前工具步（与停止同一套 ctx 取消，
// 子进程整树终止）再注入，本轮继续；
// mode=queue（排队）：排进排队队列，本轮结束后作为独立一轮自动发送。
// 会话没在执行时一律按排队处理并顺手把执行拉起来，消息不会卡在队列里。
// 无论哪种 mode：用户亲口发话＝该会话挂着的待审批计划（普通/后台/重启遗留）
// 一律作废，模型接下来直接处理这条消息（见 interact.go 的 voidPendingPlans）；
// 普通计划卡拦着本轮时，排队的消息也按插话注入（本轮卡在审批上，排队到不了）。
func (a *App) handleInterject(w http.ResponseWriter, r *http.Request) {
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	var body struct {
		Content   string `json:"content"`
		Mode      string `json:"mode"`
		VoiceUsed bool   `json:"voiceUsed"` // 本条消息含语音听写转写文字：置位会话粘性标记
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Content) == "" {
		writeErr(w, 400, "content 不能为空")
		return
	}
	// 语音听写粘性标记：用过一次即置位且永不撤下（环境快照据此注入同音错字提示）
	if body.VoiceUsed && !m.VoiceUsed {
		m.VoiceUsed = true
		_ = a.Store.MarkVoiceUsed(m.ID)
	}
	// 普通计划卡拦着本轮时（同步计划在等审批——模型已经输出完，用户眼里这一轮
	// 早就"结束了"），用户的话按插话注入：排队的消息要等本轮结束，而本轮正卡在
	// 审批等待上。下面作废计划后本轮会走到下一步，插话在那一步到达模型。
	running := a.IsRunning(m.ID)
	blockedByPlan := running && a.planWaiterOf(m.ID) != ""
	mode := "queue"
	if (body.Mode == "steer" || blockedByPlan) && running {
		mode = "steer"
	}
	origin := ""
	shareGuest := r.Header.Get("X-JX-Share-Origin") == "1"
	if mode == "steer" {
		// 插话来源标记：随消息落库，AI 自动标题等场景据此把插话与正常轮次区分开。
		// 分享访客插话用 share-interject（保留插话语义，同时让主人端认出是访客发的）
		if shareGuest {
			origin = "share-interject"
		} else {
			origin = "interject"
		}
	} else if shareGuest {
		// 访客消息落进排队队列（收尾竞态）：仍按访客消息记 origin=share，
		// 下一轮由排队续发落地时据它认出「访客轮次」
		origin = "share"
	}
	userMsg := &PendingMsg{Content: strings.TrimSpace(body.Content), Kind: kindChat, Origin: origin}
	// 用户亲发消息＝接管：插话注入的正是经理正在跑的那一轮，经理代批资格立即
	// 撤销（mgrnotify.go，轮次级授权）；排队（本轮结束后发）也照撤——用户已
	// 表态接管，经理在当前轮剩余时间里不再代决。
	a.revokeManagerTurn(m.ID)
	// 用户亲口发话＝挂着的待审批计划一律作废（interact.go 的 voidPendingPlans；
	// 普通/后台/重启遗留一起收）。两条路只差入队与作废的先后：
	//   - 普通计划卡拦着本轮：用户的话**先**入队再唤醒等待者——此刻没有模型流
	//     可 kick，工具一返回主循环就排水，话必须已经在队里；
	//   - 其余（后台计划 / 重启遗留）：**先**作废拿到回执，再与用户的话一起入队、
	//     只 kick 一次——反过来第一次 push 的 kick 会在作废完成前就叫醒主循环排水，
	//     用户的话先到、回执没到，模型白跑一轮再被打断。
	// 回执对跟用户的话走同一条道：排队的用户不希望打断输出，回执就不能替它插话；
	// 会话空闲就直接落库。
	var pm *PendingMsg
	if blockedByPlan {
		pm = a.pushPendingMsg(m.ID, mode, userMsg)
		for _, rp := range a.voidPendingPlans(m, planVoidByMessage) {
			a.deliverPlanVoidReceipt(m, rp, mode)
		}
	} else {
		receipts := a.voidPendingPlans(m, planVoidByMessage)
		if mode == "steer" {
			a.pushPendingBatch(m.ID, mode, append(receipts, userMsg))
			pm = userMsg
		} else {
			for _, rp := range receipts {
				a.deliverPlanVoidReceipt(m, rp, "queue")
			}
			pm = a.pushPendingMsg(m.ID, mode, userMsg)
		}
	}
	if !a.IsRunning(m.ID) && !a.queuePausedOf(m.ID) {
		a.kickQueue(m) // 本轮已经结束：排队消息自己开一轮，不依赖用户再点一次（暂停时只排队不拉起）
	}
	// 响应带上此刻的待生效快照：steer 的 kick 排水极快（打断→注入可在响应写回
	// 前完成），前端若按 mode 盲回显会把已生效的插话重新画成「插话中」虚线框，
	// 且摘框事件早已发过、无人再收——慢链路/远程中继下必现幽灵框。快照是真值：
	// 已排走就不画，还在队里就照画。
	writeJSON(w, 200, map[string]any{"accepted": true, "id": pm.ID, "mode": mode, "pending": a.pendingOf(m.ID)})
}

// deliverPlanVoidReceipt 把「待审批计划已取消」的回执对按用户那条话的走法投递：
// 插话就跟插话，排队就跟排队（排队的用户不希望打断输出，回执不能替它插话），
// 会话空闲就直接落库。多条回执要和用户的话一起进插话队列时不走这里，用
// pushPendingBatch 一次入队只 kick 一次（见 handleInterject）。
func (a *App) deliverPlanVoidReceipt(m *SessionMeta, rp *PendingMsg, mode string) {
	switch {
	case mode == "steer":
		a.pushPendingMsg(m.ID, "steer", rp)
	case a.IsRunning(m.ID):
		a.pushPendingMsg(m.ID, "queue", rp)
	default:
		a.landToolPair(m, rp, nil)
	}
}

// handlePending 处理排队坞上的操作：删除（remove）、提前为插话（steer）、
// 拖拽排序（move，before=锚点项 id，空=队尾）与暂停/恢复队列（pause/resume，
// 这两个是会话级开关，不需要 id）。恢复时若会话空闲且有排队消息，顺手拉起执行。
func (a *App) handlePending(w http.ResponseWriter, r *http.Request) {
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	var body struct {
		ID     string `json:"id"`
		Action string `json:"action"`
		Before string `json:"before"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "请求体格式错误")
		return
	}
	switch body.Action {
	case "pause":
		a.setQueuePaused(m.ID, true)
	case "resume":
		a.setQueuePaused(m.ID, false)
		if !a.IsRunning(m.ID) && len(a.pendingOf(m.ID).Queue) > 0 {
			a.kickQueue(m) // 空闲且有保留的排队消息：接着把它们发完
		}
	case "move":
		if body.ID == "" {
			writeErr(w, 400, "id 不能为空")
			return
		}
		if !a.movePending(m.ID, body.ID, body.Before) {
			writeErr(w, 404, "这条消息已经不在队列里了")
			return
		}
	default: // remove / steer
		if body.ID == "" {
			writeErr(w, 400, "id 不能为空")
			return
		}
		action := "remove"
		if body.Action == "steer" {
			action = "steer"
		}
		if !a.updatePending(m.ID, body.ID, action) {
			writeErr(w, 404, "这条消息已经不在队列里了")
			return
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true, "pending": a.pendingOf(m.ID)})
}

// kickQueue 会话空闲且有排队消息时，起一轮把它发出去（排队消息不依赖前端
// 定时器）：点「继续发送」、空闲时新到的消息、收口兜底续发都走这里。
func (a *App) kickQueue(m *SessionMeta) {
	run, ok := a.beginRun(m.ID)
	if !ok {
		return
	}
	a.serveQueue(m, run)
}

// serveQueue 在后台把排队消息发起来（无请求订阅者时也要跑）。被派发的会话
// （有派发方）走同一条派发链：跑完照旧回报派发方——不能因为「这一轮是队列
// 拉起的」就少了【派发回报】。
func (a *App) serveQueue(m *SessionMeta, run *sessionRun) {
	if owner := a.dispatchOwner(m); owner != nil {
		go a.runSubAgent(owner, m, run)
		return
	}
	go a.executeRun(m, run, nil)
}

// handleFork 分支对话：复制出一个新会话。body.upTo 指定分支点时只复制到
// 该 seq（含）为止——消息级分支按钮用；未指定时复制全部，目标正在执行则只
// 复制到最近一轮完成的位置（最后一条带正文且无工具调用的助手消息）。
func (a *App) handleFork(w http.ResponseWriter, r *http.Request) {
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	var body struct {
		UpTo int64 `json:"upTo"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body) // 允许空请求体（整会话分支）
	all, err := a.Store.RawMessagesAll(m.ID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	msgs := []*StoredMessage{}
	for _, x := range all {
		if x.Kind != "summary" && x.Kind != "request" && x.Kind != "audit" && (body.UpTo <= 0 || x.Seq <= body.UpTo) {
			msgs = append(msgs, x)
		}
	}
	if len(msgs) == 0 {
		writeErr(w, 400, "分支点之前没有可复制的历史")
		return
	}
	// 落库即完成：库里有的都是已完成的小步，整份复制即可（不判断"整轮"）。
	// 唯一不能带走的是尾部未闭合的工具调用组（模型输出完就落库、工具结果还没回来
	// 的那一组，对模型请求不合法）——与子对话继承同一个函数，两个分支入口都过一遍。
	msgs = trimOpenToolGroup(msgs)
	// 源会话若带继承标记行，分支复制后条目数可能被上面的剥尾巴改小，
	// 重写标记里的计数——子对话前端靠它切分继承段，数字不对会错位
	if len(msgs) > 0 && msgs[0].Kind == inheritKind {
		var im inheritMark
		if json.Unmarshal([]byte(msgs[0].Text()), &im) == nil {
			im.Count = len(msgs) - 1
			if b, err := json.Marshal(im); err == nil {
				msgs[0].Message = TextMessage("user", string(b))
			}
		}
	}
	fork := &SessionMeta{
		ID: newID(), Title: m.Title + "（分支）", Mode: m.Mode, Workspace: m.Workspace,
		ParentID: m.ParentID, Provider: m.Provider, Model: m.Model, Permission: m.Permission,
		PlanMode: m.PlanMode, GoalMode: m.GoalMode, Tools: m.Tools,
		// 分支（fork）继承父会话的快速问答档：它是「同一路的副本」，
		// 与子对话的刻意重置不同（子对话是并行的另一路活）
		QuickChat: m.QuickChat,
		CreatedAt: now(), UpdatedAt: now(),
	}
	if permModeOf(fork) == permFull {
		fork.Tools = bundleFullAccessCaps(fork.Tools) // 分支照抄父会话；完全访问照捆绑点亮
	} else {
		// 分支也是"新建的会话"：按默认策略补回默认能力（与创建路径同一函数）
		fork.Tools = mergeCapDefaults(fork.Tools, fork.Mode, permModeOf(fork))
	}
	if err := a.Store.Create(fork); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	seqMap := map[int64]int64{} // 源 seq → 新会话 seq（AppendRow 顺序分配），供快照/交付按图复制
	for _, x := range msgs {
		// Compact/Thinking/Origin/Superseded 一并照搬：分支必须继承源会话的
		// 规则压缩视图（否则折叠状态丢失、上下文瞬间膨胀回去）与思考过程
		//（DeepSeek 思考模式的历史回传依赖它）
		row := &StoredMessage{Message: x.Message, Kind: x.Kind, Origin: x.Origin,
			Compact: x.Compact, Superseded: x.Superseded, Thinking: x.Thinking, CreatedAt: fork.CreatedAt}
		if err := a.Store.AppendRow(fork.ID, row); err == nil {
			seqMap[x.Seq] = row.Seq
		}
	}
	// 文件快照与交付登记跟着消息一起搬过去：分支里同样能回退文件、看交付
	if pairs, err := a.Store.CopySnapshots(m.ID, fork.ID, seqMap); err != nil {
		log.Printf("[快照] 分支 %s 复制快照失败（分支仍可用，只是缺文件历史）: %v", fork.ID, err)
	} else {
		a.copySnapshotFiles(m, fork, pairs)
	}
	// 上传登记同迁（uid 原样保留）：分支历史注记里的 u 编号继续可解析
	if err := a.Store.CopyUploadsOnBranch(m.ID, fork.ID); err != nil {
		log.Printf("[上传] 分支 %s 复制上传登记失败: %v", fork.ID, err)
	}
	(&toolContext{app: a, sess: fork}).ensureJxAI()
	a.broadcast(Event{Type: "session_updated", SessionID: fork.ID})
	writeJSON(w, 200, fork)
}

// handleEdit 编辑历史用户消息并重发：截断该消息之后的全部记录、改写正文、
// 立即续跑一轮。语义对齐 ZCode 的 editUserQuery——同会话内截断重发；文件
// 回退是可选档（workspaceMode=rewind，对齐其"对话+文件重置"提交按钮）：
// 先做安全预检（fail-closed：有外部修改过的文件就整体拒绝并回清单），
// 文件全部恢复成功才截断对话——文件与对话要么都退、要么都不退。
// 仅空闲会话可编辑；系统注入行（回报/上传/目标续跑/继承标记）不可编辑。
func (a *App) handleEdit(w http.ResponseWriter, r *http.Request) {
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	var body struct {
		Seq           int64  `json:"seq"`
		Content       string `json:"content"`
		WorkspaceMode string `json:"workspaceMode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Seq <= 0 || strings.TrimSpace(body.Content) == "" {
		writeErr(w, 400, "需要 seq 与非空 content")
		return
	}
	if body.WorkspaceMode != "preserve" && body.WorkspaceMode != "" && body.WorkspaceMode != "rewind" {
		writeErr(w, 400, "workspaceMode 只能是 preserve 或 rewind")
		return
	}
	if _, ok := w.(http.Flusher); !ok {
		writeErr(w, 500, "当前连接不支持流式响应")
		return
	}
	lock := a.sessLock(m.ID)
	lock.Lock()
	if a.IsRunning(m.ID) {
		lock.Unlock()
		writeErr(w, 409, "该会话正在执行中，等本轮结束后再编辑")
		return
	}
	rows, err := a.Store.RawMessagesAll(m.ID)
	if err != nil {
		lock.Unlock()
		writeErr(w, 500, err.Error())
		return
	}
	valid := false
	for _, x := range rows {
		if x.Seq == body.Seq {
			valid = x.Role == "user" && x.Kind == "chat"
			break
		}
	}
	if !valid {
		lock.Unlock()
		writeErr(w, 400, "只有真实的用户消息可以编辑")
		return
	}
	// 文件回退：预检不安全就整体拒绝（对话不裁剪），把清单回给前端选"仅重发对话"
	var restored []*rewindPlan
	if body.WorkspaceMode == "rewind" {
		tctx := &toolContext{app: a, sess: m}
		safe, unsafe, _, perr := a.planRewind(tctx, m.ID, body.Seq, nil, "")
		if perr != nil {
			lock.Unlock()
			writeErr(w, 500, "文件回退预检失败: "+perr.Error())
			return
		}
		if len(unsafe) > 0 {
			lock.Unlock()
			writeJSON(w, 409, map[string]any{
				"error":   "有文件在快照之后被外部修改，无法安全回退；可改为仅重发对话（不动文件）",
				"blocked": true, "unsafe": unsafe, "safe": safe,
			})
			return
		}
		restored = safe
	}
	content := strings.TrimSpace(body.Content)
	// 图片信封：新内容里的拆出来走自动工具调用；新内容没有信封时，把被删
	// 区间里紧跟本条消息的自动图片调用对带回（用户改文字后图片不丢）
	content, imgEnvs := editUserContentEnvelopes(rows, body.Seq, content)
	doomed, _ := a.Store.CheckpointsAfter(m.ID, body.Seq) // 截断将删掉的快照（拿 id 删正文文件）
	if _, err := a.Store.EditUserMessage(m.ID, body.Seq, content); err != nil {
		lock.Unlock()
		writeErr(w, 500, "编辑落库失败: "+err.Error())
		return
	}
	if len(doomed) > 0 {
		ids := make([]int64, 0, len(doomed))
		for _, cp := range doomed {
			ids = append(ids, cp.ID)
		}
		(&toolContext{app: a, sess: m}).deleteSnapshotFiles(ids)
	}
	if restored != nil {
		tctx := &toolContext{app: a, sess: m}
		if aerr := a.applyRewind(tctx, restored); aerr != nil {
			lock.Unlock()
			log.Printf("[快照] 会话 %s 编辑回退文件失败（已尝试补偿）: %v", m.ID, aerr)
			writeErr(w, 500, "文件回退失败（已自动恢复原状）: "+aerr.Error())
			return
		}
	}
	// 图片的自动 read_image 工具调用对随编辑重发补回（消息行被删后重新落库）
	var imgEvents []Event
	a.landUserImageCalls(m, imgEnvs, func(ev Event) { imgEvents = append(imgEvents, ev) })
	run, ok := a.beginRun(m.ID)
	if !ok {
		lock.Unlock()
		writeErr(w, 409, "该会话正在执行中，等本轮结束后再编辑")
		return
	}
	lock.Unlock()
	// opening 先发 edited 确认帧：前端据此把本地记录截断对齐，再跟随续跑输出
	opening := []Event{{Type: "edited", Seq: body.Seq, Delta: content}}
	opening = append(opening, imgEvents...)
	a.serveRun(w, r, m, run, opening)
}

// handleFileRewind 撤销文件改动：不裁剪对话，只把范围内的文件改动恢复到
// 该范围之前（对齐 ZCode 文件摘要面板上的「撤销」）。三种取数口径：
//   - seqs：按轮撤销（文件改动面板的「全部撤回」）；
//   - path：只撤销这一个文件（折叠行内每行文件的「撤回」），仍限定在 seqs 内；
//   - checkpointId：只恢复到某一条快照之前（历史版本列表里的「恢复到此版本前」）。
//
// 同样 fail-closed：有不安全文件就整体拒绝；成功后落一条可见交代，并只清掉
// 真正用掉的这批快照（其余文件的快照继续留在库里，仍能再次撤回）。
func (a *App) handleFileRewind(w http.ResponseWriter, r *http.Request) {
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	var body struct {
		Seqs         []int64 `json:"seqs"`
		Path         string  `json:"path"`
		CheckpointID int64   `json:"checkpointId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
		(len(body.Seqs) == 0 && body.CheckpointID == 0) {
		writeErr(w, 400, "需要非空 seqs 或 checkpointId")
		return
	}
	if a.IsRunning(m.ID) {
		writeErr(w, 409, "该会话正在执行中，等本轮结束后再撤销")
		return
	}
	tctx := &toolContext{app: a, sess: m}
	path := strings.TrimSpace(body.Path)
	var cps []*Checkpoint
	var err error
	if body.CheckpointID != 0 {
		// 单条快照（历史版本）：只回退该文件到这次改动之前，不看消息序号
		cps, err = a.Store.CheckpointsByIDs(m.ID, []int64{body.CheckpointID})
		if err == nil && len(cps) == 0 {
			writeErr(w, 404, "快照不存在（可能已被清理）")
			return
		}
		if path == "" && len(cps) > 0 {
			path = cps[0].Path
		}
	} else {
		cps, err = a.Store.CheckpointsIn(m.ID, body.Seqs)
		if err == nil && path != "" {
			kept := cps[:0:0]
			for _, cp := range cps {
				if cp.Path == path {
					kept = append(kept, cp)
				}
			}
			cps = kept
		}
	}
	if err != nil {
		writeErr(w, 500, "取快照失败: "+err.Error())
		return
	}
	safe, unsafe, consumed := a.planRewindFor(tctx, cps)
	if len(unsafe) > 0 {
		writeJSON(w, 409, map[string]any{
			"error":   "有文件在快照之后被外部修改，无法安全回退",
			"blocked": true, "unsafe": unsafe, "safe": safe,
		})
		return
	}
	if len(safe) == 0 {
		// 没有可执行项（如"撤回新建"但文件已不在）：目标状态已达成，照样清快照
		if len(consumed) > 0 {
			_ = a.Store.DeleteCheckpoints(m.ID, consumed)
			tctx.deleteSnapshotFiles(consumed)
			a.broadcast(Event{Type: "session_updated", SessionID: m.ID})
		}
		writeJSON(w, 200, map[string]any{"restored": 0, "deleted": 0})
		return
	}
	if err := a.applyRewind(tctx, safe); err != nil {
		log.Printf("[快照] 会话 %s 撤销文件改动失败（已尝试补偿）: %v", m.ID, err)
		writeErr(w, 500, "文件回退失败（已自动恢复原状）: "+err.Error())
		return
	}
	// 这批快照已完成使命：状态已还原，留着会让下次回退拿到错误基线
	if len(consumed) > 0 {
		_ = a.Store.DeleteCheckpoints(m.ID, consumed)
		tctx.deleteSnapshotFiles(consumed)
	}
	names := []string{}
	restored, deleted := 0, 0
	for _, p := range safe {
		if p.Action == "delete" {
			deleted++
		} else {
			restored++
		}
		names = append(names, p.Path)
	}
	note := fmt.Sprintf("【文件回退】用户撤销了文件改动：恢复 %d 个文件、撤回 %d 个新建文件（%s）。",
		restored, deleted, strings.Join(names, "、"))
	_ = a.Store.AppendRow(m.ID, &StoredMessage{Message: TextMessage("user", note), Kind: kindReport, Origin: "rollback", CreatedAt: now()})
	m.UpdatedAt = now()
	_ = a.Store.SaveMeta(m)
	a.broadcast(Event{Type: "session_updated", SessionID: m.ID})
	writeJSON(w, 200, map[string]any{"restored": restored, "deleted": deleted, "paths": names})
}

// handleFileVersions 列出某文件的历史版本（快照）清单——文件改动面板每行
// 的「历史版本」按钮取数。path 用工作区相对路径（与快照同一口径）。同时回
// 当前文件是否存在与体积，供前端标注"当前"与"已删除"。
func (a *App) handleFileVersions(w http.ResponseWriter, r *http.Request) {
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	path := strings.TrimSpace(r.URL.Query().Get("path"))
	if path == "" {
		writeErr(w, 400, "需要 path")
		return
	}
	tctx := &toolContext{app: a, sess: m}
	vers, err := a.fileVersionList(tctx, path)
	if err != nil {
		writeErr(w, 500, "取历史版本失败: "+err.Error())
		return
	}
	payload := map[string]any{"path": path, "versions": vers, "exists": false, "size": 0}
	if data, exists, _ := tctx.workspaceFileBody(path); exists {
		payload["exists"] = true
		payload["size"] = len(data)
	}
	writeJSON(w, 200, payload)
}

// handleFileVersion 取一个历史版本的正文，并附带文件当前内容（供前端就地
// 对比）。版本正文缺失（.jxai/snapshots 正文文件被清掉）时 hasBody=false，
// 前端只展示元数据、不给"恢复"入口。
func (a *App) handleFileVersion(w http.ResponseWriter, r *http.Request) {
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	path := strings.TrimSpace(r.URL.Query().Get("path"))
	id := int64(0)
	if s := strings.TrimSpace(r.URL.Query().Get("id")); s != "" {
		if _, err := fmt.Sscanf(s, "%d", &id); err != nil || id == 0 {
			writeErr(w, 400, "id 不是合法快照 id")
			return
		}
	}
	if path == "" || id == 0 {
		writeErr(w, 400, "需要 path 与 id")
		return
	}
	tctx := &toolContext{app: a, sess: m}
	cps, err := a.Store.CheckpointsByIDs(m.ID, []int64{id})
	if err != nil {
		writeErr(w, 500, "取快照失败: "+err.Error())
		return
	}
	if len(cps) == 0 || cps[0].Path != path {
		writeErr(w, 404, "该文件的这条历史版本不存在（可能已被清理）")
		return
	}
	cp := cps[0]
	data, truncated, ok := tctx.fileVersionBody(cp)
	payload := map[string]any{
		"path": cp.Path, "id": cp.ID, "seq": cp.Seq, "toolName": cp.ToolName,
		"existedBefore": cp.ExistedBefore, "afterSize": cp.AfterSize,
		"createdAt": cp.CreatedAt, "manual": cp.ToolName == manualSnapshotTool,
		"hasBody": ok,
	}
	if ok {
		appendVersionBody(payload, data, truncated)
	}
	cur, exists, curTrunc := tctx.workspaceFileBody(path)
	curPayload := map[string]any{"exists": exists}
	if exists {
		appendVersionBody(curPayload, cur, curTrunc)
	}
	payload["current"] = curPayload
	writeJSON(w, 200, payload)
}

// handleDeliveryOpenFile 用系统默认程序打开一个交付文件（交付卡片整行点击/
// 「打开」按钮）。与 open-path 同口径：用户手势链路不做边界拦截（无交付
// 登记、无工作区校验——这些路由不在 call_api 目录里，AI 调不到），仅保留
// 「路径不存在」这类自然错误。
func (a *App) handleDeliveryOpenFile(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "请求体不是合法 JSON")
		return
	}
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	want := strings.TrimSpace(body.Path)
	if want == "" {
		writeErr(w, 400, "需要 path")
		return
	}
	tctx := &toolContext{app: a, sess: m}
	abs, err := tctx.resolve(want)
	if err != nil {
		writeErr(w, 400, "路径无法解析: "+want)
		return
	}
	if isDir, _, serr := tctx.envStat(abs); serr != nil || isDir {
		writeErr(w, 404, "交付文件不存在: "+abs)
		return
	}
	if m.Remote != nil {
		writeErr(w, 400, "这是 SSH 远程工作区里的文件，本机没有对应路径，无法用系统程序打开（html 网页文件仍可在右侧浏览器中打开）")
		return
	}
	if err := openPathWithDefaultApp(abs); err != nil {
		writeErr(w, 500, "打开失败: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"ok": "1"})
}

// handleDeliveryReveal 在系统文件资源管理器里定位一个交付文件（交付卡片的
// 「在文件夹中查看」）。与 open 同口径：用户手势直通，无登记/工作区校验；
// 远程会话没有本机路径，明确拒绝。
func (a *App) handleDeliveryReveal(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "请求体不是合法 JSON")
		return
	}
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	want := strings.TrimSpace(body.Path)
	if want == "" {
		writeErr(w, 400, "需要 path")
		return
	}
	if m.Remote != nil {
		writeErr(w, 400, "这是 SSH 远程工作区里的文件，本机没有对应路径，无法在资源管理器中定位")
		return
	}
	tctx := &toolContext{app: a, sess: m}
	abs, err := tctx.resolve(want)
	if err != nil {
		writeErr(w, 400, "路径无法解析: "+want)
		return
	}
	if isDir, _, serr := tctx.envStat(abs); serr != nil || isDir {
		writeErr(w, 404, "交付文件不存在: "+abs)
		return
	}
	if err := revealInExplorer(abs); err != nil {
		writeErr(w, 500, "打开所在文件夹失败: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"ok": "1"})
}

// handleOpenURL 用系统默认浏览器打开一个 http(s) 链接（桌面壳右键菜单的
// 「在系统浏览器中打开」）。只放行 http/https——file://、javascript: 等
// 一律拒绝；rundll32 FileProtocolHandler 对 URL 的处理即交给默认浏览器
// （非 Windows 平台 xdg-open/open 同理）。用户主动操作，不经模型权限门控。
func (a *App) handleOpenURL(w http.ResponseWriter, r *http.Request) {
	var body struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "请求体不是合法 JSON")
		return
	}
	raw := strings.TrimSpace(body.URL)
	if raw == "" {
		writeErr(w, 400, "需要 url")
		return
	}
	if len(raw) > 2048 {
		writeErr(w, 400, "url 过长")
		return
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		writeErr(w, 400, "仅支持打开 http/https 链接")
		return
	}
	if err := openPathWithDefaultApp(raw); err != nil {
		writeErr(w, 500, "打开失败: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"ok": "1"})
}

// handleSessionOpenPath 用系统默认程序打开一个文件或目录（右键菜单「在系统
// 中打开」与聊天文件链接的左键点击：文件走默认程序，目录等于在资源管理器里
// 打开）。用户手势链路不做任何边界拦截——调用方只有前端用户操作（call_api
// 目录闸挡着 AI，见 callapi.go），对用户自己的点击做工作区校验/确认弹窗
// 违背设计意图；仅保留「路径不存在」这类自然错误。
func (a *App) handleSessionOpenPath(w http.ResponseWriter, r *http.Request) {
	a.handleSessionOpenOrReveal(w, r, true)
}

// handleSessionRevealPath 在资源管理器里定位并选中一个文件或目录（右键菜单
// 「在文件夹中定位」）。与 open-path 同口径：用户手势直通，无边界拦截。
func (a *App) handleSessionRevealPath(w http.ResponseWriter, r *http.Request) {
	a.handleSessionOpenOrReveal(w, r, false)
}

func (a *App) handleSessionOpenOrReveal(w http.ResponseWriter, r *http.Request, open bool) {
	var body struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "请求体不是合法 JSON")
		return
	}
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	want := strings.TrimSpace(body.Path)
	if want == "" {
		writeErr(w, 400, "需要 path")
		return
	}
	if m.Remote != nil {
		writeErr(w, 400, "这是 SSH 远程工作区里的路径，本机没有对应文件，无法用系统程序打开")
		return
	}
	tctx := &toolContext{app: a, sess: m}
	abs, err := tctx.resolve(want)
	if err != nil {
		writeErr(w, 400, "路径无法解析: "+want)
		return
	}
	// 拒绝一律走 writeErr 且文案带完整解析路径（不裸 404）：文件真不存在时
	// 前端能弹出明确提示，用户也能照着路径手动前往
	if _, _, serr := tctx.envStat(abs); serr != nil {
		writeErr(w, 404, "路径不存在: "+abs)
		return
	}
	var opErr error
	if open {
		opErr = openPathWithDefaultApp(abs)
	} else {
		opErr = revealInExplorer(abs)
	}
	if opErr != nil {
		writeErr(w, 500, "打开失败: "+opErr.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"ok": "1"})
}

// handleClipboardRead 读系统剪贴板（桌面壳右键「粘贴」的实现底座：WebView2 里
// navigator.clipboard.readText 会永久挂起、execCommand('paste') 一律被拒，见
// clipboard_windows.go 头注）。返回 {text} 与可选 {png}（图片 PNG 字节，base64）、
// {files}（资源管理器复制的文件真实路径列表）。三样可能同在，前端按 Ctrl+V 的
// 口径分流（文件>图片>文本，app-ctxmenu.js 的 pasteIntoTarget）。
// 剪贴板属敏感数据：仅回环可达（loopbackOnly，与设备桥同闸），LAN/远程一律 403。
func (a *App) handleClipboardRead(w http.ResponseWriter, r *http.Request) {
	if !loopbackOnly(w, r) {
		return
	}
	text, png, files, err := readClipboardWindows()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	resp := map[string]any{"text": text}
	if len(png) > 0 {
		resp["png"] = base64.StdEncoding.EncodeToString(png)
	}
	if len(files) > 0 {
		resp["files"] = files
	}
	writeJSON(w, 200, resp)
}

// handleDiag 前端诊断打点：页面探针（web/app-chat.js 的 jxDiag）把关键分支的
// 执行结果经 1px GIF beacon 送到这里落一行日志。桌面壳 WebView2 封了远程调试
// 端口、也没有 console 可看，「点了没反应 / 请求没发出去」这类前端问题只能靠
// 它取证。只写日志不回数据（GIF 空体即可），消息截断防刷屏；走 withCORS 的
// 同源校验与访问日志，不留额外攻击面。
func (a *App) handleDiag(w http.ResponseWriter, r *http.Request) {
	m := r.URL.Query().Get("m")
	if len(m) > 500 {
		m = m[:500] + "…"
	}
	log.Printf("[diag] %s", m)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "image/gif")
	// 1x1 透明 GIF：Image beacon 只需要一个能解码的图
	_, _ = w.Write([]byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\x00\x00\x00\xff\xff\xff!\xf9\x04\x01\x00\x00\x00\x00,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;"))
}

// handleDeliveryDownload 提供文件下载（远程端交付卡的「下载」、对话里上传记录
// 双击的「下载下来」）。只放行本会话登记过的路径——交付卡（deliveries）与上传
// 记录（uploads）两张登记表（用户主动下载，不走模型权限审批；没登记的任意路径
// 一律 404，防越权读）。上传记录也走这里：远程工作区的上传文件在 SSH 那头、
// 远程访问端的文件在本机那头，访问端都拿不到能直接打开的路径，下载是唯一出口
// （前端 app-chat.js 的 openUploadedFile）。
func (a *App) handleDeliveryDownload(w http.ResponseWriter, r *http.Request) {
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	want := strings.TrimSpace(r.URL.Query().Get("path"))
	if want == "" {
		writeErr(w, 400, "需要 path")
		return
	}
	tctx := &toolContext{app: a, sess: m}
	abs, err := tctx.resolve(want)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	listed, err := a.sessionFileRegistered(tctx, abs)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if !listed {
		http.NotFound(w, r)
		return
	}
	data, err := tctx.envReadFile(abs)
	if err != nil {
		// 旧交付卡指向的文件被改名/删除后（如 立板B-加工工艺.csv → 立板B-工艺笔记.csv，
		// 2026-12-12 改名后旧卡点下载一直 404）：同会话登记里找唯一继任文件
		// （同目录、同扩展名、同系列名），找到就按它下载；找不到/不唯一给可读 404。
		if alt, ok := a.findRenamedDelivery(tctx, abs); ok {
			if b, err2 := tctx.envReadFile(alt); err2 == nil {
				abs, data, err = alt, b, nil
			}
		}
	}
	if err != nil {
		writeErr(w, 404, "文件已不存在（可能已被改名或删除）："+want)
		return
	}
	name := path.Base(filepath.ToSlash(abs))
	// Content-Length 显式报准：本地/局域网浏览器的原生下载进度条、以及远程
	// 隧道 head 帧透传的总大小（remoteaccess.go bridgeCore）都取自这里。
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(name))
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(data)
}

// sessionFileRegistered 判断工作区绝对路径 abs 是否在本会话登记过（交付卡
// deliveries 或上传记录 uploads）。登记时存的、前端回传的都是路径文本（工作区
// 相对或绝对、分隔符与大小写形态各异），两侧都经 resolve 归一成绝对路径再比：
// 远程工作区按 POSIX 区分大小写，Windows 不区分。
func (a *App) sessionFileRegistered(tctx *toolContext, abs string) (bool, error) {
	same := func(p string) bool {
		q, err := tctx.resolve(p)
		if err != nil {
			return false
		}
		if tctx.isRemote() {
			return path.Clean(q) == path.Clean(abs)
		}
		return strings.EqualFold(filepath.Clean(q), filepath.Clean(abs))
	}
	dvs, err := a.Store.DeliveriesFor(tctx.sess.ID)
	if err != nil {
		return false, err
	}
	for _, d := range dvs {
		if same(d.Path) {
			return true, nil
		}
	}
	ups, err := a.Store.UploadsFor(tctx.sess.ID)
	if err != nil {
		return false, err
	}
	for _, u := range ups {
		if u.CopyPath != "" && same(u.CopyPath) {
			return true, nil
		}
	}
	return false, nil
}

// findRenamedDelivery 在「登记过但文件已不在」时找同一文件系列里唯一存在的继任者。
// 判定从严——同会话登记表（deliveries + uploads）内、同目录、同扩展名、文件名在第一个
// '-'/'_' 之前的系列名相同（立板B-加工工艺.csv 与 立板B-工艺笔记.csv 同属「立板B」），
// 且候选恰好一个。多候选（同系列并存）不猜，交调用方报 404。
func (a *App) findRenamedDelivery(tctx *toolContext, abs string) (string, bool) {
	wantDir, wantBase := splitDeliveryPath(tctx, abs)
	wantExt := strings.ToLower(path.Ext(filepath.ToSlash(wantBase)))
	wantToken := deliveryNameToken(wantBase)
	if wantToken == "" || wantExt == "" {
		return "", false
	}
	seen := map[string]bool{}
	var cands []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		q, err := tctx.resolve(p)
		if err != nil || samePathKey(tctx, q, abs) {
			return
		}
		qDir, qBase := splitDeliveryPath(tctx, q)
		if !samePathKey(tctx, qDir, wantDir) {
			return
		}
		if strings.ToLower(path.Ext(filepath.ToSlash(qBase))) != wantExt {
			return
		}
		if deliveryNameToken(qBase) != wantToken {
			return
		}
		k := q
		if !tctx.isRemote() {
			k = strings.ToLower(q)
		}
		if seen[k] {
			return
		}
		seen[k] = true
		if isDir, _, err := tctx.envStat(q); err == nil && !isDir {
			cands = append(cands, q)
		}
	}
	if dvs, err := a.Store.DeliveriesFor(tctx.sess.ID); err == nil {
		for _, d := range dvs {
			add(d.Path)
		}
	}
	if ups, err := a.Store.UploadsFor(tctx.sess.ID); err == nil {
		for _, u := range ups {
			if u.CopyPath != "" {
				add(u.CopyPath)
			}
		}
	}
	if len(cands) == 1 {
		return cands[0], true
	}
	return "", false
}

// deliveryNameToken 取文件名的「系列名」：去掉扩展名后、第一个 '-' 或 '_' 之前的部分
// （小写、去空白）。整段没有分隔符时就是整个主名。用于识别改名继任，宁缺毋滥。
func deliveryNameToken(base string) string {
	stem := strings.TrimSuffix(base, path.Ext(filepath.ToSlash(base)))
	if i := strings.IndexAny(stem, "-_"); i > 0 {
		stem = stem[:i]
	}
	return strings.ToLower(strings.TrimSpace(stem))
}

// splitDeliveryPath 按会话形态拆目录与文件名（远程工作区 POSIX，本机按 OS 规则）。
func splitDeliveryPath(tctx *toolContext, p string) (dir, base string) {
	if tctx.isRemote() {
		return path.Dir(p), path.Base(p)
	}
	return filepath.Dir(p), filepath.Base(p)
}

// samePathKey 两条已 resolve 的绝对路径是否指向同一处（远程按 POSIX 区分大小写，
// 本机 Windows 不区分）。
func samePathKey(tctx *toolContext, a, b string) bool {
	if tctx.isRemote() {
		return path.Clean(a) == path.Clean(b)
	}
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

// handleListApprovals 返回待决定的审批（前端轮询兜底）。
func (a *App) handleListApprovals(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"approvals": a.pendingApprovals()})
}

// handleResolveApproval 接收用户对越权请求的决定。
func (a *App) handleResolveApproval(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Approved bool `json:"approved"`
		Always   bool `json:"always"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	// 经理代理（mgrnotify.go）：经理自己经 call_api 代批的请求带调用者会话头，
	// 先标注来源再登记决定——等待方醒来读到的就是已标注的值。代批是轮次级
	// 授权：卡片所属会话的经理那一轮已收口（或从不是经理轮）就拒绝——绝不
	// 代决不属自己那一轮的卡片（通知侧窗口外本就不投，这里挡主动翻清单的）。
	if managerResolveCaller(a, r) {
		if !a.managerResolveAllowed(true, r.PathValue("id")) {
			writeErr(w, 403, "这张卡不属于经理投递开启且正在执行的那一轮（经理代批是轮次级授权），请留给用户处理")
			return
		}
		a.markApprovalByManager(r.PathValue("id"))
	}
	if err := a.resolveApproval(r.PathValue("id"), body.Approved, body.Always); err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"ok": "1"})
}

// handleListQuestions 返回待回答的提问/计划审批（前端轮询兜底）。
func (a *App) handleListQuestions(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"questions": a.pendingQuestions()})
}

// handleResolveQuestion 接收用户对提问的回答（计划批准用 __approve__）；
// stop_timer=true 则是「停止倒计时」（悬停/触碰提问卡或点停止按钮）：该提问
// 转为无限等待，直到作答或本轮被停止。
func (a *App) handleResolveQuestion(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Answer    string `json:"answer"`
		StopTimer bool   `json:"stop_timer"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body.StopTimer {
		a.holdQuestion(r.PathValue("id"))
		writeJSON(w, 200, map[string]string{"ok": "1"})
		return
	}
	// 经理代理（mgrnotify.go）：经理自己经 call_api 代答的请求带调用者会话头，
	// 先标注来源再登记决定（口径同审批；代批窗口判定也同审批——轮次级授权）。
	if managerResolveCaller(a, r) {
		if !a.managerResolveAllowed(false, r.PathValue("id")) {
			writeErr(w, 403, "这张卡不属于经理投递开启且正在执行的那一轮（经理代批是轮次级授权），请留给用户处理")
			return
		}
		a.markQuestionByManager(r.PathValue("id"))
	}
	if err := a.resolveQuestion(r.PathValue("id"), body.Answer); err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"ok": "1"})
}

// handleGetProgress 返回会话的进度清单（progress_write 工具的持久化结果）。
func (a *App) handleGetProgress(w http.ResponseWriter, r *http.Request) {
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	writeJSON(w, 200, map[string]any{
		"progress": progressListOf(a, m.ID),
		"running":  runningChildrenOf(a, m.ID), // 「运行中的程序」：本会话在跑的子进程（child.go）
		"asks":     a.asyncPendingOf(m.ID),     // 「后台等待项」：挂着等用户处理的询问/审批/计划
	})
}

// handleContextStats 返回会话下一次请求的上下文占用分解与缓存命中率
// （前端输入区「上下文」按钮面板的数据源）。
func (a *App) handleContextStats(w http.ResponseWriter, r *http.Request) {
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	writeJSON(w, 200, a.contextStats(m))
}

// handleTestWorkspace 测试一个 SSH 远程工作区配置：拨号 → 远程命令 →
// SFTP → 检查目录，返回主机指纹（前端展示，保存时绑定到会话）。
func (a *App) handleTestWorkspace(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Remote *RemoteWorkspace `json:"remote"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Remote == nil {
		writeErr(w, 400, "需要 remote 字段")
		return
	}
	a.fillRemoteCreds(body.Remote) // 面板复挂路径：密码留在服务端登记库里
	fp, err := a.testRemoteWorkspace(body.Remote)
	if err != nil {
		writeJSON(w, 200, map[string]any{"ok": false, "message": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "hostKey": fp, "message": "连接成功，命令通道与 SFTP 可用，目录存在"})
}

// handleWorkspaceLs 连接远程主机列出一个目录（前端「选择远程工作目录」用）。
// 不依赖会话；连接按规格复用（连续导航不重复拨号）。path 为空时返回
// 远程用户主目录。目录不存在等业务失败以 ok:false + message 回传。
func (a *App) handleWorkspaceLs(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Remote *RemoteWorkspace `json:"remote"`
		Path   string           `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Remote == nil {
		writeErr(w, 400, "需要 remote 字段")
		return
	}
	a.fillRemoteCreds(body.Remote) // 面板复挂路径：密码留在服务端登记库里
	spec, err := body.Remote.normalize()
	if err != nil {
		writeJSON(w, 200, map[string]any{"ok": false, "message": err.Error()})
		return
	}
	rc, err := a.getBrowseClient(spec)
	if err != nil {
		writeJSON(w, 200, map[string]any{"ok": false, "message": err.Error()})
		return
	}
	home := rc.homeDir()
	p := strings.TrimSpace(body.Path)
	if p == "" {
		p = home
	}
	p = path.Clean(p)
	type dirEntry struct {
		Name  string `json:"name"`
		IsDir bool   `json:"isDir"`
		Size  int64  `json:"size,omitempty"`
	}
	entries, err := rc.listDir(p)
	if err != nil {
		writeJSON(w, 200, map[string]any{"ok": false, "path": p, "message": err.Error()})
		return
	}
	out := make([]dirEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, dirEntry{Name: e.Name, IsDir: e.IsDir, Size: e.Size})
	}
	writeJSON(w, 200, map[string]any{"ok": true, "path": p, "home": home, "entries": out})
}

// handleAttachment 提供附件库里的图片（read_image 工具的产出），
// 供前端工具卡片直接渲染原图。
func (a *App) handleAttachment(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimPrefix(r.URL.Path, "/attachments/")
	if rel == "" {
		http.NotFound(w, r)
		return
	}
	data, mediaType, err := a.loadAttachment(rel)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", mediaType)
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	_, _ = w.Write(data)
}

// handleSetSessionRemote 给会话设置 / 解除 SSH 远程工作区。
// body.remote 为空对象或省略 + clear=true 时解除（回到本地工作区）。
func (a *App) handleSetSessionRemote(w http.ResponseWriter, r *http.Request) {
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	var body struct {
		Remote *RemoteWorkspace `json:"remote"`
		Clear  bool             `json:"clear"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "请求体不是合法 JSON")
		return
	}
	if body.Clear || body.Remote == nil {
		m.Remote = nil
		a.closeRemoteSession(m.ID)
	} else {
		a.fillRemoteCreds(body.Remote) // 面板复挂路径：密码留在服务端登记库里
		spec, err := body.Remote.normalize()
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		m.Remote = spec
		a.closeRemoteSession(m.ID) // 换目标后旧连接立即回收
	}
	if err := a.Store.SaveMeta(m); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if m.Remote != nil {
		a.ctxEngine().Notify(m, ctxRemote, "挂载远程工作区："+m.Remote.Display())
	} else {
		a.ctxEngine().Notify(m, ctxRemote, "解除远程工作区，回到本地工作区")
	}
	a.broadcast(Event{Type: "session_updated", SessionID: m.ID})
	writeJSON(w, 200, m)
}

// handleEvents 是全局事件流（SSE）：子任务进度、回报就绪、会话更新。
// 前端常驻订阅，后台派发的进度从这里进（与聊天 SSE 相互独立）。
func (a *App) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, 500, "当前连接不支持流式响应")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	ch, unsub := a.subscribe()
	defer unsub()
	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()
	_, _ = w.Write([]byte(": connected\n\n"))
	flusher.Flush()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			_, _ = w.Write([]byte(": ping\n\n"))
			flusher.Flush()
		case ev := <-ch:
			data, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			_, _ = w.Write(append([]byte("data: "), append(data, '\n', '\n')...))
			flusher.Flush()
		}
	}
}

// handleChat 接收用户消息：落库 → 启动会话执行 → 以 SSE 跟随输出。
// 执行体独立于本请求（见 runtime.go 的 executeRun）：浏览器刷新/关页只断开
// 这条流，执行照旧跑完并落库；重新打开页面用 GET /api/sessions/{id}/stream 再接上。
func (a *App) handleChat(w http.ResponseWriter, r *http.Request) {
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	var body struct {
		Content   string `json:"content"`
		VoiceUsed bool   `json:"voiceUsed"` // 本条消息含语音听写转写文字（组件听写落框时打的标记）
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Content) == "" {
		writeErr(w, 400, "content 不能为空")
		return
	}
	// 语音听写粘性标记：会话内用过一次即置位且永不撤下——环境快照（agent.go）
	// 据此注入同音错字提示；内存对象同步置位，本轮组装快照时即已生效。
	if body.VoiceUsed && !m.VoiceUsed {
		m.VoiceUsed = true
		_ = a.Store.MarkVoiceUsed(m.ID)
	}
	// Claude Code 插件：斜杠命令展开（插件命令正文或 mod 命令执行；未命中原样
	// 发送，不影响普通输入）
	if a.CCPlugins != nil {
		body.Content = a.ccExpandSlashMessage(r.Context(), m, body.Content)
	}
	// 声明式组件钩子（componentbridge.go）：prompt.submit 拦截型——本栈组件
	// 优先于 CC 兼容层。任一组件可拒绝（403+reason）或改写正文；附加上下文
	// 在用户消息后落系统注入行（origin=component-hook），先于 CC hook 注入
	var compExtraContext string
	if oc := a.emitComponentHooks("prompt.submit", map[string]any{"sessionID": m.ID, "content": body.Content}); oc.Block {
		writeErr(w, 403, "消息被组件钩子拒绝："+oc.Reason)
		return
	} else {
		if oc.Content != "" {
			body.Content = oc.Content
		}
		compExtraContext = oc.AdditionalContext
	}
	// Claude Code 插件：UserPromptSubmit hook（可拒绝消息或附加上下文）
	var ccExtraContext string
	if a.CCPlugins != nil && a.CCPlugins.hasAnyHooks() {
		outcome := a.ccEmitHookEvent(r.Context(), m, "UserPromptSubmit", "", nil,
			map[string]any{"prompt": body.Content})
		if outcome.Block {
			writeErr(w, 403, "消息被插件 hook 拒绝："+outcome.Reason)
			return
		}
		if outcome.SystemMsg != "" {
			a.broadcast(Event{Type: "report", SessionID: m.ID, Output: outcome.SystemMsg})
		}
		ccExtraContext = outcome.ExtraContext
	}
	// Claude Code 插件 mods：prompt.submit（可改写文本或丢弃）
	if a.CCPlugins != nil && a.CCPlugins.hasMods() {
		oc := a.ccEmitModEvent(r.Context(), m, "prompt.submit", map[string]any{"text": body.Content})
		if oc.Answer != nil {
			if reason, ok := oc.Answer["drop"].(string); ok {
				writeErr(w, 403, "消息被 mod 丢弃："+reason)
				return
			}
		}
		if t, ok := oc.Rewrite["text"].(string); ok && strings.TrimSpace(t) != "" {
			body.Content = t
		}
	}
	if _, ok := w.(http.Flusher); !ok {
		writeErr(w, 500, "当前连接不支持流式响应")
		return
	}
	// 落库用户消息与登记执行放在同一临界区：并发重复发送只会有一条成功
	lock := a.sessLock(m.ID)
	lock.Lock()
	if a.IsRunning(m.ID) {
		lock.Unlock()
		writeErr(w, 409, "该会话正在执行中，请稍候再发")
		return
	}
	run, ok := a.beginRun(m.ID)
	if !ok {
		lock.Unlock()
		writeErr(w, 409, "该会话正在执行中，请稍候再发")
		return
	}
	// 用户亲发消息＝接管：经理代批资格撤销（mgrnotify.go，轮次级授权——用户
	// 发起的这一轮不属于经理，即使它由经理轮排队/插话衔接而来）
	a.revokeManagerTurn(m.ID)
	// 用户消息里带的图片信封拆出来（用户消息只留文字），落库后紧跟一对自动
	// 注入的 read_image 工具调用（见 userimage.go）——图片走工具结果链路，
	// 压缩/内联/卸载都跟工具走，模型仍不必自己调 read_image
	content, imgEnvs := splitUserImageEnvelopes(body.Content)
	um := TextMessage("user", content)
	// 分享访客发的消息（shares.go 的分享通道带了 X-JX-Share-Origin 头）：落库
	// 带 origin=share（主人端气泡多一枚「访客」标），本轮 run 标为「访客触发」
	//（跨会话工具硬拦 + 上下文提示，见 shareBlockedTools / timeAfter）
	shareOrigin := r.Header.Get("X-JX-Share-Origin") == "1"
	var sm *StoredMessage
	if shareOrigin {
		run.setShareTurn(true)
		sm = a.appendRow(m, StoredMessage{Message: um, Kind: kindChat, Origin: "share", CreatedAt: now()})
	} else {
		sm = a.appendMessage(m, um)
	}
	opening := []Event{{Type: "message", Message: &sm.Message, Seq: sm.Seq, Kind: kindChat}}
	a.landUserImageCalls(m, imgEnvs, func(ev Event) { opening = append(opening, ev) })
	// 用户亲口发话＝挂着的待审批计划一律作废（interact.go 的 voidPendingPlans）：
	// 空闲时会话上挂着的只会是后台计划与重启遗留的那份（普通计划的等待者意味着
	// 本轮在跑、走不到这里）。回执对紧跟在用户消息后面落库，模型这一轮就看到
	// 「计划已取消 + 用户的新话」，不必用户先手动点「取消计划」。
	for _, rp := range a.voidPendingPlans(m, planVoidByMessage) {
		a.landToolPair(m, rp, func(ev Event) { opening = append(opening, ev) })
	}
	// 组件钩子的 additionalContext：用户消息后落一条系统注入行（先于 CC hook）
	if compExtraContext != "" {
		rm := a.landUserSide(m, compExtraContext, kindReport, "component-hook", func(ev Event) {
			opening = append(opening, ev)
		})
		_ = rm
	}
	// UserPromptSubmit 的 additionalContext：用户消息后落一条系统注入行（发给模型）
	if ccExtraContext != "" {
		rm := a.landUserSide(m, ccExtraContext, kindReport, "plugin-hook", func(ev Event) {
			opening = append(opening, ev)
		})
		_ = rm
	}
	if m.Title == "" {
		m.Title = truncateRunes(body.Content, 24)
		_ = a.Store.SaveMeta(m)
		opening = append(opening, Event{Type: "title", SessionID: m.ID, Title: m.Title})
	}
	lock.Unlock()
	a.serveRun(w, r, m, run, opening)
}

// handleSessionStream 接上正在执行的会话流（刷新页面/换窗口后继续看实时输出）。
// 未在执行时立刻回一帧 done：前端据此收尾，不会一直挂着。
func (a *App) handleSessionStream(w http.ResponseWriter, r *http.Request) {
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	if _, ok := w.(http.Flusher); !ok {
		writeErr(w, 500, "当前连接不支持流式响应")
		return
	}
	run := a.runOf(m.ID)
	if run == nil {
		sseHeaders(w)
		_, _ = w.Write([]byte("data: {\"type\":\"done\"}\n\n"))
		w.(http.Flusher).Flush()
		return
	}
	a.serveRun(w, r, m, run, nil)
}

// handleStop 显式停止会话执行（SSE 断开不再等于停止）。
func (a *App) handleStop(w http.ResponseWriter, r *http.Request) {
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	if !a.stopRun(m.ID) {
		writeJSON(w, 200, map[string]any{"stopped": false, "reason": "该会话当前没有在执行"})
		return
	}
	writeJSON(w, 200, map[string]any{"stopped": true})
}

// handleRetry 失败后重试：不重复落库用户消息，直接带着当前上下文再跑一轮
// （上一轮报错时用户消息已经在库里，重发只会多出一条重复的用户消息）。
func (a *App) handleRetry(w http.ResponseWriter, r *http.Request) {
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	lock := a.sessLock(m.ID)
	lock.Lock()
	if a.IsRunning(m.ID) {
		lock.Unlock()
		writeJSON(w, 200, map[string]any{"started": false, "reason": "该会话正在执行中"})
		return
	}
	run, ok := a.beginRun(m.ID)
	lock.Unlock()
	if !ok {
		writeJSON(w, 200, map[string]any{"started": false, "reason": "该会话正在执行中"})
		return
	}
	a.revokeManagerTurn(m.ID) // 用户点重试＝接管：经理代批资格撤销（轮次级授权）
	a.clearRunError(m.ID)
	a.serveRun(w, r, m, run, []Event{{Type: "retry"}})
}

// retractWait 是 handleRetract 等执行体消费撤回的时限：模型调用中被掐断、工具
// 执行中被取消，正常在亚秒级到达步边界；等这么久还没收口说明执行体还在消费
// 路上（工具不响应取消等），不等了——执行体到自己处理，前端等 retracted 事件。
const retractWait = 3 * time.Second

// handleRetract 整条撤回一条用户消息（收回自己刚发的插话，让这次打扰没发生）：
// 删除 seq 起（含）的全部记录——消息本身、它之后模型的话与工具过程、随它落库
// 的 env/prompt/审计行；时间提示词不是存储行，自然随之消失。只收真实用户消息
// （role=user & kind=chat）：AI 发的（aiuser）与系统注入（report）不是用户能撤的。
//
// 会话空闲：直接删（前端确认过"之后的记录一并移除"），不续跑。
// 会话执行中：只许撤最新一条用户消息（更早的先停止）。在执行体上登记撤回，
// 掐当前模型流 / 取消当前工具步，执行体在步边界删库并续跑（被撤的是插话）
// 或结束本轮（被撤的是本轮开头那条）；执行体若在消费前就收口了（竞态窗口极
// 小），这里兜底按空闲口径删掉（续跑交给用户点重试）。
// 撤回点之后已有文件快照且未带 force：先回 409 带清单——文件改动不回退、快照
// 将随行删除，让用户确认过再动（与编辑重发的 blocked 口径一致）。
func (a *App) handleRetract(w http.ResponseWriter, r *http.Request) {
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	var body struct {
		Seq   int64 `json:"seq"`
		Force bool  `json:"force"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Seq <= 0 {
		writeErr(w, 400, "需要 seq")
		return
	}
	row, err := a.Store.MessageAt(m.ID, body.Seq)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if row == nil || row.Role != "user" || row.Kind != kindChat {
		writeErr(w, 400, "只有真实的用户消息可以撤回")
		return
	}
	if !body.Force {
		if cps, _ := a.Store.CheckpointsAfter(m.ID, body.Seq-1); len(cps) > 0 {
			seen := map[string]bool{}
			files := []string{}
			for _, cp := range cps {
				if !seen[cp.Path] {
					seen[cp.Path] = true
					files = append(files, cp.Path)
				}
			}
			writeJSON(w, 409, map[string]any{
				"error":   "模型据这条消息之后改过文件：撤回只重置对话，文件改动不回退，其快照随对话记录一并清除",
				"blocked": true, "files": files,
			})
			return
		}
	}
	lock := a.sessLock(m.ID)
	lock.Lock()
	run := a.runOf(m.ID)
	if run == nil {
		from, removed := a.retractFrom(m, nil, body.Seq)
		lock.Unlock()
		a.broadcastRetracted(m.ID, from)
		writeJSON(w, 200, map[string]any{"ok": true, "from": from, "removed": removed, "resumed": false})
		return
	}
	// 执行中：只许撤最新一条用户消息——更早的消息之后还有本轮正在依据的上下文，
	// 想撤它先停止
	if last, _ := a.Store.LastUserChat(m.ID); last == nil || last.Seq != body.Seq {
		lock.Unlock()
		writeErr(w, 409, "本轮执行中只能撤回最新一条消息；要撤更早的请先停止")
		return
	}
	consumed := run.setRetract(body.Seq, row.Origin == "interject" || row.Origin == "share-interject")
	lock.Unlock()
	a.revokeManagerTurn(m.ID) // 撤回＝用户接管：经理代批资格撤销（轮次级授权）
	a.kickModelStream(m.ID)   // 模型调用中：掐断当前流，主循环到步边界处理
	a.cancelToolStep(m.ID)    // 工具执行中：取消当前工具步，段尾处理
	// 等执行体消费（它处理完会叫醒这里，续跑的话执行体不收口、不用干等）；它若在
	// 消费前收口（run.done 关了但标志还在），这里兜底删掉（续跑交给用户：那一轮
	// 已经收口了）；等太久说明执行体还在消费路上（工具不响应取消等），不等了
	select {
	case <-consumed:
		writeJSON(w, 200, map[string]any{"ok": true, "resumed": run.retractResumedFlag()})
		return
	case <-run.done:
	case <-time.After(retractWait):
		writeJSON(w, 200, map[string]any{"ok": true, "deferred": true})
		return
	}
	if seq, _ := run.takeRetract(); seq > 0 {
		from, removed := a.retractFrom(m, run, seq)
		a.broadcastRetracted(m.ID, from)
		writeJSON(w, 200, map[string]any{"ok": true, "from": from, "removed": removed, "resumed": false})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "resumed": run.retractResumedFlag()})
}

// broadcastRetracted 没有执行体代发时（空闲撤回 / 执行体已收口的兜底），撤回结果
// 直接走全局总线：正看着这个会话的前端本地同步截断，列表刷新。
func (a *App) broadcastRetracted(sessionID string, from int64) {
	a.broadcast(Event{Type: "retracted", SessionID: sessionID, Seq: from})
	a.broadcast(Event{Type: "session_updated", SessionID: sessionID})
}

// sseHeaders 切换响应为 SSE。
func sseHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
}

// serveRun 把执行事件以 SSE 写给客户端：先补当前进行中的流式文本（重连不丢半句），
// 再持续转发。函数因客户端断开返回时执行不受影响；opening 为空表示纯重连。
// opening 事件由执行体统一发布（这里只订阅），否则同一条用户消息会发两遍。
func (a *App) serveRun(w http.ResponseWriter, r *http.Request, m *SessionMeta, run *sessionRun, opening []Event) {
	sseHeaders(w)
	flusher := w.(http.Flusher)
	ch, unsub := run.subscribe()
	defer unsub()
	if len(opening) > 0 {
		go a.executeRun(m, run, opening) // 启动执行；事件走订阅通道下发
	} else if text, thinking := run.snapshot(); text != "" || thinking != "" {
		// 纯重连：补上正在进行中的那半句，避免接上时丢内容
		if b, err := json.Marshal(Event{Type: "resume", SessionID: m.ID, Delta: text, Thinking: thinking}); err == nil {
			_, _ = w.Write(append([]byte("data: "), append(b, '\n', '\n')...))
		}
	}
	flusher.Flush()
	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return // 客户端断开（刷新/关页/主动取消）：执行继续，可随时再接上
		case <-ping.C:
			_, _ = w.Write([]byte(": ping\n\n"))
			flusher.Flush()
		case ev, ok := <-ch:
			if !ok {
				return // 执行结束，订阅通道关闭
			}
			b, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			if _, err := w.Write(append([]byte("data: "), append(b, '\n', '\n')...)); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}
