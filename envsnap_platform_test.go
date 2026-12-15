package main

// 环境快照的平台纯度测试（2026-12-13 mac 适配的验收固化）：
//
//   - darwin：全文不得出现 Windows 专属段落与词汇——win32com / COM / 受限令
//     / office_skill(kind=com) / danger-full-access / windows-mcp / Start-Process
//     / Get-Process / SolidWorks（Windows 档位语义与 COM 通道在 mac 上是误导，
//     模型会照着撞墙）；且必须包含 mac 专属公告——沙箱写限制语义（只限写、
//     读与联网不受限）、系统权限三段（TCC / 辅助功能+屏幕录制 / 自签分发）、
//     git 沙箱内可用的实测文案。2026-12-13 提示词瘦身后撤下的机制细节
//     （Seatbelt/sandbox-exec 命名、「沙箱执行器故障」降级口径、失败预告行）
//     另列禁词清单，不得回潮。
//   - windows：Windows 专属段落必须原样存在（线上主力的零回归守门：字面量
//     本体的逐字节比对由 dump 对照与代码评审把关，这里守「存在性」——
//     未来谁误删 Windows 分支立即红）。
//   - 其余平台：COM 类禁词同样不得出现（Linux 走 Landlock 中性文案）。
//
// 每个平台只跑各自的断言（isWindowsRuntime / isDarwinRuntime 编译期定）。
// 快照用两种形态各生成一次（完全访问带全部能力 / 只改工作区无能力），
// 「未开启操作浏览器/操作电脑」的分支行也覆盖到。

import (
	"strings"
	"testing"
)

// envSnapTexts 生成两种形态的完整环境快照（纯度断言的语料）。
func envSnapTexts(t *testing.T, a *App) []string {
	t.Helper()
	a.Components = &ComponentRegistry{ // 打开 git 公告的门（同 dump 测试）
		items:   map[string]componentEntry{gitComponentID: {}},
		enabled: map[string]bool{},
	}
	full := &SessionMeta{ID: "snap-full", Title: "snap", Mode: "coding", Permission: permFull,
		Workspace: a.Cfg.Workspace, CreatedAt: now(), UpdatedAt: now()}
	ws := &SessionMeta{ID: "snap-ws", Title: "snap", Mode: "coding", Permission: permWorkspace,
		Workspace: a.Cfg.Workspace, CreatedAt: now(), UpdatedAt: now()}
	for _, s := range []*SessionMeta{full, ws} {
		if err := a.Store.Create(s); err != nil {
			t.Fatalf("建会话失败: %v", err)
		}
	}
	return []string{a.envPrompt(full), a.envPrompt(ws)}
}

func TestEnvPromptPlatformPurity(t *testing.T) {
	a, _ := newDispatchTestApp(t)
	texts := envSnapTexts(t, a)

	if isWindowsRuntime {
		// Windows 零回归守门：专属段落存在性（字面量本体逐字节不变由
		// JX_ENVSNAP_OUT dump 前后对照与代码评审把关）。
		for i, s := range texts {
			for _, want := range []string{
				"跑 COM（win32com / New-Object -ComObject）",
				"office_skill(kind=com)",
				"受限令牌的硬限制",
				"受限令牌下报 access denied",
				"windows-mcp",
				"SolidWorks",
				"Start-Process",
			} {
				if !strings.Contains(s, want) {
					t.Fatalf("Windows 快照（形态%d）必须保留段落 %q——这是线上主力的零回归守门:\n%s", i, want, s)
				}
			}
		}
		return
	}

	// darwin / linux / android：Windows 专属词汇一律不得出现。
	banned := []string{
		"win32com", "COM", "受限令牌", "office_skill(kind=com)",
		"danger-full-access", "windows-mcp", "Start-Process", "Get-Process", "SolidWorks",
	}
	for i, s := range texts {
		for _, bad := range banned {
			if strings.Contains(s, bad) {
				t.Fatalf("非 Windows 快照（形态%d）不得含 Windows 专属词 %q:\n%s", i, bad, s)
			}
		}
	}

	if isDarwinRuntime {
		for i, s := range texts {
			for _, want := range []string{
				"mac 的 OS 沙箱只限制文件写入：读与联网不受限", // 沙箱语义（防「写被拒」误判成权限不足）
				"系统权限（mac）：~/Desktop、~/Documents、~/Downloads", // TCC 公告
				"系统权限（mac）：「操作电脑」的合成键鼠需要「辅助功能」授权、截屏需要「屏幕录制」授权", // 两项授权
				"自签证书", "quarantine", // 分发公告
				"本地与远程操作（status/add/commit/log/fetch/pull/push/clone）在命令沙箱内可正常执行", // git 实测
				"系统设置 → 隐私与安全性 → 文件与文件夹", // TCC 出路
			} {
				if !strings.Contains(s, want) {
					t.Fatalf("mac 快照（形态%d）必须包含段落 %q:\n%s", i, want, s)
				}
			}
			// 瘦身后撤下的机制细节与 Windows 移植文案不许回潮（2026-12-13）。
			for _, gone := range []string{
				"Seatbelt", "sandbox-exec", "SBPL", // 沙箱实现命名（对模型无行为价值）
				"沙箱执行器故障", // fail closed 的实现口径（可砍清单项）
				"别对着超时或空输出反复重试", // 失败预告行（Windows 实测事故的 mac 移植，已删）
			} {
				if strings.Contains(s, gone) {
					t.Fatalf("mac 快照（形态%d）不该再带瘦身后删除的文案 %q:\n%s", i, gone, s)
				}
			}
		}
		// SSH 远程会话不注入本机系统权限公告（TCC/自签是本地壳的实况）。
		remote := &SessionMeta{ID: "snap-remote", Title: "snap", Mode: "coding", Permission: permWorkspace,
			Workspace: a.Cfg.Workspace,
			Remote: &RemoteWorkspace{Host: "h", User: "u", Port: 22, Dir: "/srv"},
			CreatedAt: now(), UpdatedAt: now()}
		if err := a.Store.Create(remote); err != nil {
			t.Fatalf("建会话失败: %v", err)
		}
		if s := a.envPrompt(remote); strings.Contains(s, "系统权限（mac）") {
			t.Fatalf("SSH 远程会话不该注入本机系统权限公告:\n%s", s)
		}
	}
}
