package main

// 浏览器操作工具：形态无关地驱动 browserTarget（browser_ops.go）——桌面形态
// 的内嵌目标是右栏原生 WebView2 面板（真浏览器，用户可直接旁观共操），网页
// 形态是后台无头实例，headed 弹独立窗口。点击/输入前先 BroadcastPointer 亮出
// AI 位置（原生面板在目标页面内注入标记元素）。
// 所有工具要求会话开启「操作浏览器」能力（perm.go requireCapability 能力门控，
// 权限芯片里的 browser 复选框），fail closed；未开启时模型可在被拦后同轮带
// request_capability=true + justification 重试申请开启（弹审批卡）。每个工具的
// 描述都带这句权限提醒、schema 都带这对升级参数（capRequestProps）——工具
// 定义是模型的第一手说明，权限前置到那里，别只靠运行时报错指路。
// browser_screenshot 的截图入库为附件：用户直接看，视觉模型可内联。

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// sessionBrowserKey 当前会话在浏览器记账（active/有头实例）里的键：会话 id；
// 无会话上下文的调用空串=共享实例。
func sessionBrowserKey(t *toolContext) string {
	if t.sess != nil {
		return t.sess.ID
	}
	return ""
}

// activeHost 取工具作用目标（本会话最近一次 browser_open 选定的实例，另一
// 形态关闭时自动回退到仍在运行的实例）；实例被用户关掉窗口或从未打开时
// 返回 nil，由这里的报错把「已被用户关闭」说清楚。
func activeHost(t *toolContext) (browserTarget, error) {
	h := t.app.activeBrowser(sessionBrowserKey(t))
	if h == nil {
		if t.app.browserUserClosed(sessionBrowserKey(t)) {
			return nil, fmt.Errorf("浏览器页面已被用户在右栏关闭（用户主动关闭，非崩溃）：如需继续浏览请重新 browser_open（各实例保留的地址与登录态仍在）")
		}
		return nil, fmt.Errorf("浏览器未在运行（可能已被用户关闭窗口，或尚未打开）：请调用 browser_open（重新）打开")
	}
	return h, nil
}

// capNoteBrowser 是 browser_* 工具描述统一携带的权限提醒句。
const capNoteBrowser = "需会话开启「操作浏览器」能力：未开启时本工具会被拦下，可在被拦后同轮带 request_capability=true 与一句 justification 重试向用户申请开启（弹审批卡）；不要改用命令行拉浏览器（沙箱内必败）。"

func browserOpenTool() Tool {
	return Tool{
		Spec: toolSpec("browser_open",
			"打开或导航到指定网页或本地文件（各实例各自保留地址与登录态，重开会回到之前的页面）。url 接受浏览器支持的任意地址：http/https 网址、file:/// 本地文件路径，以及 edge://、about: 等内部页（部分内部页浏览器本身不允许嵌入打开，会自然报导航失败）。mode 选打开方式："+
			"headless（默认）在内嵌浏览器打开——桌面版显示在右栏「浏览器」面板（原生 Edge 网页，用户可旁观并随时直接操作），网页版在后台运行；两种形态都是每个会话一个独立实例（页面与登录态互不串台，用户切到别的对话时面板跟着切走，切回来即恢复）；"+
			"headed 弹一个独立的浏览器窗口，用户在真实窗口里查看和操作，适合演示给用户、需要用户配合填写的场景（各会话独立窗口与登录态、互不干扰；窗口被手动关闭后再次 open 会自动重开新窗口）。"+
			"grants 可选：给该会话的浏览器实例预授权站点权限，每项「权限名@origin」（如 automatic_downloads@https://mail.qq.com——预授权 QQ 邮箱自动下载多个文件，不再弹「网页想要下载多个文件」确认；权限名是 Chromium content settings 类型名，与浏览器设置页一一对应，常用还有 notifications、geolocation、microphone、camera；origin 可写宽如 https://[*.]qq.com）。"+
			"预授权只对列出的站点生效、其余站点保持默认询问，写入实例 profile 需重启生效（工具自动处理：在跑的实例会自动重开，登录态保留）。"+
			"之后的其他 browser_* 工具作用于最近一次 browser_open 选定的实例。返回页面标题与最终地址。"+capNoteBrowser,
			objSchema(withCapRequest(map[string]any{
				"url":    strProp("要打开的地址：http/https 网址、file:/// 本地路径或浏览器内部页（edge:// 等）"),
				"mode":   strProp("headless（默认，内嵌形态）或 headed（独立窗口）"),
				"grants": map[string]any{"type": "array", "items": strProp("预授权项：权限名@origin，如 automatic_downloads@https://mail.qq.com"), "description": "可选：给该会话浏览器实例预授权的站点权限（默认不授任何权）"},
			}), "url")),
		Run: func(t *toolContext, args json.RawMessage) (string, error) {
			if err := requireCapability(t, capBrowser, "操作浏览器", args); err != nil {
				return "", err
			}
			var p struct {
				URL    string   `json:"url"`
				Mode   string   `json:"mode"`
				Grants []string `json:"grants"`
			}
			if err := json.Unmarshal(args, &p); err != nil {
				return "", err
			}
			h := t.app.browserFor(sessionBrowserKey(t), p.Mode, actorAI)
			if len(p.Grants) > 0 {
				if g, ok := h.(interface{ ApplyGrants([]string) error }); ok {
					if err := g.ApplyGrants(p.Grants); err != nil {
						return "", fmt.Errorf("预授权写入失败: %w", err)
					}
				}
				// 未实现 ApplyGrants 的形态静默跳过（桌面面板与 chromedp 宿主
				// 均已实现：Windows 写 profile Preferences，mac 面板挂
				// WKUIDelegate 热生效）
			}
			url, title, err := h.Navigate(p.URL)
			if err != nil {
				return "", err
			}
			where := h.Where()
			if bh, ok := h.(*BrowserHost); ok {
				if note := bh.ReopenNote(); note != "" {
					where += "；" + note
				}
			}
			if len(p.Grants) > 0 {
				where += "；已预授权 " + strconv.Itoa(len(p.Grants)) + " 项站点权限"
			}
			return fmt.Sprintf("已打开：%s（标题：%s；%s）", url, title, where), nil
		},
	}
}

func browserContentTool() Tool {
	return Tool{
		Spec: toolSpec("browser_content",
			"读取当前网页的地址、标题与可见正文文本（截断到 2 万字符）。读不到正文时可用 browser_evaluate 自行提取。"+capNoteBrowser,
			objSchema(withCapRequest(map[string]any{})),
		),
		Run: func(t *toolContext, args json.RawMessage) (string, error) {
			if err := requireCapability(t, capBrowser, "操作浏览器", args); err != nil {
				return "", err
			}
			h, err := activeHost(t)
			if err != nil {
				return "", err
			}
			url, title, body, err := h.Content()
			if err != nil {
				return "", err
			}
			if len([]rune(body)) > 20000 {
				body = string([]rune(body)[:20000]) + "\n…（正文过长已截断，可用 browser_evaluate 分段提取）"
			}
			return fmt.Sprintf("地址：%s\n标题：%s\n\n%s", url, title, body), nil
		},
	}
}

func browserClickTool() Tool {
	return Tool{
		Spec: toolSpec("browser_click",
			"点击当前网页里的元素或坐标，点击后稍等页面反应。两种点法二选一："+
				"① selector=CSS 选择器（点第一个匹配项）：默认在页面内用 JS 派发完整事件序列（pointerdown/mousedown/mouseup/click，链接导航与 React/Vue 监听都覆盖，无需任何系统授权），返回会如实说明本次路径与页面是否有可观察变化（地址/标题/DOM 变化证据）；"+
				"② x + y＝视口 CSS 坐标点击（页面内容左上角为原点，走 CDP 真实鼠标事件 Input.dispatchMouseEvent），clicks=1 单击（默认）/2 双击。"+
				"——**canvas 渲染的页面（腾讯文档/金山文档智能表格等）DOM 里没有单元格元素，querySelector 找不到，必须走坐标**：标准流程＝browser_screenshot 截图看图（按返回里的「视口 CSS 宽高 / 图片宽高」把图上的像素换算成 CSS 坐标）→ browser_click({x, y, clicks: 2}) 按坐标双击进入单元格编辑态（多数 canvas 表格双击后会浮出 DOM 的 input/textarea 或可编辑层）→ browser_type({text: \"...\"})（省略 selector＝输入到当前聚焦的编辑框）→ 需要时用 browser_evaluate 发 Enter 键或点击别处提交。可先用 browser_evaluate 查 document.activeElement 或 document.querySelectorAll('input,textarea,[contenteditable]') 确认编辑态浮层。"+
				"trusted=true（默认 false）时改走系统级合成键鼠（isTrusted=true，站点视为真人操作——登录表单提交等校验 isTrusted 的场景用）：仅 mac 右栏面板支持且需要辅助功能授权，未授权时返回可读说明（JS 路径仍可用）而不报错；CDP 形态（Windows 面板/无头实例）本就是浏览器内部官方通道，无此区分。"+
				"upload_files 可选：点的是文件输入框（<input type=file> 或触发它的按钮/label）时，把给定的本地文件直接交给页面，**不弹系统文件面板**——上传要用的就是这条路（多文件按数组顺序，页面只收单文件时取第一个）。路径必须是工作区内的文件，或用户在本会话里明确给出过的路径（上传＝把文件内容交给网页，越界一律拒绝并说明怎么才放行）；传空数组＝明确取消（页面收到空清单，等同用户点「取消」）。面板形态（WKWebView）与后台无头/独立窗口形态（CDP）都支持。"+
				"上传是页面自己的 XHR/fetch 在发字节：用 upload_wait_sec 决定本次同步等多久，返回里带结果与耗时；上传中随时可用 browser_evaluate 读 window.__jxUpload（received/total/stage）看真实百分比，顶部传输进度条（dir=up）同步走动，传完自动收。"+capNoteBrowser,
			objSchema(withCapRequest(map[string]any{
				"selector": strProp("CSS 选择器（与 x/y 二选一）；用坐标点击时不需要"),
				"x":        map[string]any{"type": "number", "description": "视口 CSS 坐标 x（页面内容左上角为原点；与 y 一起给＝按坐标点击，适合 canvas 表格；0 有效）"},
				"y":        map[string]any{"type": "number", "description": "视口 CSS 坐标 y（与 x 同时给；按坐标点击）"},
				"clicks":   intProp("坐标点击的连击数：1=单击（默认）、2=双击（canvas 单元格进入编辑态用 2）"),
				"trusted":  boolProp("true 时走系统级 trusted 合成事件（isTrusted=true，需辅助功能授权，仅 mac 右栏面板）；默认 false 走页面内 JS 派发，无需授权"),
				"upload_files": map[string]any{
					"type":        "array",
					"items":       strProp("本地文件的绝对路径（相对路径按会话工作区解析）"),
					"description": "可选：点击文件输入框时要交给页面的本地文件清单（不弹系统面板）；空数组＝明确取消。工作区外的路径需用户在本会话明确给出",
				},
				"upload_wait_sec": map[string]any{
					"type":        "integer",
					"description": "可选：交文件后同步等上传收口多少秒（默认 60，0=立即返回）。大文件传得久就先给 0 或小值，再按需 browser_evaluate 读 window.__jxUpload 看进度；等不到收口时进度条与观测会在后台继续",
				},
			})),
		),
		Run: func(t *toolContext, args json.RawMessage) (string, error) {
			if err := requireCapability(t, capBrowser, "操作浏览器", args); err != nil {
				return "", err
			}
			var p struct {
				Selector string   `json:"selector"`
				X        *float64 `json:"x"`
				Y        *float64 `json:"y"`
				Clicks   int      `json:"clicks"`
				Trusted  bool     `json:"trusted"`
				// 指针是为了区分「没传」与「传了空数组」：前者是普通点击（用户在
				// 右栏手动选文件的能力照旧），后者是明确的「本次不给文件」。
				UploadFiles *[]string `json:"upload_files"`
				// 上传收口等待预算（秒）：指针区分「没传」（默认 60）与显式 0。
				UploadWaitSec *int `json:"upload_wait_sec"`
			}
			if err := json.Unmarshal(args, &p); err != nil {
				return "", err
			}
			h, err := activeHost(t)
			if err != nil {
				return "", err
			}
			// 坐标点击（canvas 表格）：x/y 同时给即走真实鼠标事件
			if p.X != nil || p.Y != nil {
				if p.X == nil || p.Y == nil {
					return "", fmt.Errorf("坐标点击需要同时给 x 与 y（视口 CSS 像素，左上角为原点）")
				}
				if p.UploadFiles != nil {
					return "", fmt.Errorf("坐标点击不支持 upload_files（文件上传请用 selector 指向 <input type=file> 或其触发按钮）")
				}
				count := p.Clicks
				if count <= 0 {
					count = 1
				}
				if count > 3 {
					count = 3
				}
				if err := h.ClickAt(*p.X, *p.Y, count); err != nil {
					return "", err
				}
				act := "单击"
				switch count {
				case 2:
					act = "双击"
				case 3:
					act = "三连击"
				}
				return fmt.Sprintf("已在坐标 (%.0f, %.0f) %s（视口 CSS 像素，CDP/浏览器真实鼠标事件）——canvas 单元格进入编辑态后可 browser_type({\"text\": \"...\"})（省略 selector 输入到当前聚焦元素），或 browser_evaluate 检查 document.activeElement", *p.X, *p.Y, act), nil
			}
			if strings.TrimSpace(p.Selector) == "" {
				return "", fmt.Errorf("请给 selector（按元素点击）或 x + y（按坐标点击，canvas 表格用）之一")
			}
			if p.UploadFiles != nil {
				files, err := validateUploadFiles(t, *p.UploadFiles)
				if err != nil {
					return "", err
				}
				up, ok := h.(panelUploader)
				if !ok {
					return "", fmt.Errorf("当前浏览器形态不支持程序化文件上传（%s）：面板形态与 CDP 形态都已接入，若见到本条说明该实例是被裁剪的实现——可先用 browser_click 点该元素让用户手动选文件", h.Where())
				}
				wait := 60 * time.Second // 默认等 1 分钟：常规包（十几 MB）足够传完并带回结果
				if p.UploadWaitSec != nil {
					wait = time.Duration(clampInt(*p.UploadWaitSec, 0, 600)) * time.Second
				}
				return up.ClickUpload(p.Selector, p.Trusted, files, wait)
			}
			// mac 原生面板：panelInputRouter（JS 优先，trusted 兜底），返回值
			// 自带「走哪条路、页面有无变化」的说明。
			if r, ok := h.(panelInputRouter); ok {
				return r.ClickJS(p.Selector, p.Trusted)
			}
			// 其余形态（chromedp 宿主 / Windows WebView2 面板）：CDP 输入事件
			// 本就是浏览器内部官方派发，天然可信，无 JS/系统级之分。
			h.BroadcastPointer(p.Selector) // 先亮出 AI 位置，人看得见要点的元素
			if err := h.Click(p.Selector); err != nil {
				return "", err
			}
			if p.Trusted {
				return "已点击 " + p.Selector + "（CDP 输入通道：浏览器内部官方派发，无 trusted 区分）", nil
			}
			return "已点击 " + p.Selector, nil
		},
	}
}

func browserTypeTool() Tool {
	return Tool{
		Spec: toolSpec("browser_type",
			"向输入框输入文本（支持中文，整段注入），clear=true 时先清空已有内容（默认清空）。两种定位方式："+
				"① selector=输入框的 CSS 选择器（如 input[name='q']）——默认走页面内 JS：用原生 value setter 设值并派发 input/change 事件（React/Vue 受控组件兼容），contenteditable 富文本用 insertText；返回带输入框当前值的读回证据。"+
				"② **省略 selector＝输入到当前聚焦元素**（配合 browser_click 坐标双击 canvas 表格单元格后浮出的编辑框：先 browser_click({x,y,clicks:2})，再 browser_type({text: \"...\"})，不必去找选择器；若当前没有聚焦的可输入元素会报错并提示先双击或用 selector）。"+
				"trusted=true（默认 false）时改走系统级合成输入（真实点击聚焦 + 系统输入法提交，isTrusted=true）：仅 mac 右栏面板支持且需要辅助功能授权，未授权时返回可读说明（JS 路径仍可用）而不报错；CDP 形态本就是浏览器内部官方通道，无此区分。"+capNoteBrowser,
			objSchema(withCapRequest(map[string]any{
				"selector": strProp("输入框的 CSS 选择器，如 input[name='q']；省略＝输入到当前聚焦元素（canvas 表格坐标双击后用）"),
				"text":     strProp("要输入的文本"),
				"clear":    boolProp("是否先清空，默认 true"),
				"trusted":  boolProp("true 时走系统级 trusted 合成输入（需辅助功能授权，仅 mac 右栏面板）；默认 false 走页面内 JS，无需授权"),
			}), "text"),
		),
		Run: func(t *toolContext, args json.RawMessage) (string, error) {
			if err := requireCapability(t, capBrowser, "操作浏览器", args); err != nil {
				return "", err
			}
			var p struct {
				Selector string `json:"selector"`
				Text     string `json:"text"`
				Clear    *bool  `json:"clear"`
				Trusted  bool   `json:"trusted"`
			}
			if err := json.Unmarshal(args, &p); err != nil {
				return "", err
			}
			clear := p.Clear == nil || *p.Clear
			h, err := activeHost(t)
			if err != nil {
				return "", err
			}
			if strings.TrimSpace(p.Selector) == "" {
				return h.TypeFocused(p.Text, clear)
			}
			// mac 原生面板：panelInputRouter（JS 优先，trusted 兜底）。
			if r, ok := h.(panelInputRouter); ok {
				return r.TypeJS(p.Selector, p.Text, clear, p.Trusted)
			}
			h.BroadcastPointer(p.Selector)
			if err := h.TypeInto(p.Selector, p.Text, clear); err != nil {
				return "", err
			}
			if p.Trusted {
				return fmt.Sprintf("已向 %s 输入 %d 个字符（CDP 输入通道：浏览器内部官方派发，无 trusted 区分）", p.Selector, len([]rune(p.Text))), nil
			}
			return fmt.Sprintf("已向 %s 输入 %d 个字符", p.Selector, len([]rune(p.Text))), nil
		},
	}
}

func browserScrollTool() Tool {
	return Tool{
		Spec: toolSpec("browser_scroll",
			"滚动当前网页。direction=down/up，amount 为滚动幅度（1≈100 像素，默认 5）。滚动走页面内 JS（window.scrollBy），无需任何系统授权；返回带 window.scrollY 前后对比作为证据。"+capNoteBrowser,
			objSchema(withCapRequest(map[string]any{
				"direction": strProp("down 或 up，默认 down"),
				"amount":    intProp("滚动幅度，1≈100 像素，默认 5"),
			})),
		),
		Run: func(t *toolContext, args json.RawMessage) (string, error) {
			if err := requireCapability(t, capBrowser, "操作浏览器", args); err != nil {
				return "", err
			}
			var p struct {
				Direction string `json:"direction"`
				Amount    int    `json:"amount"`
			}
			if err := json.Unmarshal(args, &p); err != nil {
				return "", err
			}
			if p.Amount <= 0 {
				p.Amount = 5
			}
			h, err := activeHost(t)
			if err != nil {
				return "", err
			}
			// mac 原生面板：panelInputRouter（纯 JS 滚动，返回 scrollY 前后值）。
			if r, ok := h.(panelInputRouter); ok {
				return r.ScrollJS(p.Direction, p.Amount)
			}
			if err := h.Scroll(p.Direction, p.Amount); err != nil {
				return "", err
			}
			dir := "向下"
			if strings.EqualFold(strings.TrimSpace(p.Direction), "up") {
				dir = "向上"
			}
			return fmt.Sprintf("已%s滚动 %d 格", dir, p.Amount), nil
		},
	}
}

func browserViewportTool() Tool {
	return Tool{
		Spec: toolSpec("browser_viewport",
			"设置内嵌浏览器的视口（CSS 像素，宽 320–3840、高 320–2160），用于响应式测试（如手机宽度 393×852）。reset=true 恢复默认 1280×900。"+
				"桌面右栏面板=网页实际显示区域：宽度会请求面板调整（高度跟随右栏，无法独立设定）；网页版后台实例则完整生效。"+capNoteBrowser,
			objSchema(withCapRequest(map[string]any{
				"width":  intProp("视口宽（CSS px）"),
				"height": intProp("视口高（CSS px）"),
				"reset":  boolProp("恢复默认视口"),
			})),
		),
		Run: func(t *toolContext, args json.RawMessage) (string, error) {
			if err := requireCapability(t, capBrowser, "操作浏览器", args); err != nil {
				return "", err
			}
			var p struct {
				Width  int  `json:"width"`
				Height int  `json:"height"`
				Reset  bool `json:"reset"`
			}
			if err := json.Unmarshal(args, &p); err != nil {
				return "", err
			}
			if p.Reset {
				p.Width, p.Height = 0, 0
			}
			h, err := activeHost(t)
			if err != nil {
				return "", err
			}
			if err := h.SetViewport(p.Width, p.Height); err != nil {
				return "", err
			}
			st := h.State()
			return fmt.Sprintf("视口已设为 %dx%d", st.VW, st.VH), nil
		},
	}
}

func browserEvaluateTool() Tool {
	return Tool{
		Spec: toolSpec("browser_evaluate",
			"在当前网页执行 JavaScript 并返回结果（JSON 序列化）。用于提取浏览器组件覆盖不到的数据，如 document.querySelector(...).href、JSON.stringify(window.__data)。"+capNoteBrowser,
			objSchema(withCapRequest(map[string]any{"js": strProp("要执行的 JavaScript 表达式或语句")}), "js"),
		),
		Run: func(t *toolContext, args json.RawMessage) (string, error) {
			if err := requireCapability(t, capBrowser, "操作浏览器", args); err != nil {
				return "", err
			}
			var p struct {
				JS string `json:"js"`
			}
			if err := json.Unmarshal(args, &p); err != nil {
				return "", err
			}
			h, err := activeHost(t)
			if err != nil {
				return "", err
			}
			res, err := h.Evaluate(p.JS)
			if err != nil {
				return "", err
			}
			out, err := json.Marshal(res)
			if err != nil {
				return fmt.Sprintf("%v", res), nil
			}
			s := string(out)
			if len(s) > 20000 {
				s = s[:20000] + "…"
			}
			return s, nil
		},
	}
}

func browserScreenshotTool() Tool {
	return Tool{
		Spec: toolSpec("browser_screenshot",
			"截取当前网页可见区域，以图片信封返回：用户可在界面查看，支持视觉的模型能直接看到截图。"+
				"返回里给出「视口 CSS 宽高 / 图片宽高」——用图片上的像素坐标做 browser_click({x,y}) 坐标点击时，要换算成视口 CSS 像素（图坐标 × 视口宽/图片宽，高同理）。"+
				"full_page=true 时截整页（先量文档的 scrollWidth/scrollHeight 再整幅出图，不受视口限制）：仅 mac 右栏面板支持，页面过长（超出单张位图上限）会如实报错并建议分屏截。"+capNoteBrowser,
			objSchema(withCapRequest(map[string]any{
				"full_page": boolProp("true 时截整页（默认只截可视区；仅 mac 右栏面板支持）"),
			})),
		),
		Run: func(t *toolContext, args json.RawMessage) (string, error) {
			if err := requireCapability(t, capBrowser, "操作浏览器", args); err != nil {
				return "", err
			}
			var p struct {
				FullPage bool `json:"full_page"`
			}
			if err := json.Unmarshal(args, &p); err != nil {
				return "", err
			}
			h, err := activeHost(t)
			if err != nil {
				return "", err
			}
			var buf []byte
			if p.FullPage {
				fp, ok := h.(panelFullPageShotter)
				if !ok {
					return "", fmt.Errorf("整页截图只在 mac 右栏面板可用；当前形态可以 browser_scroll + browser_screenshot 分屏截")
				}
				buf, err = fp.ScreenshotFullPage()
			} else {
				buf, err = h.Screenshot()
			}
			if err != nil {
				return "", err
			}
			att, err := t.app.storeAttachment(buf, sniffImageMediaType(buf))
			if err != nil {
				return "", err
			}
			st := h.State()
			kind := "截图"
			if p.FullPage {
				kind = "整页截图"
			}
			coordNote := fmt.Sprintf("视口 CSS %dx%d；图片 %dx%d", st.VW, st.VH, att.Width, att.Height)
			if st.VW > 0 && st.VW != att.Width {
				coordNote += fmt.Sprintf("（图片与视口不等大：坐标点击的 x/y 用 CSS 像素 = 图片像素 × %d/%d）", st.VW, att.Width)
			}
			return fmt.Sprintf("%s\n%s完成：%s（标题：%s，%dx%d；%s）",
				imageEnvelope(att, "browser-screenshot.png"), kind, st.URL, st.Title, att.Width, att.Height, coordNote), nil
		},
	}
}

func browserCloseTool() Tool {
	return Tool{
		Spec: toolSpec("browser_close",
			"关闭当前浏览器实例（工具正在作用的那个）。若另一形态的实例仍在运行，后续工具自动作用于它；都没了，下次 browser_open 重新启动。"+capNoteBrowser,
			objSchema(withCapRequest(map[string]any{}))),
		Run: func(t *toolContext, args json.RawMessage) (string, error) {
			if err := requireCapability(t, capBrowser, "操作浏览器", args); err != nil {
				return "", err
			}
			// 与右栏 ✕ 同一个收口（closeSessionBrowser）：标记、注记、面板可见性
			// 清理、browser_nav 复位、另一形态回退都在那里；本工具只多一件——把
			// 结果说给模型听。
			res := t.app.closeSessionBrowser(sessionBrowserKey(t), actorAI)
			if !res.Closed {
				return "浏览器未在运行", nil
			}
			if res.Fallback != nil {
				return "已关闭当前浏览器实例；另一实例仍在运行，后续工具作用于它", nil
			}
			return "浏览器已关闭", nil
		},
	}
}

func browserTools() []Tool {
	return []Tool{
		browserOpenTool(), browserContentTool(), browserClickTool(),
		browserTypeTool(), browserScrollTool(), browserViewportTool(),
		browserEvaluateTool(), browserScreenshotTool(), browserCloseTool(),
	}
}
