package main

// 「当前被 AI 按住的键」账本（keyrelease 系列的查询半边）。f7a478fa 的兜底是
// 「发现卡键就默默抬起」，本文件把同样的探测结果变成可查询、可推送、可一键
// 释放的状态——老板要「显示当前有哪些键被 AI 按住 + 让用户一键释放」。
//
// ⭐ 全软件统一（2026-12-12 老板口径「整个软件里头一起发现、一起管控」，
// 这是要钉死的语义，改任何一处前先对齐）：
//   - 账本是**进程级全局一份**（heldSlots 包级变量）——哪个会话、哪个工具按
//     的键都进同一本账，SessionID/SessionTitle/Connector/Tool 只是记账时的
//     归因标注（「谁按的」），不影响进不进账、更不影响释放范围；
//   - 钩子是 **WH_KEYBOARD_LL / WH_MOUSE_LL 系统级全局钩子**（所有进程的
//     输入事件流），装/卸的打点 noteDesktopUse 也是包级：任何会话用桌面连接
//     器都开同一个戒备窗口；
//   - 释放接口 **POST /api/keyboard/release 一键抬全局账本里所有 AI 的键**，
//     没有任何会话参数；四个粗粒度兜底挂点（run_end 等）同为本来的全局语义；
//   - 推送走 /api/events **全局事件流**（非会话流）：多窗口、任意页面、团子
//     组件收到的都是同一份全局状态。
//   已知精度限制（只影响标注、不影响范围）：多会话**同时**操作电脑时，归因
//   取「最近开始的那次调用」——键可能标成后启动的会话。
//
// 账本槽位与 keyrelease_windows 的兜底范围一致：7 个逻辑键（Ctrl/Shift/Alt/Win
// 左右双侧聚合 + 三个鼠标键）——卡键事故形态就是这些（普通字母键不会「持续
// 按住」卡系统输入状态，修饰键与拖拽键才会）。
//
// 三路信息源互补，各覆盖一方的盲区：
//   1. 低级钩子（按需装，见 keyheld_windows.go）：按下/抬起的精确时刻 +
//      LLKHF_INJECTED 标志——区分「模拟按下」与「真实按下」，钩子装着时最准；
//   2. 轮询合并（看门狗 500ms 周期顺手做，noteHeldPoll）：GetAsyncKeyState
//      首次见到按住即记账（起点为近似）、见不到按住即销账——兜「钩子装上
//      之前就按住的键」；记账仅限桌面戒备窗口内（窗口外用户物理打字是常态，
//      不进 AI 账本）；
//   3. 桌面调用打点（noteDesktopCall，mcp_call_tool 侧喂）：最近一次
//      cua/windows-mcp 调用的连接器/工具/会话——记账时 desktopCalls>0 就把
//      来源归到这次调用头上（「谁在按」的归因）。
//
// 来源（source）取值：连接器名（cua / windows-mcp——我们自己发的，最精确）、
// "injected"（钩子确证注入但没有我们的调用在跑——外部程序）、"unknown"（钩子
// 没看到按下事件——没装或装上之前按下的，可能是 AI 遗留也可能是用户）、
// "user"（钩子确证物理按下——真实按键，不是 AI 的，只记账供 API 透明展示，
// 前端不报警、一键释放不动它）。

import (
	"encoding/json"
	"log"
	"net/http"
	"sync"
	"time"
)

// heldKeyInfo 账本一条记录的对外形状（/api/keyboard/held 的 keys 元素、
// keyboard_held 广播的 Data.keys 元素——前端与团子组件共用的契约）。
type heldKeyInfo struct {
	Key          string `json:"key"`                    // 逻辑键名（Ctrl / Shift / Alt / Win / 鼠标左键…）
	VK           int    `json:"vk"`                     // 实际报按下的 VK（组内第一个按下的）
	SinceMS      int64  `json:"sinceMS"`                // 按住起点（unix 毫秒；钩子精确、轮询近似）
	HeldMS       int64  `json:"heldMS"`                 // 已按住时长（查询时刻现算）
	Injected     bool   `json:"injected"`               // 钩子确证是注入（模拟）按下
	Source       string `json:"source"`                 // cua / windows-mcp / injected / unknown / user
	Connector    string `json:"connector,omitempty"`    // 归因到的连接器（有则带）
	Tool         string `json:"tool,omitempty"`         // 归因到的工具名（有则带）
	SessionID    string `json:"sessionId,omitempty"`    // 归因到的会话 id（有则带）
	SessionTitle string `json:"sessionTitle,omitempty"` // 会话标题（前端展示用）
}

// desktopCall 最近一次桌面连接器调用的归因信息（noteDesktopCall 喂）。
type desktopCall struct {
	Connector    string
	Tool         string
	SessionID    string
	SessionTitle string
	StartedMS    int64
}

var (
	heldMu      sync.Mutex
	heldSlots   = map[string]*heldKeyInfo{} // 逻辑键名 → 账
	heldLastCal *desktopCall                // 最近一次桌面调用（nil = 从未）
)

// noteHeldDown 记一笔按下（钩子路径与轮询路径共用；injected = 钩子确证注入）。
// 槽已存在不覆盖（钩子先记的更准：物理按下先经钩子记成 user，轮询后见不改动；
// 注入先经钩子记账，轮询只在账上续命）。归因只在首次记账时做。
func noteHeldDown(name string, vk int, injected bool) {
	heldMu.Lock()
	defer heldMu.Unlock()
	if _, ok := heldSlots[name]; ok {
		return
	}
	s := &heldKeyInfo{Key: name, VK: vk, SinceMS: time.Now().UnixMilli(), Injected: injected}
	switch {
	case injected && desktopCalls.Load() > 0 && heldLastCal != nil:
		s.Source = heldLastCal.Connector
		s.Connector, s.Tool = heldLastCal.Connector, heldLastCal.Tool
		s.SessionID, s.SessionTitle = heldLastCal.SessionID, heldLastCal.SessionTitle
	case injected:
		s.Source = "injected"
	case !injected:
		s.Source = "user" // 调用方约定：injected=false 只来自钩子的物理事件
	}
	heldSlots[name] = s
}

// noteHeldUp 销账（钩子见到抬起事件：注入抬起或物理抬起都清——键不按了就是不按了）。
func noteHeldUp(name string) {
	heldMu.Lock()
	defer heldMu.Unlock()
	delete(heldSlots, name)
}

// noteHeldPoll 把探针见到的按住状态合并进账本（看门狗周期调用）：
//   - 记账（injected=false, source=unknown）仅限戒备窗口内（inWindow=true）；
//     窗口外用户物理按住是常态，不进 AI 账本；
//   - 销账任何时候都做（键抬了就是抬了，拖着旧账会误报）；
//   - 账上已有（钩子先记的，无论 user 还是注入）不覆盖。
func noteHeldPoll(inWindow bool, down map[string]int) {
	heldMu.Lock()
	defer heldMu.Unlock()
	for name := range heldSlots {
		if _, ok := down[name]; !ok {
			delete(heldSlots, name)
		}
	}
	if !inWindow {
		return
	}
	for name, vk := range down {
		if _, ok := heldSlots[name]; ok {
			continue
		}
		heldSlots[name] = &heldKeyInfo{Key: name, VK: vk,
			SinceMS: time.Now().UnixMilli(), Source: "unknown"}
	}
}

// noteDesktopCall 记最近一次桌面连接器调用（mcp_call_tool 执行侧打点）：
// 账本归因用「记账那一刻正在跑的调用」，这里只保留最新，不做调用栈。
func noteDesktopCall(sess *SessionMeta, connector, tool string) {
	c := &desktopCall{Connector: connector, Tool: tool, StartedMS: time.Now().UnixMilli()}
	if sess != nil {
		c.SessionID, c.SessionTitle = sess.ID, sess.Title
	}
	heldMu.Lock()
	heldLastCal = c
	heldMu.Unlock()
}

// heldKeysData 账本快照（heldMS 现算）。锁内组装，返回副本。
func heldKeysData() []heldKeyInfo {
	heldMu.Lock()
	defer heldMu.Unlock()
	now := time.Now().UnixMilli()
	out := make([]heldKeyInfo, 0, len(heldSlots))
	for _, s := range heldSlots {
		info := *s
		info.HeldMS = now - info.SinceMS
		out = append(out, info)
	}
	return out
}

// clearHeldSlots 清账（一键释放后调：键已抬，账不留）。
func clearHeldSlots() {
	heldMu.Lock()
	heldSlots = map[string]*heldKeyInfo{}
	heldMu.Unlock()
}

// heldSignature 账本内容签名（哪些键按住 + 各自来源）——广播去重的判据；
// heldMS 是时点值不参与（否则每 500ms 都算变化，广播刷屏）。
func heldSignature() string {
	heldMu.Lock()
	defer heldMu.Unlock()
	type kv struct{ Key, Source string; VK int }
	ks := make([]kv, 0, len(heldSlots))
	for _, s := range heldSlots {
		ks = append(ks, kv{s.Key, s.Source, s.VK})
	}
	b, _ := json.Marshal(ks)
	return string(b)
}

// broadcastHeldKeys 广播当前账本（键盘状态变化事件：keys 集合或来源变了才发）。
// a 为 nil（测试/未初始化）时跳过。
func (a *App) broadcastHeldKeys() {
	if a == nil {
		return
	}
	a.broadcast(Event{Type: "keyboard_held", Data: map[string]any{
		"keys": heldKeysData(),
		"busy": desktopUseActive(),
	}})
}

// handleKeyboardHeld 查「当前被按住的键」。
//
//	GET /api/keyboard/held → {"keys": [heldKeyInfo...], "busy": bool}
//
// busy = 有桌面连接器调用正在进行（此刻按住的键多半是 AI 正常操作状态，
// 前端据此不弹提示）。
func (a *App) handleKeyboardHeld(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"keys": heldKeysData(), "busy": desktopUseActive()})
}

// handleKeyboardRelease 一键释放：把账本里 AI 的键（source != user）全部抬起。
//
//	POST /api/keyboard/release → {"released": ["Ctrl", ...]}
//
// 用户手动点=意图明确：无视「桌面调用进行中让路」的防打断纪律（用户看到卡键
// 时多半没有调用在跑；真在跑也释放——打断一次操作比键一直卡着轻）。
// 账本为空时平台实现退回全量探针兜底（同 f7a478fa 的语义：用户点了释放，
// 卡键没解决比误抬一次更糟）。
func (a *App) handleKeyboardRelease(w http.ResponseWriter, r *http.Request) {
	released := releaseHeldAIKeys()
	clearHeldSlots()
	log.Printf("[键释放] 用户一键释放：已抬起 %v", released)
	a.broadcastHeldKeys()
	writeJSON(w, 200, map[string]any{"released": released})
}
