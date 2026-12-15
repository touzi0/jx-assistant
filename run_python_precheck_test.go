package main

// run_python 沙箱必败路径预检（pySandboxPrecheck）的针对性测试：
//   ① COM 特征脚本（win32com/comtypes/pythoncom/xlwings/GetActiveObject/
//      ProgID 字符串）在 workspace-write / read-only 档秒回明确报错，指路
//      office_skill(kind=com) 的 com 通道——不再挂 60 秒超时让模型误判
//      「命令通道坏了」（2026-12-11 用户主诉的主场景）；
//   ② 浏览器/GUI 启动特征（webbrowser.open / os.startfile / 可执行名）同样
//      预拦并指路 browser_* / windows-mcp；
//   ③ com=true 与沙箱外档（full / 允许使用其他软件）不拦——那两条路
//      COM 与 GUI 都能跑；
//   ④ path 重跑同样被扫（脚本内容从盘上读）；
//   ⑤ 易混词不误拦：脚本自定义 dispatch() 函数、非 COM 的 New-Object。
// 预检在联网装配运行时之前，正例全部秒回、不依赖便携 Python；被放行的
// 反例会走到 ensureSkillRuntime——本机已装配时脚本真会跑，反例脚本一律无害。

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func precheckCall(t *testing.T, a *App, sess *SessionMeta, args map[string]any) (string, error) {
	t.Helper()
	raw, _ := json.Marshal(args)
	tctx := &toolContext{app: a, sess: sess, emit: func(Event) {}, ctx: context.Background()}
	return runPython(tctx, raw)
}

func TestRunPythonComPrecheckBlocked(t *testing.T) { // ①
	if !isWindowsRuntime {
		t.Skip("COM 预检仅 Windows（mac/Linux 无 COM，预拦与文案都不出现）")
	}
	a := newRunPyTestApp(t)
	sess := &SessionMeta{ID: "testpycom04abcdef", Workspace: a.Cfg.Workspace, Permission: permWorkspace}
	for _, code := range []string{
		"import win32com.client\nwin32com.client.Dispatch('Excel.Application')",
		"from comtypes.client import CreateObject\nCreateObject('Word.Application')",
		"import pythoncom\npythoncom.CoInitialize()",
		"import xlwings",
		"app = win32com.client.GetActiveObject('Excel.Application')",
		"EnsureDispatch('Ket.Application')",
		"PROG = 'KWPS.Application'",
	} {
		_, err := precheckCall(t, a, sess, map[string]any{"code": code, "name": "com_probe"})
		if err == nil || !strings.Contains(err.Error(), "[sandbox: COM automation blocked") {
			t.Fatalf("COM 特征脚本应被预拦（秒回明确报错）:\n%s\nerr=%v", code, err)
		}
		wantAll(t, err.Error(), "com 预检", "office_skill(kind=com)", "不要为跑 COM 申请 sandbox_permissions")
	}
}

func TestRunPythonLaunchPrecheckBlocked(t *testing.T) { // ②
	a := newRunPyTestApp(t)
	sess := &SessionMeta{ID: "testpycom05abcdef", Workspace: a.Cfg.Workspace, Permission: permWorkspace}
	for _, code := range []string{
		"import webbrowser\nwebbrowser.open('https://example.com')",
		"import os\nos.startfile(r'C:\\x\\报表.xlsx')",
		"import subprocess\nsubprocess.Popen(['msedge', '--version'])",
	} {
		_, err := precheckCall(t, a, sess, map[string]any{"code": code, "name": "launch_probe"})
		if err == nil || !strings.Contains(err.Error(), "[sandbox: browser/app launch blocked") {
			t.Fatalf("浏览器/GUI 启动特征脚本应被预拦:\n%s\nerr=%v", code, err)
		}
		// 出路②按平台断言：windows-mcp 指路只在 Windows 上出现（2026-12-13
		// 平台条件化后，mac/Linux 指路换成「请用户自己打开」）。
		openHint := "windows-mcp"
		if !isWindowsRuntime {
			openHint = "请用户自己打开"
		}
		wantAll(t, err.Error(), "启动预检", "browser_*", openHint, "run_in_background")
	}
}

func TestRunPythonPrecheckGating(t *testing.T) { // ③ + ⑤
	a := newRunPyTestApp(t)
	ws := a.Cfg.Workspace
	comCode := "import win32com.client\nwin32com.client.Dispatch('Excel.Application')"

	// ③ com=true：预检直接放行（不执行脚本，纯函数级验证）
	tctx := &toolContext{app: a, sess: &SessionMeta{ID: "s", Workspace: ws, Permission: permWorkspace},
		emit: func(Event) {}, ctx: context.Background()}
	if err := pySandboxPrecheck(tctx, comCode, "", true); err != nil {
		t.Fatalf("com=true 不应预拦: %v", err)
	}
	// ③ 沙箱外档（full / 允许使用其他软件）同样放行
	for _, sess := range []*SessionMeta{
		{ID: "s", Workspace: ws, Permission: permFull},
		{ID: "s", Workspace: ws, Permission: permWorkspace, Tools: []string{capUnsandboxed}},
	} {
		tc := &toolContext{app: a, sess: sess, emit: func(Event) {}, ctx: context.Background()}
		if err := pySandboxPrecheck(tc, comCode, "", false); err != nil {
			t.Fatalf("沙箱外档（%s）不应预拦: %v", sess.Permission, err)
		}
	}
	// ③ com=true 走 runPython 全链路：只读档在预检之前就被 com 通道的越权
	// 检查拒绝（顺序证明——预检不会替 com 通道报错）
	ro := &SessionMeta{ID: "testpycom06abcdef", Workspace: ws, Permission: permReadOnly}
	if _, err := precheckCall(t, a, ro, map[string]any{"code": comCode, "com": true}); err == nil ||
		!strings.Contains(err.Error(), "全电脑只读") {
		t.Fatalf("只读档 com 通道应被越权拒绝, got: %v", err)
	}

	// ⑤ 易混词不误拦：自定义 dispatch() 函数（小写、无 COM import/ProgID）；
	// 被放行后走到运行时装配——脚本无害（打印数字）。
	rw := &SessionMeta{ID: "testpycom07abcdef", Workspace: ws, Permission: permWorkspace}
	out, err := precheckCall(t, a, rw, map[string]any{
		"code": "def dispatch(x):\n    return x + 1\nprint(dispatch(2))", "name": "dispatch_ok"})
	if err != nil && strings.Contains(err.Error(), "blocked") {
		t.Fatalf("自定义 dispatch() 不应被误拦: %v", err)
	}
	_ = out // 装配了运行时的机器上执行输出 3；未装配的机器上报「运行时不可用」——都算放行
}

func TestRunPythonPrecheckPathRerun(t *testing.T) { // ④
	if !isWindowsRuntime {
		t.Skip("COM 预检仅 Windows（mac/Linux 无 COM，path 重跑的 COM 预拦不出现）")
	}
	a := newRunPyTestApp(t)
	sess := &SessionMeta{ID: "testpycom08abcdef", Workspace: a.Cfg.Workspace, Permission: permWorkspace}
	dir := filepath.Join(a.Cfg.Workspace, ".jxai", "tmp", sess.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "comdoc.py")
	if err := os.WriteFile(script, []byte("import win32com.client\nwin32com.client.Dispatch('Word.Application')"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := precheckCall(t, a, sess, map[string]any{"path": script}); err == nil ||
		!strings.Contains(err.Error(), "[sandbox: COM automation blocked") {
		t.Fatalf("path 重跑的 COM 脚本同样应被预拦, got: %v", err)
	}
}
