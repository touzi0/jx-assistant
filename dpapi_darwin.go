//go:build darwin

package main

// macOS 的敏感字段静态加密（dpapi_windows.go 的对等物）：主密钥存登录
// 钥匙串（用户级、静态加密，绑定当前用户——密文配置被拷到别的机器/账户
// 也解不开，与 DPAPI 同一意图），敏感值用主密钥 AES-256-GCM 加密，格式
// 沿用 dpapi:v1:<base64>（config.go 的 protectSecret/unprotectSecret 通用）。
//
// 钥匙串经系统 security CLI 读写（无第三方依赖；本用户创建的 generic
// password 无 ACL 限制，读取不弹窗）。钥匙串不可用（无登录会话等）时
// 返回错误，protectSecret 按 fail-open 设计保持明文可读写、不丢配置。
//
// 无 GUI 会话的快速失败（tccguard_darwin.go P0-2 的同款口径）：launchd
// 后台/SSH 拉起的进程不在 GUI 登录会话上，security 的钥匙串交互（解锁/
// 授权）无人可应、wait4 无超时会无限挂（2026-12-13 最小包隔离验证实测
// 首启卡死）。securityRun 按会话形态选行为——无 GUI 套短超时
// （keychainHeadlessTimeout）并杀掉卡住的 security 子进程，有 GUI 保持
// 原有行为（弹窗有人可点）；会话探测复用 tccguard 的 guiSessionProbe。

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const keychainService = "jx-assistant"
const keychainAccount = "master-key"

// keychainHeadlessTimeout 无 GUI 登录会话（launchd 后台/SSH 拉起）时
// security 钥匙串命令的快速失败时限：交互无人可应，不值得等；钥匙串实际
// 可用（已解锁）时 security 毫秒级返回，不受影响。与 tccguard_darwin.go
// 的 fsTCCHeadlessTimeout 同口径。
const keychainHeadlessTimeout = 800 * time.Millisecond

// errKeychainHeadless 无 GUI 会话快速失败的哨兵：keychainMasterKey 据此
// 不再尝试写入（读已确认无人可应，写也注定挂在同一堵墙上）。
var errKeychainHeadless = errors.New("需要图形登录会话才能访问钥匙串（当前为 launchd 后台/SSH 等无 GUI 会话）")

// securityExec security CLI 执行器。做成包级 var 是为测试可注入（真机
// 形态不可构造，同 tccguard 的 guiSessionProbe）；产品路径恒跑 security。
var securityExec = func(ctx context.Context, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, "security", args...).Output()
}

// keychainHeadlessLogOnce 无头降级日志只打一次：一次配置保存会对每个敏感
// 字段各调一次 protectSecret，形态是进程级的事实，不重复刷屏。
var keychainHeadlessLogOnce sync.Once

// securityRun 按会话形态跑一条 security 钥匙串命令：有 GUI 会话＝原有
// 行为（弹窗有人可点，等用户是正当等待）；无 GUI 会话＝短超时快速失败并
// 杀掉卡住的子进程（security 卡在无人可应的钥匙串交互上时 kill 无害——
// 命令是原子的读或写）。超时看 ctx.Err()（不看 err 的形态）：子进程被
// CommandContext 超时杀掉后 Output 返回的是 *exec.ExitError（"signal:
// killed"）而不是 DeadlineExceeded——2026-12-13 探针实测，按错误类型判
// 会漏。普通错误原样透传。
func securityRun(what string, args ...string) ([]byte, error) {
	if guiSessionProbe() {
		return securityExec(context.Background(), args...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), keychainHeadlessTimeout)
	defer cancel()
	out, err := securityExec(ctx, args...)
	if err != nil && ctx.Err() != nil {
		keychainHeadlessLogOnce.Do(func() {
			log.Printf("[密钥] 无 GUI 登录会话，已跳过钥匙串加密：敏感字段明文落盘（fail-open，不影响启动）；改在有用户登录的会话里运行即可恢复加密")
		})
		return nil, fmt.Errorf("%s超时（%v 内无响应，已中止）: %w", what, keychainHeadlessTimeout, errKeychainHeadless)
	}
	return out, err
}

// keychainMasterKey 取（缺失则生成并写入）登录钥匙串里的 32 字节主密钥。
func keychainMasterKey() ([]byte, error) {
	out, err := securityRun("读取钥匙串主密钥",
		"find-generic-password", "-w", "-s", keychainService, "-a", keychainAccount)
	if errors.Is(err, errKeychainHeadless) {
		return nil, err // 读已确认无人可应，写也注定挂，短路不试
	}
	if err == nil {
		key, derr := hex.DecodeString(strings.TrimSpace(string(out)))
		if derr == nil && len(key) == 32 {
			return key, nil
		}
		// 钥匙串里的值不合法：按损坏处理，重建（-U 覆盖）
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if _, err := securityRun("写入钥匙串主密钥",
		"add-generic-password", "-U",
		"-s", keychainService, "-a", keychainAccount,
		"-w", hex.EncodeToString(key)); err != nil {
		return nil, fmt.Errorf("写入钥匙串失败: %w", err)
	}
	return key, nil
}

func dpapiProtect(plain []byte) ([]byte, error) {
	key, err := keychainMasterKey()
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, plain, nil), nil
}

func dpapiUnprotect(blob []byte) ([]byte, error) {
	key, err := keychainMasterKey()
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(blob) < gcm.NonceSize() {
		return nil, errors.New("密文太短")
	}
	return gcm.Open(nil, blob[:gcm.NonceSize()], blob[gcm.NonceSize():], nil)
}
