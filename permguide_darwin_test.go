//go:build darwin

package main

// permguide_darwin.go 的针对性测试：只测「零打扰」可保证的路径（记忆读写、
// 未确认目录不探测、忽略标记往返）。刻意不测「记忆 granted/denied 的目录
// 真读」分支——真读 ~/Desktop 在未授权机器上会触发系统弹窗挂起测试进程
//（正是产品要避免的行为，tccguard_darwin_test.go 的超时注入模式也不适用
// 于探测路径的副作用验证）。

import (
	"os"
	"path/filepath"
	"testing"
)

// TestPermGuideFoldersUnknownNotProbed 记忆缺失/timeout/unknown 的目录必须
// 报 null 且不发起真实 open（否则单测机上弹系统授权窗挂死）。
func TestPermGuideFoldersUnknownNotProbed(t *testing.T) {
	dir := t.TempDir()
	permGuideInit(dir)
	// 无记忆文件：全 null
	m := folderPermStatus()
	for _, k := range permFolderKeys {
		if m[k] != nil {
			t.Fatalf("无记忆时 %s 应为 null（未确认），实得 %v", k, m[k])
		}
	}
	// timeout/unknown 记忆：同样视为未确认、不探测
	if err := permWriteState(permFoldersFile, map[string]any{
		"desktop": "timeout", "documents": "unknown", "ts": 1,
	}); err != nil {
		t.Fatal(err)
	}
	m = folderPermStatus()
	if m["desktop"] != nil || m["documents"] != nil || m["downloads"] != nil {
		t.Fatalf("timeout/unknown 记忆应按未确认（null）处理，实得 %v", m)
	}
}

// TestPermGuideDismiss 忽略标记的写入/读取/清除往返。
func TestPermGuideDismiss(t *testing.T) {
	dir := t.TempDir()
	permGuideInit(dir)
	if d := permGuideDismissedMissing(); d != nil {
		t.Fatalf("无标记时应为 nil，实得 %v", d)
	}
	if err := permGuideDismissSave([]string{"folders", "accessibility"}); err != nil {
		t.Fatal(err)
	}
	d := permGuideDismissedMissing()
	if len(d) != 2 || d[0] != "folders" || d[1] != "accessibility" {
		t.Fatalf("忽略集合往返不一致，实得 %v", d)
	}
	permGuideDismissReset()
	if d = permGuideDismissedMissing(); d != nil {
		t.Fatalf("reset 后应为 nil，实得 %v", d)
	}
}

// TestPermReadStateCorrupt 损坏的记忆文件按「无记忆」处理（引导语义：
// 没有记忆＝未确认，不视为错误）。
func TestPermReadStateCorrupt(t *testing.T) {
	dir := t.TempDir()
	permGuideInit(dir)
	if err := os.WriteFile(filepath.Join(dir, permFoldersFile), []byte("{not-json"), 0644); err != nil {
		t.Fatal(err)
	}
	if m := permReadState(permFoldersFile); m != nil {
		t.Fatalf("损坏文件应返回 nil，实得 %v", m)
	}
}
