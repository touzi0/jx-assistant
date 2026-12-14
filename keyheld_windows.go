//go:build windows

package main

// keyheld 的 Windows 半边：按需安装的低级键鼠钩子（WH_KEYBOARD_LL /
// WH_MOUSE_LL）+ 轮询探针 + 「只抬 AI 的键」的定向释放。
//
// 为什么钩子按需装而不是常驻（性能纪律）：LL 钩子是全系统输入的必经之路，
// 回调慢了系统会直接摘钩子；桌面戒备窗口（AI 用过电脑后的 2 分钟）之外，
// 系统里没有「AI 按键」这个事件源，钩子装着只会平白吃物理输入的回调。所以
// noteDesktopUse（每次桌面连接器调用打点）时 ensure、看门狗发现窗口已过时
// uninstall——钩子的生命期恰好罩住「AI 可能按键」的时段。
//
// 钩子回调纪律（同 recorder_windows.go 的先例）：只做 mutex 保护的 map 读写
// （微秒级），panic 就地 recover，绝不阻塞、绝不做注入。注入抬起（一键释放
// 自己发的 up）也会流经钩子，把账销掉——这正是想要的效果。

import (
	"log"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

// user32 的钩子/消息 proc 与 whKeyboardLL 等常量、kbdllHookStruct 等结构
// 复用 recorder_windows.go 的声明（同包），本文件不再重复。

// 账本槽名 → 修饰键组/鼠标键的映射（keyrelease_windows 的组反向索引：
// 一键释放按槽找到整组 VK 抬——注入侧当初用的哪个 VK 不可知，整组全发 up
// 最稳，对没按下的是无害空操作）。init 建：heldSlotRelease[group0] = 组。
var heldSlotRelease = map[string][]int{}

// heldVKSlot VK → 账本槽名（钩子事件与探针都归到逻辑槽；不在表里的 VK 是
// 普通键——不进账本）。
var heldVKSlot = map[int]string{}

// heldSlotVK 账本槽名 → 代表 VK（heldVKSlot 的反向表：记账时报 vk 字段用，
// 不做每次事件的线性查找）。
var heldSlotVK = map[string]int{}

func init() {
	for _, group := range stuckKeyGroups {
		heldSlotRelease[keyLogName(group[0])] = group
		heldSlotVK[keyLogName(group[0])] = group[0]
		for _, vk := range group {
			heldVKSlot[vk] = keyLogName(group[0])
		}
	}
	for _, b := range stuckMouseButtons {
		heldSlotRelease[keyLogName(b.vk)] = []int{b.vk}
		heldVKSlot[b.vk] = keyLogName(b.vk)
		heldSlotVK[keyLogName(b.vk)] = b.vk
	}
}

// heldMouseUpFlag 槽名 → 鼠标抬起事件标志（键盘组走 sendKeyUp，鼠标走标志）。
var heldMouseUpFlag = map[string]int{
	keyLogName(vkLButton): mouseeventfLeftUp,
	keyLogName(vkRButton): mouseeventfRightUp,
	keyLogName(vkMButton): mouseeventfMidUp,
}

// 鼠标抬起消息：左/右键复用 tray_windows.go 的 wmLButtonUp/wmRButtonUp；
// 中键 Up 各处都没定义（recorder 只有 Down 系列、tray 只用左右），这里补。
const wmMButtonUp = 0x0208

// ---------- 钩子回调（进程生命周期内只创建一次） ----------

var (
	heldKbdCbOnce sync.Once
	heldKbdCb     uintptr
	heldMouseCbOnce sync.Once
	heldMouseCb   uintptr
)

func heldKbdHookCallback() uintptr {
	heldKbdCbOnce.Do(func() {
		heldKbdCb = syscall.NewCallback(func(nCode int32, wParam uintptr, lParam unsafe.Pointer) uintptr {
			// 低级钩子回调跑在系统钩子线程的原生栈上：panic 冒出去＝整进程
			// 无声死亡（windowsgui 子系统）。就地兜住，兜住后返回 0＝事件继续传链。
			defer func() {
				if r := recover(); r != nil {
					log.Printf("[键账本] 键盘钩子回调 panic（已兜住）: %v", r)
				}
			}()
			if nCode >= 0 {
				switch wParam {
				case wmKeydown, wmSysKeydown, wmKeyup, wmSysKeyup:
					k := (*kbdllHookStruct)(lParam)
					name, ok := heldVKSlot[int(k.VkCode)]
					if !ok {
						break
					}
					injected := k.Flags&llkhfInjected != 0
					if wParam == wmKeyup || wParam == wmSysKeyup {
						noteHeldUp(name) // 抬起（注入或物理）一律销账
					} else if injected {
						noteHeldDown(name, int(k.VkCode), true) // 模拟按下：记账
					} else {
						noteHeldDown(name, int(k.VkCode), false) // 真实按下：记 user 账（只展示不报警）
					}
				}
			}
			r, _, _ := procCallNextHookEx.Call(0, uintptr(nCode), wParam, uintptr(lParam))
			return r
		})
	})
	return heldKbdCb
}

func heldMouseHookCallback() uintptr {
	heldMouseCbOnce.Do(func() {
		heldMouseCb = syscall.NewCallback(func(nCode int32, wParam uintptr, lParam unsafe.Pointer) uintptr {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("[键账本] 鼠标钩子回调 panic（已兜住）: %v", r)
				}
			}()
			if nCode >= 0 {
				switch wParam {
				case wmLButtonDown, wmRButtonDown, wmMButtonDown,
					wmLButtonUp, wmRButtonUp, wmMButtonUp:
					m := (*msllHookStruct)(lParam)
					var name string
					var down bool
					switch wParam {
					case wmLButtonDown:
						name, down = keyLogName(vkLButton), true
					case wmRButtonDown:
						name, down = keyLogName(vkRButton), true
					case wmMButtonDown:
						name, down = keyLogName(vkMButton), true
					case wmLButtonUp, wmRButtonUp, wmMButtonUp:
						down = false
						switch wParam {
						case wmLButtonUp:
							name = keyLogName(vkLButton)
						case wmRButtonUp:
							name = keyLogName(vkRButton)
						default:
							name = keyLogName(vkMButton)
						}
					}
					if name == "" {
						break
					}
					injected := m.Flags&llmhfInjected != 0
					if down && injected {
						noteHeldDown(name, heldSlotVK[name], true)
					} else if down {
						noteHeldDown(name, heldSlotVK[name], false)
					} else {
						noteHeldUp(name)
					}
				}
			}
			r, _, _ := procCallNextHookEx.Call(0, uintptr(nCode), wParam, uintptr(lParam))
			return r
		})
	})
	return heldMouseCb
}

// ---------- 钩子生命周期 ----------

var (
	heldHookRunning atomic.Bool // 钩子线程在跑（防重复装；卸载后可再装）
	heldHookTID     atomic.Uint32
)

// ensureHeldHooks 幂等装钩子（noteDesktopUse 每次打点都调，装着就是刷新）。
// CompareAndSwap 防并发打点起出两条钩子线程（两条钩子不仅重复记账，还会
// 让卸载只摘到一半）。
func ensureHeldHooks() {
	if !heldHookRunning.CompareAndSwap(false, true) {
		return
	}
	go func() {
		// 低级钩子要求安装线程有消息循环且保持存活（recorder 同款）；
		// withGuardedStack：Go 回调在原生栈上的深栈护栏（同主窗口与 recorder）。
		withGuardedStack(heldHookLoop)
	}()
}

func heldHookLoop() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	hKbd, _, err := procSetWindowsHookEx.Call(whKeyboardLL, heldKbdHookCallback(), 0, 0)
	if hKbd == 0 {
		log.Printf("[键账本] 安装键盘钩子失败（状态账本退化为轮询近似）: %v", err)
		heldHookRunning.Store(false)
		return
	}
	hMouse, _, err := procSetWindowsHookEx.Call(whMouseLL, heldMouseHookCallback(), 0, 0)
	if hMouse == 0 {
		procUnhookWindowsHookEx.Call(hKbd)
		log.Printf("[键账本] 安装鼠标钩子失败（状态账本退化为轮询近似）: %v", err)
		heldHookRunning.Store(false)
		return
	}
	tid, _, _ := procGetCurrentThreadID.Call()
	heldHookTID.Store(uint32(tid))
	var msg recMsg
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if r == 0 || r == ^uintptr(0) { // WM_QUIT 或 GetMessage 出错
			break
		}
	}
	procUnhookWindowsHookEx.Call(hMouse)
	procUnhookWindowsHookEx.Call(hKbd)
	heldHookRunning.Store(false)
}

// uninstallHeldHooks 卸钩子（看门狗发现戒备窗口已过时调）。钩子卸了账本
// 里未销的账由轮询继续兜（isDown 见不到按住即销账）。
func uninstallHeldHooks() {
	if !heldHookRunning.Load() {
		return
	}
	tid := heldHookTID.Load()
	if tid == 0 {
		return
	}
	procPostThreadMessageW.Call(uintptr(tid), wmQuit, 0, 0)
}

// ---------- 轮询探针 ----------

// probeHeldDown 返回「当前实际处于按下状态」的账本槽 → 代表 VK（看门狗周期
// 调，喂给 noteHeldPoll 合并）。
func probeHeldDown() map[string]int {
	down := map[string]int{}
	for _, group := range stuckKeyGroups {
		for _, vk := range group {
			if isDown(vk) {
				down[keyLogName(group[0])] = vk
				break
			}
		}
	}
	for _, b := range stuckMouseButtons {
		if isDown(b.vk) {
			down[keyLogName(b.vk)] = b.vk
		}
	}
	return down
}

// ---------- 定向释放 ----------

// releaseHeldAIKeys 只抬账本里 AI 的键（source != user——user 是用户物理按
// 着的，一键释放不碰）。账本里没有 AI 的键时退回全量探针兜底（用户点了
// 「一键释放」，卡键没解决比误抬一次更糟——与 f7a478fa 的 releaseHeldKeys
// 同语义）。返回实际出手的槽名。
func releaseHeldAIKeys() []string {
	heldMu.Lock()
	names := make([]string, 0, len(heldSlots))
	for name, s := range heldSlots {
		if s.Source != "user" {
			names = append(names, name)
		}
	}
	heldMu.Unlock()
	if len(names) == 0 {
		return releaseHeldKeys() // 全量兜底：账本没记到但物理状态仍卡着的键
	}
	var released []string
	for _, name := range names {
		if group, ok := heldSlotRelease[name]; ok {
			for _, vk := range group {
				sendKeyUp(vk)
			}
			released = append(released, name)
		} else if flag, ok := heldMouseUpFlag[name]; ok {
			sendButtonUp(flag)
			released = append(released, name)
		}
	}
	return released
}
