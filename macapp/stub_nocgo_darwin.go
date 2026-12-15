//go:build darwin && !cgo

package macapp

import "fmt"

// darwin + CGO_ENABLED=0 的兜底桩：无壳纯引擎构建（旧打包Mac版.py 的
// 交叉编译路径）不带 ObjC 桥——runDesktop 进到 Init 即可读到这条说明，
// 浏览器形态（-browser / 默认无 desktopDefault）不受影响。

func SetHandlers(h Handlers) {}

func Init() error {
	return fmt.Errorf("本二进制为无壳构建（CGO_ENABLED=0），不含 macOS 桌面窗口；请用带壳版本或 -browser 浏览器形态")
}

func CreateMainWindow(title string, x, y, w, h float64) (int64, int64, error) {
	return 0, 0, fmt.Errorf("本二进制为无壳构建，不含 macOS 桌面窗口")
}

func LoadURL(wv int64, url string) {}
func Reload(wv int64)              {}
func EvalJS(wv int64, js string)   {}
func PageURL(wv int64) string      { return "" }
func PageTitle(wv int64) string    { return "" }
func ShowMainWindow(win int64)     {}
func HideWindow(win int64)         {}
func DestroyWindow(win int64)      {}
func RequestStop()                 {}
func Run()                         {}
func SetupTray(iconPath string)    {}
func TeardownTray()                {}
func WatchActivate(name string)    {}
func PostActivate(name string)     {}
func IsStdoutTTY() bool            { return true }
func DispatchAsync(f func())       { f() }

func WindowFrame(win int64) (float64, float64, float64, float64) { return 0, 0, 0, 0 }
func SetWindowFrame(win int64, x, y, w, h float64)               {}
func FrameOnScreen(x, y, w, h float64) bool                      { return false }

// 面板（右栏浏览器）桩：无壳构建没有 WKWebView，接口满足编译。实际路径上
// runDesktop 在 Init() 即失败退出，panelDispatch 不会置位，这些不会被调用。

func CreatePanel(storeUUID, blankJS string, cb PanelCallbacks) (int64, error) {
	return 0, fmt.Errorf("本二进制为无壳构建（CGO_ENABLED=0），不含 macOS 桌面浏览器面板")
}

func PanelCloseEvents(id int64)                                 {}
func PanelSetRect(id int64, x, y, w, h float64, visible bool)   {}
func PanelNavigate(id int64, url string)                        {}
func PanelNavAction(id int64, action int)                       {}
func PanelReload(id int64)                                      {}
func PanelURL(id int64) string                                  { return "" }
func PanelTitle(id int64) string                                { return "" }
func PanelClose(id int64)                                       {}
func PanelReleaseSync(id int64)                                 {}
func RemovePanelStore(uuid string)                              {}
func MainWvSize() (float64, float64)                            { return 0, 0 }

func PanelEvalJS(id int64, js string) (<-chan PanelResult, func()) {
	return make(chan PanelResult), func() {}
}

func PanelSnapshot(id int64) (<-chan PanelResult, func()) {
	return make(chan PanelResult), func() {}
}

func PanelSnapshotWith(id int64, o SnapshotOptions) (<-chan PanelResult, func()) {
	return make(chan PanelResult), func() {}
}

func PanelSetUpload(id int64, paths []string)              {}
func PanelClearUpload(id int64)                            {}
func PanelUploadState(id int64) (state, used, dropped int) { return 0, 0, 0 }

// 阶段三桩（真实事件合成/预授权/窗口截屏）：面板路径无壳构建到达不了
// （runDesktop 在 Init 即失败退出），签名满足编译即可。但 AxTrusted /
// HasGUISession 两个纯查询例外——它们被读守卫与桌面连接器守卫引用，无壳
// 构建也会到达（读文件、调 cua 不需要壳），取值见各自注释。

// AxTrusted 无壳构建查询不了真实授权状态：按未授权处理（fail closed）。
// 桌面连接器守卫会拒绝键鼠操作（宁可拒绝不可盲发误伤，2026-12-11 事故
// 的教训）；带壳构建（正式 mac 线）走 panel_darwin.go 的真实现。
func AxTrusted() bool { return false }

// ScreenCapturePreflight 无壳构建同样查询不了：按「未知」返回（granted 与
// known 都是 false）——/api/status 的系统权限区块显示「未知」而不是误报
// 未授权（与 AxTrusted 的 fail closed 区分：那是动作前置的守卫，宁可拒
// 执行；这是状态展示，误报「未授权」只会误导用户白跑一趟系统设置）。
func ScreenCapturePreflight() (granted, known bool) { return false, false }

// ScreenCaptureRequest 无壳构建同样发起不了真实申请：按「查不了」返回
//（known=false，前端按未知渲染，不误报被拒绝）。带壳构建走真实现。
func ScreenCaptureRequest() (granted, known bool) { return false, false }

// PermProbeSupported 无壳构建探测不可用：sysPermStatus 据此输出 supported:
// false，前端按「未知」渲染。
const PermProbeSupported = false

// HasGUISession 无壳构建（CGO_ENABLED=0）无法查询 CoreGraphics——保守按
// 「有 GUI」处理：读守卫退回 5 秒超时主防线（P0-1），不因本桩误拒已授权
// 路径。带壳构建（正式 mac 线）走 panel_darwin.go 的真实现。
func HasGUISession() bool { return true }

func PanelActivate(id int64) (<-chan PanelResult, func()) {
	return make(chan PanelResult), func() {}
}

func PanelClick(id int64, cssX, cssY, iw, ih float64) (<-chan PanelResult, func()) {
	return make(chan PanelResult), func() {}
}

func PanelInsertText(id int64, text string) error {
	return fmt.Errorf("本二进制为无壳构建（CGO_ENABLED=0），不支持面板输入")
}

func PanelSetGrants(id int64, grantsJSON string) {}

func PanelCaptureRect(cssX, cssY, cssW, cssH, iw, ih float64) (<-chan PanelResult, func()) {
	return make(chan PanelResult), func() {}
}
