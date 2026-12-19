//go:build windows

package main

// 独立窗口（「在新窗口打开」/ 把会话拖出主窗口）：把某个会话再开一扇 WebView2 窗口。
//
// 形态取老板给的三个选项里最省事、行为最可预期的一种——「两个一样的窗口」：新窗口
// 就是同一套前端的第二个实例，导航到 <base>/?session=<id>&shell=desktop&popout=1，
// 左栏/对话区/右栏齐全。后端本来就是多客户端设计（桌面壳 + 浏览器 + 手机同时在线
// 是常态），同一会话开在两扇窗口时：
//   - 两扇窗口各自接流：发送方消费自己 POST /chat 的响应流，旁观方在 message 事件
//     触发的就地翻新里发现 running，经 GET /stream 接回（app-chat.js attachRun）；
//   - 排队/插话/审批/提问走全局事件总线广播，两边同一份快照；两边同时发消息时后端
//     409 → 败方降级插话/排队（既有「别的窗口在发」口径）；
//   - 滚动位置、输入草稿、展开记忆各管各的；关掉新窗口对主窗口零影响（后端执行体
//     与连接无关，关窗时正在跑的那一轮照常跑完）。
// 不做只读镜像（两套渲染口径要维护两份）、不做「新窗口升主窗」（主窗口牵着托盘、
// 右栏面板、热重启一整串生命周期，换主窗口等于全部重排）。
//
// 与右栏原生浏览器面板的关系：面板是主窗口的子窗口（browser_panel_windows.go 的
// Z 序/落位逻辑只认主窗口），独立窗口不承载它——前端见 popout 参数就把右栏浏览器
// 视图按网页形态处理（app-core.js / bpwDesktop），这里不碰面板层；两扇顶层窗口
// 各自独立，主窗口里的子窗口层级不受任何影响。
//
// 线程模型：绑定库的 Run() 是线程消息循环（Dispatch 按创建线程投递），每扇独立
// 窗口各占一条锁定的 OS 线程跑自己的循环，COM 在该线程初始化为 STA；与主窗口
// 一样套栈护栏（stackguard_windows.go：回调期间栈拷贝的 Go 运行时缺陷）。WebView2
// 环境与主窗口共用用户数据目录和附加参数（desktopWebViewEnv）——同一浏览器进程、
// 同一份界面偏好；参数不同会让同目录的第二个环境创建失败，所以两者必须同源。

import (
	"fmt"
	"log"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"time"
	"unsafe"

	webview2 "github.com/jchv/go-webview2"
	"golang.org/x/sys/windows"
)

const (
	popoutMax      = 8    // 同时最多开几扇（每扇一个渲染进程；防手势误触无限开）
	popoutWidth    = 1100 // 新窗口默认尺寸（主窗口 1280×880，略小一点，并排看得下）
	popoutHeight   = 760
	wmCloseMsg     = 0x0010
	smXVirtualScr  = 76 // SM_XVIRTUALSCREEN 等四个：整个虚拟桌面（多显示器合并）的范围
	smYVirtualScr  = 77
	smCXVirtualScr = 78
	smCYVirtualScr = 79
)

var (
	popoutMu                    sync.Mutex
	popoutBySid                 = map[string]*popoutWnd{} // 会话 id → 窗口：同一会话只开一扇，再开＝唤到前台
	procPopoutGetSystemMetrics  = windows.NewLazySystemDLL("user32.dll").NewProc("GetSystemMetrics")
	procPopoutEnumWindows       = windows.NewLazySystemDLL("user32.dll").NewProc("EnumWindows")
	procPopoutIsWindow          = windows.NewLazySystemDLL("user32.dll").NewProc("IsWindow")
	procPopoutThread32First     = windows.NewLazySystemDLL("kernel32.dll").NewProc("Thread32First")
	procPopoutThread32Next      = windows.NewLazySystemDLL("kernel32.dll").NewProc("Thread32Next")
	procPopoutSnapshot          = windows.NewLazySystemDLL("kernel32.dll").NewProc("CreateToolhelp32Snapshot")
)

// popoutWnd 一扇独立窗口的登记项。hwnd=0 表示线程还在建窗（占位登记：并发点两次
// 「在新窗口打开」不会开两扇）；thread 是它自己的 UI 线程；browserTid 是它的
// Chromium 浏览器界面线程（关窗收尾摘输入队列挂靠要用——见 popoutAfterClose）。
type popoutWnd struct {
	sid        string
	hwnd       uintptr
	thread     uint32
	browserTid uint32
}

// popoutURL 独立窗口导航地址：同一套前端 + 指定会话 + 桌面形态 + popout 标记。
func popoutURL(base, sid string) string {
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	return base + sep + "session=" + url.QueryEscape(sid) + "&shell=desktop&popout=1"
}

// popoutTitle 窗口标题带上会话标题（任务栏一眼可辨）。与主窗口标题「AI数字助理」
// 不同串：单实例唤起/提醒闪窗按主窗口标题 FindWindow，不会被独立窗口截胡。
func popoutTitle(sessTitle string) string {
	t := strings.TrimSpace(sessTitle)
	if t == "" {
		return desktopAppTitle + " - 对话"
	}
	return truncateRunes(t, 40) + " - " + desktopAppTitle
}

// openPopoutWindow 供 POST /api/shell/popout：给会话开独立窗口（已开则唤到前台）。
// 只做登记与启动线程，建窗在线程里完成，接口立即返回；x/y 是拖出松手处的屏幕
// 坐标（CSS px，<0 或 (0,0)＝屏幕居中），dpr 为前端上报的 devicePixelRatio。
func (a *App) openPopoutWindow(sid string, x, y int, dpr float64) error {
	if a.shellWnd == 0 {
		return fmt.Errorf("仅桌面版支持在新窗口打开")
	}
	if strings.TrimSpace(a.shellBaseURL) == "" {
		return fmt.Errorf("桌面壳地址未就绪，稍后再试")
	}
	m, err := a.Store.Get(sid)
	if err != nil {
		return fmt.Errorf("会话不存在")
	}
	popoutMu.Lock()
	if p, ok := popoutBySid[sid]; ok {
		hwnd := p.hwnd
		popoutMu.Unlock()
		if hwnd != 0 {
			popoutActivate(hwnd)
		} // 还在建窗：它建好会自己ShowWindow 到前台
		return nil
	}
	if len(popoutBySid) >= popoutMax {
		popoutMu.Unlock()
		return fmt.Errorf("独立窗口已开到上限（%d 个），先关掉几个再开", popoutMax)
	}
	popoutBySid[sid] = &popoutWnd{sid: sid}
	popoutMu.Unlock()

	go runPopoutThread(a, sid, m.Title, x, y, dpr)
	return nil
}

// runPopoutThread 一条锁定线程承载一扇窗口的全部生命周期：建窗 → 导航 → 消息循环
// → 关窗收尾。任何一步失败都撤登记（下次点「在新窗口打开」重新来）。
func runPopoutThread(a *App, sid, sessTitle string, x, y int, dpr float64) {
	withGuardedStack(func() {
		defer popoutUnregister(sid)
		// COM/vtable 手工调用没有编译期保证：这颗协程裸 panic 直接杀整进程（主窗口
		// 瞬关），就地拦下落日志
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[独立窗口] 线程 panic（已拦截）: %v", r)
			}
		}()
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if hr, _, _ := procCoInitializeEx.Call(0, coinitApartmentThreaded); hr != 0 && hr != 1 {
			log.Printf("[独立窗口] COM 初始化失败 (0x%x)，未能打开会话 %s", hr, sid)
			return
		}
		dataPath, restoreEnv := desktopWebViewEnv(desktopDataDir(a))
		center := x <= 0 && y <= 0
		w := webview2.NewWithOptions(webview2.WebViewOptions{
			AutoFocus: true,
			DataPath:  dataPath,
			WindowOptions: webview2.WindowOptions{
				Title:  popoutTitle(sessTitle),
				Width:  popoutWidth,
				Height: popoutHeight,
				IconId: 1,
				Center: center,
			},
		})
		restoreEnv()
		if w == nil {
			log.Printf("[独立窗口] 创建窗口失败（会话 %s）", sid)
			return
		}
		hwnd := uintptr(w.Window())
		if !center {
			popoutPlace(hwnd, x, y, dpr)
		}
		// 记下本窗口 Chromium 的浏览器界面线程（Embed 在 NewWithOptions 里同步完成，
		// 此刻 Chrome_WidgetWin_1 已在窗口树下；个别慢机最多再等 2 秒）。关窗收尾要
		// 从它身上摘输入队列挂靠——2026-12-17 复盘：挂靠对象就是这条线程，拿错对象
		// 摘不掉（详见 popoutAfterClose）。
		browserTid := webviewBrowserThread(hwnd)
		for i := 0; browserTid == 0 && i < 20; i++ {
			time.Sleep(100 * time.Millisecond)
			browserTid = webviewBrowserThread(hwnd)
		}
		popoutMu.Lock()
		if p, ok := popoutBySid[sid]; ok {
			p.hwnd = hwnd
			p.thread = windows.GetCurrentThreadId()
			p.browserTid = uint32(browserTid)
		}
		popoutMu.Unlock()
		log.Printf("[独立窗口] 已打开会话 %s（窗口 %#x）", sid, hwnd)
		// 外链永不出壳：与主窗口同款导航守卫，按 WebView 实例登记（一个实例一份
		// handler，detach 时成对反注册）
		wv := mainWebViewOf(w)
		guard := attachNavGuard(wv)
		w.Navigate(popoutURL(a.shellBaseURL, sid))
		w.Run()
		detachNavGuard(wv, guard)
		releaseWebViewController(w)
		revived, left := popoutAfterClose(browserTid)
		log.Printf("[独立窗口] 已关闭会话 %s（窗口 %#x）：输入队列复位=%v，线程离开共用输入状态=%v", sid, hwnd, revived, left)
	})
}

// popoutAfterClose 独立窗口的窗口与控制器都没了、本线程即将回到空闲（不再取消息）
// 时的收尾。2026-12-06/07「关掉独立窗口后主窗口与托盘全点不动」的根因与修法都在
// 这里：
//
//  1. 输入队列复位（pqReviveIfIdle，见 desktop_windows.go）。独立窗口作为活动窗口被
//     销毁后，主界面这条输入队列的活动窗口会指向别的程序的前台窗口或为空且不再
//     自愈——此后用户点击主窗口、托盘置前、Alt+Tab 一概不生效，页面却照常刷新。
//     本线程此刻还在队列里，由它（或随后主界面线程收到 wmAppPopoutClosed 时）把
//     主窗口设回活动窗口即可恢复。
//  2. 把本线程从与 WebView2 浏览器界面线程共用的输入状态里摘出去。嵌入 WebView2 时
//     它把宿主线程和浏览器界面线程绑在一起（键状态/活动窗口/焦点共用），窗口关掉后
//     这层绑定并不随之解除；而本线程马上回到 Go 运行时的空闲线程池、再也不取消息。
//     实测：一条这样挂着共用输入状态却不干活的线程留在队列里之后，主窗口的输入
//     会整个失灵（用户实例 2026-12-17：连托盘菜单的模态循环都收不了摊）。
//     摘出去之后它带着自己的一份空输入状态回池子，无害。
//
// 摘除的对象必须拿对（2026-12-17 复盘，f6161836de 修不透的原因）：独立窗口挂靠的
// 是**主前端所在浏览器进程**的界面线程（两者共用同一 WebView2 profile）。而旧实现
// 用 webviewBrowserThread(主窗口) 找摘除对象——它取「主窗口下第一个 Chrome_WidgetWin_1
// 的线程」；右栏浏览器面板的 Chromium 也是主窗口的后代窗口，**面板在 Z 序顶上时取
// 到的是面板的浏览器线程**（用户关独立窗口前正用着面板，必踩）。AttachThreadInput
// 只对真正挂着的两个线程生效，摘错对象＝失败＝毒线程原样留在队列里（生产日志
// left=false 与隔离实例复现互为印证）。修法：把候选伙伴凑成超集——主界面线程 +
// 主窗口下**全部** Chromium 浏览器线程 + 本窗口自己的浏览器线程（建窗时已记下），
// 每个都试一遍（两个方向都试，Chromium 内部挂靠方向不可知；没挂上的一律失败、
// 无害），摘完复查，没摘净落一行「复发信号」日志。
//
// 返回：是否做了队列复位、是否成功摘出。
func popoutAfterClose(browserTid uintptr) (revived, left bool) {
	mh := mainWndHwnd.Load()
	if mh == 0 {
		return false, false // 主窗口在热重启的重建间隙：新窗口建好后是全新的激活
	}
	revived = pqReviveIfIdle(mh)
	self, _, _ := procGetCurrentThreadID.Call()
	candidates := popoutDetachPartners(mh)
	if browserTid != 0 {
		candidates = append(candidates, uint32(browserTid))
	}
	for _, t := range candidates {
		if t == 0 || uintptr(t) == self {
			continue
		}
		if r, _, _ := procAttachThreadInput.Call(self, uintptr(t), 0); r != 0 {
			left = true
		}
		if r, _, _ := procAttachThreadInput.Call(uintptr(t), self, 0); r != 0 {
			left = true
		}
	}
	if !left {
		// 摘无可摘不一定是失败：多扇独立窗口接连关闭时，先关那扇触发的 inputQueueHeal
		// 可能已抢先几毫秒把本线程摘掉了（2026-12-17 压测实测：主线程侧「清出停车线程」
		// 日志在前、本行在后，线程其实已经干净）。按本线程的实际状态判定，别按调用返回
		// 值——已经干净的线程就不再喊「复发信号」。
		if g, ok := popoutGUIThreadInfoOf(uint32(self)); ok && !popoutGtiBusy(g) {
			left = true
		}
	}
	if !left {
		log.Printf("[独立窗口] 关窗收尾：未能从共用输入状态摘出（候选 %d 个全失败）——复发信号，配合 inputQueueHeal 观察主线程侧是否补摘",
			len(candidates))
	}
	// 队列交给主界面线程后再确认一次（收尾次序由系统决定，两次都限定「没有自己的
	// 活动窗口」才动手，重复无害；主线程侧另有 inputQueueHeal 兜底）
	procPostMessageW.Call(mh, wmAppPopoutClosed, 0, 0)
	return revived, left
}

// popoutDetachPartners 摘输入队列挂靠时的候选伙伴（超集，谁真挂过谁会摘成功，
// 其余调用无害失败）：主界面线程 + 主窗口下全部 Chromium 浏览器线程（主前端与
// 各右栏面板的——它们同属一条共用队列）+ 其他开着的独立窗口线程。须在独立窗口
// 线程上调用（self 会被排除）。
func popoutDetachPartners(mh uintptr) []uint32 {
	self, _, _ := procGetCurrentThreadID.Call()
	var out []uint32
	seen := map[uint32]bool{}
	add := func(t uintptr) {
		if t != 0 && t != self && !seen[uint32(t)] {
			seen[uint32(t)] = true
			out = append(out, uint32(t))
		}
	}
	add(procWindowThread(mh))
	for _, t := range webviewBrowserThreads(mh) {
		add(uintptr(t))
	}
	popoutMu.Lock()
	for _, p := range popoutBySid {
		if p.thread != 0 {
			add(uintptr(p.thread))
		}
	}
	popoutMu.Unlock()
	return out
}

// procWindowThread 窗口所属线程 id（窗口已不在则为 0）。
func procWindowThread(hwnd uintptr) uintptr {
	t, _, _ := procGetWindowThreadProcessId.Call(hwnd, 0)
	return t
}

var (
	procPopoutEnumChildWindows = windows.NewLazySystemDLL("user32.dll").NewProc("EnumChildWindows")
	procPopoutGetClassNameW    = windows.NewLazySystemDLL("user32.dll").NewProc("GetClassNameW")
	popoutChildMu              sync.Mutex
	popoutChildTids            []uintptr
	popoutChildCb              = windows.NewCallback(func(h, _ uintptr) uintptr {
		var name [32]uint16
		n, _, _ := procPopoutGetClassNameW.Call(h, uintptr(unsafe.Pointer(&name[0])), uintptr(len(name)))
		if n > 0 && windows.UTF16ToString(name[:n]) == "Chrome_WidgetWin_1" {
			t, _, _ := procGetWindowThreadProcessId.Call(h, 0)
			popoutChildTids = append(popoutChildTids, t)
		}
		return 1 // 全部收齐，不提前停：主窗口下有多个 Chromium（主前端 + 各右栏面板）
	})
)

// webviewBrowserThreads 宿主窗口下**全部** WebView2 的浏览器界面线程（每个
// “Chrome_WidgetWin_1” 后代窗口一条；主前端与各右栏面板各占一条——它们不共用
// 浏览器进程，但都在同一条共用输入队列里）。摘挂靠的候选必须收全：旧实现只取
// 第一个（Z 序相关、取到谁全看运气），面板在顶上时取错对象，摘除必失败——
// 2026-12-17「关掉独立窗口后主程序卡死」修不透的根因（见 popoutAfterClose 注释）。
// 独立窗口自己调用时（传独立窗口句柄）拿到它挂靠的那一条。
func webviewBrowserThreads(host uintptr) []uintptr {
	popoutChildMu.Lock()
	defer popoutChildMu.Unlock()
	popoutChildTids = popoutChildTids[:0]
	_, _, _ = procPopoutEnumChildWindows.Call(host, popoutChildCb, 0)
	out := make([]uintptr, len(popoutChildTids))
	copy(out, popoutChildTids)
	return out
}

// webviewBrowserThread 宿主窗口里第一个 WebView2 的浏览器界面线程（建窗登记
// browserTid 用：独立窗口刚建好时窗口树下只有它自己的 Chromium，第一个就是它）。
func webviewBrowserThread(host uintptr) uintptr {
	if ts := webviewBrowserThreads(host); len(ts) > 0 {
		return ts[0]
	}
	return 0
}

// popoutPlace 拖出松手处即新窗口左上角（夹进虚拟桌面，至少整扇窗落在屏内）。
func popoutPlace(hwnd uintptr, cssX, cssY int, dpr float64) {
	if dpr <= 0 {
		dpr = 1
	}
	var r panelRect
	if ok, _, _ := procPanelGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&r))); ok == 0 {
		return
	}
	vx, vy, vw, vh := popoutVirtualScreen()
	px, py := popoutClamp(int(float64(cssX)*dpr), int(float64(cssY)*dpr),
		int(r.Right-r.Left), int(r.Bottom-r.Top), vx, vy, vw, vh)
	_, _, _ = procPanelSetWindowPos.Call(hwnd, 0, uintptr(px), uintptr(py), 0, 0, swpNoZOrder|swpNoSizeFlag|swpNoActivate)
}

// popoutClamp 把窗口左上角夹进虚拟桌面：越界就贴边（纯计算，单测覆盖）。
func popoutClamp(px, py, ww, wh, vx, vy, vw, vh int) (int, int) {
	if ww > vw {
		ww = vw // 窗比桌面还大：按左缘贴齐，至少左上角可见
	}
	if wh > vh {
		wh = vh
	}
	if px > vx+vw-ww {
		px = vx + vw - ww
	}
	if py > vy+vh-wh {
		py = vy + vh - wh
	}
	if px < vx {
		px = vx
	}
	if py < vy {
		py = vy
	}
	return px, py
}

// popoutVirtualScreen 虚拟桌面范围（多显示器合并）。
func popoutVirtualScreen() (vx, vy, vw, vh int) {
	x, _, _ := procPopoutGetSystemMetrics.Call(smXVirtualScr)
	y, _, _ := procPopoutGetSystemMetrics.Call(smYVirtualScr)
	w, _, _ := procPopoutGetSystemMetrics.Call(smCXVirtualScr)
	h, _, _ := procPopoutGetSystemMetrics.Call(smCYVirtualScr)
	return int(int32(x)), int(int32(y)), int(int32(w)), int(int32(h))
}

// popoutUnregister 窗口关闭或建窗失败：撤登记（下次可再开）。
func popoutUnregister(sid string) {
	popoutMu.Lock()
	delete(popoutBySid, sid)
	popoutMu.Unlock()
}

// ---------- 输入队列卫生：停车线程清扫（inputQueueHeal） ----------

// popoutThreadEntry 镜像 THREADENTRY32（Toolhelp 快照，x64 布局按声明序）。
type popoutThreadEntry struct {
	dwSize, cntUsage, th32ThreadID, th32OwnerProcessID, tpBasePri, tpDeltaPri, dwFlags uint32
}

// popoutThreadsOfProcess 进程的全部线程 id（Toolhelp 快照；一次几毫秒，只在
// 关窗/托盘事件点用，不做轮询）。
func popoutThreadsOfProcess(pid uint32) []uint32 {
	const th32csSnapThread = 0x00000004
	snap, _, _ := procPopoutSnapshot.Call(th32csSnapThread, 0)
	if snap == 0 {
		return nil
	}
	defer windows.CloseHandle(windows.Handle(snap))
	var out []uint32
	var te popoutThreadEntry
	te.dwSize = uint32(unsafe.Sizeof(te))
	r, _, _ := procPopoutThread32First.Call(snap, uintptr(unsafe.Pointer(&te)))
	for r != 0 {
		if te.th32OwnerProcessID == pid {
			out = append(out, te.th32ThreadID)
		}
		r, _, _ = procPopoutThread32Next.Call(snap, uintptr(unsafe.Pointer(&te)))
	}
	return out
}

// popoutGUIThreadInfoOf 线程的输入队列状态（GUITHREADINFO 镜像与取法对齐
// desktop_windows.go 的 pqReviveIfIdle，跨线程查询是官方用法）。
func popoutGUIThreadInfoOf(tid uint32) (guithreadInfo, bool) {
	var g guithreadInfo
	g.cbSize = uint32(unsafe.Sizeof(g))
	ok, _, _ := procGetGUIThreadInfo.Call(uintptr(tid), uintptr(unsafe.Pointer(&g)))
	return g, ok != 0
}

func popoutGtiBusy(g guithreadInfo) bool {
	return g.hwndActive != 0 || g.hwndFocus != 0 || g.hwndCapture != 0 || g.hwndMenuOwner != 0
}

// popoutOwnedTids 本进程所有顶级窗口的属主线程（拥有窗口 = 合法队列成员，
// 一律不动）。回调必须是包级变量：NewCallback 的槽位是永久分配，函数内每次
// 新建会泄漏。
var popoutOwnedCb = windows.NewCallback(func(h, lp uintptr) uintptr {
	var pid uint32
	tid, _, _ := procGetWindowThreadProcessId.Call(h, uintptr(unsafe.Pointer(&pid)))
	if pid == uint32(lp) {
		popoutOwnedSet[uint32(tid)] = true
	}
	return 1
})

var popoutOwnedSet map[uint32]bool

// inputQueueHeal 清扫「本进程里已停车（回 Go 空闲池、不再取消息）却仍挂着主界面
// 共用输入队列的线程」。这是 2026-12-17「关掉独立窗口后主窗/托盘全卡死」的兜底
// 半边（根因半边在 popoutAfterClose：关窗时把挂靠摘对对象）：毒线程未必只来自
// 独立窗口——任何 AttachThreadInput（提醒抢前台、选文件夹对话框置前）意外泄漏
// 都会留同款。识别签名收得很紧：**不拥有任何顶级窗口**（主 UI 线程、活着的独立
// 窗口线程、全屏蒙层线程天然排除）**却报得出非空输入队列状态**（停在消息循环里
// 的钩子线程状态为全空，天然排除）——正常使用下永远扫不到东西，零副作用。
// 只在主 UI 线程的自然事件点调用（独立窗口关闭回报、托盘唤起、托盘菜单打开）：
// 无定时器、无轮询、不是看门狗；队列已失灵时这些事件照常到达主线程（模态循环
// 也泵投递消息，用户实例实测），所以卡死现场点一下托盘就能救回来。
// 返回清出的线程数。
func inputQueueHeal(actor string) int {
	mainTid, _, _ := procGetCurrentThreadID.Call()
	pid := uint32(windows.GetCurrentProcessId())
	popoutOwnedSet = map[uint32]bool{uint32(mainTid): true}
	_, _, _ = procPopoutEnumWindows.Call(popoutOwnedCb, uintptr(pid))
	// 活着的独立窗口线程：正在泵消息的合法成员
	popoutMu.Lock()
	for _, p := range popoutBySid {
		if p.thread != 0 && p.hwnd != 0 {
			if alive, _, _ := procPopoutIsWindow.Call(p.hwnd); alive != 0 {
				popoutOwnedSet[p.thread] = true
			}
		}
	}
	popoutMu.Unlock()

	// 摘除候选伙伴：主界面线程 + 主窗下全部 Chromium 浏览器线程（谁真挂过谁成功）
	var partners []uint32
	if mh := mainWndHwnd.Load(); mh != 0 {
		if t := procWindowThread(mh); t != 0 {
			partners = append(partners, uint32(t))
		}
		for _, t := range webviewBrowserThreads(mh) {
			if t != 0 {
				partners = append(partners, uint32(t))
			}
		}
	}

	cleaned := 0
	for _, tid := range popoutThreadsOfProcess(pid) {
		if popoutOwnedSet[tid] {
			continue
		}
		g, ok := popoutGUIThreadInfoOf(tid)
		if !ok || !popoutGtiBusy(g) {
			continue
		}
		// 毒线程（不拥有任何窗口却挂着共用输入状态）：逐个伙伴两个方向都试摘
		detachedAny := false
		for _, p := range partners {
			if p == tid {
				continue
			}
			if r, _, _ := procAttachThreadInput.Call(uintptr(tid), uintptr(p), 0); r != 0 {
				detachedAny = true
			}
			if r, _, _ := procAttachThreadInput.Call(uintptr(p), uintptr(tid), 0); r != 0 {
				detachedAny = true
			}
		}
		if g2, ok2 := popoutGUIThreadInfoOf(tid); !ok2 || !popoutGtiBusy(g2) {
			cleaned++
			log.Printf("[输入队列] 清出停车线程 tid=%d（触发=%s，伙伴 %d 个，摘除=%v）——它曾挂着主界面的共用输入队列",
				tid, actor, len(partners), detachedAny)
		} else {
			log.Printf("[输入队列] 停车线程 tid=%d 未能摘净（触发=%s，active=0x%x focus=0x%x）——复发信号，需排查",
				tid, actor, g2.hwndActive, g2.hwndFocus)
		}
	}
	return cleaned
}

// popoutActivate 已开的窗口唤到前台（还原 + 置前；被最小化过也能回来）。
func popoutActivate(hwnd uintptr) {
	procDesktopShowWindow.Call(hwnd, 9) // SW_RESTORE
	procSetForegroundWindow.Call(hwnd)
}

// closeAllPopouts 桌面壳整体退出前把独立窗口一并关掉（各线程的消息循环随之返回，
// 控制器 Close 让渲染进程退场）；不等待——进程马上就退，剩下交给 Job Object 回收。
func closeAllPopouts() {
	popoutMu.Lock()
	hwnds := make([]uintptr, 0, len(popoutBySid))
	for _, p := range popoutBySid {
		if p.hwnd != 0 {
			hwnds = append(hwnds, p.hwnd)
		}
	}
	popoutMu.Unlock()
	for _, h := range hwnds {
		_, _, _ = procPostMessageW.Call(h, wmCloseMsg, 0, 0)
	}
	if len(hwnds) > 0 {
		time.Sleep(300 * time.Millisecond) // 给 WM_CLOSE 一点排队时间，收尾更干净
	}
}
