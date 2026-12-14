//go:build !windows && !darwin

package main

// 非 Windows/mac 桌面形态桩：桌面壳本身只在 Windows 与 mac 提供
// （desktop_other.go / desktop_darwin.go），原生浏览器面板随之恒为 nil
// （embeddedTarget 回退到无头 chromedp 宿主）。

func newBrowserPanel(app *App, dispatch func(f func()), mainWnd uintptr, sid string) browserTarget {
	return nil
}
