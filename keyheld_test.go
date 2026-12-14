package main

// keyheld 账本纯逻辑的针对性测试（跨平台）：记账归因（谁在按）、轮询合并的
// 窗口门、销账、签名 diff、查询 API 的形状。钩子与真注入的 Windows 测试在
// keyheld_windows_test.go（平台实现各管各的，账本语义在这里一次钉死）。

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func resetHeldState() {
	heldMu.Lock()
	heldSlots = map[string]*heldKeyInfo{}
	heldLastCal = nil
	heldMu.Unlock()
	desktopCalls.Store(0)
}

// 账本测试用的 VK 字面值（VK_* 常量在 keyrelease_windows.go 里是 Windows
// 专属，跨平台测试文件自带字面值：0x10 Shift / 0x11 Ctrl / 0x12 Alt）。

// TestHeldDownAttributesToDesktopCall 归因链：desktopCalls>0 且有最近调用
// 打点时，注入按下的键归到这次调用头上（连接器+工具+会话）。
func TestHeldDownAttributesToDesktopCall(t *testing.T) {
	resetHeldState()
	desktopCalls.Store(1)
	noteDesktopCall(&SessionMeta{ID: "s1", Title: "整理桌面"}, "windows-mcp", "MultiSelect")
	noteHeldDown("Ctrl", 0x11, true)
	keys := heldKeysData()
	if len(keys) != 1 || keys[0].Source != "windows-mcp" {
		t.Fatalf("注入按下应归因到进行中的桌面调用: %+v", keys)
	}
	if keys[0].Connector != "windows-mcp" || keys[0].Tool != "MultiSelect" ||
		keys[0].SessionID != "s1" || keys[0].SessionTitle != "整理桌面" {
		t.Fatalf("归因字段不完整: %+v", keys[0])
	}
}

// TestHeldDownInjectedNoCall 注入但没有我们的调用在跑 → 外部程序。
func TestHeldDownInjectedNoCall(t *testing.T) {
	resetHeldState()
	noteHeldDown("Ctrl", 0x11, true)
	keys := heldKeysData()
	if len(keys) != 1 || keys[0].Source != "injected" || !keys[0].Injected {
		t.Fatalf("无调用时注入应标 injected: %+v", keys)
	}
}

// TestHeldDownPhysicalIsUser 钩子确证的物理按下 → user（真实按键，只记账
// 供 API 透明，不算 AI 的）。
func TestHeldDownPhysicalIsUser(t *testing.T) {
	resetHeldState()
	noteHeldDown("Ctrl", 0x11, false)
	keys := heldKeysData()
	if len(keys) != 1 || keys[0].Source != "user" || keys[0].Injected {
		t.Fatalf("物理按下应记 user: %+v", keys)
	}
}

// TestHeldPollGatesByWindow 轮询合并的窗口门：窗口内记账（unknown）、
// 窗口外只销账不记账（用户物理打字不进 AI 账本）。
func TestHeldPollGatesByWindow(t *testing.T) {
	resetHeldState()
	noteHeldPoll(true, map[string]int{"Shift": 0x10})
	if keys := heldKeysData(); len(keys) != 1 || keys[0].Source != "unknown" {
		t.Fatalf("窗口内轮询首见应记 unknown: %+v", keys)
	}
	noteHeldPoll(false, map[string]int{})
	if keys := heldKeysData(); len(keys) != 0 {
		t.Fatalf("探针见不到按住应销账: %+v", keys)
	}
	noteHeldPoll(false, map[string]int{"Shift": 0x10}) // 窗口外：物理按住不记账
	if keys := heldKeysData(); len(keys) != 0 {
		t.Fatalf("窗口外不记账: %+v", keys)
	}
}

// TestHeldPollKeepsHookAccount 钩子先记的账（user 或注入）轮询不覆盖——
// 钩子比轮询准（能区分模拟/真实），后到的粗信息不许抹掉先到的细信息。
func TestHeldPollKeepsHookAccount(t *testing.T) {
	resetHeldState()
	noteHeldDown("Ctrl", 0x11, false) // 物理按下：user
	noteHeldPoll(true, map[string]int{"Ctrl": 0x11})
	keys := heldKeysData()
	if len(keys) != 1 || keys[0].Source != "user" {
		t.Fatalf("轮询不该覆盖钩子记的 user 账: %+v", keys)
	}
	noteHeldDown("Alt", 0x12, true) // 注入账
	noteHeldPoll(true, map[string]int{"Alt": 0x12})
	keys = heldKeysData()
	alt := findKey(keys, "Alt")
	if alt == nil || alt.Source != "injected" {
		t.Fatalf("轮询不该覆盖钩子记的注入账: %+v", keys)
	}
}

func findKey(keys []heldKeyInfo, name string) *heldKeyInfo {
	for i := range keys {
		if keys[i].Key == name {
			return &keys[i]
		}
	}
	return nil
}

// TestHeldUpClears 抬起销账（注入抬起与物理抬起都清——键不按了就是不按了）。
func TestHeldUpClears(t *testing.T) {
	resetHeldState()
	noteHeldDown("Ctrl", 0x11, true)
	noteHeldUp("Ctrl")
	if keys := heldKeysData(); len(keys) != 0 {
		t.Fatalf("抬起后应销账: %+v", keys)
	}
}

// TestHeldHeldMSComputedOnQuery HeldMS 按查询时刻现算（不落账），且账本
// 副本不被外部改动污染。
func TestHeldHeldMSComputedOnQuery(t *testing.T) {
	resetHeldState()
	noteHeldDown("Ctrl", 0x11, true)
	heldMu.Lock()
	heldSlots["Ctrl"].SinceMS = time.Now().Add(-2 * time.Second).UnixMilli()
	heldMu.Unlock()
	keys := heldKeysData()
	if len(keys) != 1 || keys[0].HeldMS < 1900 {
		t.Fatalf("HeldMS 应按查询时刻现算（约 2000ms）: %+v", keys)
	}
}

// TestHeldSignatureDiff 签名只看键集合与来源（heldMS 是时点值不参与——
// 否则 500ms 轮询每次都算变化，广播刷屏）。
func TestHeldSignatureDiff(t *testing.T) {
	resetHeldState()
	s1 := heldSignature()
	noteHeldDown("Ctrl", 0x11, true)
	s2 := heldSignature()
	if s1 == s2 {
		t.Fatal("键集合变化签名必须变")
	}
	if s3 := heldSignature(); s3 != s2 {
		t.Fatalf("纯时间推移不该改签名: %s vs %s", s2, s3)
	}
}

// TestHandleKeyboardHeldAPI 查询 API 的形状：keys + busy。
func TestHandleKeyboardHeldAPI(t *testing.T) {
	resetHeldState()
	noteHeldDown("Ctrl", 0x11, true)
	a := &App{}
	req := httptest.NewRequest("GET", "/api/keyboard/held", nil)
	rr := httptest.NewRecorder()
	a.handleKeyboardHeld(rr, req)
	if rr.Code != 200 {
		t.Fatalf("状态码 %d", rr.Code)
	}
	var body struct {
		Keys []heldKeyInfo `json:"keys"`
		Busy bool          `json:"busy"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是合法 JSON: %v", err)
	}
	if len(body.Keys) != 1 || body.Keys[0].Key != "Ctrl" {
		t.Fatalf("keys 应含 Ctrl: %s", rr.Body.String())
	}
	if body.Busy {
		t.Fatal("无桌面调用时 busy 应为 false")
	}
	if !strings.Contains(rr.Body.String(), `"source"`) {
		t.Fatal("响应应带 source 字段（前端与团子共用契约）")
	}
}
