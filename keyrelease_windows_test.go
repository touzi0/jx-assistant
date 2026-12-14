//go:build windows

package main

// keyrelease 的针对性测试：
//   1. 判定逻辑（mock 探针）：让路、窗口、整组抬起、只抬按着的；
//   2. 真实 API 冒烟：真注入一个左 Ctrl 按下 → releaseHeldKeys 抬起 →
//      GetAsyncKeyState 验证清零（复现「AI 按下不抬起」→ 验证兜底确实能清）。
//      跑之前先确认所有修饰键都没被按着（用户正用键盘时跳过，避免把用户
//      自己按着的键抬了——与 vt_windows_test 同一条纪律）。

import (
	"slices"
	"testing"
	"time"
)

// swapProbes 把底层探针/注入换成假实现，返回还原函数。
func swapProbes(down map[int]bool) (ups *[]int, buttonUps *[]int, restore func()) {
	realIsDown, realUp, realBtnUp := isDown, sendKeyUp, sendButtonUp
	var keyUps, btnUps []int
	isDown = func(vk int) bool { return down[vk] }
	sendKeyUp = func(vk int) { keyUps = append(keyUps, vk) }
	sendButtonUp = func(f int) { btnUps = append(btnUps, f) }
	return &keyUps, &btnUps, func() { isDown, sendKeyUp, sendButtonUp = realIsDown, realUp, realBtnUp }
}

func resetDesktopUseState() {
	lastDesktopUseMS.Store(0)
	desktopCalls.Store(0)
}

func TestReleaseHeldKeysLiftsWholeModifierGroup(t *testing.T) {
	resetDesktopUseState()
	ups, _, restore := swapProbes(map[int]bool{vkCtrl: true}) // 只报通用 Ctrl 按着
	defer restore()
	released := releaseHeldKeys()
	// 通用+左+右三个 VK 都要发抬起：注入侧当初用哪个 VK 按下不可知
	for _, vk := range []int{vkCtrl, vkLCtrl, vkRCtrl} {
		if !slices.Contains(*ups, vk) {
			t.Fatalf("Ctrl 组应整组抬起，实际抬起: %v", *ups)
		}
	}
	if !slices.Contains(released, "Ctrl") {
		t.Fatalf("释放清单应含 Ctrl: %v", released)
	}
}

func TestReleaseHeldKeysSkipsUnheldGroups(t *testing.T) {
	resetDesktopUseState()
	ups, _, restore := swapProbes(map[int]bool{vkAlt: true})
	defer restore()
	releaseHeldKeys()
	for _, vk := range []int{vkCtrl, vkLCtrl, vkRCtrl, vkShift, vkLShift, vkRShift, vkLWin, vkRWin} {
		if slices.Contains(*ups, vk) {
			t.Fatalf("没按着的组不该被抬起: %v", *ups)
		}
	}
}

func TestReleaseHeldKeysMouseButtons(t *testing.T) {
	resetDesktopUseState()
	_, btnUps, restore := swapProbes(map[int]bool{vkLButton: true, vkRButton: true})
	defer restore()
	releaseHeldKeys()
	if !slices.Contains(*btnUps, mouseeventfLeftUp) || !slices.Contains(*btnUps, mouseeventfRightUp) {
		t.Fatalf("按着的鼠标键应抬起: %v", *btnUps)
	}
}

func TestReleaseStuckKeysYieldsToActiveDesktopCall(t *testing.T) {
	resetDesktopUseState()
	ups, _, restore := swapProbes(map[int]bool{vkCtrl: true})
	defer restore()
	noteDesktopUse()
	desktopCalls.Store(1)
	releaseStuckKeys("test")
	if len(*ups) != 0 {
		t.Fatalf("桌面调用进行中应让路（防打断 AI 自己按着的键）: %v", *ups)
	}
	// force 版不受计数限制（杀连接器进程路径：救的恰恰是这次调用按的键）
	releaseStuckKeysForce("test")
	if len(*ups) == 0 {
		t.Fatal("force 版应无视计数照常释放")
	}
}

func TestReleaseStuckKeysRespectsRecentWindow(t *testing.T) {
	resetDesktopUseState()
	ups, _, restore := swapProbes(map[int]bool{vkCtrl: true})
	defer restore()
	// 从未用过桌面连接器：此刻按着的键属于用户，不动
	releaseStuckKeys("test")
	if len(*ups) != 0 {
		t.Fatalf("无桌面使用记录时不应释放: %v", *ups)
	}
	// 打点后立刻释放（窗口内）
	noteDesktopUse()
	releaseStuckKeys("test")
	if len(*ups) == 0 {
		t.Fatal("窗口内应释放")
	}
}

func TestReleaseStuckKeysAllIgnoresWindow(t *testing.T) {
	resetDesktopUseState()
	ups, _, restore := swapProbes(map[int]bool{vkCtrl: true})
	defer restore()
	releaseStuckKeysAll("test") // 进程退出全清版：不看窗口
	if len(*ups) == 0 {
		t.Fatal("全清版应释放")
	}
}

// TestReleaseStuckKeysRealAPI 真实 API 冒烟：注入左 Ctrl 按下（不发抬起，
// 模拟 AI 中断留下的卡键）→ 释放 → GetAsyncKeyState 验证清零。
// 前提：跑测试时所有修饰键都处于松开（用户正打字则跳过，不抬用户的键）。
func TestReleaseStuckKeysRealAPI(t *testing.T) {
	realIsDown, realUp, realBtnUp := isDown, sendKeyUp, sendButtonUp
	restore := func() { isDown, sendKeyUp, sendButtonUp = realIsDown, realUp, realBtnUp }
	defer restore()
	resetDesktopUseState()
	// 用户此刻按着任何修饰键就不跑（真注入会抬用户的键）
	for _, group := range stuckKeyGroups {
		for _, vk := range group {
			if isDown(vk) {
				t.Skipf("测试开始时有修饰键处于按下（%s），跳过真实注入以免干扰", keyLogName(vk))
			}
		}
	}
	noteDesktopUse()
	// 注入一个「按下不抬起」的左 Ctrl——模拟 cua/windows-mcp 中断留下的卡键。
	// keybd_event 是 void API：LazyProc.Call 的第三返回值对它恒非 nil（errno 0
	// 被包装成 "operation completed successfully"），不能当失败判，忽略。
	// defer 先于注入注册：后面任何断言失败都必须把键清掉，不能让测试自己
	// 留下一个真卡键（这本身就是本次要修的事故形态）。
	defer func() { _, _, _ = procKeybdEvent.Call(vkLCtrl, 0, keyeventfKeyUp, 0) }()
	_, _, _ = procKeybdEvent.Call(vkLCtrl, 0, 0, 0)
	if !isDown(vkLCtrl) {
		t.Fatal("注入左 Ctrl 按下后应报告按下（否则冒烟前提不成立）")
	}
	releaseStuckKeysAll("test")
	if isDown(vkLCtrl) {
		t.Fatal("释放后左 Ctrl 仍处于按下状态——兜底没起作用")
	}
	if isDown(vkCtrl) {
		t.Fatal("释放后通用 Ctrl 状态未清")
	}
}

func TestWatchdogWindowGate(t *testing.T) {
	// 看门狗主循环不好直接测（常驻 goroutine），这里钉住它的门参数语义：
	// 窗口与阈值必须是正时长且鼠标阈值长于修饰键（误判代价不对称）。
	if stuckKeyWatchWindow <= 0 || stuckKeyPollEvery <= 0 {
		t.Fatal("看门狗窗口/轮询间隔必须为正")
	}
	if stuckKeyMouseThresh <= stuckKeyModThresh {
		t.Fatal("鼠标键阈值应长于修饰键（按住左键拖动是合法动作，误判代价更高）")
	}
	if releaseRecentWindow < stuckKeyWatchWindow {
		t.Fatal("粗粒度挂点窗口不应短于看门狗窗口（否则终态释放比看门狗更保守，语义不一致）")
	}
	_ = time.Second // 引用 time，避免单独调整常量类型时遗漏
}
