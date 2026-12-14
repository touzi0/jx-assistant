//go:build windows

package main

// AI 操作电脑（cua / windows-mcp 桌面连接器）后的「按键按下不抬起」兜底。
//
// 为什么需要（2026-12-12 多名用户反馈「开着 AI 数字助理就没法复制粘贴，
// 重启助理才好」的根因）：桌面连接器按住键的路径不止一条——cua 的
// foreground 模式用 SendInput 注入真实修饰键（上游二进制自己的错误文案就
// 承认 "modifier keys may still be held"）；windows-mcp 的 Shortcut/Type 走
// keybd_event 逐个发、drag/multi_select 靠进程内账本 finally 释放。任何一条
// 中途中断（调用超时、连接器进程被杀、上游重试失败）都会把「按下」留在
// 系统级输入状态里：keybd_event/SendInput 注入的按键状态属于整个登录会话，
// 注入进程死了状态还在，用户此后打 C 变 Ctrl+C、按啥都触发快捷键，只有
// 物理再按一次那个键或重启才清得掉。
//
// 兜底策略（刻意不做的事同样写清楚）：
//   - 不在每条 MCP 命令后释放：桌面连接器是常驻会话态（连着才能连续操作，
//     drag/multi_select 这类工具在多步之间会一直按住修饰键/鼠标键），每条
//     命令后一刀切抬起会把 AI 自己正按着的键打断。释放只放在粗粒度节点；
//   - 不改连接器进程的生命周期：不因为释放键去断开/重启连接器（保持会话态）；
//   - 释放只抬「当前仍处于按下状态」的修饰键与鼠标键：先查
//     GetAsyncKeyState 再出手，没卡键的机器零注入零副作用。注入的抬起事件
//     带系统 INJECTED 标志，语音组件与 windows-mcp 的钩子都会放行，不会
//     误触它们对物理输入的过滤。
//
// 挂点（全部满足「此刻没有桌面连接器调用在跑」才动手，防打断并行的会话）：
//   1. 一轮对话终态（runtime.go executeRun 收口：完成/停止/出错/传输中断）；
//   2. 停止看门狗硬终结（forceStopRun）；
//   3. MCP 连接器进程被杀前（mcpclient.shutdownLocked：rpc 失败/超时后的
//      重启路径，正是「进程死在按键中途」的最贴身位置，用 force 版）；
//   4. 进程退出收口（shutdownJobs，全清版）。
//
// 看门狗：AI 用过桌面连接器后的时间窗口内每 500ms 轮询，修饰键持续按住
// 超 3 秒、鼠标键超 15 秒即判为遗留并抬起。窗口外用户长按修饰键
// （游戏、输入法、Ctrl+滚轮缩放）不受任何影响——这是不装全局钩子也能
// 区分「AI 遗留」与「用户长按」的代价最小做法：误判只发生在「AI 刚操作
// 过电脑的 2 分钟内用户恰好长按修饰键 3 秒」，后果只是那一次长按被打断。

import (
	"log"
	"time"
)

var (
	procGetAsyncKeyState = user32.NewProc("GetAsyncKeyState")
	procKeybdEvent       = user32.NewProc("keybd_event")
	procMouseEvent       = user32.NewProc("mouse_event")
)

// 虚拟键码（Win32 VK_*，只列兜底用得到的）。
const (
	vkLButton = 0x01
	vkRButton = 0x02
	vkMButton = 0x04
	vkShift   = 0x10
	vkCtrl    = 0x11
	vkAlt     = 0x12
	vkLWin    = 0x5B
	vkRWin    = 0x5C
	vkLShift  = 0xA0
	vkRShift  = 0xA1
	vkLCtrl   = 0xA2
	vkRCtrl   = 0xA3
	vkLAlt    = 0xA4
	vkRAlt    = 0xA5
)

const (
	keyeventfKeyUp     = 0x0002
	mouseeventfLeftUp  = 0x0004
	mouseeventfRightUp = 0x0010
	mouseeventfMidUp   = 0x0020
)

// stuckKeyGroups 修饰键组：组内任一 VK 报告按下，就整组（通用+左+右）各发
// 一次抬起。注入侧当初用的可能是通用 VK 也可能是侧别 VK，状态表对几种写
// 法的落位不完全一致，整组全发一次 up 最稳；对没按下的键发 up 是无害空操作。
var stuckKeyGroups = [][]int{
	{vkCtrl, vkLCtrl, vkRCtrl},
	{vkShift, vkLShift, vkRShift},
	{vkAlt, vkLAlt, vkRAlt},
	{vkLWin, vkRWin},
}

// stuckMouseButtons 鼠标键：VK 状态 → 对应的抬起事件标志（drag 卡住左键
// 是 cua 二进制里明确存在的失败路径 "the button may still be held"）。
var stuckMouseButtons = []struct{ vk, upFlag int }{
	{vkLButton, mouseeventfLeftUp},
	{vkRButton, mouseeventfRightUp},
	{vkMButton, mouseeventfMidUp},
}

// 看门狗参数：窗口（AI 用过电脑后多久内保持戒备）、轮询间隔、阈值。
const (
	stuckKeyWatchWindow = 2 * time.Minute
	stuckKeyPollEvery   = 500 * time.Millisecond
	stuckKeyModThresh   = 3 * time.Second
	stuckKeyMouseThresh = 15 * time.Second
	// releaseRecentWindow 粗粒度挂点的窗口：一轮终态/杀连接器前，只在最近
	// 用过桌面连接器时才出手，防误抬用户此刻自己按着的键（与看门狗窗口
	// 分开取值：终态释放要兜「本轮刚用完」的确定场景，不需要两分钟那么长）。
	releaseRecentWindow = 10 * time.Minute
)

// 底层探针/注入是包级函数变量（不是纯函数）：单测里要替换成假实现——
// 生产实现直接读/写真实键状态，依赖「运行测试那一刻用户没在按键盘」，
// 见 vt_windows_test 的同类先例。
var (
	// isDown 查一个 VK 当前是否处于按下状态。GetAsyncKeyState 返回 SHORT，
	// 最高位（符号位）为「当前按住」。
	isDown = func(vk int) bool {
		r, _, _ := procGetAsyncKeyState.Call(uintptr(vk))
		return r&0x8000 != 0
	}
	// sendKeyUp 注入一次按键抬起（KEYEVENTF_KEYUP；扫描码 0 由系统按 VK 反查）。
	sendKeyUp = func(vk int) {
		_, _, _ = procKeybdEvent.Call(uintptr(vk), 0, keyeventfKeyUp, 0)
	}
	// sendButtonUp 注入一次鼠标按键抬起（位置用系统当前光标，抬按键状态不需要坐标）。
	sendButtonUp = func(upFlag int) {
		_, _, _ = procMouseEvent.Call(uintptr(upFlag), 0, 0, 0, 0)
	}
)

// releaseStuckKeys 抬起仍按着的修饰键与鼠标键（粗粒度挂点用）：
// 最近没用过桌面连接器不动；有桌面调用在跑则让路。
func releaseStuckKeys(reason string) { releaseStuckKeysIn(reason, false, false) }

// releaseStuckKeysForce 同上但无视正在进行的桌面调用——只在杀连接器进程的
// 路径用（mcpclient.shutdownLocked）：rpc 失败决定杀进程重启时，这次调用
// 的计数还没减，恰恰是它按住的键需要救。
func releaseStuckKeysForce(reason string) { releaseStuckKeysIn(reason, true, false) }

// releaseStuckKeysAll 全清版（进程退出收口用）：不看窗口不看计数——进程都
// 退出了，把按着的键清干净是最后一道，此刻用户物理按着键的概率趋近于零。
func releaseStuckKeysAll(reason string) { releaseStuckKeysIn(reason, true, true) }

func releaseStuckKeysIn(reason string, force, ignoreWindow bool) {
	if !force && desktopUseActive() {
		log.Printf("[键释放] %s：桌面连接器调用仍在进行，让路不释放", reason)
		return
	}
	last := lastDesktopUseMS.Load()
	if !ignoreWindow && (last == 0 || time.Since(time.UnixMilli(last)) > releaseRecentWindow) {
		return // 最近没让 AI 碰过电脑：此刻按着的键属于用户，不碰
	}
	released := releaseHeldKeys()
	if len(released) > 0 {
		log.Printf("[键释放] %s：已抬起遗留按键 %v（AI 操作电脑中断留下的按下状态）", reason, released)
	}
}

// releaseHeldKeys 把所有仍按着的修饰键/鼠标键抬起一遍，返回实际动了哪些。
func releaseHeldKeys() []string {
	var released []string
	for _, group := range stuckKeyGroups {
		held := false
		for _, vk := range group {
			if isDown(vk) {
				held = true
				break
			}
		}
		if !held {
			continue
		}
		for _, vk := range group {
			sendKeyUp(vk)
		}
		released = append(released, keyLogName(group[0]))
	}
	for _, b := range stuckMouseButtons {
		if !isDown(b.vk) {
			continue
		}
		sendButtonUp(b.upFlag)
		released = append(released, keyLogName(b.vk))
	}
	return released
}

// keyLogName 给日志用的键名（recorder_windows.go 的 vkName 是记录器私有的
// VK 全表，这里只要兜底涉及的几个）。
func keyLogName(vk int) string {
	switch vk {
	case vkCtrl:
		return "Ctrl"
	case vkShift:
		return "Shift"
	case vkAlt:
		return "Alt"
	case vkLWin, vkRWin:
		return "Win"
	case vkLButton:
		return "鼠标左键"
	case vkRButton:
		return "鼠标右键"
	case vkMButton:
		return "鼠标中键"
	}
	return "VK"
}

// startStuckKeyWatchdog 启动遗留键看门狗（NewApp 里起一次）。窗口外空转，
// 每 500ms 醒一次开销可忽略。同一周期顺带做键账本的轮询合并（keyheld.go：
// 记账/销账 + 戒备窗口外卸钩子 + 账本变化时广播给前端）。
func (a *App) startStuckKeyWatchdog() {
	go func() {
		held := map[int]time.Duration{} // vk → 已连续按住多久（窗口内累计）
		lastSig := ""                   // 上次账本签名（变化才广播，防 500ms 刷屏）
		for {
			time.Sleep(stuckKeyPollEvery)
			last := lastDesktopUseMS.Load()
			inWindow := last != 0 && time.Since(time.UnixMilli(last)) <= stuckKeyWatchWindow
			// 键账本轮询合并：窗口内记账（AI 调用进行中也记——那是 AI 正常
			// 操作态，API 查得到、前端按 busy 不报警）；窗口外只销账（用户
			// 物理打字不进 AI 账本）并把低级钩子卸掉（性能纪律）。
			if inWindow {
				noteHeldPoll(true, probeHeldDown())
			} else {
				noteHeldPoll(false, probeHeldDown())
				uninstallHeldHooks()
			}
			if sig := heldSignature(); sig != lastSig {
				lastSig = sig
				a.broadcastHeldKeys()
			}
			if !inWindow || desktopUseActive() {
				clear(held) // 窗口外或 AI 正在操作：按着的键不归我们管
				continue
			}
			watch := func(vk int, threshold time.Duration) {
				if !isDown(vk) {
					delete(held, vk)
					return
				}
				held[vk] += stuckKeyPollEvery
				if held[vk] >= threshold {
					sendKeyUp(vk)
					delete(held, vk)
					log.Printf("[键释放] 看门狗：修饰键 %s 按住超过 %v，判为 AI 遗留已抬起", keyLogName(vk), threshold)
				}
			}
			for _, group := range stuckKeyGroups {
				for _, vk := range group {
					watch(vk, stuckKeyModThresh)
				}
			}
			for _, b := range stuckMouseButtons {
				if !isDown(b.vk) {
					delete(held, b.vk)
					continue
				}
				held[b.vk] += stuckKeyPollEvery
				if held[b.vk] >= stuckKeyMouseThresh {
					sendButtonUp(b.upFlag)
					delete(held, b.vk)
					log.Printf("[键释放] 看门狗：鼠标键 %s 按住超过 %v，判为 AI 遗留已抬起", keyLogName(b.vk), stuckKeyMouseThresh)
				}
			}
		}
	}()
}
