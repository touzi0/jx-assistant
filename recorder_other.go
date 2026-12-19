//go:build !windows && !darwin

package main

// 演示记录器的兜底空桩：全局键鼠监听、按事件截屏与麦克风录音的实现是
// Windows（recorder_windows.go）与 macOS（recorder_darwin.go，三个采集层经
// macapp 的 CGEventTap / ScreenCaptureKit / AVAudioEngine）的桌面形态；其余
// 平台起录请求如实报「当前平台不支持」（HTTP 端点经 recorderSupported 提前
// 拦下，模型侧不持有录制工具）。

import "fmt"

func recorderSupported() bool { return false }

func recorderStart(dir string) error {
	return fmt.Errorf("演示记录器仅支持 Windows/macOS 桌面（当前平台没有全局键鼠钩子、截屏与录音实现）；请让用户直接口述操作步骤")
}

func recorderStop() (*recorderStats, error) {
	return nil, fmt.Errorf("当前没有在录的演示记录（且当前平台不支持演示记录器）")
}

func recorderStatusText() string {
	return "当前平台不支持演示记录器（仅 Windows/macOS 桌面）。"
}

// recorderActiveInfo 非桌面平台恒为未在录（与真实现同签名，status 端点共用）。
func recorderActiveInfo() (bool, string) { return false, "" }
