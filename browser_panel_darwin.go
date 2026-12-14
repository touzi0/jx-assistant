//go:build darwin

package main

// 桌面右栏原生浏览器面板（mac 版）：主窗口的第二个 WKWebView 子视图
// （macapp 面板桥），结构逐函数对齐 browser_panel_windows.go——每个方法
// ＝主线程 dispatch（macapp.DispatchAsync）+ channel 回执 + 超时。用户得到
// 原生 WebKit 渲染与交互（滚动、输入法、右键菜单、下载都是系统行为），AI
// 的 browser_* 工具驱动同一控件：人机共操天然成立。
//
// 与 Windows 版的平台差异（语义等价、手法不同处全在注释里）：
//   - 会话隔离：WKWebsiteDataStore dataStoreForIdentifier:（macOS 14+）每会话
//     一个持久 store，UUID 由 sid 确定性派生；对应 Windows 的
//     data/webview-browsers/<会话>/ profile，本进程在同名目录里放 marker
//     （store.txt 记 UUID）供 browser_cleanup.go 的按天回收认领与联动删除。
//   - 坐标换算规则（一次定死）：前端上报 CSS px、原点在主界面视口左上、y 向
//     下；macOS NSView 坐标原点在左下、y 向上——面板是主 WKWebView（＝窗口
//     contentView）的子视图，落位时按父视图 isFlipped 自适应翻转 y（见
//     macapp 桥侧 br_panel_set_rect 注释）。尺度上 CSS px 与 AppKit points
//     天然同尺度（Web 布局单位即 points，Retina 只是 backing 放大），**不乘
//     dpr**；页面非 1 缩放由 handleBrowserPanelRect 按 mainClientSize÷上报
//     视口宽高的比例校准后再进来（mac 的 mainClientSize＝主 WKWebView 的
//     bounds 缓存，见 panel_clientrect_darwin.go）。
//   - Z 序/让位：mac 子视图天然浮于父视图的网页内容之上，但 HTML 浮层
//     （设置等全屏 .modal）同样压不过它——让位＝把面板隐藏（对应 Windows 的
//     YieldTop 压底；主 WKWebView 铺满客户区且不透明，藏掉即被盖住）。
//   - 关闭：面板是同进程子视图，没有可等的独立浏览器进程句柄——「真关」
//     语义＝反挂 delegate、摘视图、移除表项（ARC 释放 WKWebView，其
//     WebContent 进程由 WebKit 异步带退）；store 保留（登录态下次打开仍在），
//     由按天回收与 RemovePanelStore 负责真正删数据。三阶段日志口径与
//     Windows 版对齐（本平台阶段二无进程可等，如实写日志）。
//   - AI 点击/输入/滚动（阶段三）：合成真实键鼠事件（探针4 验证的链路）——
//     Click/聚焦点击走 CGEvent move/down/up（post 到 kCGHIDEventTap，
//     isTrusted=true，站点视为用户操作）；整段中文输入走 NSTextInputClient
//     的 insertText（等价 Chromium Input.insertText 的 IME 提交语义，React
//     受控组件吃到 input 事件）；Scroll 合成像素精度滚轮（懒加载页面真实
//     触发）。事件合成前置两道守卫：AX（辅助功能）授权未通过时拒绝执行并
//     给出授权路径——盲发 CGEvent 会把键鼠落进用户当时的前台窗口（2026-12-11
//     真实事故，Cmd+W 关掉了用户窗口），这是硬安全要求；坐标换算出面板范围
//     时报错不发。页面缩放用「面板视口 CSS 尺寸（JS 同批上报）÷ view bounds」
//     的实测比例校准，不赌 1:1。
//
// 线程模型：所有 WKWebView 调用必须发生在主线程（NSApp runloop 所在线
// 线程）——HTTP 侧一律经 dispatch 投递，结果经 channel 回到调用方
// goroutine。**等待 evaluateJavaScript/takeSnapshot 结果的 goroutine 绝不能
// 是主线程**（completionHandler 也在主线程回，主线程等它＝死锁）——所以
// macapp.PanelEvalJS/PanelSnapshot 的发起在 dispatch 闭包里、channel 在
// HTTP goroutine 上等。生命周期用 createMu 串行化（创建/关闭），数据字段用
// stateMu 短临界区——主线程回调（导航完成等）只碰 stateMu。

import (
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"jxassistant/macapp"
)

type browserPanel struct {
	app      *App
	dispatch func(f func()) // 投主线程（macapp.DispatchAsync 的包装）
	mainWnd  uintptr        // 桌面壳主窗口 handle（记账用；mac 面板挂在主 Wv 上）
	sid      string         // 面板归属的会话 id（空=共享面板）

	createMu  sync.Mutex // 生命周期串行化（创建/关闭）
	createErr error

	stateMu     sync.Mutex // 数据锁：短临界区，主线程回调也仅持此锁
	started     bool
	panelId     int64 // macapp 面板句柄（0=未创建）
	storeUUID   string
	mediaGrants string // grants 预授权的媒体映射 JSON（创建时落位，热更新；见 ApplyGrants）
	visible     bool
	rectX, rectY, rectW, rectH int // 舞台矩形（CSS px；与 points 同尺度，见文件头）
	cssW, cssH int // 面板视口 CSS px（= 舞台矩形宽高）
	url, title string
	navCh      chan struct{} // 最近一次导航的完成信号（didFinish 关闭）

	closing     bool          // 关闭已发起：迟到事件一律跳过
	closingDone chan struct{} // 本实例正在进行的那次关闭的完成信号；nil=没有在关（见 closePanel）
	diedSince   int64         // WebContent 死亡风暴计数（10 分钟窗口）
	diedN       int
}

func newBrowserPanel(app *App, dispatch func(f func()), mainWnd uintptr, sid string) browserTarget {
	return &browserPanel{app: app, dispatch: dispatch, mainWnd: mainWnd, sid: sid}
}

// init 挂 profile 回收钩子：删除 data/webview-browsers/<会话>/ marker 目录
// 前读出 store UUID，删除后联动移除 WKWebsiteDataStore 的持久数据（WebKit
// 的 profile 在 ~/Library/WebKit 下按 UUID 归档，不联动删会留孤儿——marker
// 目录本身只有几十字节，回收的主收益在 store 侧）。
func init() {
	browserProfileRemovedHook = func(key, markerDir string) {
		b, err := os.ReadFile(filepath.Join(markerDir, "store.txt"))
		if err != nil {
			return // 没有 marker（Windows/Linux 形态的目录）：无附加动作
		}
		uuid := strings.TrimSpace(strings.TrimPrefix(string(b), "uuid="))
		if uuid == "" {
			return
		}
		macapp.RemovePanelStore(uuid)
		log.Printf("[浏览器] 已联动移除 mac 面板 store（会话=%q）", key)
	}
}

// ---------- store 与 profile marker ----------

// panelStoreUUID 从会话键确定性派生 store 的 UUID（v5 风格：SHA-1 哈希定
// version/variant 位）：同一会话每次打开都落到同一 store（登录态保留），
// marker 目录里记的与 WebKit 实际用的永远一致；不同会话天然不同。不依赖
// 运行时随机数——随机 UUID 一旦 marker 丢失就再也对不上旧 store。
func panelStoreUUID(key string) string {
	h := sha1.Sum([]byte("jx-mac-panel:" + key))
	b := h[:]
	b[6] = (b[6] & 0x0f) | 0x50 // version 5
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// dataPath marker 目录（目录名结构与 Windows 面板完全一致，browser_cleanup.go
// 的按天回收与白名单按同一口径认领这里）。
func (p *browserPanel) dataPath() string {
	if key := browserProfileKey(p.sid); key != "" {
		return filepath.Join(p.app.Cfg.DataDir, "webview-browsers", key)
	}
	return filepath.Join(p.app.Cfg.DataDir, "webview-browser")
}

// ensureStore 建/刷新 marker 目录并返回 store UUID。WebKit 的持久数据不在
// marker 目录里（在 ~/Library/WebKit 下按 UUID 归档）——marker 的职责只有
// 两个：让回收扫描认得这个会话（目录名形状）+ 记下 UUID 供删除时联动移除
// WebKit store；touch 一次也把「最近用过」的 mtime 留给活跃判定。
func (p *browserPanel) ensureStore() string {
	key := browserProfileKey(p.sid)
	uuid := panelStoreUUID(key)
	dir := p.dataPath()
	_ = os.MkdirAll(dir, 0o755)
	_ = os.WriteFile(filepath.Join(dir, "store.txt"), []byte("uuid="+uuid+"\n"), 0o644)
	return uuid
}

func (p *browserPanel) touchMarker() {
	if p.storeUUID == "" {
		return
	}
	_ = os.WriteFile(filepath.Join(p.dataPath(), "store.txt"), []byte("uuid="+p.storeUUID+"\n"), 0o644)
}

// ---------- 创建 ----------

// ensureStarted 惰性创建面板控件（首个矩形同步或首次导航触发）。创建在主
// 线程执行，HTTP 侧等 channel——与 Windows 版同构。
func (p *browserPanel) ensureStarted() error {
	if p.dispatch == nil {
		return fmt.Errorf("桌面窗口尚未就绪（可能正在热重启），稍后重试")
	}
	p.waitCloseSettled() // 上一轮关闭还在收尾：先等它关完（store 语义上不留并发实例）
	p.createMu.Lock()
	defer p.createMu.Unlock()
	p.stateMu.Lock()
	started, cerr := p.started, p.createErr
	p.stateMu.Unlock()
	if started {
		return nil
	}
	if cerr != nil {
		return cerr
	}
	done := make(chan error, 1)
	p.dispatch(func() {
		// 创建链路在主线程原生栈上（AppKit 分配/delegate 挂接）：panic 冒
		// 出去即整进程死，就地兜住转成 error。
		err := error(nil)
		func() {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("浏览器面板创建 panic: %v", r)
					log.Printf("[browser-panel] 创建 panic（已兜住）: %v\n%s", r, debug.Stack())
				}
			}()
			err = p.createOnUI()
		}()
		done <- err
	})
	select {
	case err := <-done:
		if err != nil {
			p.stateMu.Lock()
			p.createErr = err
			p.stateMu.Unlock()
			return fmt.Errorf("浏览器面板创建失败: %w", err)
		}
		p.stateMu.Lock()
		p.started = true
		p.stateMu.Unlock()
		return nil
	case <-time.After(30 * time.Second):
		err := fmt.Errorf("浏览器面板创建超时")
		p.stateMu.Lock()
		p.createErr = err
		p.stateMu.Unlock()
		return err
	}
}

// createOnUI 在主线程创建面板（marker store + WKWebView 子视图 + delegate）。
func (p *browserPanel) createOnUI() error {
	uuid := p.ensureStore()
	pid, err := macapp.CreatePanel(uuid, blankInterceptorJS, macapp.PanelCallbacks{
		NavDone:      p.onNavDoneEvent,     // 主线程回调（didFinish 栈上）
		ContentDied:  p.onContentDiedEvent, // 主线程回调
		DownloadDone: func(path string) { log.Printf("[browser-panel] 下载完成（sid=%q）: %s", p.sid, path) },
		DownloadFail: func(path, reason string) { log.Printf("[browser-panel] 下载失败（sid=%q %s）: %s", p.sid, path, reason) },
	})
	if err != nil {
		return err
	}
	p.stateMu.Lock()
	p.panelId, p.storeUUID = pid, uuid
	grants := p.mediaGrants
	p.closing = false
	p.stateMu.Unlock()
	if grants != "" {
		macapp.PanelSetGrants(pid, grants) // 创建前已 ApplyGrants：落到新面板
	}
	p.applyRectOnUI()
	return nil
}

// ---------- 矩形落位 ----------

// SetRect 前端矩形同步入口（CSS px 原值，见文件头换算注释）；visible=true
// 时确保面板已创建。
func (p *browserPanel) SetRect(x, y, w, h int, dpr float64, visible bool) error {
	if dpr <= 0 {
		dpr = 1
	}
	_ = dpr // mac 上 CSS px 与 points 同尺度（见文件头），dpr 仅诊断字段
	if x < 0 {
		x = 0
	}
	if y < 0 {
		y = 0
	}
	if visible && (w < 8 || h < 8) {
		visible = false // 布局未就绪/极小：按隐藏处理，别用脏矩形
	}
	p.stateMu.Lock()
	// 只采纳合法矩形：隐藏上报只带 visible 字段（x/y/w/h 全零），清掉旧尺寸
	// 会让隐藏分支退化成 64x64 占位，回来时还得等一次完整矩形
	if w >= 8 && h >= 8 {
		p.rectX, p.rectY, p.rectW, p.rectH = x, y, w, h
	}
	p.visible = visible
	if visible {
		p.cssW = clampInt(w, 1, 65535)
		p.cssH = clampInt(h, 1, 65535)
	}
	created := p.panelId != 0
	p.stateMu.Unlock()
	// 先存矩形、后创建：首个可见矩形到达时 createOnUI 的 applyRect 直接落
	// 在目标位置出生。
	if visible && !created {
		if err := p.ensureStarted(); err != nil {
			return err
		}
	}
	p.stateMu.Lock()
	created = p.panelId != 0
	p.stateMu.Unlock()
	if !created {
		return nil
	}
	p.dispatch(p.applyRectOnUI)
	return nil
}

// applyRectOnUI 把缓存的矩形应用到面板（仅主线程调用）。
func (p *browserPanel) applyRectOnUI() {
	defer panelRecover("applyRectOnUI") // 主线程原生栈上的 AppKit 调用：panic 即整进程死
	p.stateMu.Lock()
	id := p.panelId
	x, y, w, h, visible := p.rectX, p.rectY, p.rectW, p.rectH, p.visible
	p.stateMu.Unlock()
	if id == 0 {
		return
	}
	if w < 8 || h < 8 {
		w, h = 64, 64 // 尚无有效矩形（创建后首个矩形未到）：占位尺寸，反正隐藏着
	}
	// 让位态（HTML 浮层开着）落位也保持隐藏：浮层期间窗口 resize 等触发的
	// 重落位不得把面板提回来（对应 Windows 版压底语义）。
	if p.app != nil && atomic.LoadInt32(&p.app.panelOverlayYield) != 0 {
		visible = false
	}
	macapp.PanelSetRect(id, float64(x), float64(y), float64(w), float64(h), visible)
}

// YieldTop HTML 全屏浮层（设置等 .modal）的让位开关（对齐 Windows 版入口；
// 让位实现见文件头「Z 序/让位」）。标记记在 App 级（panelOverlayYield）：
// 浮层开着时才惰性创建的面板，首次落位（applyRectOnUI）同样让位。
func (p *browserPanel) YieldTop(yield bool) {
	if p.dispatch == nil {
		return
	}
	p.dispatch(func() { p.applyYieldOnUI(yield) })
}

func (p *browserPanel) applyYieldOnUI(yield bool) {
	defer panelRecover("applyYieldOnUI")
	p.stateMu.Lock()
	id := p.panelId
	p.stateMu.Unlock()
	if id == 0 {
		return // 未创建：标记已在 App 级，下次落位生效
	}
	if yield {
		macapp.PanelSetRect(id, 0, 0, 64, 64, false) // 挪到角落并隐藏：浮层完整显示
		return
	}
	p.applyRectOnUI() // 恢复：按缓存矩形回位并显示
}

// ---------- 导航 ----------

// Navigate 打开/跳转地址，返回落定地址与标题。不做 scheme 白名单——
// 浏览器（这里是 WebKit）能开什么由它自己决定，开不了自然报错。
func (p *browserPanel) Navigate(raw string) (string, string, error) {
	return p.navigate(raw)
}

func (p *browserPanel) navigate(raw string) (string, string, error) {
	u := strings.TrimSpace(raw)
	if u == "" {
		return "", "", fmt.Errorf("地址为空")
	}
	if err := p.ensureStarted(); err != nil {
		return "", "", err
	}
	p.stateMu.Lock()
	if p.navCh != nil {
		close(p.navCh) // 旧等待者放行（读到中间态）
	}
	p.navCh = make(chan struct{})
	ch := p.navCh
	id := p.panelId
	p.stateMu.Unlock()
	if id == 0 {
		return "", "", fmt.Errorf("浏览器面板尚未就绪")
	}
	p.dispatch(func() { macapp.PanelNavigate(id, u) })
	select {
	case <-ch:
	case <-time.After(browserTimeout):
		return "", "", fmt.Errorf("导航超时（60 秒）: %s", u)
	}
	p.stateMu.Lock()
	url, title := p.url, p.title
	p.stateMu.Unlock()
	return url, title, nil
}

func (p *browserPanel) NavAction(action string) error {
	if err := p.ensureStarted(); err != nil {
		return err
	}
	act := 2
	switch action {
	case "back":
		act = 0
	case "forward":
		act = 1
	case "reload":
		act = 2
	default:
		return fmt.Errorf("未知导航动作: %s（支持 back/forward/reload）", action)
	}
	p.stateMu.Lock()
	if p.navCh != nil {
		close(p.navCh)
	}
	p.navCh = make(chan struct{})
	ch := p.navCh
	id := p.panelId
	p.stateMu.Unlock()
	if id == 0 {
		return fmt.Errorf("浏览器面板尚未就绪")
	}
	p.dispatch(func() { macapp.PanelNavAction(id, act) })
	// 无历史可跳时不会触发 didFinish：短等即读当前态，不报错（对齐 Windows 版）
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
	}
	url, title := p.uiReadNav()
	p.stateMu.Lock()
	p.url, p.title = url, title
	p.stateMu.Unlock()
	return nil
}

// onNavDoneEvent didFinish / didFail 的主线程回调（macapp 转发，带当前页
// url/title）：只做登记 + 放行等待者，其余（广播/touch/补读标题）转
// goroutine——回调栈在 WKNavigationDelegate 上，别做文件 IO。
func (p *browserPanel) onNavDoneEvent(u, t string) {
	p.stateMu.Lock()
	closing := p.closing
	if !closing {
		p.url, p.title = u, t
	}
	ch := p.navCh
	p.navCh = nil
	p.stateMu.Unlock()
	if ch != nil {
		close(ch)
	}
	if closing {
		return
	}
	go p.navCompletedAsync(u, t)
}

func (p *browserPanel) navCompletedAsync(u, t string) {
	defer panelRecover("navCompleted")
	p.touchMarker() // 导航完成＝会话活跃信号（回收的 mtime 判定）
	p.app.broadcast(Event{Type: "browser_nav", URL: u, Title: t, SessionID: p.sid})
	// 标题常在完成后一拍才就绪（SPA 渐进渲染）：稍后补读一次（对齐 Windows 版）
	time.AfterFunc(600*time.Millisecond, func() { p.dispatch(p.onTitleChanged) })
}

func (p *browserPanel) onTitleChanged() {
	defer panelRecover("onTitleChanged")
	p.stateMu.Lock()
	if p.closing {
		p.stateMu.Unlock()
		return
	}
	id, old, u := p.panelId, p.title, p.url
	p.stateMu.Unlock()
	if id == 0 {
		return
	}
	t := macapp.PanelTitle(id) // 主线程（经 dispatch 进来）
	if t == "" || t == old {
		return
	}
	p.stateMu.Lock()
	p.title = t
	p.stateMu.Unlock()
	p.app.broadcast(Event{Type: "browser_nav", URL: u, Title: t, SessionID: p.sid})
}

// onContentDiedEvent 面板 WebContent 死亡（主线程回调）：转 goroutine 自愈。
func (p *browserPanel) onContentDiedEvent() {
	go p.recoverContent()
}

// recoverContent WebContent 死亡自愈：默认 reload；10 分钟内 4 次+ 判风暴，
// 不再自动 reload（页面本身反复崩，reload 只会空转）——等用户换页或关开。
func (p *browserPanel) recoverContent() {
	defer panelRecover("recoverContent")
	log.Printf("[browser-panel] WebContent 进程死亡（sid=%q）", p.sid)
	now := time.Now().UnixMilli()
	p.stateMu.Lock()
	if now-p.diedSince > 10*60*1000 {
		p.diedSince, p.diedN = now, 0
	}
	p.diedN++
	n := p.diedN
	id := p.panelId
	p.stateMu.Unlock()
	if n >= 4 {
		log.Printf("[browser-panel] WebContent 10 分钟内死亡 %d 次：不再自动重载（sid=%q），等待用户操作", n, p.sid)
		return
	}
	if id == 0 {
		return
	}
	p.dispatch(func() { macapp.PanelReload(id) })
}

// ---------- evaluateJavaScript 通道 ----------

// Evaluate 在页面执行 JS 并返回结果（JSON 反序列化后的值）。
func (p *browserPanel) Evaluate(js string) (any, error) {
	p.stateMu.Lock()
	id := p.panelId
	p.stateMu.Unlock()
	if id == 0 {
		return nil, fmt.Errorf("浏览器面板尚未就绪：先 browser_open")
	}
	// 发起经主队列投递、completionHandler 也在主线程回——本 goroutine（HTTP
	// 侧）等 channel，绝不在主线程上等（死锁，见文件头线程模型）。
	ch, forget := macapp.PanelEvalJS(id, js)
	defer forget() // 迟到回调（超时后）查不到注册即丢弃
	select {
	case r := <-ch:
		if r.Err {
			return nil, fmt.Errorf("页面脚本执行失败: %s", r.Value)
		}
		if r.Value == "" || r.Value == "null" || r.Value == "undefined" {
			return nil, nil
		}
		var v any
		if err := json.Unmarshal([]byte(r.Value), &v); err != nil {
			return nil, fmt.Errorf("evaluate 结果解析失败: %w", err)
		}
		return v, nil
	case <-time.After(browserTimeout):
		return nil, fmt.Errorf("脚本执行超时（60 秒）")
	}
}

// ---------- browserTarget 操作面 ----------

func (p *browserPanel) Content() (string, string, string, error) {
	v, err := p.Evaluate(`document.body ? document.body.innerText : ""`)
	if err != nil {
		return "", "", "", err
	}
	body, _ := v.(string)
	u, t := p.uiReadNav()
	p.stateMu.Lock()
	p.url, p.title = u, t
	p.stateMu.Unlock()
	return u, t, body, nil
}

// evalPoint 取选择器中心坐标与页面视口 CSS 尺寸（元素不存在或不可见时报
// 错）。视口尺寸（innerWidth/innerHeight）与坐标同批上报——合成事件换算时
// 用「面板 view bounds ÷ 视口 CSS 尺寸」的实测比例校准页面缩放（与
// handleBrowserPanelRect 的主文档校准同构：比例是量出来的，不赌 1:1）。
func (p *browserPanel) evalPoint(selector string) (x, y, iw, ih float64, err error) {
	sel, _ := json.Marshal(selector)
	js := `(function(){var el=document.querySelector(` + string(sel) + `);if(!el)return null;` +
		`var r=el.getBoundingClientRect();if(r.width<1||r.height<1)return null;` +
		`return [r.x+r.width/2, r.y+r.height/2, window.innerWidth, window.innerHeight];})()`
	v, err := p.Evaluate(js)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	arr, ok := v.([]any)
	if !ok || len(arr) != 4 {
		return 0, 0, 0, 0, fmt.Errorf("元素不存在或不可见: %s", selector)
	}
	nums := make([]float64, 4)
	for i, item := range arr {
		n, ok := item.(float64)
		if !ok {
			return 0, 0, 0, 0, fmt.Errorf("元素位置异常: %s", selector)
		}
		nums[i] = n
	}
	return nums[0], nums[1], nums[2], nums[3], nil
}

func (p *browserPanel) waitVisible(selector string, d time.Duration) error {
	deadline := time.Now().Add(d)
	var lastErr error
	for time.Now().Before(deadline) {
		if _, _, _, _, err := p.evalPoint(selector); err == nil {
			return nil
		} else {
			lastErr = err
		}
		time.Sleep(250 * time.Millisecond)
	}
	if _, _, _, _, err := p.evalPoint(selector); err == nil {
		return nil
	}
	if lastErr != nil && strings.Contains(lastErr.Error(), "元素不存在") {
		return fmt.Errorf("元素不存在或不可见: %s", selector)
	}
	return fmt.Errorf("等待元素超时: %s", selector)
}

// errDarwinAX 辅助功能（Accessibility）未授权时的统一拒绝文案——这是合成
// 键鼠事件的硬前置（文件头「AI 点击/输入/滚动」段）：未授权时 CGEvent 会落
// 进用户当时的前台窗口（2026-12-11 事故：Cmd+W 关掉用户窗口、Cmd+D 误开
// Safari）。这里必须拒绝执行，绝不静默降级到 JS 事件或盲发。
var errDarwinAX = fmt.Errorf("需要辅助功能授权才能模拟点击/输入：系统设置 → 隐私与安全性 → 辅助功能，勾选「坚祥数字助理」后重试；或改用 browser_open mode=headed（系统 Chrome 驱动，不需要该授权）")

// axGuard 合成键鼠事件的前置守卫（Click/TypeInto/Scroll 共用）。
func (p *browserPanel) axGuard() error {
	if macapp.AxTrusted() {
		return nil
	}
	return errDarwinAX
}

// synthClick 合成真实鼠标点击（CGEvent move→down→up，isTrusted=true）。
// 两段时序：先激活窗口（激活是异步的，主 runloop 要转一圈才生效——在主线程
// 闭包里 usleep 等不来，事件会发进当时的前台应用），Go 侧等 300ms 让 runloop
// 空转处理完激活，再发事件（桥侧有 isActive+isKey 硬校验，没激活成功报错
// 不发——防误伤的最后防线）。等待纪律：回执在 channel——本函数在 HTTP 侧
// goroutine 上等，绝不能在主线程上等（死锁，见文件头线程模型）。
func (p *browserPanel) synthClick(x, y, iw, ih float64) error {
	p.stateMu.Lock()
	id := p.panelId
	p.stateMu.Unlock()
	if id == 0 {
		return fmt.Errorf("浏览器面板尚未就绪")
	}
	ach, aforget := macapp.PanelActivate(id)
	select {
	case r := <-ach:
		if r.Err {
			return fmt.Errorf("窗口前置失败: %s", r.Value)
		}
	case <-time.After(10 * time.Second):
	}
	aforget()
	time.Sleep(300 * time.Millisecond) // 激活传播窗口（runloop 空转期）
	ch, forget := macapp.PanelClick(id, x, y, iw, ih)
	defer forget()
	select {
	case r := <-ch:
		if r.Err {
			return fmt.Errorf("合成点击失败: %s", r.Value)
		}
		return nil
	case <-time.After(15 * time.Second):
		return fmt.Errorf("合成点击超时（主线程繁忙）")
	}
}

// Click 合成真实鼠标点击（CGEvent，站点的 isTrusted 校验/登录表单等场景与
// 用户手点等价）；点击后稍等页面反应（与 Windows 版同节奏）。
func (p *browserPanel) Click(selector string) error {
	if err := p.waitVisible(selector, 10*time.Second); err != nil {
		return err
	}
	x, y, iw, ih, err := p.evalPoint(selector)
	if err != nil {
		return err
	}
	p.showPointerAt(x, y)
	if err := p.axGuard(); err != nil {
		return err
	}
	if err := p.synthClick(x, y, iw, ih); err != nil {
		return err
	}
	time.Sleep(800 * time.Millisecond)
	return nil
}

// TypeInto 合成事件整段输入：真实点击聚焦（focus/blur 行为与用户操作一致）→
// 可选清空 → 整段文本经 NSTextInputClient 的 insertText（IME 提交语义，
// 等价 Chromium 的 Input.insertText：中文整段一次可插、触发 input 事件）→
// 后验内容确实进框（React 受控组件的 setState 在 input 事件后同步 flush，
// 稍候再读）。不假装成功：后验失败如实报错并给降级路径。
func (p *browserPanel) TypeInto(selector, text string, clear bool) error {
	if err := p.waitVisible(selector, 10*time.Second); err != nil {
		return err
	}
	x, y, iw, ih, err := p.evalPoint(selector)
	if err != nil {
		return err
	}
	p.showPointerAt(x, y)
	if err := p.axGuard(); err != nil {
		return err
	}
	if err := p.synthClick(x, y, iw, ih); err != nil { // 点击聚焦（真实事件路径）
		return err
	}
	time.Sleep(600 * time.Millisecond) // 等焦点就位（真实点击的事件链完成）
	if clear {
		sel, _ := json.Marshal(selector)
		js := `(function(){var el=document.querySelector(` + string(sel) + `);if(!el)return;` +
			`if(el.value!==undefined){el.value='';el.dispatchEvent(new Event('input',{bubbles:true}));}` +
			`else{el.textContent='';}})()`
		if _, err := p.Evaluate(js); err != nil {
			return fmt.Errorf("清空输入框失败: %w", err)
		}
	}
	if text == "" {
		return nil
	}
	p.stateMu.Lock()
	id := p.panelId
	p.stateMu.Unlock()
	if id == 0 {
		return fmt.Errorf("浏览器面板尚未就绪")
	}
	if err := macapp.PanelInsertText(id, text); err != nil {
		return err
	}
	// 后验：insertText 无返回值（通道投递成功≠生效），读聚焦元素的值确认。
	time.Sleep(250 * time.Millisecond)
	tj, _ := json.Marshal(text)
	js := `(function(t){var a=document.activeElement;if(!a)return false;` +
		`var v=(a.value!==undefined)?String(a.value):(a.textContent||'');` +
		`return v.indexOf(t)>=0;})(` + string(tj) + `)`
	v, err := p.Evaluate(js)
	if err != nil {
		return nil // 后验通道故障不掩盖主路径：err 是 eval 的，输入可能已生效
	}
	if ok, _ := v.(bool); !ok {
		return fmt.Errorf("输入未生效（页面未接收程序化文本：可能聚焦失败或站点拦截）：可改用 browser_open mode=headed（系统 Chrome）后重试")
	}
	return nil
}

// Scroll 合成像素精度滚轮（真实事件：懒加载页面的滚动哨兵真实触发）。
// direction=down/up，amount 1≈100px（与 Windows 面板的滚轮步长语义一致）。
// 滚轮按「光标下的可滚动区域」分发——桥侧会先把光标移到面板中心。
func (p *browserPanel) Scroll(direction string, amount int) error {
	if err := p.axGuard(); err != nil {
		return err
	}
	if amount <= 0 {
		amount = 5
	}
	dy := float64(amount) * 100
	if strings.EqualFold(strings.TrimSpace(direction), "up") {
		dy = -dy
	}
	p.stateMu.Lock()
	id := p.panelId
	p.stateMu.Unlock()
	if id == 0 {
		return fmt.Errorf("浏览器面板尚未就绪：先 browser_open")
	}
	ach, aforget := macapp.PanelActivate(id) // 前台前置（两段时序，见 synthClick）
	select {
	case r := <-ach:
		if r.Err {
			return fmt.Errorf("窗口前置失败: %s", r.Value)
		}
	case <-time.After(10 * time.Second):
	}
	aforget()
	time.Sleep(300 * time.Millisecond)
	ch, forget := macapp.PanelScroll(id, 0, dy)
	defer forget()
	select {
	case r := <-ch:
		if r.Err {
			return fmt.Errorf("合成滚动失败: %s", r.Value)
		}
	case <-time.After(15 * time.Second):
		return fmt.Errorf("合成滚动超时（主线程繁忙）")
	}
	time.Sleep(400 * time.Millisecond) // 滚动动画/懒加载哨兵的起效窗口
	return nil
}

// Screenshot takeSnapshot 截可视区 PNG（探针3 已验证：约 100ms 出图、截自己
// 进程窗口无需屏幕录制权限）。
func (p *browserPanel) Screenshot() ([]byte, error) {
	p.stateMu.Lock()
	id := p.panelId
	p.stateMu.Unlock()
	if id == 0 {
		return nil, fmt.Errorf("浏览器面板尚未就绪：先 browser_open")
	}
	ch, forget := macapp.PanelSnapshot(id)
	defer forget()
	select {
	case r := <-ch:
		if r.Err {
			return nil, fmt.Errorf("面板截图失败: %s", r.Value)
		}
		if len(r.Data) == 0 {
			return nil, fmt.Errorf("截图数据无效")
		}
		return r.Data, nil
	case <-time.After(browserTimeout):
		return nil, fmt.Errorf("面板截图超时（60 秒）")
	}
}

// SetViewport 桌面面板语义（与 Windows 版一致）：视口=面板实际尺寸。宽度经
// browser_resize 事件请前端让位（--content-w 调整），高度跟随右栏；矩形回流
// 后 State 反映实际值。
func (p *browserPanel) SetViewport(w, h int) error {
	if w == 0 || h == 0 {
		w, h = browserDefW, browserDefH
	}
	w = clampInt(w, browserMinSide, browserMaxW)
	h = clampInt(h, browserMinSide, browserMaxH)
	p.app.broadcast(Event{Type: "browser_resize", X: float64(w), Y: float64(h), SessionID: p.sid})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		p.stateMu.Lock()
		cw := p.cssW
		p.stateMu.Unlock()
		if cw >= w-4 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil
}

// ---------- grants 预授权（browser_open 的 grants 入口） ----------

// darwinPanelGrantPerms 本面板可映射的 grants 权限名：automatic_downloads 由
// 下载委托天然满足（mac 面板下载直接落盘、无「下载多个文件」确认弹窗）；
// camera/microphone 映射到 WKUIDelegate 的媒体授权回调（按 host 预授权，
// 未匹配的站点保持 WebKit 默认询问）。其余权限名（notifications/
// geolocation 等）mac 面板无对应机制——如实报错，不静默吞掉（方案 §5 纪律：
// 映射不了的不要假装成功）。
var darwinPanelGrantPerms = map[string]bool{
	"automatic_downloads": true,
	"camera":              true,
	"microphone":          true,
}

// grantHostPattern 把 Chromium origin 语法（https://[*.]qq.com）解析成 host
// 匹配模式（qq.com）：桥侧按「相等或 .后缀」匹配（qq.com、www.qq.com 都中）。
func grantHostPattern(origin string) string {
	s := strings.TrimSpace(origin)
	s = strings.TrimPrefix(s, "https://")
	s = strings.TrimPrefix(s, "http://")
	s = strings.TrimPrefix(s, "[*.]")
	if i := strings.Index(s, "/"); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

// ApplyGrants 给本面板预授权站点权限。与 Chromium 形态（写 profile 的
// Preferences、需实例先真退场再重开）不同：mac 面板没有 Preferences 文件，
// 可映射项挂 WKUIDelegate 的媒体回调，**立即生效**——在跑的实例热更新、
// 登录态不动；未创建的实例记在结构里、创建时落位。不可映射项整体报错
// （部分生效部分报错最误导：调用方不知道哪项真的生效了）。
func (p *browserPanel) ApplyGrants(grants []string) error {
	if len(grants) == 0 {
		return nil
	}
	type entry struct {
		Host  string   `json:"host"`
		Perms []string `json:"perms"`
	}
	byHost := map[string][]string{}
	var unsupported []string
	for _, g := range grants {
		at := strings.LastIndex(g, "@")
		if at < 0 {
			return fmt.Errorf("预授权项格式错误（应为 权限名@origin）: %s", g)
		}
		perm, origin := strings.TrimSpace(g[:at]), strings.TrimSpace(g[at+1:])
		if !darwinPanelGrantPerms[perm] {
			unsupported = append(unsupported, g)
			continue
		}
		if perm == "automatic_downloads" {
			continue // 下载委托天然自动接受：无需登记
		}
		host := grantHostPattern(origin)
		if host == "" {
			return fmt.Errorf("预授权项 origin 无效: %s", g)
		}
		byHost[host] = append(byHost[host], perm)
	}
	if len(unsupported) > 0 {
		return fmt.Errorf("mac 右栏面板暂不支持预授权 %s（无对应 WebKit 机制）：该预授权请用 browser_open mode=headed（系统 Chrome）实现",
			strings.Join(unsupported, "、"))
	}
	media := make([]entry, 0, len(byHost))
	for host, perms := range byHost {
		media = append(media, entry{Host: host, Perms: perms})
	}
	b, err := json.Marshal(media)
	if err != nil {
		return err
	}
	p.stateMu.Lock()
	p.mediaGrants = string(b)
	id := p.panelId
	p.stateMu.Unlock()
	if id != 0 {
		macapp.PanelSetGrants(id, string(b)) // 已在跑：热生效
	}
	return nil
}

func (p *browserPanel) State() BrowserState {
	p.stateMu.Lock()
	st := BrowserState{Running: p.started && !p.closing, URL: p.url, Title: p.title, VW: p.cssW, VH: p.cssH}
	p.stateMu.Unlock()
	if !st.Running {
		return st
	}
	if u, t := p.uiReadNav(); u != "" {
		st.URL, st.Title = u, t
	}
	return st
}

// Started 面板是否「在运行」：关闭一开始就为 false——工具层据此报「浏览器
// 未在运行」，下次 browser_open 会重建实例。
func (p *browserPanel) Started() bool {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	return p.started && !p.closing
}

func (p *browserPanel) Where() string {
	return "右栏「浏览器」面板（原生 WebKit，用户可直接操作）"
}

// ---------- 关闭（真关：拆视图 + 释放；store 保留待回收） ----------
//
// 用户对「关闭浏览器」的硬要求（与 Windows 版同源）：必须真关——面板从窗口
// 上拆掉、事件停发、句柄作废；不许「几分钟后后台回收」这类延迟机制。mac 面
// 板是同进程子视图，没有可等的独立浏览器进程句柄（WebContent 由 WebKit 托
// 管，视图释放后随之退场），所以「三阶段」在 mac 上收敛为两步真动作＋一段
// 如实日志：
//
//	阶段一（主线程投递）：反挂 delegate → 摘视图 → 移除表项（对象交 ARC，
//	  WebContent 异步退场；迟到回调在反挂后不会再发生）。
//	阶段二（后台 goroutine）：无进程句柄可等（如实写日志），完成后放行
//	  等待者（ApplyGrants/ensureStarted 的重建语义上不需要它，但对外
//	  channel 语义与 Windows 版对齐——done＝「面板已拆」）。
//
// store（登录态）不随关闭删除：下次 browser_open 回到原页面；真正删数据
// 走按天回收（browser_cleanup.go → RemovePanelStore）。

// Close 关闭面板实例（右栏 ✕ / browser_close 的收口都调它）。
func (p *browserPanel) Close() { p.closePanel("未标注发起方") }

// CloseWithReason 同 Close，额外把发起方写进日志（与 Windows 版同签名：
// closeSessionBrowser 的统一收口会调）。
func (p *browserPanel) CloseWithReason(reason string) { p.closePanel(reason) }

// closePanel 发起关闭，返回「面板已拆除」的完成信号。普通调用方不等
// （Close：界面与 HTTP 都不卡）；需要「确实关干净」的调用方等这个 channel。
func (p *browserPanel) closePanel(reason string) <-chan struct{} {
	done := make(chan struct{})
	p.createMu.Lock()
	parts := p.detach(done) // 同一锁区里登记「正在关」（见 waitCloseSettled）
	p.createErr = nil       // 关掉即允许下次重建
	p.createMu.Unlock()
	if !parts.live {
		close(done) // 没开过或正在关：幂等
		return done
	}
	log.Printf("[browser-panel] 关闭: 发起（原因=%s sid=%q 面板=%d）", reason, p.sid, parts.panelId)
	p.app.broadcast(Event{Type: "browser_nav", URL: "", Title: "", SessionID: p.sid}) // 工具栏地址/标题复位
	go func() {
		defer close(done)
		defer func() { // 本次关闭收尾：清掉「关闭进行中」标记
			p.stateMu.Lock()
			if p.closingDone == done {
				p.closingDone = nil
			}
			p.stateMu.Unlock()
		}()
		if parts.dispatch != nil {
			stage := make(chan struct{}, 1)
			parts.dispatch(func() { // 阶段一：主线程拆视图
				defer panelRecover("面板关闭 阶段一")
				macapp.PanelClose(parts.panelId)
				stage <- struct{}{}
			})
			select {
			case <-stage:
				log.Printf("[browser-panel] 关闭: 已拆面板视图（sid=%q 面板=%d，store 保留待回收）", p.sid, parts.panelId)
			case <-time.After(5 * time.Second):
				log.Printf("[browser-panel] 关闭: 拆视图 5 秒未在主线程执行（sid=%q，事件循环可能已停）", p.sid)
			}
		} else {
			log.Printf("[browser-panel] 关闭: 无可用的主线程投递（sid=%q），面板随前端收尾释放", p.sid)
		}
		// 阶段二：mac 面板无独立浏览器进程句柄可等（WebContent 随视图释放由
		// WebKit 异步带退；delegate 已反挂，不会有迟到回调）。
		log.Printf("[browser-panel] 关闭: 完成（sid=%q）", p.sid)
	}()
	return done
}

// panelDarwinParts 从面板里取走的现场（detach 返回）。
type panelDarwinParts struct {
	panelId  int64
	dispatch func(f func())
	live     bool // 取走前是否在运行：false=没开过/已在关，调用方据此幂等返回
}

// detach 取走面板句柄并清空状态（调用方须持 createMu）。closing 一置位，
// 迟到回调（didFinish / 标题补读 / ContentDied）在各自入口被挡掉。
func (p *browserPanel) detach(done chan struct{}) panelDarwinParts {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	parts := panelDarwinParts{
		panelId:  p.panelId,
		dispatch: p.dispatch,
		// 「有东西可拆」就算在运行（对齐 Windows 版口径：不只看 started——
		// 创建超时后句柄仍可能稍晚落进字段，同样要拆干净）
		live: !p.closing && (p.started || p.panelId != 0),
	}
	p.closing = true
	if parts.live && done != nil {
		p.closingDone = done
	}
	p.panelId = 0
	p.started, p.visible = false, false
	p.url, p.title = "", ""
	p.cssW, p.cssH = 0, 0
	if p.navCh != nil {
		close(p.navCh) // 旧等待者放行（读到中间态）
		p.navCh = nil
	}
	return parts
}

// waitCloseSettled 等上一轮关闭收尾（面板拆除完成）。
func (p *browserPanel) waitCloseSettled() {
	p.stateMu.Lock()
	done := p.closingDone
	p.stateMu.Unlock()
	if done == nil {
		return
	}
	max := 15 * time.Second // 拆视图投递 5s + 收尾余量（mac 无进程等待段）
	select {
	case <-done:
	case <-time.After(max):
		log.Printf("[browser-panel] 创建: 上一轮关闭 %s 仍未完成（sid=%q），照常创建", max, p.sid)
	}
}

// releaseAfterMainLoopGone 前端窗口循环已退出后的兜底释放（前端热重启用；
// 仅主线程调用——panelFrontendReset 在 desktop_darwin.go 的主线程循环里调）：
// 不走 Dispatch（旧 runloop 已停，投递会堆积），同步直拆。
func (p *browserPanel) releaseAfterMainLoopGone() {
	p.createMu.Lock()
	defer p.createMu.Unlock()
	parts := p.detach(nil) // 前端要换新窗口：不再等这次关闭
	p.createErr = nil      // 允许在新前端上重建
	if parts.panelId != 0 {
		macapp.PanelReleaseSync(parts.panelId)
	}
}

// BroadcastPointer 点击/输入前亮出 AI 位置：在目标页面内注入临时标记元素
// （与 Windows 版同一份脚本，见 browser_panel_common.go）。
func (p *browserPanel) BroadcastPointer(selector string) {
	x, y, _, _, err := p.evalPoint(selector)
	if err != nil {
		return
	}
	p.showPointerAt(x, y)
}

func (p *browserPanel) showPointerAt(x, y float64) {
	_, _ = p.Evaluate(pointerMarkJS(x, y))
}

// uiReadNav 同步读当前地址与标题（主线程往返，短超时兜底缓存值）。
func (p *browserPanel) uiReadNav() (string, string) {
	res := make(chan [2]string, 1)
	p.dispatch(func() {
		p.stateMu.Lock()
		id := p.panelId
		p.stateMu.Unlock()
		if id == 0 {
			res <- [2]string{"", ""}
			return
		}
		res <- [2]string{macapp.PanelURL(id), macapp.PanelTitle(id)}
	})
	select {
	case r := <-res:
		return r[0], r[1]
	case <-time.After(5 * time.Second):
		p.stateMu.Lock()
		defer p.stateMu.Unlock()
		return p.url, p.title
	}
}
