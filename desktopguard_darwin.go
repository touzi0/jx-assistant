//go:build darwin

package main

// 桌面连接器（cua，门控「操作电脑」）的 AX（辅助功能）守卫——mac 桌面壳
// 的浏览器面板对 trusted 合成路径有同款守卫（browser_panel_darwin.go 的
// ClickJS/TypeJS trusted 分支，未授权 fail closed 绝不盲发），本文件补
// **主程序侧**：mcp_call_tool 调 cua 的落点（mcpservers.go CallToolByName
// 的 desktop 分支，与键释放打点同一处——检查点只在这一处，对齐 perm.go
// 「权限判断只在一处」的纪律）。
//
// 为什么按连接器粒度拦而不是逐工具拦：cua-driver 的几十个工具动态来自
// mcp_read_connector（点击/输入/滚动/截屏/读窗口树……），主程序侧无法可靠
// 枚举「哪些是键鼠类」——漏配一个就回到盲发事故。AX 未授权时盲发 CGEvent
// 会落进当时的前台窗口（2026-12-11 真实事故：Cmd+W 关掉用户窗口、Cmd+D
// 误开 Safari），误放的风险远大于误拦（AX 未授权时 cua 的无障碍树定位本来
// 也失败；截屏走另一项「屏幕录制」授权，用户引导口径两项一起）。fail
// closed。
//
// 无壳构建（CGO_ENABLED=0）下 macapp.AxTrusted 查不了真实授权（stub 恒
// false）：守卫按未授权拒绝——宁可拒绝不可盲发；带壳构建（正式 mac 线）
// 走真实现。

import (
	"fmt"
	"log"

	"jxassistant/macapp"
)

// axTrustedProbe 辅助功能授权探针（包级 var 为测试可注入；产品路径恒用
// macapp.AxTrusted）。
var axTrustedProbe = macapp.AxTrusted

// errDesktopAX 拒绝文案：口径与桌面壳 axGrantHint（browser_panel_darwin.go）
// 一致，落点换成桌面连接器。
var errDesktopAX = fmt.Errorf("需要辅助功能授权才能操作电脑（点击/输入/读窗口）：系统设置 → 隐私与安全性 → 辅助功能，勾选「坚祥数字助理」后重试。未授权时绝不合成键鼠事件——事件会落进当时的前台窗口，误伤正在使用的应用")

// desktopEventGuard 桌面连接器调用的前置守卫（唯一调用点在 CallToolByName
// 的 desktop 分支，先于连接器进程启动与工具执行）：授权放行；未授权拒绝
// 并记日志（「确实没发事件」的排查佐证——守卫返回后调用链直接终止）。
func desktopEventGuard() error {
	if axTrustedProbe() {
		return nil
	}
	log.Printf("[桌面守卫] 辅助功能未授权，已拒绝桌面连接器调用（不启动驱动、不合成任何键鼠事件）")
	return errDesktopAX
}
