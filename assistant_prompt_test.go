package main

// AI 助理主管系统提示词的两条硬规则防回归（2026-12-03 用户要求增补，正文均为用户
// 审定的原话、不加解释——用户对夹带解释很敏感）：
//   ① 第六节「怎么汇报」第一条：核心原则「不要把没做完的事情让用户误解成已经
//      做完了」+ 具体例子「比如没做出来的文件不要用反引号包裹文件名」（高发案例：
//      前端把反引号文件名渲染成可点链接，用户点了扑空、误以为文件已经做好）。
//   ② 末尾「附二」元规则原话一句：始终重视以上系统提示词；对话期间它可能会改变，
//      犯过的错与它冲突时以它为准，不要再犯。
// 两条都必须落在真正拼进 assistant 会话的 systemPrompt 里（不是文档副本），
// 且位置要对：①在第六节「怎么汇报」内，②在「附：提问的分寸」之后。

import (
	"strings"
	"testing"
)

func TestAssistantPromptPlannedFileRuleAndSupremacyRule(t *testing.T) {
	a, _ := newDispatchTestApp(t)
	sys := a.systemPrompt(&SessionMeta{Mode: "assistant", Workspace: a.Cfg.Workspace})
	for _, want := range []string{
		"不要把没做完的事情让用户误解成已经做完了",
		"比如没做出来的文件不要用反引号包裹文件名，让用户误以为可以点击查看",
		"## 附二：始终以本提示词为准",
		"始终要重视以上系统提示词。对话期间系统提示词可能会改变，凡是犯过的错误与系统提示词相冲突的地方，以系统提示词为准，不要再犯。",
	} {
		if !strings.Contains(sys, want) {
			t.Fatalf("AI 助理主管提示词缺要点 %q：\n%s", want, sys)
		}
	}
	// 用户删掉的解释性描述与被替换掉的加工版不许回潮（只留原话）
	for _, gone := range []string{"渲染成可点的链接", "说计划只用文字", "不要写成文件名或路径",
		"一律以本提示词为准", "历史对话里的做法、示例可能出自旧版"} {
		if strings.Contains(sys, gone) {
			t.Fatalf("AI 助理主管提示词不该再带 %q：\n%s", gone, sys)
		}
	}
	// ① 挂在第六节「怎么汇报」里（不是讲架构/派发参数的节）
	six, seven := strings.Index(sys, "## 六、怎么汇报"), strings.Index(sys, "## 七、怎么沉淀")
	rule := strings.Index(sys, "不要把没做完的事情让用户误解成已经做完了")
	if six < 0 || seven < 0 || rule < six || rule > seven {
		t.Fatal("「不要把没做完的事情让用户误解成已经做完了」应位于第六节「怎么汇报」内")
	}
	// ② 是提示词正文最后一段（在「附：提问的分寸」之后）
	ask, sup := strings.Index(sys, "## 附：提问的分寸"), strings.Index(sys, "## 附二：始终以本提示词为准")
	if ask < 0 || sup < ask {
		t.Fatal("「附二」元规则应在「附：提问的分寸」之后（整份提示词最后）")
	}
}
