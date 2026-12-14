//go:build darwin

package main

// DataDir 重锚（darwinAnchorDataDir）的针对性单测：三条规则 + Save 还原。
// 不碰真实 ~/Library（只测纯函数与临时目录下的 Save 行为）。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDarwinAnchorDataDirRules(t *testing.T) {
	root := darwinAppDataRoot()
	if root == "" {
		t.Skip("用户目录探测失败（HOME 异常），跳过")
	}
	if !strings.HasSuffix(root, filepath.Join("Library", "Application Support", "坚祥数字助理")) {
		t.Fatalf("数据根不是 ~/Library/Application Support/坚祥数字助理: %q", root)
	}

	old := desktopInstalled
	defer func() { desktopInstalled = old }()
	desktopInstalled = true

	// 相对路径（含默认值 "data"）→ 重锚 App Support
	cfg := &Config{DataDir: "data"}
	darwinAnchorDataDir(cfg)
	if want := filepath.Join(root, "data"); cfg.DataDir != want {
		t.Fatalf("默认 \"data\" 应重锚 %q，实得 %q", want, cfg.DataDir)
	}
	if cfg.dataDirRaw != "data" {
		t.Fatalf("dataDirRaw 应记原始相对值，实得 %q", cfg.dataDirRaw)
	}

	// 相对路径带层级 → 整体挂到 App Support 根下
	cfg = &Config{DataDir: "dd/sub"}
	darwinAnchorDataDir(cfg)
	if want := filepath.Join(root, "dd", "sub"); cfg.DataDir != want {
		t.Fatalf("相对层级路径应挂 App Support 根下得 %q，实得 %q", want, cfg.DataDir)
	}

	// 用户显式绝对路径 → 原样尊重（不得覆盖用户配置）
	abs := filepath.Join(t.TempDir(), "mydata")
	cfg = &Config{DataDir: abs}
	darwinAnchorDataDir(cfg)
	if cfg.DataDir != abs || cfg.dataDirRaw != "" {
		t.Fatalf("绝对路径应原样保留（%q），实得 %q raw=%q", abs, cfg.DataDir, cfg.dataDirRaw)
	}

	// 非安装形态（开发目录）→ 不动
	desktopInstalled = false
	cfg = &Config{DataDir: "data"}
	darwinAnchorDataDir(cfg)
	if cfg.DataDir != "data" || cfg.dataDirRaw != "" {
		t.Fatalf("开发形态不应重锚，实得 %q raw=%q", cfg.DataDir, cfg.dataDirRaw)
	}
}

func TestDarwinAnchorDataDirSaveRestoresRaw(t *testing.T) {
	// 重锚是运行时解析、不落盘：Save 写回原始相对值，配置文件不被固化成
	// 机器特定绝对路径（换机/换用户名时配置仍可移植，相对值按新形态重解析）。
	old := desktopInstalled
	defer func() { desktopInstalled = old }()
	desktopInstalled = true

	cfg := &Config{DataDir: "data", Port: 9001}
	darwinAnchorDataDir(cfg)
	if !filepath.IsAbs(cfg.DataDir) {
		t.Fatalf("重锚后应为绝对路径，实得 %q", cfg.DataDir)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := cfg.Save(path); err != nil {
		t.Fatalf("Save: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读回: %v", err)
	}
	if strings.Contains(string(b), `"dataDir": "`+cfg.DataDir) {
		t.Fatalf("配置文件固化了锚定后的绝对路径 %q", cfg.DataDir)
	}
	if !strings.Contains(string(b), `"dataDir": "data"`) {
		t.Fatalf("配置文件应保留原始相对值 \"data\"，实得:\n%s", b)
	}
}
