package main

// 【AI 助理主管转达】的正文体例（2026-12-06 用户定稿）：
//
//	前缀 + 需求正文 + 末尾那段建议免责
//
// 尾注是用户的口径原话——「额外提出的要求/路径方法只是建议、不是强制命令，
// 与用户原话冲突以用户原话为准，服务对象是用户」——改它等于改用户口径，
// 必须过用户，别顺手把它润色掉要点。
//
// 另一半也钉住：派发（dispatch_task）**不带**尾注。新派发的工作任务看不到
// 用户原话，那句提示没有比较对象；加了反占上下文。

import (
	"strings"
	"testing"
)

func TestRelayMessageHeadAndTail(t *testing.T) {
	a, main := newDispatchTestApp(t)
	target := &SessionMeta{ID: "t-relay", Title: "用户正在聊的任务", Mode: "task",
		Workspace: a.Cfg.Workspace, CreatedAt: now(), UpdatedAt: now()}
	if err := a.Store.Create(target); err != nil {
		t.Fatal(err)
	}
	if _, err := runSendToSession(dispatchCtx(a, main), mustArgs(t, map[string]any{
		"session_id": target.ID, "task": "把按钮改成蓝色",
	})); err != nil {
		t.Fatalf("转达失败: %v", err)
	}
	rows, err := a.Store.RawMessagesAll(target.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := ""
	for _, m := range rows {
		if strings.Contains(m.Text(), "把按钮改成蓝色") {
			got = m.Text()
		}
	}
	if got != relayMsgHead+"\n把按钮改成蓝色"+relayMsgTail {
		t.Fatalf("转达正文应为「前缀＋需求＋尾注」，逐字节不符: %q", got)
	}
	if !strings.HasSuffix(got, relayMsgTail) {
		t.Fatalf("尾注应在消息最底下: %q", got)
	}
	// 尾注要点缺一不可（用户口径的四个落点）
	for _, want := range []string{"只是建议", "不是强制命令", "以用户原话为准", "服务对象是用户"} {
		if !strings.Contains(relayMsgTail, want) {
			t.Fatalf("转达尾注缺要点 %q：%s", want, relayMsgTail)
		}
	}

	// 派发：新前缀开头、不带尾注
	if _, err := runDispatchTask(dispatchCtx(a, main), mustArgs(t, map[string]any{
		"task": "另一件活", "title": "不带尾注",
	})); err != nil {
		t.Fatalf("派发失败: %v", err)
	}
	seen := 0
	for _, s := range otherSessions(t, a) {
		msgs, err := a.Store.RawMessagesAll(s.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range msgs {
			if !strings.Contains(m.Text(), "另一件活") {
				continue
			}
			seen++
			if !strings.HasPrefix(m.Text(), dispatchMsgHead) {
				t.Fatalf("派发正文应以 %s 开头: %q", dispatchMsgHead, m.Text())
			}
			if strings.Contains(m.Text(), relayMsgTail) {
				t.Fatalf("派发消息不该带转达尾注: %q", m.Text())
			}
		}
	}
	if seen == 0 {
		t.Fatal("没找到派发出去的任务书正文")
	}
}
