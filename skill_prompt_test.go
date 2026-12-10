package main

// 创建技能模式提示词的「走别人系统前端路径」防回归（2026-12-08 用户要求增补，
// 正文为老板原话、一字不改——与 assistant_prompt_test.go 守的 2026-12-03 增补
// 同一纪律）：操作系统/操作网页类任务要遵守被管理系统原有的权限、不绕过其
// 前端权限、尽量走前端路径、脚本只是快速模拟人的操作、安全优先于效率。
// 必须落在真正拼进 skill-create 会话的 systemPrompt 里（不是文档副本），且
// 位置要对：在「权限与验证」段内、「默认完全访问」与「关键步骤吃不准时」
// 之间——本模式的完全访问是自己的工具边界，紧跟其后的原话正是「不越别人
// 系统的界」的对照位。

import (
	"strings"
	"testing"
)

func TestSkillPromptFrontendPermissionRule(t *testing.T) {
	a, _ := newDispatchTestApp(t)
	sys := a.systemPrompt(&SessionMeta{Mode: "skill-create", Workspace: a.Cfg.Workspace})
	// 整段原话一字不差（含强调记号），拆开断言会放过语序改写
	quote := "涉及到**操作系统、操作网页**一类的任务，要注意**遵守管理系统原有的权限，不要绕过他们的前端权限**。所以要**尽量走别人系统的前端路径**，**脚本只是快速模拟人的操作**。**既要追求效率，但首先要保证安全，在安全的情况下追求效率。**"
	if !strings.Contains(sys, quote) {
		t.Fatalf("创建技能提示词缺整段原话（前端权限红线）：%q", quote)
	}
	perm := strings.Index(sys, "权限与验证：本模式默认完全访问")
	verify := strings.Index(sys, "关键步骤吃不准时，亲自用")
	rule := strings.Index(sys, quote)
	if perm < 0 || verify < 0 || rule < 0 {
		t.Fatal("定位标记缺失：权限与验证段头 / 关键步骤吃不准时 / 原话")
	}
	if rule < perm || rule > verify {
		t.Fatal("原话应在「权限与验证」段内（默认完全访问之后、关键步骤验证之前），不在段内会失去对照语境")
	}
}
