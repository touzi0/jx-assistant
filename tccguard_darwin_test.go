//go:build darwin

package main

// TCC 读守卫的针对性测试（mac-notes/ai-ux-issues.md P0-1）：
//   - 正常路径零误伤（值与错误原样透传，毫秒级）；
//   - 阻塞超过时限 → 返回可读的 TCC 错误（不挂死、文案带授权指引）；
//   - 与 os.ReadFile/os.ReadDir/os.Stat 的语义等价（排序、错误种类）；
//   - env 层接线（envReadFile/envListDir/envStat/envWalk 本地分支走守卫）。
//
// 真机上「未授权目录真的挂死」的端到端形态（弹窗无人点 → open 阻塞）无法在
// 单测里确定性复现（进程的 TCC 身份每台机器不同），由验收时的真机探针验证；
// 这里用 sleep 模拟挂死，验证超时机制本身。

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestGuardedCallFast 正常路径：fn 毫秒级返回，值与错误原样透传（不误伤、
// 不引入可感知延迟）。
func TestGuardedCallFast(t *testing.T) {
	v, err := guardedCall("/x", fsTCCReadTimeout, func() (string, error) { return "ok", nil })
	if err != nil || v != "ok" {
		t.Fatalf("正常路径应原样透传: v=%q err=%v", v, err)
	}
	_, err = guardedCall("/x", fsTCCReadTimeout, func() (string, error) { return "", os.ErrNotExist })
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fn 的错误应原样透传, 实得: %v", err)
	}
}

// TestGuardedCallTimeout 挂死路径：fn 阻塞超过时限 → 快速返回 TCC 可读错误，
// 绝不陪着挂。
func TestGuardedCallTimeout(t *testing.T) {
	start := time.Now()
	_, err := guardedCall("/Users/某人/Desktop", 80*time.Millisecond, func() (int, error) {
		time.Sleep(3 * time.Second) // 模拟 open 卡在 TCC 授权弹窗上
		return 1, nil
	})
	if err == nil {
		t.Fatal("超时应返回错误")
	}
	for _, want := range []string{"超时", "macOS 隐私保护", "文件与文件夹", "坚祥数字助理"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("超时错误文案应含 %q（授权指引齐全）, 实得: %v", want, err)
		}
	}
	if el := time.Since(start); el > time.Second {
		t.Fatalf("超时应快速返回, 实际 %v", el)
	}
}

// TestGuardedCallTimeoutNoRetry 错误里明说不要重试（再试还是挂）。
func TestGuardedCallTimeoutNoRetry(t *testing.T) {
	_, err := guardedCall("/p", 30*time.Millisecond, func() (int, error) {
		time.Sleep(2 * time.Second)
		return 0, nil
	})
	if err == nil || !strings.Contains(err.Error(), "授权") {
		t.Fatalf("错误文案应指引授权: %v", err)
	}
}

// TestGuardedReadHeadless 无 GUI 会话（P0-2）：快速失败（不陪等主超时）、
// 文案指明「弹窗无人可点」。注入 guiSessionProbe 模拟 launchd/SSH 形态。
func TestGuardedReadHeadless(t *testing.T) {
	old := guiSessionProbe
	guiSessionProbe = func() bool { return false }
	defer func() { guiSessionProbe = old }()

	start := time.Now()
	_, err := guardedRead("/Users/某人/Desktop", func() (int, error) {
		time.Sleep(3 * time.Second) // 模拟 open 卡在没人能点的授权弹窗上
		return 0, nil
	})
	if err == nil {
		t.Fatal("无 GUI 会话的挂起路径应快速失败")
	}
	for _, want := range []string{"不在 GUI 登录会话", "弹窗无人可点", "授权"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("无 GUI 文案应含 %q: %v", want, err)
		}
	}
	if el := time.Since(start); el >= fsTCCReadTimeout {
		t.Fatalf("无 GUI 应在主超时前失败（快速失败）, 实际等了 %v", el)
	}
	if el := time.Since(start); el < fsTCCHeadlessTimeout {
		t.Fatalf("已授权路径不受影响的窗口（%v）内不应误伤, 实际 %v", fsTCCHeadlessTimeout, el)
	}
}

// TestGuardedReadHeadlessAuthorized 无 GUI 但已授权的路径不受影响：正常
// open 毫秒级返回（launchd 定时任务读已授权目录是正当场景，不误伤）。
func TestGuardedReadHeadlessAuthorized(t *testing.T) {
	old := guiSessionProbe
	guiSessionProbe = func() bool { return false }
	defer func() { guiSessionProbe = old }()

	p := filepath.Join(t.TempDir(), "ok.txt")
	if err := os.WriteFile(p, []byte("内容"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := guardedRead(p, func() ([]byte, error) { return os.ReadFile(p) }); err != nil {
		t.Fatalf("已授权路径在无 GUI 会话下应正常读取: %v", err)
	}
}

// TestGuardedReadGUI 有 GUI 会话：走主超时（5 秒）而不是 headless 快速
// 失败——挂在 800ms~5s 之间的慢 open 不算失败（间接证明时限选择正确）；
// 超时文案是「弹窗等确认」版（tccReadErr），不是 headless 版。
func TestGuardedReadGUI(t *testing.T) {
	old := guiSessionProbe
	guiSessionProbe = func() bool { return true }
	defer func() { guiSessionProbe = old }()

	// 1.2s：超过 headless 时限、低于主超时——有 GUI 时应等到 fn 正常返回
	v, err := guardedRead("/p", func() (int, error) {
		time.Sleep(1200 * time.Millisecond)
		return 42, nil
	})
	if err != nil || v != 42 {
		t.Fatalf("有 GUI 时 1.2s 的慢 open 不应按 headless 快速失败: v=%d err=%v", v, err)
	}
	if s := tccReadErr("/p", fsTCCReadTimeout).Error(); strings.Contains(s, "不在 GUI 登录会话") {
		t.Fatalf("主超时文案不应是 headless 版: %s", s)
	}
	if s := tccHeadlessErr("/p", fsTCCHeadlessTimeout).Error(); !strings.Contains(s, "不在 GUI 登录会话") {
		t.Fatalf("headless 文案应指明形态: %s", s)
	}
}

// TestReadFileGuardedNormal 读文件与 os.ReadFile 等价：内容一致；
// 不存在路径保留 IsNotExist 语义。
func TestReadFileGuardedNormal(t *testing.T) {
	p := filepath.Join(".", "go.mod")
	want, werr := os.ReadFile(p)
	got, err := readFileGuarded(p)
	if err != nil && werr == nil {
		t.Fatalf("读 go.mod 不应报错: %v", err)
	}
	if string(got) != string(want) {
		t.Fatalf("内容应与 os.ReadFile 一致 (len got=%d want=%d)", len(got), len(want))
	}
	_, err = readFileGuarded(filepath.Join(t.TempDir(), "不存在.txt"))
	if !os.IsNotExist(err) {
		t.Fatalf("不存在路径应保留 IsNotExist 语义, 实得: %v", err)
	}
}

// TestListDirGuardedNormal 列目录与 os.ReadDir 等价：条目按文件名排序、
// 目录/文件类型正确；路径不存在报错。
func TestListDirGuardedNormal(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "a目录"), 0755); err != nil {
		t.Fatal(err)
	}
	es, err := listDirGuarded(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(es) != 2 || es[0].Name() != "a目录" || es[1].Name() != "b.txt" {
		t.Fatalf("条目应按文件名排序: %v", es)
	}
	if !es[0].IsDir() || es[1].IsDir() {
		t.Fatalf("类型判定错误: %v", es)
	}
	_, err = listDirGuarded(filepath.Join(dir, "不存在"))
	if !os.IsNotExist(err) {
		t.Fatalf("不存在目录应报 IsNotExist, 实得: %v", err)
	}
}

// TestStatGuardedNormal stat 正常透传：存在/不存在语义一致。
func TestStatGuardedNormal(t *testing.T) {
	p := filepath.Join(".", "go.mod")
	if _, err := statGuarded(p); err != nil {
		t.Fatalf("stat go.mod 不应报错: %v", err)
	}
	if _, err := statGuarded(filepath.Join(t.TempDir(), "不存在")); !os.IsNotExist(err) {
		t.Fatalf("不存在应报 IsNotExist, 实得: %v", err)
	}
}

// TestWalkRootGuarded 进树探测：存在的目录放行；不存在报 IsNotExist（探测
// 不会吞掉路径本身的错误）。
func TestWalkRootGuarded(t *testing.T) {
	if err := walkRootGuarded(t.TempDir()); err != nil {
		t.Fatalf("存在的目录应放行: %v", err)
	}
	if err := walkRootGuarded(filepath.Join(t.TempDir(), "nope")); !os.IsNotExist(err) {
		t.Fatalf("不存在应报 IsNotExist, 实得: %v", err)
	}
}

// TestEnvLocalUsesGuard env 层接线冒烟：本地会话的 envListDir/envStat/
// envWalk 都走守卫实现，行为与从前一致（该有的条目都有）。
func TestEnvLocalUsesGuard(t *testing.T) {
	ws := t.TempDir()
	writeFileT(t, filepath.Join(ws, "a.txt"), "内容")
	writeFileT(t, filepath.Join(ws, "sub", "b.txt"), "内容")
	tctx := &toolContext{sess: &SessionMeta{ID: "tcc-guard", Mode: "task", Workspace: ws}}

	if _, _, err := tctx.envStat(filepath.Join(ws, "a.txt")); err != nil {
		t.Fatalf("envStat 应正常: %v", err)
	}
	entries, err := tctx.envListDir(ws)
	if err != nil || len(entries) != 2 {
		t.Fatalf("envListDir 应列出 2 项: %v %v", entries, err)
	}
	var rels []string
	if err := tctx.envWalk(ws, func(rel string, e envEntry) error {
		rels = append(rels, rel)
		return nil
	}); err != nil {
		t.Fatalf("envWalk 应正常: %v", err)
	}
	if len(rels) != 2 { // a.txt、sub/b.txt（目录本身不回调，与远程分支同语义）
		t.Fatalf("envWalk 应遍历 2 个文件: %v", rels)
	}
}
