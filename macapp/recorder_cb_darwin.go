//go:build darwin && cgo

package macapp

/*
// 演示记录器回调的 //export 入口（cgo 规定使用 //export 的文件 preamble 只
// 能放声明不能放函数定义；原型与 recorder_darwin.go 的 extern 声明一致）。
//
// 回调纪律（与 callback_darwin.go 同源）：goRecTapEvent 跑在 tap 线程、
// goRecAudioFrame 跑在 AVAudioEngine 渲线程——都是系统原生回调栈，panic
// 冒出去＝整进程无声死亡，就地兜住落日志；回调内只做拷贝 + 非阻塞转发。
extern void goRecTapEvent(int kind, int a, int x, int y);
extern void goRecAudioFrame(float* data, int frames, int channels, double rate);
*/
import "C"

import (
	"log"
	"runtime/debug"
)

// goRecTapEvent tap 线程上的键鼠事件投递（拷贝 + 非阻塞转发）。
//
//export goRecTapEvent
func goRecTapEvent(kind, a, x, y C.int) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[macapp] 录制 tap 回调 panic（已兜住）: %v\n%s", r, debug.Stack())
		}
	}()
	recTapDispatch(int(kind), int(a), int(x), int(y))
}

// goRecAudioFrame 渲线程上的音频帧（C 缓冲在返回后即被释放，这里同步拷进 Go）。
//
//export goRecAudioFrame
func goRecAudioFrame(data *C.float, frames, channels C.int, rate C.double) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[macapp] 录音回调 panic（已兜住）: %v\n%s", r, debug.Stack())
		}
	}()
	recAudioDispatch(data, frames, channels, rate)
}
