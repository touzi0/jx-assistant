package main

// runtime 块纯度防线的平台分派与 Windows 版检查。
// windowsRuntimeBlockReject 与 darwinRuntimeBlockReject 同构：只认运行时
// 根下 python/ 平台目录（Windows 布局），macos/linux/android 及混杂包全部
// 给出可读理由拒绝；套一层目录的发布形态、散装 Windows 特征文件形态都覆盖。

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowsRuntimeBlockReject(t *testing.T) {
	cases := []struct {
		name   string
		layout []string // 运行时根下的条目（"__wrap__"=整体套一层；"__loose__"=散装 embeddable）
		want   string   // 非空 = 期望拒绝（含理由关键词），空 = 期望放行
	}{
		{name: "纯 Windows 包放行", layout: []string{"python"}, want: ""},
		{name: "macOS 运行时拒绝", layout: []string{"macos"}, want: "macOS 运行时"},
		{name: "Linux 运行时拒绝", layout: []string{"linux"}, want: "Linux 运行时"},
		{name: "macos+python 混合包拒绝", layout: []string{"python", "macos"}, want: "macOS 运行时"},
		{name: "python+linux 混合包拒绝", layout: []string{"python", "linux"}, want: "Linux 运行时"},
		{name: "python+android 混合包拒绝", layout: []string{"python", "android"}, want: "多平台运行时"},
		{name: "缺 python 拒绝", layout: []string{"some-dir"}, want: "没有 Windows 运行时"},
		{name: "散装 Windows 特征文件拒绝（缺 python 层）", layout: []string{"__loose__"}, want: "散装"},
		{name: "套一层的纯 Windows 包放行", layout: []string{"__wrap__"}, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for _, name := range tc.layout {
				switch name {
				case "__wrap__":
					wrap := filepath.Join(root, "wrapped")
					if err := os.MkdirAll(filepath.Join(wrap, "python"), 0755); err != nil {
						t.Fatal(err)
					}
					continue
				case "__loose__":
					// embeddable 散装形态：python.exe / python314._pth 直接在根下
					if err := os.WriteFile(filepath.Join(root, "python.exe"), []byte("x"), 0644); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(root, "python314._pth"), []byte("python314.zip\n"), 0644); err != nil {
						t.Fatal(err)
					}
					continue
				}
				if err := os.MkdirAll(filepath.Join(root, name), 0755); err != nil {
					t.Fatal(err)
				}
			}
			reason := windowsRuntimeBlockReject(root)
			if tc.want == "" && reason != "" {
				t.Fatalf("应放行，却被拒绝: %s", reason)
			}
			if tc.want != "" && (reason == "" || !strings.Contains(reason, tc.want)) {
				t.Fatalf("应拒绝（含 %q），实际: %q", tc.want, reason)
			}
		})
	}
}

// TestRuntimeBlockRejectIgnoresPackagingMetadata 打包元数据（__MACOSX 等）
// 不得顶掉「唯一业务子目录」判定：ditto 打的包（根 = __MACOSX + 业务目录
// 并列）在两版防线下都按纯包对待——mac 包不再误拒、windows 包通过、
// 真 mac 包喂 windows 版仍拒绝。
func TestRuntimeBlockRejectIgnoresPackagingMetadata(t *testing.T) {
	mk := func(t *testing.T, dirs ...string) string {
		t.Helper()
		root := t.TempDir()
		for _, d := range dirs {
			if err := os.MkdirAll(filepath.Join(root, d), 0755); err != nil {
				t.Fatal(err)
			}
		}
		return root
	}
	t.Run("纯 mac 包+__MACOSX：darwin 版放行", func(t *testing.T) {
		if reason := darwinRuntimeBlockReject(mk(t, "macos", "__MACOSX")); reason != "" {
			t.Fatalf("__MACOSX 不应顶掉根部判定，却被拒绝: %s", reason)
		}
	})
	t.Run("套一层 mac 包+__MACOSX：darwin 版放行", func(t *testing.T) {
		if reason := darwinRuntimeBlockReject(mk(t, "__MACOSX", "wrapped/macos")); reason != "" {
			t.Fatalf("__MACOSX 并列时唯一业务子目录应被下钻，却被拒绝: %s", reason)
		}
	})
	t.Run("纯 windows 包+__MACOSX：windows 版放行", func(t *testing.T) {
		if reason := windowsRuntimeBlockReject(mk(t, "python", "__MACOSX")); reason != "" {
			t.Fatalf("__MACOSX 不应顶掉根部判定，却被拒绝: %s", reason)
		}
	})
	t.Run("套一层 windows 包+__MACOSX：windows 版放行", func(t *testing.T) {
		if reason := windowsRuntimeBlockReject(mk(t, "__MACOSX", "wrapped/python")); reason != "" {
			t.Fatalf("__MACOSX 并列时唯一业务子目录应被下钻，却被拒绝: %s", reason)
		}
	})
	t.Run("真 mac 包+__MACOSX 喂 windows 版：仍拒绝", func(t *testing.T) {
		reason := windowsRuntimeBlockReject(mk(t, "macos", "__MACOSX"))
		if !strings.Contains(reason, "macOS 运行时") {
			t.Fatalf("mac 包在 windows 版必须仍被拒绝（含 macOS 运行时理由），实际: %q", reason)
		}
	})
	t.Run("zip 端到端：ditto 形态解压后判定正确", func(t *testing.T) {
		// ditto --sequesterRsrc 打出的 zip：__MACOSX 资源叉条目与业务目录并列，
		// 经真实 unzip 后喂两版防线（与 findRootWith 的 __MACOSX 修复同一场景）
		assert := func(layout map[string]string, wantDarwinPass, wantWinPass bool) {
			t.Helper()
			tmp := t.TempDir()
			zipPath := filepath.Join(tmp, "blk.zip")
			if err := os.WriteFile(zipPath, makeZip(t, layout), 0644); err != nil {
				t.Fatal(err)
			}
			dst := filepath.Join(tmp, "out")
			if err := unzip(zipPath, dst); err != nil {
				t.Fatal(err)
			}
			dReason := darwinRuntimeBlockReject(dst)
			wReason := windowsRuntimeBlockReject(dst)
			if wantDarwinPass && dReason != "" {
				t.Fatalf("darwin 版应放行: %s", dReason)
			}
			if !wantDarwinPass && (dReason == "" || !strings.Contains(dReason, "Windows 运行时")) {
				t.Fatalf("darwin 版应拒 windows 包，实际: %q", dReason)
			}
			if wantWinPass && wReason != "" {
				t.Fatalf("windows 版应放行: %s", wReason)
			}
			if !wantWinPass && (wReason == "" || !strings.Contains(wReason, "macOS 运行时")) {
				t.Fatalf("windows 版应拒 mac 包，实际: %q", wReason)
			}
		}
		assert(map[string]string{"macos/bin/python3": "x", "__MACOSX/macos/._python3": "\x00\x05\x16\x07"}, true, false)
		assert(map[string]string{"python/python.exe": "x", "__MACOSX/python/._python.exe": "\x00\x05\x16\x07"}, false, true)
	})
}

// TestRuntimeBlockRejectDispatch 分派壳接线验证：runtimeBlockReject 必须
// 转调本平台的检查函数（防止平台壳接错/漏实现导致防线失效）。
func TestRuntimeBlockRejectDispatch(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "macos"), 0755); err != nil {
		t.Fatal(err)
	}
	got := runtimeBlockReject(root)
	switch {
	case isDarwinRuntime:
		if want := darwinRuntimeBlockReject(root); got != want {
			t.Fatalf("darwin 分派壳必须转调 darwinRuntimeBlockReject: got %q want %q", got, want)
		}
	case isWindowsRuntime:
		if !strings.Contains(got, "macOS 运行时") {
			t.Fatalf("windows 分派壳未生效（应拒 macOS 包）: %q", got)
		}
	}
}

// TestRuntimeBlockRejectIntegration 集成级：通道发来的 Linux 块（darwin/
// windows 两平台防线都会拒的形态）在解压后被本平台防线拦下——拒绝理由进
// 日志、本地旧运行时一个字节不动、不写应用记账；Windows 侧补写块版本标记
// （下轮不再重拉），mac 侧维持现状不落标记。
func TestRuntimeBlockRejectIntegration(t *testing.T) {
	if isLinuxRuntime || isAndroidRuntime {
		t.Skip("linux/android 暂无纯度防线（other 分派放行），本用例仅 darwin/windows 构建验证")
	}
	a, skillsDir := newBlocksTestApp(t)
	rt := filepath.Join(skillsDir, "_runtime")
	writeFileTB(t, filepath.Join(rt, "python", "python314._pth"), "python314.zip\n")
	const oldMark = "py3.14.8-20261111-1"
	writeFileTB(t, filepath.Join(rt, runtimeMarkerName), oldMark+"\n")

	var logBuf bytes.Buffer
	log.SetOutput(&logBuf)
	defer log.SetOutput(os.Stderr)

	rel, _ := serveZip(t, "runtime-py3.15.0-20261213-1.zip",
		makeZip(t, map[string]string{"linux/bin/python3": "x"}))
	err := a.applyRuntimeBlock(&updateBlock{Version: "py3.15.0-20261213-1", File: "runtime-py3.15.0-20261213-1.zip"}, rel, "")
	if err == nil || !strings.Contains(err.Error(), "被拒绝") || !strings.Contains(err.Error(), "Linux 运行时") {
		t.Fatalf("Linux 块必须被拒绝（说人话理由）: %v", err)
	}
	logged := logBuf.String()
	for _, frag := range []string{"[更新] runtime 块跳过（", "Linux 运行时", "本地未改动）"} {
		if !strings.Contains(logged, frag) {
			t.Fatalf("日志缺少可读理由片段 %q，实际:\n%s", frag, logged)
		}
	}
	if !exists(filepath.Join(rt, "python", "python314._pth")) {
		t.Fatal("拒绝路径不写盘：旧运行时必须原样保留")
	}
	if exists(filepath.Join(rt, "macos")) {
		t.Fatal("拒绝路径不写盘：被拒包的内容不得落进 _runtime")
	}
	switch mark := readMark(filepath.Join(rt, runtimeMarkerName)); {
	case isWindowsRuntime:
		if mark != "py3.15.0-20261213-1" {
			t.Fatalf("Windows 侧拒绝后必须补写块版本标记（下轮不再重拉），实际: %q", mark)
		}
	case isDarwinRuntime:
		if mark != oldMark {
			t.Fatalf("mac 侧维持现状不落标记，实际: %q", mark)
		}
	}
}
