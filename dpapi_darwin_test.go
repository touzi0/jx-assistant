//go:build darwin

package main

// 钥匙串加密链路回归：protectSecret/unprotectSecret 全链（含格式前缀与
// fail-open 语义）与 AES-GCM 原语往返。依赖登录钥匙串（security CLI），
// 无登录会话的环境会按 fail-open 降级——那也是要验证的行为之一。

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestDPAPIDarwinRoundTrip(t *testing.T) {
	plain := "sk-测试密钥-abc123"
	enc, err := protectSecret(plain)
	if err != nil {
		t.Fatalf("加密失败: %v", err)
	}
	if !strings.HasPrefix(enc, dpapiPrefix) {
		t.Fatalf("应带 dpapi:v1 前缀（钥匙串可用时）: %q", enc)
	}
	if got := unprotectSecret(enc); got != plain {
		t.Fatalf("往返不一致: %q", got)
	}
	// 明文与空值原样
	if unprotectSecret("明文旧值") != "明文旧值" || protectThenCheck(t, "") != "" {
		t.Fatal("明文/空值应原样")
	}
}

// —— 无 GUI 会话快速失败（tccguard_darwin.go P0-2 的同款口径）——
// 机制测试用注入（guiSessionProbe / securityExec 都是包级 var，真机形态
// 不可构造——同 tccguard 测试的 sleep 模拟法）；真机端到端由无头探针
// 验证（隔离环境实测见 BUILD-REPORT-20261213-minimal-1 摩擦点）。

// injectHeadless 模拟无 GUI 会话 + security 挂在无人可应的钥匙串交互上
// （ctx 到期才返回，返回 ctx 的超时错误——与 CommandContext 超时杀进程
// 后的返回形态一致）。
func injectHeadless(t *testing.T) (restore func()) {
	t.Helper()
	oldProbe, oldExec := guiSessionProbe, securityExec
	guiSessionProbe = func() bool { return false }
	securityExec = func(ctx context.Context, args ...string) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return func() { guiSessionProbe, securityExec = oldProbe, oldExec }
}

// TestSecurityRunHeadlessFastFail 无 GUI 会话：security 挂死 →
// keychainHeadlessTimeout 内快速失败，错误带哨兵且文案指明需要图形
// 登录会话。
func TestSecurityRunHeadlessFastFail(t *testing.T) {
	restore := injectHeadless(t)
	defer restore()

	start := time.Now()
	_, err := securityRun("读取钥匙串主密钥", "find-generic-password")
	if !errors.Is(err, errKeychainHeadless) {
		t.Fatalf("无 GUI 挂起应返回钥匙串无头错误, 实得: %v", err)
	}
	for _, want := range []string{"图形登录会话", "钥匙串", "超时"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("无头文案应含 %q: %v", want, err)
		}
	}
	if el := time.Since(start); el > time.Second {
		t.Fatalf("无 GUI 应快速失败（<1s）, 实际 %v", el)
	}
}

// TestSecurityRunHeadlessReachable 无 GUI 但钥匙串实际可用（security 毫秒
// 级正常返回）不受误伤：launchd 定时任务读已解锁钥匙串是正当场景。
func TestSecurityRunHeadlessReachable(t *testing.T) {
	oldProbe, oldExec := guiSessionProbe, securityExec
	guiSessionProbe = func() bool { return false }
	securityExec = func(ctx context.Context, args ...string) ([]byte, error) {
		return []byte("值"), nil
	}
	defer func() { guiSessionProbe, securityExec = oldProbe, oldExec }()

	out, err := securityRun("读取钥匙串主密钥", "find-generic-password")
	if err != nil || string(out) != "值" {
		t.Fatalf("可用的钥匙串在无 GUI 会话下应正常返回: %v %q", err, out)
	}
}

// TestSecurityRunGUIUnchanged 有 GUI 会话保持原有行为：超过 headless
// 时限的慢 security 也不打断（弹窗有人可点，等用户是正当等待），普通
// 错误原样透传（不是钥匙串超时就不掺和）。
func TestSecurityRunGUIUnchanged(t *testing.T) {
	oldProbe, oldExec := guiSessionProbe, securityExec
	guiSessionProbe = func() bool { return true }
	securityExec = func(ctx context.Context, args ...string) ([]byte, error) {
		time.Sleep(1100 * time.Millisecond)
		return []byte("慢值"), nil
	}
	defer func() { guiSessionProbe, securityExec = oldProbe, oldExec }()

	out, err := securityRun("读取钥匙串主密钥", "find-generic-password")
	if err != nil || string(out) != "慢值" {
		t.Fatalf("有 GUI 时慢 security 不应被打断: %v %q", err, out)
	}

	wantErr := errors.New("security: 找不到该物件")
	securityExec = func(ctx context.Context, args ...string) ([]byte, error) {
		return nil, wantErr
	}
	if _, err := securityRun("读取钥匙串主密钥", "find-generic-password"); !errors.Is(err, wantErr) {
		t.Fatalf("普通错误应原样透传, 实得: %v", err)
	}
}

// TestKeychainMasterKeyHeadlessAbort keychainMasterKey 的无头短路：读已
// 确认无人可应后不再尝试写入（写也注定挂在同一堵墙上）——整链 1 秒内
// 返回。
func TestKeychainMasterKeyHeadlessAbort(t *testing.T) {
	restore := injectHeadless(t)
	defer restore()

	start := time.Now()
	_, err := keychainMasterKey()
	if !errors.Is(err, errKeychainHeadless) {
		t.Fatalf("无 GUI 会话应返回钥匙串无头错误, 实得: %v", err)
	}
	if el := time.Since(start); el > time.Second {
		t.Fatalf("无头应整链快速失败（读超时即短路，不再试写）, 实际 %v", el)
	}
}

// TestSecurityRunRealExecTimeout 真实子进程版（看护「signal: killed」陷阱）：
// exec.CommandContext 超时杀掉子进程后 Output 返回的是 *exec.ExitError 而
// 不是 DeadlineExceeded（2026-12-13 探针实测）——securityRun 的超时判定
// 按 ctx.Err() 不按错误类型，这里用真挂死的子进程走完整路径（挂死 → 800ms
// 超时 → kill → ExitError → 无头错误），防止将来改回按类型判而漏判。
func TestSecurityRunRealExecTimeout(t *testing.T) {
	oldProbe, oldExec := guiSessionProbe, securityExec
	guiSessionProbe = func() bool { return false }
	securityExec = func(ctx context.Context, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, "sleep", "5").Output() // 真子进程挂死 5 秒
	}
	defer func() { guiSessionProbe, securityExec = oldProbe, oldExec }()

	start := time.Now()
	_, err := securityRun("读取钥匙串主密钥", "find-generic-password")
	if !errors.Is(err, errKeychainHeadless) {
		t.Fatalf("真实子进程挂死应被判为无头超时: %v", err)
	}
	if el := time.Since(start); el > time.Second {
		t.Fatalf("应在 1 秒内返回, 实际 %v", el)
	}
}

func protectThenCheck(t *testing.T, s string) string {
	t.Helper()
	out, err := protectSecret(s)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestDPAPIDarwinPrimitive(t *testing.T) {
	blob, err := dpapiProtect([]byte("中文内容"))
	if err != nil {
		t.Skipf("钥匙串不可用（无登录会话）: %v", err)
	}
	if bytes.Equal(blob, []byte("中文内容")) {
		t.Fatal("不应是直通明文")
	}
	back, err := dpapiUnprotect(blob)
	if err != nil || string(back) != "中文内容" {
		t.Fatalf("原语往返失败: %v %q", err, back)
	}
}
