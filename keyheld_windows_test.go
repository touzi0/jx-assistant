//go:build windows

package main

// keyheld Windows 半边的针对性测试：
//   1. 定向释放（mock 探针）：只抬账本里 AI 的键，user 的键不碰；账本空退全量；
//   2. 一键释放 API（httptest + mock 探针）：返回已释放清单、账清、广播可发；
//   3. 低级钩子真装/卸 + 真注入冒烟：keybd_event 注入 Ctrl 按下（钩子确证
//      injected）→ 账本出现 → 释放 → 账清。跑之前先确认修饰键都松开
//      （用户正用键盘时跳过——与 keyrelease_windows_test 同一条纪律）。

import (
	"encoding/json"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

// TestReleaseHeldAIKeysOnlyAIOnes 定向释放：AI 的键整组抬，user 的键不动。
func TestReleaseHeldAIKeysOnlyAIOnes(t *testing.T) {
	resetHeldState()
	resetDesktopUseState()
	ups, _, restore := swapProbes(map[int]bool{vkCtrl: true, vkShift: true})
	defer restore()
	noteHeldDown("Ctrl", vkCtrl, true)  // AI 注入按住
	noteHeldDown("Shift", vkShift, false) // 用户物理按住（钩子确证）
	released := releaseHeldAIKeys()
	if !slices.Contains(released, "Ctrl") {
		t.Fatalf("AI 的 Ctrl 应释放: %v", released)
	}
	if slices.Contains(released, "Shift") {
		t.Fatalf("用户物理按住的 Shift 不该被一键释放: %v", released)
	}
	for _, vk := range []int{vkCtrl, vkLCtrl, vkRCtrl} {
		if !slices.Contains(*ups, vk) {
			t.Fatalf("Ctrl 组应整组抬起（注入侧用的哪个 VK 不可知）: %v", *ups)
		}
	}
	for _, vk := range []int{vkShift, vkLShift, vkRShift} {
		if slices.Contains(*ups, vk) {
			t.Fatalf("Shift 组一个 up 都不该发: %v", *ups)
		}
	}
}

// TestReleaseHeldAIKeysFallback 账本空时退全量探针兜底（用户点了释放，
// 卡键没解决比误抬一次更糟——同 f7a478fa 的语义）。
func TestReleaseHeldAIKeysFallback(t *testing.T) {
	resetHeldState()
	resetDesktopUseState()
	ups, _, restore := swapProbes(map[int]bool{vkCtrl: true})
	defer restore()
	released := releaseHeldAIKeys()
	if !slices.Contains(released, "Ctrl") {
		t.Fatalf("账本空应退全量兜底释放 Ctrl: %v", released)
	}
	if !slices.Contains(*ups, vkCtrl) {
		t.Fatalf("兜底路径应实际注入抬起: %v", *ups)
	}
}

// TestHandleKeyboardReleaseAPI 一键释放接口：返回已释放清单 + 账清 +
// （无订阅者时）广播不 panic。
func TestHandleKeyboardReleaseAPI(t *testing.T) {
	resetHeldState()
	resetDesktopUseState()
	ups, _, restore := swapProbes(map[int]bool{vkCtrl: true})
	defer restore()
	noteHeldDown("Ctrl", vkCtrl, true)
	a := &App{}
	req := httptest.NewRequest("POST", "/api/keyboard/release", nil)
	rr := httptest.NewRecorder()
	a.handleKeyboardRelease(rr, req)
	if rr.Code != 200 {
		t.Fatalf("状态码 %d: %s", rr.Code, rr.Body.String())
	}
	var body struct {
		Released []string `json:"released"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是合法 JSON: %v", err)
	}
	if !slices.Contains(body.Released, "Ctrl") {
		t.Fatalf("released 应含 Ctrl: %s", rr.Body.String())
	}
	if keys := heldKeysData(); len(keys) != 0 {
		t.Fatalf("释放后账本应清空: %+v", keys)
	}
	if len(*ups) == 0 {
		t.Fatal("应实际注入抬起")
	}
}

// TestHeldHookRealAPISmoke 低级钩子真装/卸 + 真注入冒烟：装钩子 → keybd_event
// 注入左 Ctrl 按下（不发抬起，模拟 AI 卡键）→ 钩子线程把它记进账本（injected
// = true）→ 查询 API 确认 → 一键释放 → 账清 + 物理状态清零 → 卸钩子。
// 前提：跑测试时所有修饰键都松开（用户正打字则跳过——真注入会真的按 Ctrl）。
func TestHeldHookRealAPISmoke(t *testing.T) {
	realIsDown, realUp, realBtnUp := isDown, sendKeyUp, sendButtonUp
	restore := func() { isDown, sendKeyUp, sendButtonUp = realIsDown, realUp, realBtnUp }
	defer restore()
	resetHeldState()
	resetDesktopUseState()
	for _, group := range stuckKeyGroups {
		for _, vk := range group {
			if isDown(vk) {
				t.Skipf("测试开始时有修饰键处于按下（%s），跳过真实注入以免干扰", keyLogName(vk))
			}
		}
	}
	noteDesktopUse() // 打点顺带 ensure 钩子（生产路径同一入口）
	deadline := time.Now().Add(5 * time.Second)
	for !heldHookRunning.Load() || heldHookTID.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("5 秒内钩子没装上（heldHookLoop 起不来？）")
		}
		time.Sleep(20 * time.Millisecond)
	}
	defer uninstallHeldHooks()

	// 注入「按下不抬起」的左 Ctrl——模拟 AI 中断留下的卡键。defer 先于注入
	// 注册：断言失败也必须把键清掉，测试自己不留真卡键（学 keyrelease 冒烟）。
	defer func() { _, _, _ = procKeybdEvent.Call(vkLCtrl, 0, keyeventfKeyUp, 0) }()
	_, _, _ = procKeybdEvent.Call(vkLCtrl, 0, 0, 0)

	// 钩子线程异步记账：等账本出现 Ctrl（2 秒预算——钩子是消息泵驱动的，
	// 快机器毫秒级、慢机器留余量）
	found := false
	deadline = time.Now().Add(2 * time.Second)
	for !found && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		if k := findKey(heldKeysData(), "Ctrl"); k != nil && k.Injected {
			found = true
		}
	}
	if !found {
		t.Fatal("注入按下 2 秒内没进账本（钩子事件没到或记账失败）")
	}

	// 一键释放（真注入路径）：物理状态清零 + 账清
	a := &App{}
	req := httptest.NewRequest("POST", "/api/keyboard/release", nil)
	rr := httptest.NewRecorder()
	a.handleKeyboardRelease(rr, req)
	if rr.Code != 200 {
		t.Fatalf("一键释放失败: %d %s", rr.Code, rr.Body.String())
	}
	time.Sleep(150 * time.Millisecond) // 等抬起事件落地 + 钩子销账
	if isDown(vkLCtrl) || isDown(vkCtrl) {
		t.Fatal("释放后 Ctrl 仍处于按下——一键释放没起作用")
	}
	if keys := heldKeysData(); len(keys) != 0 {
		t.Fatalf("释放后账本应清空: %+v", keys)
	}
}
