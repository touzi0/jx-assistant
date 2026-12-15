package macapp

// Handlers 是壳侧事件回调集合（SetHandlers 在 Init 前设置一次）。
// 除 NavAllow 是导航守卫的同步判定（必须快速、纯 CPU）外，其余都是主
// 线程上的异步通知——回调内只做「置标记 / 投递」，不做阻塞等待。
// 类型定义与平台实现分离：三个实现（darwin+cgo 真桥 / darwin 无 cgo /
// 非 darwin）共用这一份签名。
type Handlers struct {
	NavAllow        func(url string) bool // 主 frame 导航是否放行（false＝拦截转系统浏览器）
	ContentDied     func()                // WebContent 进程死亡（reload / 升级重建由调用方分级）
	TrayOpen        func()                // 托盘：打开主界面
	TrayReload      func()                // 托盘：刷新界面
	Quit            func()                // 退出请求（托盘退出 / 关窗直退 / Cmd+Q / Dock 退出）
	Activate        func()                // 二次启动唤起
	NewWindow       func(url string)      // window.open / _blank：转系统浏览器
	WantCloseToTray func() bool           // 关窗是否驻留托盘（设置页运行期可改，每次关窗现问）
}

// PanelCallbacks 右栏浏览器面板的事件回调（CreatePanel 注册；回调发生在
// 主线程的 WKNavigationDelegate 回调栈上——只做登记与非阻塞投递，不做文件
// IO 或阻塞等待）。nil 字段＝不关心该事件。类型与平台实现分离（同 Handlers）。
type PanelCallbacks struct {
	NavDone      func(url, title string) // didFinish / didFail：导航收口
	ContentDied  func()                  // 面板 WebContent 死亡（Go 侧 reload 自愈）
	DownloadDone func(path string)       // 下载完成（path＝落盘路径）
	DownloadFail func(path, reason string)
}

// SnapshotOptions takeSnapshot 的参数（零值＝可视区，与旧行为完全一致）。
// 三个旋钮对应的能力：Rect 指定区域（整页截图靠它，先在页面里量
// scrollWidth/scrollHeight 再整幅传进来）、Width 等比缩放输出宽、
// AfterScreenUpdates 先等一轮渲染（macOS 10.15+）。
// 定义在共用文件里：无壳构建（CGO_ENABLED=0）的桩也要用同一个类型。
type SnapshotOptions struct {
	Rect               *[4]float64 // CSS 点矩形 {x,y,宽,高}，原点＝文档左上
	Width              float64     // 输出宽（点）；0＝按屏幕 scale 原尺寸
	AfterScreenUpdates bool
}

// PanelResult 面板异步动作（evaluateJavaScript / takeSnapshot）的回执。
// Err=true 时 Value 是错误描述；成功时 Value 是 JSON 值文本（eval）或空、
// Data 是 PNG 字节（snapshot）。
type PanelResult struct {
	Err   bool
	Value string
	Data  []byte
}
