package main

import (
	"strings"
	"time"
)

// browserTarget 统一 browser_* 工具与右栏面板端点的操作面，形态对工具层透明：
//   * chromedp 宿主（browser_host.go）：有头独立窗口（旧版行为），以及网页
//     模式下充当内嵌形态的无头实例（无面板镜像，仅供 AI 工具使用）；
//   * 桌面右栏原生 WebView2 面板（browser_panel_windows.go）：真浏览器嵌入
//     桌面壳窗口，AI 经控件官方 CDP 通道驱动同一控件，人机共操。
// App.browserFor/activeBrowser 按形态取目标并记账（browserActive），
// 其余 browser_* 工具一律作用于最近一次选定的实例。

type browserTarget interface {
	// Navigate 打开地址（http/https 与本地文件 file:///），返回落定后的地址
	// 与标题。file:// 本地 html 是交付预览的主要形态，工具与用户点击同口径。
	Navigate(raw string) (string, string, error)
	// NavAction 后退/前进/刷新（面板地址栏与工具共用）。
	NavAction(action string) error
	// Content 读当前页地址、标题与可见正文（innerText）。
	Content() (url, title, body string, err error)
	// Click 点击匹配 CSS 选择器的第一个元素（先广播 AI 指针标记）。
	Click(selector string) error
	// TypeInto 向匹配选择器的输入框整段注入文本（中文正确路径），clear 先清空。
	TypeInto(selector, text string, clear bool) error
	// TypeFocused 向当前聚焦元素输入文本（canvas 表格坐标双击后浮出的编辑框
	// 常自动获得焦点；browser_type 省略 selector 时走这条路）。clear 先清空。
	// 返回给模型看的说明（含聚焦元素描述与值读回证据）。
	TypeFocused(text string, clear bool) (string, error)
	// ClickAt 按视口 CSS 坐标（页面内容左上角为原点）发送真实鼠标点击：
	// count=1 单击、2 双击。canvas 渲染的页面（在线智能表格等）DOM 里定位不到
	// 单元格，只能走坐标（CDP Input.dispatchMouseEvent / 面板等价通道）。
	ClickAt(x, y float64, count int) error
	// Scroll 滚动页面（direction=down/up，amount 1≈100px）。
	Scroll(direction string, amount int) error
	// SetViewport 设定视口（宽 320–3840、高 320–2160；0 值恢复默认）。
	SetViewport(w, h int) error
	// Evaluate 在页面执行 JS 并返回结果（JSON 反序列化后的值）。
	Evaluate(js string) (any, error)
	// Screenshot 截取当前可见区域（PNG 字节）。
	Screenshot() ([]byte, error)
	// State 当前运行态快照（地址/标题/视口）。
	State() BrowserState
	Started() bool
	// Where 给工具回显用的打开位置描述（右栏面板/独立窗口/后台无头）。
	Where() string
	Close()
	// BroadcastPointer 点击/输入前亮出 AI 即将操作的位置（形态各自实现可见化）。
	BroadcastPointer(selector string)
}

// panelInputRouter 浏览器输入的「路由扩展」接口：页面内 JS 派发优先，系统级
// 合成键鼠事件只作 trusted 难例兜底（站点校验 isTrusted 的登录表单等场景）。
// 目前仅 mac 原生 WKWebView 面板实现（browser_panel_darwin.go）——它没有
// CDP 这类浏览器内部通道，过去全靠系统级 CGEvent（抢用户前台、坐标翻转、
// 还要求辅助功能授权），才需要这条分层。chromedp 宿主与 Windows 面板走
// CDP 官方通道（本来就是浏览器内部派发），不实现本接口、也不需要——
// 工具层对未实现者直接走 browserTarget 基础方法。返回值 note 是给模型读
// 的「本次走了哪条路、页面有没有可观察变化」说明。
type panelInputRouter interface {
	// ClickJS 点击元素：默认页面内 JS 事件序列（无需任何系统授权）；
	// trusted=true 时走系统级合成点击（需要辅助功能授权，未授权时返回
	// 可读说明而不算失败）。
	ClickJS(selector string, trusted bool) (note string, err error)
	// TypeJS 整段输入：默认设 value + 派发 input/change（React/Vue 受控
	// 组件兼容）；contenteditable 走 execCommand insertText。trusted=true
	// 或 JS 路径失败时走系统级合成输入（需要辅助功能授权）。
	TypeJS(selector, text string, clear, trusted bool) (note string, err error)
	// ScrollJS 滚动页面：纯 JS（window.scrollBy），无需任何授权——返回
	// window.scrollY 前后对比。
	ScrollJS(direction string, amount int) (note string, err error)
}

// panelUploader 程序化文件上传（browser_click 带 upload_files 时用）：点一下
// 页面的文件输入（或其触发器），把本地文件直接交给页面，不弹系统文件面板。
// 两种形态各走自己的原生通道、语义同一套：mac 原生面板走 WKUIDelegate 的
// runOpenPanel 回调（文件字节由 WebKit 自读），CDP 形态（chromedp 宿主：
// 网页形态的后台无头实例与有头独立窗口）走 Page 文件选择框拦截 +
// DOM.setFileInputFiles。两条路都接 browserUploadWatch 读页面侧上传进度。
//
// 为什么挂在 click 上而不是单独一个 browser_upload 工具：触发文件选择框的
// 必然是页面上的一次点击（input 本身 / 包它的 label / 页面自己调 input.click()
// 的按钮），把「交给哪些文件」与「哪次点击」绑在一次调用里，登记与消费就在
// 同一动作内闭环——不会留下「登记完了但没人来取」的悬挂态（那要超时、并发
// 互斥，还得猜页面什么时候弹框）。
type panelUploader interface {
	// ClickUpload 点击并把本地文件交给页面的文件选择框；files 已由工具层按
	// 路径白名单校验，空清单＝明确取消（页面收到空数组）。wait 是等上传收口
	// 的时间预算（<=0 只交接文件、立即返回）。返回的说明里带「页面是否真的
	// 取用了这些文件」以及上传结果/进度。
	ClickUpload(selector string, trusted bool, files []string, wait time.Duration) (note string, err error)
}

// panelFullPageShotter 整页截图（mac 原生面板）：先量页面 scrollWidth/
// scrollHeight 再整幅截图，不受视口限制。
type panelFullPageShotter interface {
	ScreenshotFullPage() ([]byte, error)
}

// focusedProbeJS 聚焦元素探测/清空脚本（TypeFocused 共用，Windows 面板与
// chromedp 宿主同源）：%s 位置填 true/false（是否清空）。返回
// {ok, tag, id, cls, why}；清空走原生 value setter + input/change（React/Vue
// 受控组件兼容）或 contenteditable 选区删除。
const focusedProbeJS = `(function(clear){var el=document.activeElement;` +
	`if(!el||el===document.body||el===document.documentElement)return {ok:0,why:"当前没有聚焦的输入框/可编辑元素（先坐标双击单元格，或用 selector 指定输入框）"};` +
	`var tag=el.tagName||"";var cls=typeof el.className==="string"?el.className:"";` +
	`var editable=!!el.isContentEditable||tag==="INPUT"||tag==="TEXTAREA"||tag==="SELECT";` +
	`if(!editable)return {ok:0,tag:tag,why:"当前聚焦元素不是可输入控件（"+tag+"）——先坐标双击让编辑框浮出并聚焦，或用 selector 指定输入框"};` +
	`var r={ok:1,tag:tag,id:el.id||"",cls:cls.slice(0,60)};if(!clear)return r;` +
	`try{if(el.isContentEditable){var rg=document.createRange();rg.selectNodeContents(el);var s=window.getSelection();s.removeAllRanges();s.addRange(rg);document.execCommand("delete",false,null);el.dispatchEvent(new Event("input",{bubbles:true}));}` +
	`else if(el.value!==undefined){var proto=tag==="TEXTAREA"?HTMLTextAreaElement.prototype:HTMLInputElement.prototype;var d=Object.getOwnPropertyDescriptor(proto,"value");if(d&&d.set){d.set.call(el,"");}else{el.value="";}el.dispatchEvent(new Event("input",{bubbles:true}));el.dispatchEvent(new Event("change",{bubbles:true}));}}catch(e){}return r;})(%s)`

// focusedReadbackJS 读回聚焦元素当前值（截断，给模型/脚本当证据）。
const focusedReadbackJS = `(function(){var el=document.activeElement;if(!el)return "";var v=el.isContentEditable?(el.textContent||""):(el.value!==undefined?String(el.value):"");return v.length>120?v.slice(0,120)+"…":v;})()`

// focusedDesc 拼聚焦元素的人类可读描述（TypeFocused 回执共用）。
func focusedDesc(tag, id, cls string) string {
	d := "<" + strings.ToLower(tag) + ">"
	if id != "" {
		d = "<" + strings.ToLower(tag) + "#" + id + ">"
	} else if cls != "" {
		d = "<" + strings.ToLower(tag) + "." + strings.Fields(cls)[0] + ">"
	}
	return d
}
