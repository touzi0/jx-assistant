//go:build !darwin

package main

import "net/http"

// 非 darwin 平台没有这套系统授权探测（辅助功能/屏幕录制是 macOS 的 TCC
// 概念）：/api/status 的 sysperms 字段输出 null（前端按「无此区块」处理），
// 一键跳转路由也不注册（server.go 的 isDarwinRuntime 条件）。这里的 handler
// 桩只为满足 server.go 常量条件分支里的符号检查（Go 对恒假分支的代码仍
// 做类型检查），运行时永远到不了。
func sysPermStatus() map[string]any { return nil }

func permGuideInit(dataDir string) {}

func (a *App) handleSysPermOpen(w http.ResponseWriter, r *http.Request) {
	writeErr(w, http.StatusBadRequest, "系统权限面板跳转仅 macOS 提供")
}

func (a *App) handleSysPermRequest(w http.ResponseWriter, r *http.Request) {
	writeErr(w, http.StatusBadRequest, "系统权限申请仅 macOS 提供")
}

func (a *App) handleSysPermGuide(w http.ResponseWriter, r *http.Request) {
	writeErr(w, http.StatusBadRequest, "权限引导标记仅 macOS 提供")
}
