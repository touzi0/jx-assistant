//go:build darwin

package main

// mac 系统权限探测（/api/status 暴露 + 设置页「系统权限」区块）：
//   - 辅助功能（Accessibility）：AXIsProcessTrusted——系统级合成键鼠
//     （trusted 路径）的硬前置（browser_panel_darwin.go 的 trusted 分支，
//     未授权 fail closed 绝不盲发；页面内 JS 派发的默认路径不依赖它）；
//   - 屏幕录制（Screen Capture）：CGPreflightScreenCaptureAccess——截屏的
//     硬前置；
//   - 文件夹权限（TCC）刻意**不探测**：一探测就会弹授权窗，正是要避免的
//     打扰——读侧靠 tccguard_darwin.go 的超时守卫兜底（公告见环境快照的
//     「系统权限（mac）」段）。
// 两条探测都是纯查询（不触发弹窗）、开销可忽略：/api/status 每次请求现查，
// tccutil reset 之后状态即时反映，无需缓存失效逻辑。启动时不主动弹窗、
// 不常驻轮询——展示只在设置页打开时发生（产品语义：不打断）。

import (
	"encoding/json"
	"net/http"
	"os/exec"

	"jxassistant/macapp"
)

// sysPermStatus 系统（TCC）授权状态：/api/status 的 sysperms 字段。
// 无壳构建（macapp.PermProbeSupported=false）返回 supported:false——前端
// 按「未知」渲染，不误报未授权；screenCapture 查询不了时为 null（JSON）。
// 引导扩展（permguide_darwin.go）：folders（文件夹零打扰快照，无壳构建
// 纯 Go 同样可用）与 dismissed（用户跳过时的缺失集合）一并在此下发——
// 前端每次现拉现判，不做前端缓存。引导一律发生在启动之后（安装脚本零
// 权限动作，2026-12-13 开发者口径）。
// microphone（2026-12-15 随 mac 操作录制器接入）：true 已授权 / false 受限
// 或已拒绝（AVCaptureDevice authorizationStatus）/ null 还没问过（未确认
// ——「立即申请」触发系统弹窗，首次起录时也会触发）。
func sysPermStatus() map[string]any {
	m := map[string]any{
		"platform":      "darwin",
		"supported":     macapp.PermProbeSupported,
		"accessibility": macapp.AxTrusted(),
		"folders":       folderPermStatus(),
		"dismissed":     permGuideDismissedMissing(),
	}
	switch macapp.RecMicStatus() {
	case 3: // authorized
		m["microphone"] = true
	case 1, 2: // restricted / denied
		m["microphone"] = false
	default: // 0 = notDetermined（还没问过）→ null
		m["microphone"] = nil
	}
	if !macapp.PermProbeSupported {
		// 无壳构建：AX/屏幕录制查不了（保持 supported:false 的既有语义），
		// 文件夹引导纯 Go 照常工作
		return m
	}
	capture, known := macapp.ScreenCapturePreflight()
	if known {
		m["screenCapture"] = capture
	} else {
		m["screenCapture"] = nil
	}
	return m
}

// handleSysPermOpen 设置页「系统权限」的一键跳转：打开系统设置里对应的
// 隐私面板（x-apple.systempreferences: 深链，只导航、不代改任何授权——
// 授权动作永远由用户在系统面板里亲手完成）。只在 darwin 注册路由（见
// server.go），动作无数据副作用，全电脑只读档也可用。
func (a *App) handleSysPermOpen(w http.ResponseWriter, r *http.Request) {
	var p struct {
		Target string `json:"target"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		writeErr(w, 400, "参数解析失败: "+err.Error())
		return
	}
	url := ""
	switch p.Target {
	case "accessibility":
		url = "x-apple.systempreferences:com.apple.preference.security?Privacy_Accessibility"
	case "screencapture":
		url = "x-apple.systempreferences:com.apple.preference.security?Privacy_ScreenCapture"
	case "microphone":
		url = "x-apple.systempreferences:com.apple.preference.security?Privacy_Microphone"
	default:
		writeErr(w, 400, "target 只接受 accessibility / screencapture / microphone")
		return
	}
	if err := exec.Command("open", url).Start(); err != nil {
		writeErr(w, 500, "打开系统设置失败: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
