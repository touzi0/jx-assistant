//go:build !windows

package main

// keyrelease_windows.go 在非 Windows 平台的兜底桩（平台适配纪律：
// _other.go 必须可编译、不支持的能力返回明确行为而不是静默崩）。桌面键鼠
// 兜底只对 Windows 成立，其他平台全部空实现，调用点保持同一套代码。
// noteDesktopUse / desktopCalls 在全平台的 keyrelease.go 里，无需桩。

func releaseStuckKeys(reason string)      {}
func releaseStuckKeysForce(reason string) {}
func releaseStuckKeysAll(reason string)   {}

func (a *App) startStuckKeyWatchdog() {}
