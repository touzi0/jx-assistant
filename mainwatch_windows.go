//go:build windows

package main

// UI 线程自愈看门狗（Windows 桌面形态）：兜住「主线程没死、但整个界面全哑」
// 这一类故障——2026-12-06 两条卡死报告就是它。
//
// 现场（用户机器上现抓的 GetGUIThreadInfo）：
//   flags = GUI_INMENUMODE|GUI_POPUPMENUMODE，hwndMenuOwner/hwndActive/
//   hwndCapture/hwndFocus 全是托盘隐藏窗口 JXAssistantTrayWnd，屏幕上还挂着
//   一个 158×81 的菜单窗口（class #32768）。
// 即：托盘右键菜单的 TrackPopupMenu 模态循环起来了，但菜单拿不到输入
//（托盘图标所在进程不在前台时 SetForegroundWindow 常被前台锁拒绝），于是
// 循环永不返回——UI 线程被它占着，主窗口点不动、托盘菜单项点了也没反应；
// 但消息仍在泵（后端、渲染进程的轮询都还正常，看起来「没崩」）。
//
// 主修复在 tray_windows.go：抢前台强化 + 菜单自身 20 秒看门狗（SetTimer →
// EndMenu）。这里再补一层进程级兜底，覆盖「定时器没能派发」「别的模态循环」
// 「主线程真被卡住」等其它形态：
//  1. 主线程进了菜单模态循环超过 watchMenuGrace → 找到本进程的菜单窗口
//     （class #32768），代用户按 Esc 收起；找不到菜单窗就给菜单所有者投
//     WM_CANCELMODE。Esc 收菜单这招在真机验过：投递后 INMENUMODE 立刻清掉，
//     卡死的实例当场恢复可用。
//  2. 主线程完全不泵消息（连 WM_NULL 都超时）→ 落一份 goroutine 快照到
//     <dataDir>/hang-<时间>.txt 并写日志（限频 5 分钟），为下一次取证。
//  3. 本进程有个隐藏窗口攥着鼠标捕获（capture 落在隐藏窗上＝所有鼠标点击都
//     喂给看不见的窗口，界面同样「点哪都没反应」）超过 watchCaptureGrace →
//     给它投 WM_CANCELMODE 让它交还捕获。
//
// 全部只读探测 + 「代按一次 Esc / 交还一次捕获」：不重启、不销毁任何窗口；
// 正常使用菜单（几秒内选完）远在门槛之内，不会被打断。

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	guiInMenuMode = 0x0004 // GUI_INMENUMODE

	watchTick         = 3 * time.Second  // 探测周期
	watchMenuGrace    = 25 * time.Second // 菜单停留上限（托盘自带 20 秒看门狗，这里只兜底）
	watchCaptureGrace = 9 * time.Second  // 隐藏窗口攥着捕获多久算异常
	watchHangGrace    = 9 * time.Second  // 主线程不泵消息多久算卡死
	watchDumpCooldown = 5 * time.Minute  // goroutine 快照限频

	wmCancelMode = 0x001F
	wmKeyDown    = 0x0100
	wmKeyUp      = 0x0101
	vkEscape     = 0x1B

	smtoBlock        = 0x0001
	smtoAbortIfHung  = 0x0002
	menuWndClassName = "#32768" // 系统菜单窗的类名（TrackPopupMenu 建的就是它）
)

var (
	watchUser32            = windows.NewLazySystemDLL("user32.dll")
	procGetGUIThreadInfo   = watchUser32.NewProc("GetGUIThreadInfo")
	procEnumWindowsW       = watchUser32.NewProc("EnumWindows")
	procGetClassNameW      = watchUser32.NewProc("GetClassNameW")
	procSendMessageTimeout = watchUser32.NewProc("SendMessageTimeoutW")
	procIsWindowVisibleW   = watchUser32.NewProc("IsWindowVisible")

	watchStarted int32 // 只启一次
)

// guiThreadInfoW 镜像 GUITHREADINFO（x64 布局与官方一致，字段顺序不可改）。
type guiThreadInfoW struct {
	cbSize        uint32
	flags         uint32
	hwndActive    uintptr
	hwndFocus     uintptr
	hwndCapture   uintptr
	hwndMenuOwner uintptr
	hwndMoveSize  uintptr
	hwndCaret     uintptr
	rcCaret       [4]int32
}

// startUIThreadWatchdog 起看门狗（runDesktopLoop 挂完托盘后调用一次）。
func startUIThreadWatchdog(dataDir string) {
	if !atomic.CompareAndSwapInt32(&watchStarted, 0, 1) {
		return
	}
	go uiWatchLoop(dataDir)
}

func uiWatchLoop(dataDir string) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[看门狗] 循环异常退出（已兜住）：%v", r)
		}
	}()
	var menuTicks, captureTicks int
	var lastDump time.Time
	for {
		time.Sleep(watchTick)
		hwnd := mainWndHwnd.Load()
		if hwnd == 0 { // 前端重建间隙：没有主窗口，一切归零
			menuTicks, captureTicks = 0, 0
			continue
		}
		var pid uint32
		tid, _, _ := procGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
		if tid == 0 {
			continue
		}
		// ① 主线程还泵消息吗？
		if !uiThreadPumping(hwnd) {
			menuTicks, captureTicks = 0, 0
			if time.Since(lastDump) >= watchDumpCooldown {
				lastDump = time.Now()
				path := writeGoroutineDump(dataDir)
				log.Printf("[看门狗] 主线程超过 %v 不响应消息（疑似彻底卡死）；goroutine 快照：%s", watchHangGrace, path)
			}
			continue
		}
		g, ok := guiThreadInfoOf(tid)
		if !ok {
			continue
		}
		// ② 菜单模态循环超时 → 代按 Esc 收起
		if g.flags&guiInMenuMode != 0 {
			captureTicks = 0
			menuTicks++
			if time.Duration(menuTicks)*watchTick < watchMenuGrace {
				continue
			}
			menuTicks = 0
			if mw := findOwnPopupMenuWindow(); mw != 0 {
				procPostMessageW.Call(mw, wmKeyDown, vkEscape, 0x00010001) // WM_KEYDOWN VK_ESCAPE（lParam 扫描码 1）
				procPostMessageW.Call(mw, wmKeyUp, vkEscape, 0xC0010001)   // WM_KEYUP
				log.Printf("[看门狗] 本进程卡在菜单模态循环超过 %v：已代按 Esc 收起（菜单窗 0x%x，所有者 0x%x，捕获 0x%x），UI 线程已归位",
					watchMenuGrace, mw, g.hwndMenuOwner, g.hwndCapture)
			} else if g.hwndMenuOwner != 0 {
				procPostMessageW.Call(g.hwndMenuOwner, wmCancelMode, 0, 0)
				log.Printf("[看门狗] 本进程卡在菜单模态循环超过 %v（找不到菜单窗）：已给菜单所有者 0x%x 投 WM_CANCELMODE",
					watchMenuGrace, g.hwndMenuOwner)
			}
			continue
		}
		menuTicks = 0
		// ③ 隐藏窗口攥着鼠标捕获 → 投 WM_CANCELMODE 交还
		if g.hwndCapture != 0 && g.hwndCapture != hwnd && ownWindowHidden(g.hwndCapture) {
			captureTicks++
			if time.Duration(captureTicks)*watchTick >= watchCaptureGrace {
				captureTicks = 0
				procPostMessageW.Call(g.hwndCapture, wmCancelMode, 0, 0)
				log.Printf("[看门狗] 隐藏窗口 0x%x 攥着鼠标捕获超过 %v（界面会变得点哪都没反应）：已投 WM_CANCELMODE 交还捕获",
					g.hwndCapture, watchCaptureGrace)
			}
			continue
		}
		captureTicks = 0
	}
}

// uiThreadPumping 主线程是否还在处理窗口消息（卡死的线程连 WM_NULL 都不会回）。
func uiThreadPumping(hwnd uintptr) bool {
	var res uintptr
	r, _, _ := procSendMessageTimeout.Call(hwnd, wmNull, 0, 0,
		smtoBlock|smtoAbortIfHung, uintptr(watchHangGrace/time.Millisecond),
		uintptr(unsafe.Pointer(&res)))
	return r != 0
}

// guiThreadInfoOf 取某线程的 GUI 状态（菜单模式、捕获窗口、活动窗口……）。
func guiThreadInfoOf(tid uintptr) (guiThreadInfoW, bool) {
	var g guiThreadInfoW
	g.cbSize = uint32(unsafe.Sizeof(g))
	r, _, _ := procGetGUIThreadInfo.Call(tid, uintptr(unsafe.Pointer(&g)))
	return g, r != 0
}

// ownWindowHidden 该窗口是否属于本进程且不可见（隐藏窗口攥着捕获＝异常）。
func ownWindowHidden(hwnd uintptr) bool {
	if hwnd == 0 {
		return false
	}
	var pid uint32
	procGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	if pid == 0 || pid != uint32(os.Getpid()) {
		return false
	}
	r, _, _ := procIsWindowVisibleW.Call(hwnd)
	return r == 0
}

// watchMenuFind 是 EnumWindows 的收集状态（只有看门狗一个调用方）。
var watchMenuFind struct {
	mu    sync.Mutex
	found uintptr
}

var watchEnumProc = windows.NewCallback(func(hwnd, _ uintptr) uintptr {
	var pid uint32
	procGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	if pid == 0 || pid != uint32(os.Getpid()) {
		return 1 // 继续枚举
	}
	var buf [64]uint16
	n, _, _ := procGetClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if n == 0 {
		return 1
	}
	if windows.UTF16ToString(buf[:n]) == menuWndClassName {
		watchMenuFind.mu.Lock()
		watchMenuFind.found = hwnd
		watchMenuFind.mu.Unlock()
		return 0 // 找到了，停
	}
	return 1
})

// findOwnPopupMenuWindow 找一个属于本进程的菜单窗口（#32768），没有返回 0。
func findOwnPopupMenuWindow() uintptr {
	watchMenuFind.mu.Lock()
	watchMenuFind.found = 0
	watchMenuFind.mu.Unlock()
	procEnumWindowsW.Call(watchEnumProc, 0)
	watchMenuFind.mu.Lock()
	defer watchMenuFind.mu.Unlock()
	return watchMenuFind.found
}

// writeGoroutineDump 把全部 goroutine 栈写进 dataDir（供事后取证），返回路径。
func writeGoroutineDump(dataDir string) string {
	buf := make([]byte, 1<<20)
	for i := 0; i < 4; i++ { // 栈多时扩容重取
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, len(buf)*2)
	}
	path := filepath.Join(dataDir, fmt.Sprintf("hang-%s.txt", time.Now().Format("20060102-150405")))
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		return "写入失败：" + err.Error()
	}
	return path
}
