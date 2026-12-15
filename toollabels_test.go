package main

// 工具显示名（toollabels.go）的守门测试：
//   · 老板点名的几个名字必须一字不差（run_command=运行命令行、run_python=运行脚本…）；
//   · 查不到就返回原名（插件/MCP 动态工具、以后新加的工具不会变空白、不报错）；
//   · toolLabelText 按整词替换（already 里的 read 不能被换掉）；
//   · 已注册的工具如果还没起中文名，只在测试日志里点名，不判失败——老板口径是
//     「查不到显示原名」，「新工具必须先起名」不是硬约束；
//   · **发给模型的请求里工具名仍是英文原名**（显示名只活在前端与用户可见文案里）。

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestToolLabelBossNamed(t *testing.T) {
	want := map[string]string{
		"run_command":        "运行命令行",
		"run_python":         "运行脚本",
		"read":               "查看文件",
		"write":              "写入文件",
		"edit":               "修改文件",
		"list_dir":           "列目录",
		"read_image":         "读取图片",
		"browser_open":       "浏览器打开",
		"browser_click":      "浏览器点击",
		"browser_content":    "浏览器查看",
		"browser_screenshot": "浏览器截图",
	}
	for name, zh := range want {
		if got := toolLabel(name); got != zh {
			t.Fatalf("%s 的显示名应为 %q，实际 %q", name, zh, got)
		}
	}
}

func TestToolLabelFallback(t *testing.T) {
	for _, name := range []string{"mcp__solidworks__read_model", "some_future_tool", ""} {
		if got := toolLabel(name); got != name {
			t.Fatalf("没收录的工具应原样返回，%q 变成了 %q", name, got)
		}
	}
}

func TestToolLabelTextWholeWord(t *testing.T) {
	// already 里的 read 不是独立词：不能换成「查看文件」
	got := toolLabelText("已 already 读过，用 read 与 read_image 两个工具")
	if !strings.Contains(got, "already") {
		t.Fatalf("整词匹配失败，already 被误改：%q", got)
	}
	if !strings.Contains(got, "查看文件") || !strings.Contains(got, "读取图片") {
		t.Fatalf("工具名没换成中文：%q", got)
	}
	if strings.Contains(got, "read ") || strings.Contains(got, "read_image") {
		t.Fatalf("原文里的工具名还留着：%q", got)
	}
	// 长名优先：read_image 不能被 read 先吃掉半截
	if got := toolLabelText("read_image"); got != "读取图片" {
		t.Fatalf("长名优先失效：%q", got)
	}
}

// TestToolLabelsCoverage 把各模式注册的工具过一遍，缺中文名的在日志里点名。
func TestToolLabelsCoverage(t *testing.T) {
	a, _ := newDispatchTestApp(t)
	missing := []string{}
	for _, mode := range []string{"assistant", "aux", "office", "coding", "beginner-coding", "skill-create", "task"} {
		for _, tl := range a.toolsFor(mode) {
			name := tl.Spec.Function.Name
			if _, ok := toolLabels[name]; !ok {
				missing = append(missing, name)
			}
		}
	}
	if len(missing) > 0 {
		t.Logf("这些工具还没有中文显示名（界面会显示原名，不报错）：%s", strings.Join(missing, ", "))
	}
}

// TestModelRequestKeepsRawToolNames 抓一次真实请求确认：发给模型的 tools 定义里
// 全是英文原名，显示名（中文）一个字都没漏进去——显示层改动不碰模型协议。
func TestModelRequestKeepsRawToolNames(t *testing.T) {
	var mu sync.Mutex
	bodies := []string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"好的\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
	}))
	t.Cleanup(srv.Close)

	a := newCompactTestApp(t)
	a.initRuntime()
	a.sessLocks = map[string]*sync.Mutex{}
	a.Cfg.Workspace = t.TempDir()
	a.Cfg.Providers = []ProviderCfg{{ID: "fakep", Name: "假渠道", BaseURL: srv.URL,
		Models: []ModelCfg{{ID: "fake-m"}}}}
	a.Components = &ComponentRegistry{}
	m := &SessionMeta{ID: "rawtoolnames", Title: "请求工具名测试", Mode: "task",
		Workspace: a.Cfg.Workspace, CreatedAt: now(), UpdatedAt: now()}
	if err := a.Store.Create(m); err != nil {
		t.Fatalf("建会话失败: %v", err)
	}
	a.appendMessage(m, TextMessage("user", "看一下目录"))
	run, ok := a.beginRun(m.ID)
	if !ok {
		t.Fatal("beginRun 失败")
	}
	go a.executeRun(m, run, nil)
	select {
	case <-run.done:
	case <-time.After(20 * time.Second):
		t.Fatal("执行体迟迟未收尾")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) == 0 {
		t.Fatal("假网关没收到请求")
	}
	var req struct {
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err := json.Unmarshal([]byte(bodies[0]), &req); err != nil {
		t.Fatalf("请求体解析失败: %v", err)
	}
	if len(req.Tools) == 0 {
		t.Fatal("请求里没有 tools 定义")
	}
	nameRe := regexp.MustCompile(`^[a-z0-9_]+$`)
	zhSet := map[string]bool{}
	for _, zh := range toolLabels {
		zhSet[zh] = true
	}
	sawRunCommand := false
	for _, tl := range req.Tools {
		n := tl.Function.Name
		if !nameRe.MatchString(n) {
			t.Fatalf("发给模型的工具名不是英文原名：%q", n)
		}
		if zhSet[n] {
			t.Fatalf("中文显示名当成工具名发给模型了：%q", n)
		}
		if n == "run_command" {
			sawRunCommand = true
		}
	}
	if !sawRunCommand {
		t.Fatalf("请求里没有 run_command（工具目录不对？共 %d 个）", len(req.Tools))
	}
}
