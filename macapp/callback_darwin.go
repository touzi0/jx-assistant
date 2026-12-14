//go:build darwin && cgo

package macapp

/*
// 本文件承载 //export 回调：cgo 规定使用 //export 的文件 preamble 只能放
// 声明不能放函数定义（ObjC 桥全部在 bridge_darwin.go 的 preamble）。原型由
// cgo 自动生成（_cgo_export.h），bridge 侧的 extern 声明与之保持一致。
//
// 回调纪律（与 Windows 壳 panelRecover 同源）：这些帧都长在 AppKit 原生
// 回调栈上，panic 冒出去＝整进程无声死亡，就地兜住落日志。回调内只做
// 「拷贝 + 非阻塞投递 / 置标记」，不发起可能阻塞的调用。
*/
import "C"

import (
	"log"
	"runtime/debug"
	"unsafe"
)

// goMacappNavGuard 导航守卫同步判定（bridge 的 decidePolicy 回调里调）：
// 返回 1 放行、0 拦截。只做纯 CPU 判定，回调栈上安全。
//
//export goMacappNavGuard
func goMacappNavGuard(wvId C.longlong, url *C.char) C.int {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[macapp] 导航守卫回调 panic（按拦截处理）: %v\n%s", r, debug.Stack())
		}
	}()
	s := ""
	if url != nil {
		s = C.GoString(url)
	}
	if f := hget().NavAllow; f != nil && f(s) {
		return 1
	}
	return 0
}

// goMacappWantCloseToTray 关窗驻留设置的同步查询（windowShouldClose 回调里
// 调）：1＝关窗只隐藏驻留托盘，0＝关窗退出。
//
//export goMacappWantCloseToTray
func goMacappWantCloseToTray() C.int {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[macapp] 关窗设置回调 panic（按默认驻留处理）: %v\n%s", r, debug.Stack())
		}
	}()
	if f := hget().WantCloseToTray; f == nil || f() {
		return 1
	}
	return 0
}

// goMacappEvent 壳侧事件的统一异步入口（kind 与 bridge 的 enum 对齐：
// 1=WebContent 死 2=托盘打开 3=托盘刷新 4=退出请求 5=唤起 6=新窗口）。
//
//export goMacappEvent
func goMacappEvent(kind C.int, wvId C.longlong, url *C.char) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[macapp] 事件回调 panic（kind=%d）: %v\n%s", int(kind), r, debug.Stack())
		}
	}()
	s := ""
	if url != nil {
		s = C.GoString(url)
	}
	h := hget()
	switch int(kind) {
	case 1:
		if h.ContentDied != nil {
			h.ContentDied()
		}
	case 2:
		if h.TrayOpen != nil {
			h.TrayOpen()
		}
	case 3:
		if h.TrayReload != nil {
			h.TrayReload()
		}
	case 4:
		if h.Quit != nil {
			h.Quit()
		}
	case 5:
		if h.Activate != nil {
			h.Activate()
		}
	case 6:
		if h.NewWindow != nil {
			h.NewWindow(s)
		}
	}
}

// goMacappDispatch 主队列 block 的执行入口（DispatchAsync 投递的闭包凭
// 注册表 id 找回并执行）。
//
//export goMacappDispatch
func goMacappDispatch(id C.longlong) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[macapp] 投递闭包 panic（id=%d）: %v\n%s", int64(id), r, debug.Stack())
		}
	}()
	dispatchRun(int64(id))
}

// goMacappPanelEvent 面板事件入口（kind 与 panel_darwin.go preamble 的 enum
// 对齐：10=导航收口 11=WebContent 死亡 12=下载完成 13=下载失败）。
//
//export goMacappPanelEvent
func goMacappPanelEvent(kind C.int, panelId C.longlong, url, title *C.char) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[macapp] 面板事件回调 panic（kind=%d panel=%d）: %v\n%s", int(kind), int64(panelId), r, debug.Stack())
		}
	}()
	u, t := "", ""
	if url != nil {
		u = C.GoString(url)
	}
	if title != nil {
		t = C.GoString(title)
	}
	panelEventDispatch(int(kind), int64(panelId), u, t)
}

// goMacappPanelResult 面板异步动作的结果（evaluateJavaScript 的 JSON 值或
// 错误描述、takeSnapshot 的失败描述）。
//
//export goMacappPanelResult
func goMacappPanelResult(callId C.longlong, err C.int, json *C.char) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[macapp] 面板结果回调 panic（call=%d）: %v\n%s", int64(callId), r, debug.Stack())
		}
	}()
	v := ""
	if json != nil {
		v = C.GoString(json)
	}
	panelResultDeliver(int64(callId), PanelResult{Err: err != 0, Value: v})
}

// goMacappPanelData 面板截图数据（takeSnapshot 的 PNG 字节；回调内立即拷贝）。
//
//export goMacappPanelData
func goMacappPanelData(callId C.longlong, err C.int, data unsafe.Pointer, length C.int) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[macapp] 面板数据回调 panic（call=%d）: %v\n%s", int64(callId), r, debug.Stack())
		}
	}()
	r := PanelResult{Err: err != 0}
	if err == 0 && data != nil && length > 0 {
		buf := C.GoBytes(unsafe.Pointer(data), C.int(length))
		r.Data = buf
	}
	panelResultDeliver(int64(callId), r)
}
