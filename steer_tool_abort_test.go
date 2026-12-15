package main

// 插话遇到正在执行的工具（长命令）时的「宽限 → 打断 → 注入」验收测试
// （用户 2026-12-15 口径）：
//   - 长命令（sleep 30 秒）执行中插话 → 先等宽限（默认 5 秒），命令仍未结束
//     就取消当前工具步（与停止按钮同一套 ctx 取消，子进程整树终止）：进程真死、
//     工具结果带「用户插话，工具执行被中止」落库、插话注入、本轮继续调模型；
//   - 短命令（sleep 1 秒）执行中插话 → 宽限期内命令正常跑完，不打断，插话在
//     下一步调用模型前注入；
//   - 宽限期内插话被撤回/移出队列 → 到点不打断工具；
//   - 宽限期下限：宽限时间到了才打断，绝不提前（老板强调「一般情况能正常执行
//     完成」）。
//
// 打断链路走真实组件：executeRun → RunAgent → run_command（真子进程）→
// httptest 假网关（首请求返回工具调用，第二次请求返回完整回复）。

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// steerToolTestApp 建一套最小可跑的工具会话 App（假渠道回调由调用方给）。
func steerToolTestApp(t *testing.T, srvURL string) *App {
	t.Helper()
	a := newCompactTestApp(t)
	a.initRuntime()
	a.sessLocks = map[string]*sync.Mutex{}
	a.Cfg.Workspace = t.TempDir()
	a.Cfg.Providers = []ProviderCfg{{ID: "fakep", Name: "假渠道", BaseURL: srvURL,
		Models: []ModelCfg{{ID: "fake-m"}}}}
	a.Components = &ComponentRegistry{}
	return a
}

func mkSteerToolSession(t *testing.T, a *App, id string) *SessionMeta {
	t.Helper()
	m := &SessionMeta{ID: id, Title: "插话打断长命令测试", Mode: "task",
		Workspace: a.Cfg.Workspace, CreatedAt: now(), UpdatedAt: now()}
	if err := a.Store.Create(m); err != nil {
		t.Fatalf("建会话失败: %v", err)
	}
	a.appendMessage(m, TextMessage("user", "开始"))
	return m
}

// waitToolRunning 等「工具调用已落库、工具结果还没落库」的窗口（工具正在执行）。
func waitToolRunning(t *testing.T, a *App, sid string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		all, _ := a.Store.RawMessagesAll(sid)
		called, finished := false, false
		for _, msg := range all {
			if msg.Role == "assistant" && len(msg.ToolCalls) > 0 {
				called = true
			}
			if msg.Role == "tool" {
				finished = true
			}
		}
		if called && !finished {
			return
		}
		if finished {
			t.Fatal("没卡进工具执行窗口（工具已经跑完了）")
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("等不到工具执行窗口")
}

// TestSteerAbortsLongToolAfterGrace 长命令执行中插话 → 等满宽限（5 秒）后打断、
// 进程真被终止、插话注入、本轮继续。
func TestSteerAbortsLongToolAfterGrace(t *testing.T) {
	var mu sync.Mutex
	bodies := []string{}
	firstDone := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		n := len(bodies)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		if n == 1 {
			// 长命令：把自己 PID 写进工作区 pid.txt，然后睡 30 秒
			cmd := `$PID | Set-Content -Encoding ascii pid.txt; Start-Sleep -Seconds 30`
			args, _ := json.Marshal(map[string]any{"command": cmd, "timeout_sec": 60})
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_long\",\"function\":{\"name\":\"run_command\",\"arguments\":%q}}]}}]}\n\n", string(args))
			fmt.Fprint(w, "data: [DONE]\n\n")
			fl.Flush()
			close(firstDone)
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"长命令被打断后收到插话的完整回复\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	t.Cleanup(srv.Close)

	a := steerToolTestApp(t, srv.URL)
	m := mkSteerToolSession(t, a, "steerlong")
	run, ok := a.beginRun(m.ID)
	if !ok {
		t.Fatal("beginRun 失败")
	}
	go a.executeRun(m, run, nil)

	select {
	case <-firstDone:
	case <-time.After(10 * time.Second):
		t.Fatal("首请求迟迟未到")
	}
	// 等命令真正启动：pid.txt 写出且进程活着
	pidPath := filepath.Join(a.Cfg.Workspace, "pid.txt")
	deadline := time.Now().Add(15 * time.Second)
	var pid int
	for {
		raw, err := os.ReadFile(pidPath)
		if err == nil {
			if v, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && v > 0 && processAlive(v) {
				pid = v
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("长命令迟迟没开始执行（pid.txt 未生成或进程已死）")
		}
		time.Sleep(20 * time.Millisecond)
	}
	waitToolRunning(t, a, m.ID)

	steerAt := time.Now()
	a.pushPending(m.ID, "steer", "长命令别等了，听我说", "", "")

	// 宽限期内（1 秒后）命令应仍在运行：绝不能一插话就打断
	time.Sleep(1 * time.Second)
	if !processAlive(pid) {
		t.Fatalf("宽限期内命令就被打断了（应等满宽限 %v 才打断）", a.steerToolWait)
	}

	select {
	case <-run.done:
	case <-time.After(30 * time.Second):
		t.Fatal("执行体迟迟未收尾（插话没有打断长命令）")
	}
	elapsed := time.Since(steerAt)
	if elapsed < 4500*time.Millisecond {
		t.Fatalf("打断过早：插话后 %v 就收尾（默认宽限应为 5 秒）", elapsed)
	}
	if elapsed > 15*time.Second {
		t.Fatalf("打断过晚：插话后 %v 才收尾（默认宽限应为 5 秒）", elapsed)
	}

	// 强制打断要真把子进程停掉：命令进程必须已死
	dead := false
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if !processAlive(pid) {
			dead = true
			break
		}
	}
	if !dead {
		t.Fatalf("命令进程（pid=%d）仍在运行：强制打断没有真正终止子进程", pid)
	}

	all, err := a.Store.RawMessagesAll(m.ID)
	if err != nil {
		t.Fatalf("读历史失败: %v", err)
	}
	toolIdx, steerIdx, finalIdx := -1, -1, -1
	for i, msg := range all {
		txt, _ := msg.Content.(string)
		if msg.Role == "tool" {
			toolIdx = i
			if !strings.Contains(txt, "（用户插话，工具执行被中止）") {
				t.Errorf("被中止的工具结果应带插话打断标注, got %q", txt)
			}
		}
		if msg.Role == "user" && txt == "长命令别等了，听我说" {
			steerIdx = i
		}
		if msg.Role == "assistant" && strings.Contains(txt, "长命令被打断后收到插话的完整回复") {
			finalIdx = i
		}
		if strings.Contains(txt, "（会话被中断") {
			t.Errorf("插话打断不是用户停止，不该出现会话被中断标注: %q", txt)
		}
	}
	if toolIdx < 0 || steerIdx < 0 || finalIdx < 0 {
		t.Fatalf("历史不完整：工具结果=%d 插话=%d 完整回复=%d", toolIdx, steerIdx, finalIdx)
	}
	if !(toolIdx < steerIdx && steerIdx < finalIdx) {
		t.Errorf("落库顺序不对：工具结果(%d) → 插话(%d) → 完整回复(%d)", toolIdx, steerIdx, finalIdx)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) < 2 {
		t.Fatalf("假网关只收到 %d 次请求，打断后应继续调模型", len(bodies))
	}
	if !strings.Contains(bodies[1], "长命令别等了，听我说") {
		t.Errorf("第二次模型请求没有带上插话内容")
	}
	if !strings.Contains(bodies[1], "（用户插话，工具执行被中止）") {
		t.Errorf("第二次模型请求没有让模型看到工具被插话打断")
	}
	t.Logf("长命令插话打断：等 %v 打断 → 进程 %d 已终止 → 工具带标注落库 → 插话注入 → 继续完成 ✓", elapsed.Round(100*time.Millisecond), pid)
}

// TestSteerKeepsShortToolRunning 短命令（1 秒）执行中插话 → 宽限期内正常跑完、
// 不打断，插话在下一步调用模型前注入。
func TestSteerKeepsShortToolRunning(t *testing.T) {
	var mu sync.Mutex
	bodies := []string{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		n := len(bodies)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		if n == 1 {
			cmd := `Start-Sleep -Seconds 1; Write-Output short-cmd-finished`
			args, _ := json.Marshal(map[string]any{"command": cmd, "timeout_sec": 30})
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_short\",\"function\":{\"name\":\"run_command\",\"arguments\":%q}}]}}]}\n\n", string(args))
			fmt.Fprint(w, "data: [DONE]\n\n")
			fl.Flush()
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"短命令跑完后收到插话的完整回复\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	t.Cleanup(srv.Close)

	a := steerToolTestApp(t, srv.URL)
	if a.steerToolWait != steerToolWaitDefault {
		t.Fatalf("默认宽限应为 %v，got %v", steerToolWaitDefault, a.steerToolWait)
	}
	m := mkSteerToolSession(t, a, "steershort")
	run, ok := a.beginRun(m.ID)
	if !ok {
		t.Fatal("beginRun 失败")
	}
	go a.executeRun(m, run, nil)

	waitToolRunning(t, a, m.ID)
	steerAt := time.Now()
	a.pushPending(m.ID, "steer", "短命令期间的插话", "", "")

	select {
	case <-run.done:
	case <-time.After(20 * time.Second):
		t.Fatal("执行体迟迟未收尾")
	}
	// 没等满 5 秒宽限：短命令跑完（约 1-2 秒）就自然进入下一步
	if el := time.Since(steerAt); el > 4*time.Second {
		t.Fatalf("短命令场景不该等到宽限到点：插话后 %v 才收尾", el)
	}

	all, err := a.Store.RawMessagesAll(m.ID)
	if err != nil {
		t.Fatalf("读历史失败: %v", err)
	}
	toolIdx, steerIdx, finalIdx := -1, -1, -1
	for i, msg := range all {
		txt, _ := msg.Content.(string)
		if msg.Role == "tool" {
			toolIdx = i
			if strings.Contains(txt, "用户插话") {
				t.Errorf("短命令不该被打断（工具结果出现插话打断标注）: %q", txt)
			}
			if !strings.Contains(txt, "short-cmd-finished") {
				t.Errorf("短命令应完整执行完并拿到输出, got %q", txt)
			}
		}
		if msg.Role == "user" && txt == "短命令期间的插话" {
			steerIdx = i
		}
		if msg.Role == "assistant" && strings.Contains(txt, "短命令跑完后收到插话的完整回复") {
			finalIdx = i
		}
	}
	if toolIdx < 0 || steerIdx < 0 || finalIdx < 0 {
		t.Fatalf("历史不完整：工具结果=%d 插话=%d 完整回复=%d", toolIdx, steerIdx, finalIdx)
	}
	if !(toolIdx < steerIdx && steerIdx < finalIdx) {
		t.Errorf("落库顺序不对：工具结果(%d) → 插话(%d) → 完整回复(%d)", toolIdx, steerIdx, finalIdx)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) < 2 || !strings.Contains(bodies[1], "短命令期间的插话") {
		t.Errorf("第二次模型请求没有带上插话内容")
	}
	if !strings.Contains(bodies[1], "short-cmd-finished") {
		t.Errorf("第二次模型请求没有带上完整工具结果")
	}
}

// TestSteerRemovedWithinGraceDoesNotAbortTool 宽限期内把插话从队列移走（撤回/
// 编辑）：到点不打断工具，命令照常跑完。
func TestSteerRemovedWithinGraceDoesNotAbortTool(t *testing.T) {
	var mu sync.Mutex
	bodies := []string{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		n := len(bodies)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		if n == 1 {
			cmd := `Start-Sleep -Seconds 2; Write-Output keep-running-marker`
			args, _ := json.Marshal(map[string]any{"command": cmd, "timeout_sec": 30})
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_keep\",\"function\":{\"name\":\"run_command\",\"arguments\":%q}}]}}]}\n\n", string(args))
			fmt.Fprint(w, "data: [DONE]\n\n")
			fl.Flush()
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"命令正常跑完后收尾\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	t.Cleanup(srv.Close)

	a := steerToolTestApp(t, srv.URL)
	a.steerToolWait = 300 * time.Millisecond // 宽限缩短：确保计时器在命令跑完前到点
	m := mkSteerToolSession(t, a, "steerrm")
	run, ok := a.beginRun(m.ID)
	if !ok {
		t.Fatal("beginRun 失败")
	}
	go a.executeRun(m, run, nil)

	waitToolRunning(t, a, m.ID)
	pm := a.pushPending(m.ID, "steer", "发错了要撤回的插话", "", "")
	if !a.updatePending(m.ID, pm.ID, "remove") {
		t.Fatal("移除待发插话失败")
	}
	time.Sleep(600 * time.Millisecond) // 过了宽限时间，确认没有打断

	select {
	case <-run.done:
	case <-time.After(20 * time.Second):
		t.Fatal("执行体迟迟未收尾")
	}
	all, err := a.Store.RawMessagesAll(m.ID)
	if err != nil {
		t.Fatalf("读历史失败: %v", err)
	}
	gotTool := ""
	for _, msg := range all {
		txt, _ := msg.Content.(string)
		if msg.Role == "tool" {
			gotTool = txt
		}
		if msg.Role == "user" && txt == "发错了要撤回的插话" {
			t.Errorf("已移出队列的插话不应落库")
		}
	}
	if strings.Contains(gotTool, "用户插话") {
		t.Errorf("插话已移出队列，工具不该被打断: %q", gotTool)
	}
	if !strings.Contains(gotTool, "keep-running-marker") {
		t.Errorf("命令应正常跑完并拿到输出, got %q", gotTool)
	}
}
