//go:build darwin && !cgo

package macapp

// 演示记录器（操作录制器）的无壳构建（CGO_ENABLED=0，旧打包Mac版.py 的
// 交叉编译路径）桩：三个采集层（CGEventTap / ScreenCaptureKit /
// AVAudioEngine）都要 ObjC 桥，无 cgo 时如实报不可用——RecSupported=false，
// 主包的端点/状态文案据此提前公告（对照 stub_nocgo_darwin.go 的整体语义：
// AxTrusted fail closed、ScreenCapturePreflight 按「未知」）。

import (
	"errors"
	"time"
)

const RecSupported = false

// RecTapEvent 类型定义（与 cgo 实现同形；无壳构建不会真的投递事件）。
type RecTapEvent struct {
	Kind, A, X, Y int
}

func RecTapStart(sink func(RecTapEvent)) error {
	return errors.New("本二进制为无壳构建（CGO_ENABLED=0），没有全局键鼠监听实现")
}

func RecTapStop() {}

func RecShotReset() {}

func RecShootScreen() ([]byte, int, int, error) {
	return nil, 0, 0, errors.New("本二进制为无壳构建（CGO_ENABLED=0），不支持截屏")
}

func RecMicStatus() int { return 0 }

func RecMicRequest(time.Duration) (bool, bool) { return false, false }

func RecAudioStart(onFrame func(inter []float32, channels int, rate float64)) error {
	return errors.New("本二进制为无壳构建（CGO_ENABLED=0），没有录音实现")
}

func RecAudioStop() {}

func RecKeyChar(keyCode uint32, shift, caps bool) string { return "" }

func RecFrontTitle() string { return "" }

func RecSecureInput() bool { return false }
