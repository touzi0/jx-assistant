//go:build darwin

package main

// mac 面板文案/守卫分支的针对性测试（2026-12-13 右栏浏览器验收缺陷①②③⑤）：
// 面板不可见时 Where/SetViewport/Screenshot 的行为与文案、AX 拒绝文案按本机
// 浏览器实况分支。都只测提前返回的分支，不触 macapp（不需要真 WKWebView）。

import (
	"errors"
	"strings"
	"testing"
)

func TestDarwinPanelWhereByVisibility(t *testing.T) {
	p := &browserPanel{}
	if got := p.Where(); !strings.Contains(got, "未显示") {
		t.Fatalf("面板隐藏时 Where 应如实说未显示: %q", got)
	}
	p.stateMu.Lock()
	p.visible = true
	p.stateMu.Unlock()
	if got := p.Where(); !strings.Contains(got, "用户可直接操作") {
		t.Fatalf("面板可见时 Where 文案异常: %q", got)
	}
}

func TestDarwinPanelViewportHidden(t *testing.T) {
	p := &browserPanel{}
	if err := p.SetViewport(900, 700); !errors.Is(err, errPanelHidden) {
		t.Fatalf("面板隐藏时 SetViewport 应报 errPanelHidden（不得假装成功返回 0x0）: %v", err)
	}
}

func TestDarwinPanelScreenshotHidden(t *testing.T) {
	p := &browserPanel{}
	p.stateMu.Lock()
	p.panelId = 1 // 有面板实例但未显示（面板收起/未挂载视图的实况）
	p.stateMu.Unlock()
	if _, err := p.Screenshot(); !errors.Is(err, errPanelHidden) {
		t.Fatalf("面板隐藏时 Screenshot 应报 errPanelHidden（不得交出 128x128 占位图）: %v", err)
	} else {
		t.Logf("返回原文: %v", err)
	}
}

// TestDarwinAXHintByLocalBrowsers trusted 路径的授权指引文案必须按本机实况：
// 有 Chrome/Edge 才指 mode=headed；没有时说清「授权是唯一路径」，
// 不得再指一条 exec 必败的死路（验收缺陷④）。JS 路径（默认）不需要该
// 授权——文案里不得把 JS 路径也一并拒绝。
func TestDarwinAXHintByLocalBrowsers(t *testing.T) {
	msg := axGrantHint()
	t.Logf("本机浏览器实况: hasCDP=%v safari=%v；文案: %s", darwinHasCDPBrowser(), darwinSafariInstalled(), msg)
	for _, want := range []string{"辅助功能", "系统设置 → 隐私与安全性"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("AX 文案缺 %q: %q", want, msg)
		}
	}
	if darwinHasCDPBrowser() {
		if !strings.Contains(msg, "mode=headed") {
			t.Fatalf("本机有可驱动浏览器，应指路 headed: %q", msg)
		}
		return
	}
	if strings.Contains(msg, "browser_open mode=headed（系统 Chrome") {
		t.Fatalf("本机无可驱动浏览器，文案仍在指 headed 死路: %q", msg)
	}
	if !strings.Contains(msg, "唯一路径") {
		t.Fatalf("无替代路径时应说明授权是唯一路径: %q", msg)
	}
}

// TestTrustedDeniedNote 显式 trusted=true 但未授权的说明：不算失败、如实说
// 「未执行」，且必须指出 JS 路径无需授权可用（任务口径：不能整个失败）。
func TestTrustedDeniedNote(t *testing.T) {
	note := trustedDeniedNote()
	for _, want := range []string{"trusted=true", "已取消本次合成", "去掉 trusted", "辅助功能"} {
		if !strings.Contains(note, want) {
			t.Fatalf("trusted 拒绝说明缺 %q: %q", want, note)
		}
	}
	t.Logf("文案: %s", note)
}
