//go:build darwin

package main

import "jxassistant/macapp"

// mainClientSize 桌面主窗口客户区尺寸（AppKit points）。主 WKWebView 就是
// 窗口 contentView（铺满客户区），因此「主视图尺寸 ÷ 前端上报的视口宽高」
// 就是 CSS px → 面板落位 points 的实测比例——供 handleBrowserPanelRect 做比
// 例校准（与 Windows 版同构：比例是量出来的，不赌「恰好 1:1」；100% 缩放
// 与未缩放的 WKWebView 页面恰好为 1）。桌面壳未运行/窗口未就绪时返回
// 0,0，调用方跳过校准。读的是主线程维护的缓存（macapp.MainWvSize），无
// 阻塞、无跨线程 AppKit 调用。
func mainClientSize() (int, int) {
	w, h := macapp.MainWvSize()
	return int(w), int(h)
}
