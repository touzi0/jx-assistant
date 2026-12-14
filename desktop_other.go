//go:build !windows && !darwin

package main

import "fmt"

// 非 Windows/mac 平台暂无桌面壳：网页形态（默认浏览器）不受影响。
// （mac 的实现在 desktop_darwin.go。）
func runDesktop(app *App, url string) error {
	return fmt.Errorf("桌面壳仅支持 Windows（本平台请用浏览器模式）")
}

func desktopWorkspaceDefault(cfg *Config) (string, bool) { return "", false }

// 渲染模式（设置页「界面渲染」）在非 Windows 平台没有桌面壳，恒为不可用。
func (a *App) displayMode() map[string]any {
	return map[string]any{"desktop": false, "software": false}
}

func (a *App) setDisplayMode(software bool) error {
	return fmt.Errorf("仅 Windows 桌面版支持渲染模式切换")
}

// 在新窗口打开（独立窗口）依赖 WebView2 桌面壳：非 Windows 平台恒不可用。
func (a *App) openPopoutWindow(sid string, x, y int, dpr float64) error {
	return fmt.Errorf("仅 Windows 桌面版支持在新窗口打开")
}

func guiLogRedirect() {}

func attachParentConsole() {}
