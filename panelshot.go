package main

// panel_screenshot 工具：对桌面版右侧栏截图（任何视图通用）。背景（用户
// 口径）：用户在右栏打开了什么不再注入对话——模型不该顺带知道；当用户主动
// 说「我在右侧栏打开了 XX」时，模型用本工具看画面。截的是屏幕像素（GDI
// BitBlt），因此右栏里无论是什么内容都支持——原生 WebView2 浏览器面板、
// 普通视图、以后新增的视图一概通用。

import (
	"encoding/json"
	"fmt"
	"net/http"
)

// panelViewReport 前端注入 JS 回传的右栏矩形（CSS px，相对主界面客户区）。
type panelViewReport struct {
	X, Y, W, H float64
	Dpr        float64
	IW, IH     float64 // 前端视口 CSS 尺寸（innerWidth/innerHeight）：mac 壳用它量页面缩放比例
	OK         bool // 右栏展开且有有效尺寸
}

// panelViewProbeJS 注入主界面的探针：读右栏（#rpanel）矩形并回传。右栏收起时
// rect 为零 → ok=false。两平台桌面壳共用同一段（回传通道 POST
// /api/shell/panel-view；Windows 用 dpr 换物理像素，mac 用 iw/ih 量缩放比例）。
const panelViewProbeJS = `(function(){` +
	`var p=document.getElementById('rpanel'),ok=false,x=0,y=0,w=0,h=0;` +
	`if(p&&!p.classList.contains('hidden')){var r=p.getBoundingClientRect();` +
	`x=r.x;y=r.y;w=r.width;h=r.height;ok=r.width>8&&r.height>8;}` +
	`fetch('/api/shell/panel-view',{method:'POST',headers:{'Content-Type':'application/json'},` +
	`body:JSON.stringify({x:x,y:y,w:w,h:h,dpr:window.devicePixelRatio||1,` +
	`iw:window.innerWidth||0,ih:window.innerHeight||0,ok:ok})` +
	`}).catch(function(){});})()`

// handleShellPanelView 收前端探针回传（只服务本机主界面注入的 JS；跨平台，
// 非 Windows 下通道不会被填充，工具侧自然报「仅桌面版支持」）。
func (a *App) handleShellPanelView(w http.ResponseWriter, r *http.Request) {
	var rep panelViewReport
	if err := json.NewDecoder(r.Body).Decode(&rep); err != nil {
		writeErr(w, http.StatusBadRequest, "参数解析失败: "+err.Error())
		return
	}
	if a.panelViewCh != nil {
		select {
		case a.panelViewCh <- rep:
		default: // 只留最新一份，旧等待者早已超时放行
		}
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func panelScreenshotTool() Tool {
	return Tool{
		Spec: toolSpec("panel_screenshot",
			"截取桌面版右侧栏的当前画面，以图片信封返回（用户可查看，支持视觉的模型能直接看到）。"+
				"适用于：用户说他在右侧栏打开了某个网页、让你看看内容/检查效果/确认显示是否正常时。"+
				"右栏无论是「浏览器」页面还是其他视图都能截到；右栏没开时会明确报错。仅桌面版支持。",
			objSchema(map[string]any{})),
		Run: func(t *toolContext, args json.RawMessage) (string, error) {
			buf, err := t.app.captureRightPanel()
			if err != nil {
				return "", err
			}
			att, err := t.app.storeAttachment(buf, sniffImageMediaType(buf))
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("%s\n右侧栏截图完成（%dx%d）", imageEnvelope(att, "panel-screenshot.png"), att.Width, att.Height), nil
		},
	}
}
