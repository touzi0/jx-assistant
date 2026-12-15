package main

// 环境快照 dump（验收对照用）：JX_ENVSNAP_OUT=<路径> 时把两种形态会话的
// envPrompt 全文写盘（full 档带全部能力 / workspace 档无能力），供改动前后
// 逐字节比对与平台文案审查（mac 快照不得含 Windows 专属段落）。不设环境
// 变量即跳过，不参与常规测试轮。
//
// 平台无关的行（模型清单、时间派生等）随环境略有不同，比对时聚焦平台
// 分派的公告行；文件头带一行生成环境备注，方便区分来源。

import (
	"os"
	"strings"
	"testing"
)

func TestEnvSnapDump(t *testing.T) {
	out := os.Getenv("JX_ENVSNAP_OUT")
	if out == "" {
		t.Skip("设 JX_ENVSNAP_OUT=<路径> 才输出环境快照全文（验收对照用）")
	}
	a, _ := newDispatchTestApp(t)
	// 打开 git 工具门（gitToolEnabled 依赖组件注册表）：空 manifest 注册表
	// 够用——只为让 envPrompt 渲染 git 公告行，覆盖平台分派。
	a.Components = &ComponentRegistry{
		items:   map[string]componentEntry{gitComponentID: {}},
		enabled: map[string]bool{},
	}

	var b strings.Builder
	b.WriteString("# 生成平台：darwin=" + boolStr(isDarwinRuntime) + " windows=" + boolStr(isWindowsRuntime) + " linux=" + boolStr(isLinuxRuntime) + " android=" + boolStr(isAndroidRuntime) + "\n")

	b.WriteString("=== 形态1：coding / 完全访问（捆绑全部能力） ===\n")
	full := &SessionMeta{ID: "dump-full", Title: "dump", Mode: "coding", Permission: permFull,
		Workspace: a.Cfg.Workspace, VoiceUsed: true, CreatedAt: now(), UpdatedAt: now()}
	if err := a.Store.Create(full); err != nil {
		t.Fatalf("建会话失败: %v", err)
	}
	b.WriteString(a.envPrompt(full))

	b.WriteString("\n=== 形态2：coding / 只改工作区（无能力开关） ===\n")
	ws := &SessionMeta{ID: "dump-ws", Title: "dump", Mode: "coding", Permission: permWorkspace,
		Workspace: a.Cfg.Workspace, CreatedAt: now(), UpdatedAt: now()}
	if err := a.Store.Create(ws); err != nil {
		t.Fatalf("建会话失败: %v", err)
	}
	b.WriteString(a.envPrompt(ws))

	b.WriteString("\n=== 形态3：skill-create / 只改工作区（演示记录器段落） ===\n")
	sc := &SessionMeta{ID: "dump-sc", Title: "dump", Mode: "skill-create", Permission: permWorkspace,
		Workspace: a.Cfg.Workspace, CreatedAt: now(), UpdatedAt: now()}
	if err := a.Store.Create(sc); err != nil {
		t.Fatalf("建会话失败: %v", err)
	}
	b.WriteString(a.envPrompt(sc))

	if err := os.WriteFile(out, []byte(b.String()), 0o644); err != nil {
		t.Fatalf("写快照文件失败: %v", err)
	}
	t.Logf("环境快照已写入 %s（%d 字节）", out, b.Len())
}

func boolStr(v bool) string {
	if v {
		return "true"
	}
	return "false"
}
