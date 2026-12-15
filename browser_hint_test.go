package main

// 浏览器可执行文件探测与启动失败文案的针对性测试（2026-12-13 验收缺陷④）：
// mac 上没有可 CDP 驱动的浏览器（Chrome/Edge/Chromium 均缺）时，错误文案必须
// 说清事实并给出走得通的路，不得再把用户指去 mode=headed 撞
// exec: "google-chrome": executable file not found。

import (
	"strings"
	"testing"
)

// TestBrowserExeHint 分平台文案：Windows 口径一个字都不能变（回归锚）；
// mac 按「有没有可驱动浏览器」分两支，都不得包含 exec 原文式的死路指路。
func TestBrowserExeHint(t *testing.T) {
	if !isDarwinRuntime {
		if got := browserExeHint(); got != "需要系统自带的 Edge，或已安装的 Chrome" {
			t.Fatalf("Windows 文案被改动（要求不动）: %q", got)
		}
		return
	}
	if findBrowserExe() == "" {
		got := browserExeHint()
		for _, want := range []string{"本机没有可被 AI 驱动的", "请安装 Chrome", "辅助功能"} {
			if !strings.Contains(got, want) {
				t.Fatalf("mac 无浏览器文案缺 %q: %q", want, got)
			}
		}
		if darwinSafariInstalled() && !strings.Contains(got, "Safari 不支持被 AI 驱动") {
			t.Fatalf("装了 Safari 却没说清它不可驱动: %q", got)
		}
		return
	}
	got := browserExeHint()
	if !strings.Contains(got, "需要已安装的 Chrome/Edge") {
		t.Fatalf("mac 有浏览器时文案异常: %q", got)
	}
}

// TestBrowserHostNavigateHeadedNoExe 真实启动路径（本机无 Chrome 时必失败）：
// 报错必须带 browserExeHint 的事实说明。装有 Chrome/Edge 的机器跳过（那条
// 路走得通，不是本缺陷场景）。
func TestBrowserHostNavigateHeadedNoExe(t *testing.T) {
	if findBrowserExe() != "" {
		t.Skip("本机装有 Chrome/Edge（headed 能启动，测不到无浏览器分支）")
	}
	h := newBrowserHost(&App{Cfg: &Config{DataDir: t.TempDir()}}, false, "")
	defer h.Close()
	_, _, err := h.Navigate("about:blank")
	if err == nil {
		t.Fatal("本机无可驱动浏览器，启动应失败")
	}
	t.Logf("报错原文: %v", err)
	if !strings.Contains(err.Error(), "启动浏览器失败（") {
		t.Fatalf("报错形态异常: %v", err)
	}
	if isDarwinRuntime && !strings.Contains(err.Error(), "本机没有可被 AI 驱动的") {
		t.Fatalf("mac 无浏览器时未说清事实（应带 browserExeHint）: %v", err)
	}
}
