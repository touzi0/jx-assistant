package main

// 桌面壳的平台无关共用小件（Windows 与 mac 壳都用）。

import (
	"runtime"
	"strings"
)

// desktopInstalled 「桌面安装形态」标记：桌面形态且启动 cwd 无 go.mod（即
// main.go 会把 cwd 锚到 exe 旁的安装版路径）。mac 的 DataDir 重锚与桌面日志
// 落位（desktop_datadir_darwin.go）以它为判定；开发目录（仓库内 go run/构建）
// 恒为 false，走旧相对路径语义。
var desktopInstalled bool

// desktopLockMainThread 把 main goroutine 钉在进程初始主线程上（mac 的
// AppKit 硬约束：NSWindow/NSApp 只能在该线程实例化）。必须在 main() 的
// 第一句可阻塞语句之前调用——main goroutine 一旦在 IO 唤醒后被调度器迁到
// 别的线程，LockOSThread 锁的就不再是主线程（2026-12-11 实测踩坑：
// runDesktop 里才锁，NSWindow 实例化即 NSInternalInconsistencyException）。
// isDarwinRuntime 是编译期常量：非 darwin 构建里整段被消除，零开销。
func desktopLockMainThread() {
	if isDarwinRuntime {
		runtime.LockOSThread()
	}
}

// desktopDataDir 桌面壳本地状态的落地根目录（WebView2 用户数据 / mac 壳的
// 窗口记忆与单实例锁）：跟随配置里的 dataDir，而不是写死 "data"——开发/
// 测试实例用隔离的数据目录时，浏览器 profile 与桌面壳状态也跟着隔离，不会
// 和正式实例互相干扰。mac 桌面安装形态下 Cfg.DataDir 已被 darwinAnchorDataDir
// 重锚为 ~/Library/Application Support 下的绝对路径，本函数返回重锚后的值
// （锁文件与窗口记忆随之离开只读的 .app Resources）；其余形态（配置绝对
// 路径、开发目录相对 "data"）语义不变。
func desktopDataDir(app *App) string {
	if app != nil && app.Cfg != nil && strings.TrimSpace(app.Cfg.DataDir) != "" {
		return app.Cfg.DataDir
	}
	return "data"
}
