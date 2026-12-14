package main

// keyrelease 系列的跨平台共享状态（Windows 实现见 keyrelease_windows.go，
// 其他平台是 keyrelease_other.go 的空桩）：桌面连接器（门控「操作电脑」的
// cua / windows-mcp）的使用打点与在跑计数。状态本身与平台无关，放这里让
// mcpservers.go 的打点代码在所有平台都可编译。

import (
	"sync/atomic"
	"time"
)

var (
	// lastDesktopUseMS 最后一次桌面连接器调用开始/结束的时刻（unix 毫秒）。
	lastDesktopUseMS atomic.Int64
	// desktopCalls 正在进行的桌面连接器调用数（>0 时释放动作让路，防打断）。
	desktopCalls atomic.Int32
)

// noteDesktopUse 打点一次桌面连接器的使用（开始与结束都打：看门狗的戒备
// 窗口从结束起算，更贴近「遗留键暴露」的时机）。顺手 ensure 低级钩子
// （keyheld_windows.go：钩子生命期跟着戒备窗口走，窗口外不装——性能纪律）。
func noteDesktopUse() {
	lastDesktopUseMS.Store(time.Now().UnixMilli())
	ensureHeldHooks()
}

// desktopUseActive 是否有桌面连接器调用正在进行。
func desktopUseActive() bool { return desktopCalls.Load() > 0 }
