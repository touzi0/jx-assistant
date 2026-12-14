//go:build !windows

package main

// keyheld_windows 的非 Windows 桩（平台适配纪律：_other.go 可编译、不支持
// 的能力返回明确行为而不是静默崩）。键鼠注入兜底与低级钩子只对 Windows 成立：
// 账本恒空（/api/keyboard/held 永远返回空 keys）、一键释放无动作。账本纯逻辑
// 与 API handler 在跨平台的 keyheld.go。

func ensureHeldHooks()      {}
func uninstallHeldHooks()   {}
func releaseHeldAIKeys() []string { return nil }
