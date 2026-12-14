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

// 阶段三桩（真实事件合成/预授权/窗口截屏）：无壳构建到达不了这些路径
// （runDesktop 在 Init 即失败退出），签名满足编译即可。

func AxTrusted() bool { return false }

func PanelActivate(id int64) (<-chan PanelResult, func()) {
	return make(chan PanelResult), func() {}
}

func PanelClick(id int64, cssX, cssY, iw, ih float64) (<-chan PanelResult, func()) {
	return make(chan PanelResult), func() {}
}

func PanelScroll(id int64, dx, dy float64) (<-chan PanelResult, func()) {
	return make(chan PanelResult), func() {}
}

func PanelInsertText(id int64, text string) error {
	return fmt.Errorf("本二进制为无壳构建（CGO_ENABLED=0），不支持面板输入")
}

func PanelSetGrants(id int64, grantsJSON string) {}

func PanelCaptureRect(cssX, cssY, cssW, cssH, iw, ih float64) (<-chan PanelResult, func()) {
	return make(chan PanelResult), func() {}
}
