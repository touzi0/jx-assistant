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
	popoutMu                   sync.Mutex
	popoutBySid                = map[string]*popoutWnd{} // 会话 id → 窗口：同一会话只开一扇，再开＝唤到前台
	procPopoutGetSystemMetrics = windows.NewLazySystemDLL("user32.dll").NewProc("GetSystemMetrics")
)

// popoutWnd 一扇独立窗口的登记项。hwnd=0 表示线程还在建窗（占位登记：并发点两次
// 「在新窗口打开」不会开两扇）；thread 是它自己的 UI 线程（当前没有跨线程投递的
// 需要，留给排查）。
type popoutWnd struct {
	sid    string
	hwnd   uintptr
	thread uint32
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
		popoutMu.Lock()
		if p, ok := popoutBySid[sid]; ok {
			p.hwnd = hwnd
			p.thread = windows.GetCurrentThreadId()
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
		revived, left := popoutAfterClose()
		log.Printf("[独立窗口] 已关闭会话 %s（窗口 %#x）：输入队列复位=%v，线程离开共用输入状态=%v", sid, hwnd, revived, left)
	})
}

// popoutAfterClose 独立窗口的窗口与控制器都没了、本线程即将回到空闲（不再取消息）
// 时的收尾。2026-12-06/07「关掉独立窗口后主窗口与托盘全点不动」的根因与修法都在
// 这里，隔离实例上稳定复现并逐条验证过：
//
//  1. 输入队列复位（pqReviveIfIdle，见 desktop_windows.go）。独立窗口作为活动窗口被
//     销毁后，主界面这条输入队列的活动窗口会指向别的程序的前台窗口或为空且不再
//     自愈——此后用户点击主窗口、托盘置前、Alt+Tab 一概不生效，页面却照常刷新。
//     本线程此刻还在队列里，由它（或随后主界面线程收到 wmAppPopoutClosed 时）把
//     主窗口设回活动窗口即可恢复。
//  2. 把本线程从与 WebView2 浏览器界面线程共用的输入状态里摘出来。嵌入 WebView2 时
//     它把宿主线程和浏览器界面线程绑在一起（键状态/活动窗口/焦点共用），窗口关掉后
//     这层绑定并不随之解除；而本线程马上回到 Go 运行时的空闲线程池、再也不取消息。
//     实测：一条这样挂着共用输入状态却不干活的线程留在队列里之后，再开独立窗口，
//     主窗口就点不动（全新实例第一扇独立窗口一切正常，关过一扇再开就必现）。
//     摘出去之后它带着自己的一份空输入状态回池子，无害。
//
// 返回：是否做了队列复位、是否成功摘出。
func popoutAfterClose() (revived, left bool) {
	mh := mainWndHwnd.Load()
	if mh == 0 {
		return false, false // 主窗口在热重启的重建间隙：新窗口建好后是全新的激活
	}
	revived = pqReviveIfIdle(mh)
	self, _, _ := procGetCurrentThreadID.Call()
	for _, t := range []uintptr{webviewBrowserThread(mh), procWindowThread(mh)} {
		if t != 0 && t != self {
			if r, _, _ := procAttachThreadInput.Call(self, t, 0); r != 0 {
				left = true
			}
		}
	}
	// 队列交给主界面线程后再确认一次（收尾次序由系统决定，两次都限定「没有自己的
	// 活动窗口」才动手，重复无害）
	procPostMessageW.Call(mh, wmAppPopoutClosed, 0, 0)
	return revived, left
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
	popoutChildTid             uintptr
	popoutChildCb              = windows.NewCallback(func(h, _ uintptr) uintptr {
		var name [32]uint16
		n, _, _ := procPopoutGetClassNameW.Call(h, uintptr(unsafe.Pointer(&name[0])), uintptr(len(name)))
		if n > 0 && windows.UTF16ToString(name[:n]) == "Chrome_WidgetWin_1" {
			popoutChildTid, _, _ = procGetWindowThreadProcessId.Call(h, 0)
			return 0 // 找到即停
		}
		return 1
	})
)

// webviewBrowserThread 宿主窗口里 WebView2 的浏览器界面线程（“Chrome_WidgetWin_1”
// 子窗口所属线程）。独立窗口与主窗口共用同一个浏览器进程，拿到的是同一条。
func webviewBrowserThread(host uintptr) uintptr {
	popoutChildMu.Lock()
	defer popoutChildMu.Unlock()
	popoutChildTid = 0
	_, _, _ = procPopoutEnumChildWindows.Call(host, popoutChildCb, 0)
	return popoutChildTid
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
