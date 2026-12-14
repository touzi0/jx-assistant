//go:build windows

package main

// 键释放兜底的端到端验证（真实拉起隔离的 windows-mcp，不碰正在运行的实例
// ——python 子进程由本测试自己拉起、自己收掉）。
//
// 复现的场景就是用户反馈的那条链：
//   1. AI 操作电脑：MultiSelect 按住 Ctrl 逐点点击（进程内账本管理着这次
//      「按下」，正常收尾会由 finally 释放——这是 windows-mcp 自己的纪律）；
//   2. 中途进程死掉（这里直接强杀，等价于 rpc 超时崩溃/被系统回收）：账本
//      随进程蒸发，Ctrl 的「按下」留在系统会话状态里——这就是卡键；
//   3. Go 侧 rpc 断开走重试路径：mcpclient.shutdownLocked 先
//      releaseStuckKeysForce 抬掉遗留键、再杀进程重启重连；
//   4. 重试的 MultiSelect 正常执行并由账本自然释放。
// 断言钉三处：操作期间 Ctrl 确实处于按下（卡键前提成立）、链路走完后
// 修饰键全松开、desktopCalls 计数归零（没有把「进行中」状态漏在外面）。
//
// 默认跳过：会拉起 windows-mcp 进程、真点鼠标 20 下（MultiSelect 重试会
// 再跑一遍）、闪 AI 控制指示器。设 JX_E2E=1 且确信没人在用键鼠时才跑。
// 前置检查：跑之前所有修饰键/鼠标键都必须是松开状态（测试会真按 Ctrl——
// 用户此刻按着任何修饰键都会让断言失真，也会抬用户的键）。

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDesktopConnectorStuckKeyE2E(t *testing.T) {
	if os.Getenv("JX_E2E") == "" {
		t.Skip("设 JX_E2E=1 才跑（真拉起 windows-mcp、真点鼠标、闪控制指示器）")
	}
	// 用户正按着任何修饰键/鼠标键就不跑（真按 Ctrl + 抬键都会干扰用户）
	for _, group := range stuckKeyGroups {
		for _, vk := range group {
			if isDown(vk) {
				t.Skipf("测试开始时有修饰键处于按下（%s），跳过以免干扰", keyLogName(vk))
			}
		}
	}
	for _, b := range stuckMouseButtons {
		if isDown(b.vk) {
			t.Skip("测试开始时有鼠标键处于按下，跳过以免干扰")
		}
	}
	resetDesktopUseState()

	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	r := newTestMCPR(t)
	app := &App{Cfg: &Config{DataDir: t.TempDir(), SkillsDir: filepath.Join(wd, "技能")}, MCPServers: r}
	if err := app.materializeBuiltinMCP(); err != nil {
		t.Fatalf("释放内置连接器失败: %v", err)
	}
	if _, err := r.Test("windows-mcp"); err != nil {
		t.Fatalf("连接 windows-mcp 失败: %v", err)
	}
	defer r.ShutdownAll()

	// MultiSelect：按住 Ctrl 点 10 个左上角点位，每点间隔 0.5s（约 5s 的
	// 窗口供测试中途杀进程；点位选屏幕角落，只可能选中桌面图标，无害）
	locs := make([][2]int, 10)
	for i := range locs {
		locs[i] = [2]int{8, 8}
	}
	args, _ := json.Marshal(map[string]any{"press_ctrl": true, "locs": locs})

	type callResult struct {
		text string
		err  error
	}
	done := make(chan callResult, 1)
	go func() {
		text, _, err := r.CallToolByName(context.Background(), "windows-mcp", "MultiSelect", args)
		done <- callResult{text, err}
	}()

	// 等 Ctrl 按下、点击进行中（begin_call 的 visual ack + 首点之后）
	deadline := time.Now().Add(15 * time.Second)
	ctrlHeld := false
	for !ctrlHeld && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		ctrlHeld = isDown(vkCtrl) || isDown(vkLCtrl)
	}
	if !ctrlHeld {
		t.Fatal("15 秒内 MultiSelect 没有把 Ctrl 按下去——前置未成立，检查 windows-mcp 是否正常")
	}
	t.Log("MultiSelect 进行中：Ctrl 处于按下（AI 按键场景成立）")

	// 中途强杀连接器进程（账本随进程蒸发，Ctrl 留在系统里——用户反馈的卡键）
	r.mu.Lock()
	c := r.clients["windows-mcp"]
	r.mu.Unlock()
	if c == nil || c.cmd == nil || c.cmd.Process == nil {
		t.Fatal("拿不到 windows-mcp 的进程句柄")
	}
	pid := c.cmd.Process.Pid
	killChildTree(pid)
	t.Logf("已强杀 windows-mcp 进程树（PID %d）——账本蒸发，Ctrl 卡在系统状态里", pid)

	// 等调用链走完：rpc 断开 → shutdownLocked（releaseStuckKeysForce 先抬键）
	// → 重启重连 → 重试的 MultiSelect 正常跑完（账本自然释放）
	select {
	case res := <-done:
		if res.err != nil {
			t.Logf("MultiSelect 调用返回错误（预期内，进程被杀过）: %v", res.err)
		} else {
			t.Logf("MultiSelect 重试成功: %s", res.text)
		}
	case <-time.After(90 * time.Second):
		t.Fatal("MultiSelect 调用 90 秒未返回（重试链路卡死）")
	}

	// 终态断言：修饰键全松开 + 计数归零
	time.Sleep(300 * time.Millisecond) // 等最后的 up 事件落地
	for _, group := range stuckKeyGroups {
		for _, vk := range group {
			if isDown(vk) {
				t.Fatalf("链路收尾后 %s 仍处于按下——卡键没有被兜底清掉", keyLogName(vk))
			}
		}
	}
	if n := desktopCalls.Load(); n != 0 {
		t.Fatalf("链路收尾后 desktopCalls 应归零，实为 %d", n)
	}
	if !desktopUseRecent() {
		t.Log("desktopUse 打点仍在（正常，窗口期内）")
	}
	t.Log("端到端验证通过：中断产生的卡键被释放链路清干净，复制粘贴可用")
}

// desktopUseRecent 报告最近是否用过桌面连接器（E2E 断言用）。
func desktopUseRecent() bool {
	last := lastDesktopUseMS.Load()
	return last != 0 && time.Since(time.UnixMilli(last)) < releaseRecentWindow
}
