//go:build !darwin

package macapp

import (
	"fmt"
	"time"
)

// 非 darwin 兜底桩：主包只在 darwin 的 desktop_darwin.go 里 import 本包
// （ObjC 源码不受 build tag 控制，只能靠「不 import」隔离），这里的同名
// 符号只为了让 go build ./... / go vet 在其他平台扫到本包时不报缺符号。

func SetHandlers(h Handlers) {}

func Init() error { return fmt.Errorf("mac 桌面壳仅支持 macOS") }

func CreateMainWindow(title string, x, y, w, h float64) (int64, int64, error) {
	return 0, 0, fmt.Errorf("mac 桌面壳仅支持 macOS")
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

// 面板（右栏浏览器）桩：无壳构建没有 WKWebView，接口满足编译。

func CreatePanel(storeUUID, blankJS string, cb PanelCallbacks) (int64, error) {
	return 0, fmt.Errorf("本构建不含 macOS 桌面浏览器面板")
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

// 系统权限探测桩：非 darwin 没有这套概念（主包 sysperm_other.go 不 import
// 本包、路由也不注册）；这里只为包内符号完整，与 AxTrusted 桩同款。
func ScreenCapturePreflight() (granted, known bool) { return false, false }

// ScreenCaptureRequest 同上（主动申请形态的非 darwin 桩，仅为符号完整）。
func ScreenCaptureRequest() (granted, known bool) { return false, false }

const PermProbeSupported = false

// 演示记录器（操作录制器）的非 darwin 桩（仅为 go build ./... / go vet 在
// 其他平台扫到本包时不报缺符号；主包只在 darwin 的 recorder_darwin.go 里
// import 这些）。
const RecSupported = false

// RecTapEvent 类型定义（与 darwin cgo 实现同形；非 darwin 不会投递事件）。
type RecTapEvent struct {
	Kind, A, X, Y int
}

func RecTapStart(sink func(RecTapEvent)) error {
	return fmt.Errorf("操作录制器仅支持 macOS")
}

func RecTapStop() {}

func RecShotReset() {}

func RecShootScreen() ([]byte, int, int, error) {
	return nil, 0, 0, fmt.Errorf("操作录制器仅支持 macOS")
}

func RecMicStatus() int { return 0 }

func RecMicRequest(time.Duration) (bool, bool) { return false, false }

func RecAudioStart(onFrame func(inter []float32, channels int, rate float64)) error {
	return fmt.Errorf("操作录制器仅支持 macOS")
}

func RecAudioStop() {}

func RecKeyChar(keyCode uint32, shift, caps bool) string { return "" }

func RecFrontTitle() string { return "" }

func RecSecureInput() bool { return false }
