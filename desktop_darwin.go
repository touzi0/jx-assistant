//go:build darwin

package main

// macOS 桌面壳（阶段一）：进程内用 cgo 起 NSApp，主窗口内嵌 WKWebView 承载
// Web UI——与 Windows 壳（desktop_windows.go）同一个进程模型：HTTP/SSE 跑
// goroutine，AppKit 事件循环跑主线程，UI 动作经 macapp.DispatchAsync 投递。
// 右栏原生浏览器面板（阶段二已落地，browser_panel_darwin.go）：主窗口的
// 第二个 WKWebView 子视图按矩形上报落位，AI 的 browser_* 工具与用户浏览
// 驱动同一控件（panelDispatch 置位后 embeddedTarget 自动切面板）。
//
// 生命周期语义（对齐 tray_windows.go / desktop_windows.go）：
//   - 关窗（✕/Cmd+W）只隐藏，进程与后端驻留托盘（closeToTray 默认开，设置页
//     可关成「关窗即退出」）；整体退出唯一入口是托盘菜单「退出」（Cmd+Q 与
//     Dock 退出被 applicationShouldTerminate 拦下走同一退出流）；
//   - 单实例：dataDir 下 flock 锁文件；二次启动广播唤起已有窗口后退出；
//   - 崩溃自愈：WebContent 进程死亡自动 reload，10 分钟 3 次升级重建前端；
//   - JX_DESKTOP_AUTOCLOSE 秒数>0 时到点自动退出（自动化冒烟用）。

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"jxassistant/macapp"
)

const desktopAppTitle = "坚祥数字助理" // 与 .app 名一致（Windows 版 2026-11 换的「AI数字助理」是安装包换名史，mac 线从「坚祥」起步）

var (
	frontendQuitReq    int32 // 退出请求（托盘「退出」/关窗直退/Cmd+Q/autoclose）
	frontendRestartReq int32 // 前端重建请求（托盘「刷新界面」/WebContent 崩溃风暴升级）
	pfMu               sync.Mutex
	pfRenderExitSince  int64
	pfRenderExitN      int
	desktopCurWin      int64 // 当前主窗口 handle（主线程读写；托盘/唤起回调同在主线程）
	desktopCurWv       int64
)

// runDesktop 起 AppKit 主窗口并驻留，直到退出请求。main goroutine 起始就
// 在进程初始主线程上（探针实测：NSApplication 初始化与事件循环都必须在这条
// 线程），第一时间锁死。
func runDesktop(app *App, url string) error {
	// 主线程已在 main() 开头锁定（desktopLockMainThread——晚锁会迁线程）；
	// 这里再锁一次幂等无害，作双保险。
	runtime.LockOSThread()
	if err := macapp.Init(); err != nil {
		return err
	}
	release, already := acquireSingleInstance(app)
	defer release()
	if already {
		macapp.PostActivate(desktopActivateName(app))
		log.Printf("已有桌面实例在跑：已唤起其主窗口，本进程退出")
		return nil
	}
	// 事件回调一次性注册（窗口循环里只换 handle 挂点，不换 handler）
	macapp.SetHandlers(macapp.Handlers{
		NavAllow: func(u string) bool {
			if navGuardAllow(u) {
				return true
			}
			log.Printf("[导航守卫] 拦截顶层导航并转系统浏览器: %s", u)
			navGuardOpen(u)
			return false
		},
		ContentDied: func() { handleWebContentDied(desktopCurWv) },
		TrayOpen:    func() { trayShowMainWindow(app) },
		TrayReload: func() {
			// 托盘「刷新界面」＝重建前端（对齐 tray_windows 的 trayReloadUI：
			// 渲染进程挂死时 reload 无效，销毁重建才救得回）
			log.Printf("托盘：重启前端界面（重建 WebView）")
			atomic.StoreInt32(&frontendRestartReq, 1)
			macapp.RequestStop()
		},
		Quit: func() {
			log.Printf("退出请求：桌面壳收口")
			atomic.StoreInt32(&frontendQuitReq, 1)
			macapp.RequestStop()
		},
		Activate: func() {
			log.Printf("收到二次启动唤起：恢复主窗口")
			trayShowMainWindow(app)
		},
		NewWindow: func(u string) {
			// 壳内不开新窗口（右栏面板是阶段二的子视图方案）：与被拦外链同一条路
			log.Printf("[导航守卫] 新窗口请求转系统浏览器: %s", u)
			navGuardOpen(u)
		},
		WantCloseToTray: func() bool { return app.Cfg.closeToTrayOn() },
	})
	macapp.WatchActivate(desktopActivateName(app))
	// 托盘先挂上：后端驻留的可见锚点，主窗口关闭/重建都不消失
	macapp.SetupTray(desktopTrayIconPath())
	defer macapp.TeardownTray()

	// 前端窗口循环：Run 只在退出/重建请求时返回（stop 语义），收尾按请求分流
	// 重建或退出——窗口的生死与进程的生死解耦，后端一个字节都不动。
	dataRoot := desktopDataDir(app)
	var prev *[4]float64
	if x, y, w, h, ok := loadDesktopWindowFrame(dataRoot); ok {
		prev = &[4]float64{x, y, w, h}
	}
	for {
		x, y, w, h := 0.0, 0.0, 0.0, 0.0
		if prev != nil && macapp.FrameOnScreen(prev[0], prev[1], prev[2], prev[3]) {
			x, y, w, h = prev[0], prev[1], prev[2], prev[3]
		}
		win, wv, err := macapp.CreateMainWindow(desktopAppTitle, x, y, w, h)
		if err != nil {
			return fmt.Errorf("创建桌面窗口失败: %v", err)
		}
		desktopCurWin, desktopCurWv = win, wv
		// 壳→业务接线（对照 desktop_windows.go 的 App 钩子清单）：独立窗口拼址
		// 与 popout 判据用 shellBaseURL/shellWnd；shellEval 是 panelshot 的主界面
		// 注入通道（evaluateJavaScript 不等待结果）；panelViewCh 只建通道不消费
		// （panelshot 的 mac 截屏在阶段三，现在通道空转无害）。
		app.shellBaseURL = url
		app.shellWnd = uintptr(win)
		app.panelViewCh = make(chan panelViewReport, 1)
		app.shellEval = func(js string) {
			macapp.DispatchAsync(func() { macapp.EvalJS(wv, js) })
		}
		// 右栏原生浏览器面板（阶段二）：登记本轮前端窗口的主线程投递与窗口
		// handle——panelFrontendReset 会同步释放旧窗口的面板（本函数在主线程
		// 调用，旧 runloop 已停），本轮的面板由此后的矩形上报/导航按会话惰性
		// 创建。AI 的 browser_* 工具自此走原生面板（embeddedTarget 的
		// panelDispatch 判据），不再回退无头 chromedp。
		app.panelFrontendReset(func(f func()) { macapp.DispatchAsync(f) }, uintptr(win))
		sep := "?"
		if strings.Contains(url, "?") {
			sep = "&"
		}
		macapp.LoadURL(wv, url+sep+"shell=desktop")
		if secs, err := strconv.Atoi(os.Getenv("JX_DESKTOP_AUTOCLOSE")); err == nil && secs > 0 {
			// 每轮前端都各自布防（重建后新窗口也要等得到关窗指令）
			go func() {
				time.Sleep(time.Duration(secs) * time.Second)
				atomic.StoreInt32(&frontendQuitReq, 1) // 冒烟关窗 = 真退出（托盘驻留语义不影响）
				macapp.RequestStop()
			}()
		}
		log.Printf("mac 桌面壳已启动: %s（%s）", url, runtime.Version())
		macapp.Run()
		recorderShutdown() // 还在录演示就停录收尾（保 audio.wav、生成 INDEX.md；与 desktop_windows.go 同位）
		// 收尾：先记窗口位置（尺寸记忆），再销毁窗口（WKWebView 及其
		// WebContent 进程随窗口释放）；后端照跑。
		if fx, fy, fw, fh := macapp.WindowFrame(win); fw > 0 && fh > 0 {
			saveDesktopWindowFrame(dataRoot, fx, fy, fw, fh)
			prev = &[4]float64{fx, fy, fw, fh}
		}
		macapp.DestroyWindow(win)
		desktopCurWin, desktopCurWv = 0, 0
		switch {
		case atomic.LoadInt32(&frontendQuitReq) == 1:
			log.Printf("退出请求：桌面壳退出")
			return nil
		case atomic.LoadInt32(&frontendRestartReq) == 1:
			atomic.StoreInt32(&frontendRestartReq, 0)
			log.Printf("前端热重启：重建界面（后端与任务不受影响）")
		default:
			// 意外返回（AppKit 侧不应出现，防御性兜住）：自动重建前端
			log.Printf("桌面窗口意外结束：自动重建前端（后端与任务不受影响）")
		}
	}
}

// handleWebContentDied WebContent（渲染）进程死亡的自愈分级（对齐 Windows
// ProcessFailed 的渲染档）：默认 reload 恢复；10 分钟内 3 次升级重建前端
// （防崩溃循环）。回调在主线程（WKNavigationDelegate）。
func handleWebContentDied(wv int64) {
	log.Printf("[WebContent] 渲染进程死亡")
	now := time.Now().UnixMilli()
	pfMu.Lock()
	defer pfMu.Unlock()
	if now-pfRenderExitSince > 10*60*1000 {
		pfRenderExitSince, pfRenderExitN = now, 0
	}
	pfRenderExitN++
	if pfRenderExitN >= 3 {
		pfRenderExitN = 0
		log.Printf("[WebContent] 10 分钟内死亡 3 次：重建前端（防崩溃循环）")
		atomic.StoreInt32(&frontendRestartReq, 1)
		macapp.RequestStop()
		return
	}
	macapp.Reload(wv)
}

// trayShowMainWindow 恢复/置前主窗口（托盘「打开」与二次启动唤起共用）。
func trayShowMainWindow(app *App) {
	if app != nil && app.shellWnd != 0 {
		macapp.ShowMainWindow(int64(app.shellWnd))
	}
}

// ---------- 单实例（dataDir 下 flock 锁文件 + 分布式通知唤起） ----------

// acquireSingleInstance 尝试独占锁文件；already=true 表示已有桌面实例在跑
// （此时 release 为空函数，调用方广播唤起后退出）。锁文件打开失败不拦截
// 启动，退化为允许多开（对齐 Windows 互斥体失败的处理）。JX_DESKTOP_MUTEX
// 覆盖锁名（开发调试多实例并行用，与 Windows 同名开关）。
func acquireSingleInstance(app *App) (release func(), already bool) {
	name := "desktop.lock"
	if v := strings.TrimSpace(os.Getenv("JX_DESKTOP_MUTEX")); v != "" {
		name = v
	}
	path := filepath.Join(desktopDataDir(app), name)
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return func() {}, false
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return func() {}, true
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, false
}

// desktopActivateName 单实例唤起广播名：锁名派生（JX_DESKTOP_MUTEX 覆盖时
// 跟着换，开发实例与正式实例互不打扰）。
func desktopActivateName(app *App) string {
	name := "desktop.lock"
	if v := strings.TrimSpace(os.Getenv("JX_DESKTOP_MUTEX")); v != "" {
		name = v
	}
	var b strings.Builder
	b.WriteString("com.jxkj.assistant.activate.")
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('.')
		}
	}
	return b.String()
}

// desktopTrayIconPath 托盘/窗口图标：.app 形态从 Contents/Resources 取
// app.icns；开发裸二进制取不到时 macapp 用 SF Symbol 兜底。
func desktopTrayIconPath() string {
	if exe, err := os.Executable(); err == nil {
		p := filepath.Join(filepath.Dir(exe), "..", "Resources", "app.icns")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// ---------- 窗口尺寸记忆（data/desktop-window.json，AppKit 坐标） ----------

func loadDesktopWindowFrame(root string) (x, y, w, h float64, ok bool) {
	b, err := os.ReadFile(filepath.Join(root, "desktop-window.json"))
	if err != nil {
		return 0, 0, 0, 0, false
	}
	var f struct {
		X, Y, W, H float64
	}
	if json.Unmarshal(b, &f) != nil || f.W < 480 || f.H < 400 {
		return 0, 0, 0, 0, false
	}
	return f.X, f.Y, f.W, f.H, true
}

func saveDesktopWindowFrame(root string, x, y, w, h float64) {
	_ = os.MkdirAll(root, 0o755)
	b, err := json.Marshal(struct {
		X, Y, W, H float64
	}{x, y, w, h})
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(root, "desktop-window.json"), b, 0o644)
}

// ---------- desktop_other.go 收窄 tag 后由本文件接管的符号 ----------

// guiLogRedirect：访达/Dock 双击启动没有控制台（stdout 连 /dev/null，非
// tty），日志改落 DataDir/desktop.log（超 5MB 轮转 .old、7 天清）；带终端/管道
// 启动保持打屏。panic/fatal 堆栈同样接到这份日志（mac 无控制台时闪退才留痕）。
// 桌面安装形态（.app 双击，desktopInstalled）按重锚规则落
// ~/Library/Application Support——.app 装进 /Applications 时 exe 旁只读，
// 硬编码 "data" 一个字都写不进去，日志整场丢失（2026-12-12 实测）。此时尚
// 在 LoadConfig 之前，按同一套规则预读 -config 的 dataDir（darwinEarlyDataDir，
// 与 darwinAnchorDataDir 同口径），日志与引擎最终认定的 DataDir 同目录。
// 其余形态（服务器模式 nohup / 开发目录）维持落 cwd 相对 data/ 的旧行为。
func guiLogRedirect() {
	if macapp.IsStdoutTTY() {
		return
	}
	logDir := "data"
	if desktopInstalled {
		logDir = darwinEarlyDataDir()
	}
	logPath := filepath.Join(logDir, "desktop.log")
	_ = os.MkdirAll(filepath.Dir(logPath), 0o755)
	if st, err := os.Stat(logPath); err == nil && st.Size() > 5<<20 {
		_ = os.Rename(logPath, logPath+".old")
	}
	if st, err := os.Stat(logPath + ".old"); err == nil && time.Since(st.ModTime()) > 7*24*time.Hour {
		_ = os.Remove(logPath + ".old")
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	log.SetOutput(f)
	os.Stderr = f
	if err := debug.SetCrashOutput(f, debug.CrashOptions{}); err != nil {
		log.Printf("崩溃输出接管失败（panic 堆栈可能仍丢失）: %v", err)
	}
}

// attachParentConsole：mac 无「GUI 子系统摘控制台」的概念，空实现。
func attachParentConsole() {}

// desktopWorkspaceDefault：mac 不做「安装目录下的默认工作区」归置——安装版
// 的 config.json 由 launch 启动器预置到 ~/Library/Application Support（可写
// 状态与 .app 分离，整包更新不丢数据）；开发目录跑时 main.go 的 cwd 锚定
// 逻辑兜底。返回不迁移。
func desktopWorkspaceDefault(cfg *Config) (string, bool) { return "", false }

// displayMode 供 GET /api/display-mode：desktop=桌面壳是否在跑（与 Windows
// 同判据 shellWnd）；software 恒 false（mac 无「软件合成渲染」概念）。
func (a *App) displayMode() map[string]any {
	return map[string]any{"desktop": a.shellWnd != 0, "software": false}
}

// setDisplayMode 渲染模式切换（Windows 的桌面/软件合成二选一）在 mac 没有
// 对应物：给可读报错而不是静默成功。
func (a *App) setDisplayMode(software bool) error {
	return fmt.Errorf("mac 桌面版暂不支持渲染模式切换")
}

// openPopoutWindow 独立会话窗口：阶段二之后的独立工作项（接口已预留）。
func (a *App) openPopoutWindow(sid string, x, y int, dpr float64) error {
	return fmt.Errorf("mac 桌面版暂不支持在新窗口打开（后续版本提供）")
}
