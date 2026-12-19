package main

// run_python 工具桥的核心路径测试（不联网、不依赖便携 Python）：
//  1. token 生命周期：伪造 token 403；release 后真 token 也 403
//  2. 白名单：非白名单工具（browser_open）被拒且错误可读；白名单 read 成功
//  3. 回报归集：bridgeInterceptReport 命中收集表时吃掉回报（父会话零消息）、
//     jx.wait 语义（取走即清）；bridgeRelease 把未取走的转交父会话
//
// 端到端（真脚本 import jx、后台作业、子任务编排）走开发实例人工验收
//（见会话记录：编译并行开发版 → 浏览器发消息实测 P0/P1/P2）。

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newBridgeTestApp(t *testing.T) (*App, *SessionMeta, *httptest.Server) {
	t.Helper()
	a, m := newQueueTestApp(t)
	srv := httptest.NewServer(http.HandlerFunc(a.handleBridgeTool))
	t.Cleanup(srv.Close)
	// listenPort 只影响 jx.py 里写的地址；桥测试直接打 httptest 服务器
	return a, m, srv
}

func bridgePost(t *testing.T, srv *httptest.Server, token, tool string, args map[string]any) (int, map[string]any) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"token": token, "tool": tool, "args": args})
	resp, err := srv.Client().Post(srv.URL, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("桥请求失败: %v", err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// 桥 token 生命周期 + 工具范围（= 会话工具目录，不再有白名单）+ 递归深度限制。
func TestBridgeTokenAndWhitelist(t *testing.T) {
	a, m, srv := newBridgeTestApp(t)
	// 工作区放一个文件供 read 读
	ws := a.Cfg.Workspace
	target := filepath.Join(ws, "hello.txt")
	if err := os.WriteFile(target, []byte("桥测试正文"), 0o644); err != nil {
		t.Fatalf("准备文件失败: %v", err)
	}

	tc := &toolContext{app: a, sess: m}
	a.listenPort = 0                                            // 不影响本测试（jx.py 地址不由这里校验）
	key, bridgeDir, _, cleanup, err := a.bridgePrepare(tc, "") // 测试不依赖运行时就绪
	if err != nil {
		t.Fatalf("桥装配失败: %v", err)
	}
	if key == "" || bridgeDir == "" || cleanup == nil {
		t.Fatal("bridgePrepare 应返回 key、桥目录与收尾函数")
	}
	// jx.py 落在本次运行专属桥目录（不是会话脚本目录根，避免并发/嵌套互覆盖）且带端点路径
	py, rerr := os.ReadFile(filepath.Join(bridgeDir, "jx.py"))
	if rerr != nil || !strings.Contains(string(py), "/api/bridge/tool") {
		t.Fatalf("jx.py 未正确落盘: err=%v len=%d", rerr, len(py))
	}

	// 伪造 token → 403
	if code, _ := bridgePost(t, srv, "forged-token", "read", map[string]any{"path": filepath.Join(ws, "hello.txt")}); code != http.StatusForbidden {
		t.Fatalf("伪造 token 应 403，得到 %d", code)
	}

	// 拿真 token：从 bridgeTokens 表里取（bridgePrepare 不直接返回 token）
	a.bridgeMu.Lock()
	var token string
	for tk, bt := range a.bridgeTokens {
		if bt.key == key {
			token = tk
		}
	}
	a.bridgeMu.Unlock()
	if token == "" {
		t.Fatal("桥表里找不到刚装配的 token")
	}

	// 工具目录同源：browser_open 不再被白名单挡掉，而是走到能力门控（会话没开
	// 「操作浏览器」→ 与 AI 在对话里调 browser_open 得到同一条拒绝）
	_, out := bridgePost(t, srv, token, "browser_open", map[string]any{"url": "http://x"})
	if ok, _ := out["ok"].(bool); ok {
		t.Fatal("会话未开操作浏览器能力，browser_open 应被能力门控拒绝")
	}
	if s, _ := out["error"].(string); !strings.Contains(s, "操作浏览器") {
		t.Fatalf("应走到能力门控（报错提起「操作浏览器」）：%v", out["error"])
	}
	// 不在本会话工具目录里的工具：拒绝文案给出可用清单
	_, out = bridgePost(t, srv, token, "no_such_tool", map[string]any{})
	if s, _ := out["error"].(string); !strings.Contains(s, "不在当前会话") || !strings.Contains(s, "browser_open") {
		t.Fatalf("未知工具拒绝文案应列出本会话可用工具：%v", out["error"])
	}
	// _tools 列出的就是本会话工具目录（含 browser_* 与 run_python）
	_, out = bridgePost(t, srv, token, "_tools", map[string]any{})
	if arr, _ := out["result"].([]any); len(arr) == 0 {
		t.Fatalf("_tools 应返回工具清单: %v", out)
	} else {
		joined := ""
		for _, it := range arr {
			if s, ok := it.(string); ok {
				joined += s + " "
			}
		}
		for _, want := range []string{"browser_open", "browser_click", "run_python", "dispatch_sub", "read"} {
			if !strings.Contains(joined, want) {
				t.Fatalf("_tools 缺 %s: %s", want, joined)
			}
		}
	}
	// 白名单内：read 成功读到文件
	_, out = bridgePost(t, srv, token, "read", map[string]any{"path": filepath.Join(ws, "hello.txt")})
	if ok, _ := out["ok"].(bool); !ok {
		t.Fatalf("read 应成功：%v", out)
	}
	if s, _ := out["result"].(string); !strings.Contains(s, "桥测试正文") {
		t.Fatalf("read 结果应含文件正文：%q", s)
	}

	// release 后再调 → 403；桥目录随收尾清掉
	cleanup()
	if code, _ := bridgePost(t, srv, token, "read", map[string]any{"path": filepath.Join(ws, "hello.txt")}); code != http.StatusForbidden {
		t.Fatalf("release 后 token 应失效（403），得到 %d", code)
	}
	if _, serr := os.Stat(bridgeDir); serr == nil {
		t.Fatal("release 后本次运行的桥目录应被清理")
	}
	// 幂等：再 release 不炸
	cleanup()
}

// run_python 递归深度：脚本里的桥 token 深度=1 时再调 run_python（tc.pyDepth=2）
// 必须在装配运行时之前被拒（无需真跑 Python）。
func TestBridgeRunPythonDepthLimit(t *testing.T) {
	a, m, srv := newBridgeTestApp(t)
	_, _, _, cleanup, err := a.bridgePrepare(&toolContext{app: a, sess: m}, "")
	if err != nil {
		t.Fatalf("桥装配失败: %v", err)
	}
	defer cleanup()
	a.bridgeMu.Lock()
	var tok *bridgeToken
	for _, bt := range a.bridgeTokens {
		tok = bt
	}
	tok.depth = pyMaxDepth // 模拟「脚本里已经套了一层 run_python」
	a.bridgeMu.Unlock()
	_, out := bridgePost(t, srv, tok.token, "run_python", map[string]any{"code": "print(1)"})
	if ok, _ := out["ok"].(bool); ok {
		t.Fatal("嵌套第 2 层 run_python 应被拒绝")
	}
	if s, _ := out["error"].(string); !strings.Contains(s, "嵌套层数已达上限") {
		t.Fatalf("拒绝文案应说明嵌套上限：%v", out["error"])
	}
}

// 解释器在可写位置：sitecustomize 正常落盘、boot 为空（直跑脚本形态）。
func TestBridgeWritableRuntimeSitecustomize(t *testing.T) {
	a, m, _ := newBridgeTestApp(t)
	tc := &toolContext{app: a, sess: m}
	rt := t.TempDir()
	bin := filepath.Join(rt, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatalf("建运行时布局失败: %v", err)
	}
	fakePy := filepath.Join(bin, "python3")
	if err := os.WriteFile(fakePy, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("伪造解释器失败: %v", err)
	}
	_, _, boot, cleanup, err := a.bridgePrepare(tc, fakePy)
	if err != nil {
		t.Fatalf("桥装配失败: %v", err)
	}
	defer cleanup()
	if boot != "" {
		t.Fatal("可写运行时应直跑脚本（boot 为空），不应走兜底入口")
	}
	b, rerr := os.ReadFile(filepath.Join(bridgeSiteDir(fakePy), "sitecustomize.py"))
	if rerr != nil || !strings.Contains(string(b), "JXPY_BRIDGE_DIR") {
		t.Fatalf("sitecustomize 未正确落盘: err=%v len=%d", rerr, len(b))
	}
}

// 解释器在只读位置（.app 包内基线 / 系统 python3 场景）：sitecustomize 写不进
// 不再静默——bridgePrepare 返回命令行兜底入口（jx-boot.py），并用真解释器
//（PATH 里的 python3）按 run_python 的注入方式实跑一次 boot+脚本：import jx
// 成功（jx.py 在桥目录、sys.path 已注入）且 sys.argv[0] 与直跑语义一致。
func TestBridgeReadOnlyRuntimeBoot(t *testing.T) {
	pyExe, lerr := exec.LookPath("python3")
	if lerr != nil {
		t.Skip("本机没有 python3，跳过实跑（兜底文件落盘断言仍执行）")
	}
	a, m, _ := newBridgeTestApp(t)
	tc := &toolContext{app: a, sess: m}
	// 伪造只读运行时布局：bin 目录 0555，bridgeSiteDir 解析到其下不可创建的
	// Lib/site-packages → MkdirAll 失败 → 兜底路径
	ro := t.TempDir()
	bin := filepath.Join(ro, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatalf("建只读布局失败: %v", err)
	}
	fakePy := filepath.Join(bin, "python3")
	if err := os.WriteFile(fakePy, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("伪造解释器失败: %v", err)
	}
	if err := os.Chmod(bin, 0o555); err != nil {
		t.Fatalf("锁只读失败: %v", err)
	}
	defer os.Chmod(bin, 0o755) // t.TempDir 清理需要写权限

	key, bridgeDir, boot, cleanup, err := a.bridgePrepare(tc, fakePy)
	if err != nil {
		t.Fatalf("只读运行时下桥装配不应失败（应走兜底）: %v", err)
	}
	defer cleanup()
	if key == "" || bridgeDir == "" {
		t.Fatal("bridgePrepare 应返回 key 与桥目录")
	}
	if boot == "" {
		t.Fatal("sitecustomize 写不进时应返回兜底入口（非空 boot）——静默丢掉 import jx 是本次要修的缺陷")
	}
	b, rerr := os.ReadFile(boot)
	if rerr != nil || !strings.Contains(string(b), "runpy") {
		t.Fatalf("兜底入口未正确落盘: err=%v len=%d", rerr, len(b))
	}

	// 实跑兜底通路：环境变量同 run_python 的命令行注入（boot 读它们注 sys.path）
	dir := pySessionDir(tc)
	script := filepath.Join(dir, "boot_check.py")
	code := "import jx, sys\nprint('JXOK ' + jx._URL)\nprint('ARGV0 ' + sys.argv[0])\n"
	if err := os.WriteFile(script, []byte(code), 0o644); err != nil {
		t.Fatalf("写测试脚本失败: %v", err)
	}
	cmd := exec.Command(pyExe, boot, script)
	cmd.Env = append(os.Environ(), "JXPY_SESSION_DIR="+dir, "JXPY_BRIDGE_DIR="+bridgeDir)
	out, cerr := cmd.CombinedOutput()
	if cerr != nil {
		t.Fatalf("兜底入口实跑失败: %v\n%s", cerr, out)
	}
	if !strings.Contains(string(out), "JXOK http://127.0.0.1:") {
		t.Fatalf("import jx 未生效（sys.path 注入失败）:\n%s", out)
	}
	if !strings.Contains(string(out), "ARGV0 "+script) {
		t.Fatalf("sys.argv[0] 应与直跑一致（runpy 语义）:\n%s", out)
	}
}

// 回报归集与释放转交：拦截吃掉回报 → wait 取走即清；未取走的由 release 转交。
func TestBridgeInterceptAndRelease(t *testing.T) {
	a, m, _ := newBridgeTestApp(t)
	tc := &toolContext{app: a, sess: m}
	key, _, _, cleanup, err := a.bridgePrepare(tc, "")
	if err != nil {
		t.Fatalf("桥装配失败: %v", err)
	}
	a.bridgeMu.Lock()
	var tok *bridgeToken
	for _, bt := range a.bridgeTokens {
		if bt.key == key {
			tok = bt
		}
	}
	a.bridgeMu.Unlock()

	sub := &SessionMeta{ID: "subbridge1", Title: "桥派测试子任务", Mode: "task",
		Workspace: a.Cfg.Workspace, CreatedAt: now(), UpdatedAt: now()}
	bw := &bridgeWait{subID: sub.ID, title: sub.Title, key: key, tok: tok,
		ready: make(chan struct{}), started: time.Now()}
	a.bridgeWaits[sub.ID] = bw

	before := countUserRows(t, a, m.ID)
	reportText := "【派发回报】任务会话「桥派测试子任务」本轮结束。\n…摘要…"
	if !a.bridgeInterceptReport(sub, reportText) {
		t.Fatal("收集表里的子任务应被拦截")
	}
	// 拦截吃掉回报：父会话不该有任何新消息
	if got := countUserRows(t, a, m.ID); got != before {
		t.Fatalf("拦截后父会话不应有新消息：before=%d after=%d", before, got)
	}
	// 取走即清（模拟 jx.wait 的取走语义：表项删除）；同会话再次拦截不再命中
	a.bridgeMu.Lock()
	delete(a.bridgeWaits, sub.ID)
	a.bridgeMu.Unlock()
	if a.bridgeInterceptReport(sub, reportText) {
		t.Fatal("wait 取走后表项应已清除，二次拦截不应命中")
	}

	// 未取走的：登记第二个子任务并拦截，release 后转交父会话
	sub2 := &SessionMeta{ID: "subbridge2", Title: "第二个子任务", Mode: "task",
		Workspace: a.Cfg.Workspace, CreatedAt: now(), UpdatedAt: now()}
	a.bridgeWaits[sub2.ID] = &bridgeWait{subID: sub2.ID, title: sub2.Title, key: key, tok: tok,
		ready: make(chan struct{}), started: time.Now()}
	if !a.bridgeInterceptReport(sub2, "第二份回报正文") {
		t.Fatal("第二个子任务应被拦截")
	}
	cleanup() // release：未取走回报转交（异步投递）
	waitRowsContain(t, a, m.ID, "第二份回报正文", 5*time.Second)
}

// ---------- 辅助 ----------

func countUserRows(t *testing.T, a *App, sid string) int {
	t.Helper()
	rows, err := a.Store.RawMessagesAll(sid)
	if err != nil {
		t.Fatalf("读历史失败: %v", err)
	}
	n := 0
	for _, r := range rows {
		if r.Role == "user" {
			n++
		}
	}
	return n
}

func waitRowsContain(t *testing.T, a *App, sid, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		rows, err := a.Store.RawMessagesAll(sid)
		if err == nil {
			for _, r := range rows {
				if s, ok := r.Content.(string); ok && strings.Contains(s, want) {
					return
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("等不到包含 %q 的消息行", want)
}
