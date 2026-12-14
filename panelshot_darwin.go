//go:build darwin

package main

// 右侧栏截图的 mac 实现：与 Windows 版同一探针协议（shellEval 注入
// panelViewProbeJS 读 #rpanel 的 CSS px 矩形 → POST /api/shell/panel-view →
// panelViewCh），截屏换 mac 等价物——整窗 CGWindowListCreateImage（dlsym
// 运行时符号，SDK 已 obsoleted 不能直接调；截自己进程窗口不需要屏幕录制
// 权限，探针3 实测 80ms 出图），再裁出右栏矩形。截屏幕像素级窗口画面的好处
// 同 Windows：右栏里无论是原生 WKWebView 面板还是任何 HTML 视图都一样成立。
// 坐标换算与 Windows 的差异：CSS px 与 AppKit points 同尺度（不乘 dpr），
// 页面缩放用「主 wv bounds ÷ 探针回传的视口 CSS 尺寸」的实测比例校准
// （与 handleBrowserPanelRect 同构）；换算与截屏一次在主线程完成
// （macapp.PanelCaptureRect）。

import (
	"fmt"
	"time"

	"jxassistant/macapp"
)

// captureRightPanel 截右侧栏当前画面（PNG 字节）。
func (a *App) captureRightPanel() ([]byte, error) {
	if a.shellEval == nil || a.shellWnd == 0 {
		return nil, fmt.Errorf("右侧栏截图仅桌面版支持；网页/手机端没有右侧栏")
	}
	// 丢弃陈旧回传，注入探针，等前端 POST 回来（与 Windows 版同款时序）
	select {
	case <-a.panelViewCh:
	default:
	}
	a.shellEval(panelViewProbeJS)
	var rep panelViewReport
	select {
	case rep = <-a.panelViewCh:
	case <-time.After(2500 * time.Millisecond):
		return nil, fmt.Errorf("读取右侧栏状态超时（界面可能正忙，稍后再试）")
	}
	if !rep.OK {
		return nil, fmt.Errorf("右侧栏当前没有打开内容（处于收起状态）")
	}
	if rep.W < 8 || rep.H < 8 {
		return nil, fmt.Errorf("右侧栏矩形异常（%.0fx%.0f）", rep.W, rep.H)
	}
	ch, forget := macapp.PanelCaptureRect(rep.X, rep.Y, rep.W, rep.H, rep.IW, rep.IH)
	defer forget()
	select {
	case r := <-ch:
		if r.Err {
			return nil, fmt.Errorf("右侧栏截图失败: %s", r.Value)
		}
		if len(r.Data) == 0 {
			return nil, fmt.Errorf("截图数据无效")
		}
		return r.Data, nil
	case <-time.After(8 * time.Second):
		return nil, fmt.Errorf("右侧栏截图超时")
	}
}
