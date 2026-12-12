//go:build windows

package main

// 前台命令结束后「残留子进程收口注记」的针对性真机测试（kill-on-close
// 纪律的可观测性面）：Start-Process 脱离 shell 的子进程会随命令结束被清场，
// 注记必须把「被终止 + 正确出路」带给模型——这是「命令行一执行完，软件就
// 跟着关掉了」主诉的机制兜底。沙箱（workspace-write）与完全访问（full）
// 两条路径都验；子进程用 ping（不写文件、控制台程序，沙箱内也能跑）。

import (
	"context"
	"strings"
	"testing"
	"time"
)

// lingeringCmd 起一个脱离 shell、活 20 秒的子进程：主命令（powershell 的
// Start-Process 立即返回）先退，Job 里剩 ping——正是收口注记要说明的场景。
const lingeringCmd = `Start-Process -FilePath cmd -ArgumentList '/c','ping -n 20 127.0.0.1' -WindowStyle Hidden`

func TestLingeringProcNoteConfined(t *testing.T) {
	ws := t.TempDir()
	out, err := spawnConfinedWindows(context.Background(), sandboxRun{
		Dir: ws, Command: lingeringCmd, Shell: "powershell", Policy: permWorkspace,
		Workspace: ws, Timeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("沙箱路径执行失败: %v", err)
	}
	if !strings.Contains(out, "随命令收口") || !strings.Contains(out, "run_in_background") {
		t.Fatalf("残留子进程注记缺失（沙箱路径）:\n%s", out)
	}
}

func TestLingeringProcNoteUnconfined(t *testing.T) {
	ws := t.TempDir()
	out, err := runUnconfinedLocal(context.Background(), sandboxRun{
		Dir: ws, Command: lingeringCmd, Shell: "powershell", Policy: permFull,
		Workspace: ws, Timeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("完全访问路径执行失败: %v", err)
	}
	if !strings.Contains(out, "随命令收口") || !strings.Contains(out, "windows-mcp") {
		t.Fatalf("残留子进程注记缺失（完全访问路径）:\n%s", out)
	}
}
