package main

// 「快速问答」开关（SessionMeta.QuickChat，2026-12-23 起名「快速聊天」，
// 2026-12-28 更名）的验收测试：
//  1. 工具限制复用计划模式暂停名单（suspendedInPlan）——计划模式暂停的，快速
//     问答一样暂停（含 2026-12-28 补漏的 run_python / dispatch_sub /
//     mcp_call_tool / git_sync），只读探索类放行；不再有单独的快速问答白名单；
//  2. 环境快照：开=多「快速问答」三句（固定三句，防膨胀）、关=无；同状态逐字
//     稳定；除快速问答行外开关不改变快照其它任何一行；
//  3. 缓存硬约束（回归）：开 / 关快速问答，发给模型的**工具目录一字不差**——
//     工具目录与系统提示词不因开关变化（请求形状稳定、前缀缓存不受影响）。
//     老板对表的核心约束，防止将来被误改成目录裁剪；
//  4. 硬拦集成：开着快速问答时模型调 write → 工具结果是被拒话术、文件没落地；
//     对照组（关）同调用真执行；
//  5. PATCH 往返与迁移：quickChat 可开可关落库往返；quick_chat 列默认 0；
//  6. exit_plan_mode（同步）三条出路（2026-12-28 老板口述）：批准 → 退出
//     快速问答、直接按计划办事（不进计划模式）；给修改意见 → 退出快速问答、
//     进入计划模式修订；取消 → 留在快速问答。快速问答下 enter_plan_mode 报错；
//  7. 轮次上限（按轮不按次）：一条用户消息内最多 5 轮「带工具调用的模型响应」
//     （并行多个工具只算一轮）；第 4 轮在该轮最后一个工具结果后提醒「只剩最后
//     一轮机会」；满 5 轮后再发工具调用 → 整轮被拒（只告知、不掐断）。
//
// 假模型与请求体捕获仿 shares_test / audit_model_test 的既有套路；硬拦分支
// 与 PlanMode 同款（agent.go 执行链的 else-if 分支），这里走真实 RunAgent
// 路径，覆盖从模型工具调用到拒绝话术落库的整条链。

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// ① 快速问答复用计划模式暂停名单：同一函数（suspendedInPlan）判定，不再有
// 单独的快速问答白名单。含 2026-12-28 补漏的四个洞。
func TestQuickChatReusesPlanSuspendList(t *testing.T) {
	// 暂停（调了被拒）——快速问答与计划模式共用同一名单
	for _, name := range []string{
		"write", "edit", "run_command", "job_output", "job_list", "job_kill", "request_manager",
		"run_python", "dispatch_sub", "mcp_call_tool", "git_sync", // 2026-12-28 补漏（做得比计划模式晚的洞）
		"browser_open", "browser_click", "browser_screenshot", "computer_screenshot",
	} {
		if !suspendedInPlan("office", name) {
			t.Errorf("计划模式/快速问答应暂停 %s", name)
		}
	}
	// 放行（只读探索 + 交互 + 联网）
	for _, name := range []string{
		"web_search", "web_fetch", "read", "grep", "glob", "list_dir", "read_image",
		"ask_user_question", "exit_plan_mode", "progress_write",
	} {
		if suspendedInPlan("office", name) {
			t.Errorf("快速问答应放行 %s（只读探索类不该暂停）", name)
		}
	}
}

// ② 环境快照两态与稳定性。
func TestQuickChatEnvPromptTwoStates(t *testing.T) {
	a := &App{Cfg: &Config{Workspace: t.TempDir()}}

	off := a.envPrompt(&SessionMeta{Mode: "task"})
	if strings.Contains(off, "快速问答") {
		t.Fatalf("未开快速问答的会话不该带相关提示:\n%s", off)
	}

	on := a.envPrompt(&SessionMeta{Mode: "task", QuickChat: true})
	for _, want := range []string{
		"快速问答", "只读探索与联网搜索后快速回答，不动手",
		"web_search", "web_fetch", "exit_plan_mode",
		"5 轮工具调用", "第 4 轮", "快而短",
		"只有用户明确要你动手时", "用正文回答，不要提计划",
	} {
		if !strings.Contains(on, want) {
			t.Fatalf("开启后的环境快照应含 %q:\n%s", want, on)
		}
	}
	// 提示词就是三句（老板过目的精简版）——防将来又膨胀
	if n := strings.Count(on, "\n- 快速问答："); n != 3 {
		t.Fatalf("快速问答提示词应恰为 3 句，实得 %d 句:\n%s", n, on)
	}

	// 同一状态逐字稳定（开关不动其它行、不闪变）
	if again := a.envPrompt(&SessionMeta{Mode: "task", QuickChat: true}); again != on {
		t.Fatal("同一状态的环境快照应逐字稳定")
	}

	// 差异只限「快速问答」行：过滤后两态逐字相同（其余行毫发无损）
	filter := func(s string) string {
		var out []string
		for _, ln := range strings.Split(s, "\n") {
			if strings.Contains(ln, "快速问答") {
				continue
			}
			out = append(out, ln)
		}
		return strings.Join(out, "\n")
	}
	if filter(off) != filter(on) {
		t.Fatalf("除快速问答行外，开关不应改变快照其它行:\n--- off\n%s\n--- on\n%s", filter(off), filter(on))
	}
}

// ③ 缓存硬约束 + ④ 硬拦集成：一个假模型服务记录请求体；两个会话（关/开）各跑一轮，
// 模型都调 write 写各自文件——关的该执行、开的该被拒且文件不落地；
// 同时断言两次请求的 tools 目录一字不差（开/关不改变工具目录）。
func TestQuickChatToolCatalogUnchangedAndBlock(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]json.RawMessage
	reqN := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var parsed map[string]json.RawMessage
		if err := json.Unmarshal(b, &parsed); err == nil {
			mu.Lock()
			bodies = append(bodies, parsed)
			mu.Unlock()
		}
		mu.Lock()
		n := reqN
		reqN++
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		// 每会话两跳：第 1 跳（n=0 关、n=2 开）让模型调 write；第 2 跳收尾文本
		if n == 0 || n == 2 {
			file := "qc-off.txt"
			if n == 2 {
				file = "qc-on.txt"
			}
			args, _ := json.Marshal(map[string]string{"path": file, "content": "hello"})
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"type\":\"function\",\"function\":{\"name\":\"write\",\"arguments\":%q}}]}}]}\n\n", string(args))
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"好的\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)

	a := newCompactTestApp(t)
	a.initRuntime()
	a.sessLocks = map[string]*sync.Mutex{}
	a.Cfg.Workspace = t.TempDir()
	a.Cfg.Providers = []ProviderCfg{{ID: "fakep", Name: "假渠道", BaseURL: srv.URL,
		Models: []ModelCfg{{ID: "fake-m"}}}}

	mk := func(id string, quick bool) *SessionMeta {
		m := &SessionMeta{ID: id, Title: id, Mode: "task", Workspace: a.Cfg.Workspace,
			QuickChat: quick, CreatedAt: now(), UpdatedAt: now()}
		if err := a.Store.Create(m); err != nil {
			t.Fatalf("建会话 %s 失败: %v", id, err)
		}
		return m
	}
	off := mk("qc-off", false)
	on := mk("qc-on", true)

	if err := a.RunAgent(context.Background(), off, func(Event) {}); err != nil {
		t.Fatalf("关档会话 RunAgent 失败: %v", err)
	}
	if err := a.RunAgent(context.Background(), on, func(Event) {}); err != nil {
		t.Fatalf("开档会话 RunAgent 失败: %v", err)
	}

	// 缓存硬约束：两次请求的工具目录一字不差（开/关不改变请求形状）
	if len(bodies) < 4 {
		t.Fatalf("应捕获 4 个模型请求（两会话各两跳），实得 %d", len(bodies))
	}
	toolsOff := strings.TrimSpace(string(bodies[0]["tools"]))
	toolsOn := strings.TrimSpace(string(bodies[2]["tools"]))
	if toolsOff == "" || toolsOn == "" {
		t.Fatal("请求体应携带工具目录（tools 数组）")
	}
	if toolsOff != toolsOn {
		t.Fatalf("开/关快速问答不得改变工具目录（前缀缓存硬约束）:\n off=%s\n on =%s", toolsOff, toolsOn)
	}

	// 关档：write 真执行，文件落地
	if _, err := os.Stat(filepath.Join(a.Cfg.Workspace, "qc-off.txt")); err != nil {
		t.Fatalf("对照组（关）write 应真执行、文件应落地: %v", err)
	}
	// 开档：工具结果是被拒话术，文件不落地
	all, err := a.Store.RawMessagesAll(on.ID)
	if err != nil {
		t.Fatal(err)
	}
	blocked := false
	for _, msg := range all {
		if msg.Role != "tool" {
			continue
		}
		txt, _ := msg.Content.(string)
		if strings.Contains(txt, "快速问答状态下该工具不可用：write") {
			blocked = true
		}
	}
	if !blocked {
		t.Fatalf("开着快速问答时 write 应被硬拦（工具结果应为拒绝话术）:\n%s", dumpToolRows(t, a, on.ID))
	}
	if _, err := os.Stat(filepath.Join(a.Cfg.Workspace, "qc-on.txt")); !os.IsNotExist(err) {
		t.Fatalf("被拦的 write 不该落地文件（err=%v）", err)
	}
	// 关档的对照组工具结果里不应出现任何快速问答话术
	for _, msg := range allOf(t, a, off.ID) {
		if msg.Role == "tool" {
			txt, _ := msg.Content.(string)
			if strings.Contains(txt, "快速问答") {
				t.Fatalf("关档会话的工具结果不该出现快速问答话术: %s", txt)
			}
		}
	}
}

func allOf(t *testing.T, a *App, sid string) []*StoredMessage {
	t.Helper()
	all, err := a.Store.RawMessagesAll(sid)
	if err != nil {
		t.Fatal(err)
	}
	return all
}

func dumpToolRows(t *testing.T, a *App, sid string) string {
	t.Helper()
	var b strings.Builder
	for _, msg := range allOf(t, a, sid) {
		if msg.Role == "tool" {
			txt, _ := msg.Content.(string)
			b.WriteString("tool: " + txt + "\n")
		}
	}
	return b.String()
}

// ⑤ 迁移列：quick_chat 存在、NOT NULL 默认 0；新建会话默认关、开/关往返落库。
func TestQuickChatMigrationColumnAndRoundTrip(t *testing.T) {
	a := newCompactTestApp(t)

	rows, err := a.Store.db.Query(`PRAGMA table_info(sessions)`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			t.Fatal(err)
		}
		if name == "quick_chat" {
			found = true
			if notnull != 1 {
				t.Fatalf("quick_chat 应 NOT NULL")
			}
			if !dflt.Valid || dflt.String != "0" {
				t.Fatalf("quick_chat 默认值应为 0，实得 %+v", dflt)
			}
		}
	}
	if !found {
		t.Fatal("0019_session_quick_chat 迁移应加出 quick_chat 列")
	}

	m := &SessionMeta{ID: "qc-mig", Mode: "task", CreatedAt: now(), UpdatedAt: now()}
	if err := a.Store.Create(m); err != nil {
		t.Fatal(err)
	}
	if got, err := a.Store.Get(m.ID); err != nil || got.QuickChat {
		t.Fatalf("新建会话快速问答应默认关: %+v %v", got, err)
	}
	m.QuickChat = true
	if err := a.Store.SaveMeta(m); err != nil {
		t.Fatal(err)
	}
	if got, err := a.Store.Get(m.ID); err != nil || !got.QuickChat {
		t.Fatalf("开启后应读回 true: %+v %v", got, err)
	}
	m.QuickChat = false
	if err := a.Store.SaveMeta(m); err != nil {
		t.Fatal(err)
	}
	if got, err := a.Store.Get(m.ID); err != nil || got.QuickChat {
		t.Fatalf("关闭后应读回 false: %+v %v", got, err)
	}
}

// ⑤b PATCH 往返：HTTP 接口改 quickChat 落库并回显。
func TestQuickChatPatchRoundTrip(t *testing.T) {
	a := newCompactTestApp(t)
	a.initRuntime()
	a.sessLocks = map[string]*sync.Mutex{}

	m := &SessionMeta{ID: "qc-patch", Mode: "task", Workspace: a.Cfg.Workspace,
		CreatedAt: now(), UpdatedAt: now()}
	if err := a.Store.Create(m); err != nil {
		t.Fatal(err)
	}

	patch := func(v bool) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"quickChat": v})
		req := httptest.NewRequest("PATCH", "/api/sessions/"+m.ID, strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		a.Routes().ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("PATCH quickChat=%v 应 200，实得 %d: %s", v, rec.Code, rec.Body.String())
		}
		var got map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("响应不是 JSON: %v", err)
		}
		return got
	}

	// 注意：SessionMeta 的 json tag 带 omitempty——false 时字段从响应里省略，
	// 所以「关」的断言口径是「缺失或 false」，不是「必须显式为 false」。
	qc := func(m map[string]any) bool { v, _ := m["quickChat"].(bool); return v }
	got := patch(true)
	if !qc(got) {
		t.Fatalf("开启响应应回显 quickChat=true: %v", got)
	}
	if m2, err := a.Store.Get(m.ID); err != nil || !m2.QuickChat {
		t.Fatalf("开启应落库: %+v %v", m2, err)
	}
	got = patch(false)
	if qc(got) {
		t.Fatalf("关闭响应不该回显 quickChat=true: %v", got)
	}
	if m2, err := a.Store.Get(m.ID); err != nil || m2.QuickChat {
		t.Fatalf("关闭应落库: %+v %v", m2, err)
	}
}

// ⑥ exit_plan_mode（同步）在快速问答下的三条出路：批准 → 退出快速问答、直接
// 按计划办事（不进计划模式）；给修改意见 → 退出快速问答、进入计划模式修订；
// 取消 → 留在快速问答。走 runExitPlanMode 真实入口（审批卡经 a.questions 登记、
// resolveQuestion 作答）。
func TestQuickChatExitPlanThreeOutcomes(t *testing.T) {
	cases := []struct {
		name       string
		answer     string
		wantQuick  bool
		wantPlan   bool
		wantSubstr string
	}{
		{"批准退出快速问答不进计划模式", "__approve__", false, false, "已退出快速问答"},
		{"修改意见进计划模式", "先别动 A，只改 B", false, true, "进入计划模式"},
		{"取消留在快速问答", "__ignore__", true, false, "取消了这份计划"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newCompactTestApp(t)
			a.initRuntime()
			a.sessLocks = map[string]*sync.Mutex{}

			m := &SessionMeta{ID: "qc-exit", Mode: "task", Workspace: a.Cfg.Workspace,
				QuickChat: true, CreatedAt: now(), UpdatedAt: now()}
			if err := a.Store.Create(m); err != nil {
				t.Fatal(err)
			}
			outCh := make(chan string, 1)
			errCh := make(chan error, 1)
			go func() {
				tctx := &toolContext{ctx: context.Background(), app: a, sess: m, emit: func(Event) {}}
				out, err := runExitPlanMode(tctx, json.RawMessage(`{"plan":"# 计划\n整理 README"}`))
				outCh <- out
				errCh <- err
			}()
			var q *UserQuestion
			for i := 0; i < 500; i++ {
				a.permMu.Lock()
				for _, cand := range a.questions {
					if cand.SessionID == m.ID && cand.Kind == askKindPlan {
						q = cand
						break
					}
				}
				a.permMu.Unlock()
				if q != nil {
					break
				}
				time.Sleep(2 * time.Millisecond)
			}
			if q == nil {
				t.Fatal("等待 exit_plan_mode 计划审批卡登记超时")
			}
			if err := a.resolveQuestion(q.ID, tc.answer); err != nil {
				t.Fatalf("作答失败: %v", err)
			}
			if err := <-errCh; err != nil {
				t.Fatalf("runExitPlanMode 报错: %v", err)
			}
			out := <-outCh
			if !strings.Contains(out, tc.wantSubstr) {
				t.Fatalf("返回应含 %q: %s", tc.wantSubstr, out)
			}
			got, err := a.Store.Get(m.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.QuickChat != tc.wantQuick || got.PlanMode != tc.wantPlan {
				t.Fatalf("状态不符: quick=%v plan=%v（期望 quick=%v plan=%v）",
					got.QuickChat, got.PlanMode, tc.wantQuick, tc.wantPlan)
			}
		})
	}
}

// ⑦ 快速问答下 enter_plan_mode 直接报错、引导 exit_plan_mode（快速问答已经是
// 只读探索，无需再「进入」计划模式；批准进入还会破坏三选一互斥）。
func TestQuickChatEnterPlanModeRejected(t *testing.T) {
	m := &SessionMeta{ID: "qc-enter", Mode: "task", QuickChat: true}
	tctx := &toolContext{ctx: context.Background(), app: &App{}, sess: m, emit: func(Event) {}}
	_, err := runEnterPlanMode(tctx, json.RawMessage(`{"reason":"想先计划一下"}`))
	if err == nil || !strings.Contains(err.Error(), "exit_plan_mode") {
		t.Fatalf("快速问答下 enter_plan_mode 应报错并引导 exit_plan_mode，实得 %v", err)
	}
}

// ⑧ 轮次上限（按轮不按次）：一轮＝一次带工具调用的模型响应（并行多工具只算一
// 轮）；满 5 轮后再发工具调用整轮被拒（只告知、不掐断）；第 4 轮在该轮最后一个
// 工具结果后提醒「只剩最后一轮机会」。
func TestQuickChatRoundLimitByRounds(t *testing.T) {
	var mu sync.Mutex
	n := 0
	// 每跳的 write 计划：轮 1（2 个并行）/ 2（2 个）/ 3（1 个）/ 4（1 个）/ 5（1 个）/
	// 第 6 跳（满 5 轮后再来 → 被拒）/ 第 7 跳文本收尾。
	writes := [][]string{
		{"qc-r1-a.txt", "qc-r1-b.txt"},
		{"qc-r2-a.txt", "qc-r2-b.txt"},
		{"qc-r3.txt"},
		{"qc-r4.txt"},
		{"qc-r5.txt"},
		{"qc-r6.txt"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		i := n
		n++
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if i < len(writes) {
			var tcs []string
			for j, f := range writes[i] {
				args, _ := json.Marshal(map[string]string{"path": f, "content": "x"})
				tcs = append(tcs, fmt.Sprintf(`{"index":%d,"id":"c%d-%d","type":"function","function":{"name":"write","arguments":%q}}`,
					j, i, j, string(args)))
			}
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[%s]}}]}\n\n", strings.Join(tcs, ","))
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"好了\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)

	// 临时把 write 从暂停名单拿掉：本测试只验「按轮」计数与提醒（不改名单语义本身）
	delete(planSuspendedTask, "write")
	defer func() { planSuspendedTask["write"] = true }()

	a := newCompactTestApp(t)
	a.initRuntime()
	a.sessLocks = map[string]*sync.Mutex{}
	a.Cfg.Workspace = t.TempDir()
	a.Cfg.Providers = []ProviderCfg{{ID: "fakep", Name: "假渠道", BaseURL: srv.URL,
		Models: []ModelCfg{{ID: "fake-m"}}}}

	m := &SessionMeta{ID: "qc-round", Mode: "task", Workspace: a.Cfg.Workspace,
		QuickChat: true, CreatedAt: now(), UpdatedAt: now()}
	if err := a.Store.Create(m); err != nil {
		t.Fatal(err)
	}
	if err := a.RunAgent(context.Background(), m, func(Event) {}); err != nil {
		t.Fatalf("RunAgent 失败: %v", err)
	}

	// 前 5 轮共 7 个 write 真执行（轮 1 的 2 个并行只算一轮——按「次」算第 2 轮就该超了）；
	// 第 6 跳（满 5 轮后）被拒，第 6 个文件不落地。
	for _, f := range []string{"qc-r1-a.txt", "qc-r1-b.txt", "qc-r2-a.txt", "qc-r2-b.txt", "qc-r3.txt", "qc-r4.txt", "qc-r5.txt"} {
		if _, err := os.Stat(filepath.Join(a.Cfg.Workspace, f)); err != nil {
			t.Fatalf("应放行落地的 %s 不在: %v", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(a.Cfg.Workspace, "qc-r6.txt")); !os.IsNotExist(err) {
		t.Fatal("满 5 轮后的 write 不该落地")
	}

	all := allOf(t, a, "qc-round")
	capNote, lastNote := 0, 0
	for _, msg := range all {
		if msg.Role != "tool" {
			continue
		}
		txt, _ := msg.Content.(string)
		if strings.Contains(txt, "快速问答的工具调用已达到 5 轮上限") {
			capNote++
		}
		if strings.Contains(txt, "只剩最后一轮机会") {
			lastNote++
		}
	}
	if capNote != 1 {
		t.Fatalf("满 5 轮后应恰有 1 条上限拒绝（实得 %d）:\n%s", capNote, dumpToolRows(t, a, "qc-round"))
	}
	if lastNote != 1 {
		t.Fatalf("第 4 轮应恰有 1 条「只剩最后一轮」提醒（实得 %d）:\n%s", lastNote, dumpToolRows(t, a, "qc-round"))
	}
}
