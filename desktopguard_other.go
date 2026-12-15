//go:build !darwin

package main

// 非 macOS 平台的占位实现：Windows 走 UIAutomation（COM，系统权限模型
// 不同，没有 AX 授权弹窗形态），恒放行；Linux/安卓不带桌面连接器。mac 的
// 真守卫在 desktopguard_darwin.go，签名一致、mcpservers.go 跨平台同码。

func desktopEventGuard() error { return nil }
