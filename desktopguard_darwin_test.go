//go:build darwin

package main

// 桌面连接器 AX 守卫的针对性测试（mac-notes/ai-ux-issues.md P0-3/A4）：
// 未授权拒绝（文案可读、指路授权）；授权放行。真机授权状态的端到端形态
// 由验收探针验证（进程的 TCC 身份每台机器不同，单测注入探针）。

import (
	"strings"
	"testing"
)

// TestDesktopEventGuardDenied 未授权：返回可读错误（指路系统设置），绝不
// 放行——盲发 CGEvent 会误伤前台窗口（2026-12-11 事故）。
func TestDesktopEventGuardDenied(t *testing.T) {
	old := axTrustedProbe
	axTrustedProbe = func() bool { return false }
	defer func() { axTrustedProbe = old }()

	err := desktopEventGuard()
	if err == nil {
		t.Fatal("AX 未授权必须拒绝")
	}
	for _, want := range []string{"辅助功能", "系统设置", "勾选", "坚祥数字助理"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("拒绝文案应含 %q（可读指路）: %v", want, err)
		}
	}
}

// TestDesktopEventGuardAllowed 已授权：放行（nil），正常调用不受影响。
func TestDesktopEventGuardAllowed(t *testing.T) {
	old := axTrustedProbe
	axTrustedProbe = func() bool { return true }
	defer func() { axTrustedProbe = old }()

	if err := desktopEventGuard(); err != nil {
		t.Fatalf("AX 已授权应放行: %v", err)
	}
}
