package main

// 自动化钩子（executor=hook）的纯函数与判断链路测试：
//   - 检查命令输出的解析：夹带日志噪声、多行缩进 JSON；只认 {"events":[…]} 一种协议
//     （邮件技能结果文件的 messages、ERP 接口的 records、裸数组等别的形状一律不认）；
//   - 触发条件的过滤；
//   - 钩子就是一条命令：命令与工作目录必填，条件可选可改可清，改回 AI 任务时配置随之清掉；
//   - 首次检查建基线不唤起 → 同一批事件不重复唤起 → 新事件才唤起，消息里带着
//     任务描述与事件内容；长期助理与新工作任务两条投递都走到；
//   - 唤起消息的形状（标题行、任务、事件数上限、正文缩进）。

import (
	"strings"
	"testing"
	"time"
)

func TestHookLastJSONDocument(t *testing.T) {
	cases := []struct {
		name, in string
		ok       bool
	}{
		{"纯 JSON", `{"events":[]}`, true},
		{"缩进多行", "{\n \"ok\": true,\n \"events\": [\n  {\"id\": 1}\n ]\n}", true},
		{"前面有日志噪声", "[账号] ly***@qq.com | 协议 IMAP\n---- 拉取完成: 0/0 封 ----\n{\"events\":[{\"id\":\"9\"}]}", true},
		{"噪声里也有花括号但不是行首文档", "  [进度] {x}\n{\"events\":[]}", true},
		{"尾随文本", "{\"events\":[]}\nCSV: foo.csv", true},
		{"没有 JSON", "hello\nworld", false},
		{"空", "   ", false},
	}
	for _, c := range cases {
		doc, ok := lastJSONDocument(c.in)
		if ok != c.ok {
			t.Fatalf("%s: ok=%v, want %v", c.name, ok, c.ok)
		}
		if ok && doc == nil {
			t.Fatalf("%s: 解析出 nil", c.name)
		}
	}
}

func TestHookNormalizeEvents(t *testing.T) {
	events, err := normalizeHookEvents(hookTestJSON(t, `{"events":[{"id":"a1","title":"新邮件","detail":"正文","time":"2026-12-04 10:00"},{"title":"无id"}]}`))
	if err != nil {
		t.Fatalf("通用形状解析失败: %v", err)
	}
	if len(events) != 2 || events[0].ID != "a1" || events[0].Title != "新邮件" || events[0].Time != "2026-12-04 10:00" {
		t.Fatalf("通用形状不对: %+v", events)
	}
	if !strings.HasPrefix(events[1].ID, "auto:") {
		t.Fatalf("没有 id 的事件应合成去重键, got %+v", events[1])
	}

	// 单据类监控同理：命令自己把记录整理成 events（一条编造的销售订单，正文带单号/客户/金额）
	events, err = normalizeHookEvents(hookTestJSON(t, "{\n \"events\": [\n  {\n   \"id\": \"9000000000000000001\",\n   \"title\": \"SO209901010001 示例客户\",\n   \"detail\": \"{\\\"salesOrderNo\\\":\\\"SO209901010001\\\",\\\"partnerName\\\":\\\"示例客户\\\",\\\"totalIncl\\\": 1234.5}\",\n   \"time\": \"2026-01-01 10:00:00\"\n  }\n ]\n}"))
	if err != nil || len(events) != 1 {
		t.Fatalf("events 形状解析失败: %v %+v", err, events)
	}
	e := events[0]
	if e.ID != "9000000000000000001" || !strings.Contains(e.Title, "SO209901010001") || !strings.Contains(e.Title, "示例客户") ||
		!strings.Contains(e.Detail, "totalIncl") || e.Time != "2026-01-01 10:00:00" {
		t.Fatalf("事件字段不对: %+v", e)
	}
	// 数字 id 也当字符串
	if events, err = normalizeHookEvents(hookTestJSON(t, `{"events":[{"id":1001,"title":"x"}]}`)); err != nil || len(events) != 1 || events[0].ID != "1001" {
		t.Fatalf("数字 id 解析不对: %v %+v", err, events)
	}
	// 数组里不是对象的条目跳过；协议外的字段不映射（subject/from 只当不存在）
	events, err = normalizeHookEvents(hookTestJSON(t, `{"events":["裸字符串",{"id":"7","subject":"询价","from":"a@b.c","time":"2026-01-01 09:00:00"}]}`))
	if err != nil || len(events) != 1 || events[0].ID != "7" || events[0].Title != "" || events[0].Detail != "" {
		t.Fatalf("协议外的字段不应被映射: %v %+v", err, events)
	}

	// 只认一种协议：邮件技能 fetch.py 的 messages、ERP 接口的 records、data.records、裸数组都不认
	for name, in := range map[string]string{
		"messages": `{"count":1,"messages":[{"uid":1001,"subject":"询价"}]}`,
		"records":  `{"ok":true,"records":[{"id":1,"salesOrderNo":"SO1"}]}`,
		"data":     `{"data":{"total":2,"records":[{"id":"a"},{"id":"b"}]}}`,
		"裸数组":      `[{"id":1,"title":"x"}]`,
		"没数组":      `{"ok":true,"total":0}`,
	} {
		if ev, err := normalizeHookEvents(hookTestJSON(t, in)); err == nil {
			t.Fatalf("%s 形状不该被认: %+v", name, ev)
		}
	}

	// stdout 里没有 JSON 文档就报错（结果只认 stdout，不读什么结果文件）
	if _, err := parseHookEvents("hello\nworld"); err == nil {
		t.Fatal("输出里没有 JSON 应报错")
	}
}

func TestHookFilterEvents(t *testing.T) {
	events := []HookEvent{
		{ID: "1", Title: "询价：保护膜", Detail: "正文"},
		{ID: "2", Title: "RE: 报价单", Detail: "正文"},
		{ID: "3", Title: "周末团建通知", Detail: "正文"},
	}
	if got := filterHookEvents(events, ""); len(got) != 3 {
		t.Fatalf("空条件应全部通过, got %d", len(got))
	}
	if got := filterHookEvents(events, "询价, 报价；团建/没有的"); len(got) != 3 {
		t.Fatalf("中英文分隔符都该认, got %+v", got)
	}
	if got := filterHookEvents(events, "报价"); len(got) != 1 || got[0].ID != "2" {
		t.Fatalf("关键词过滤不对, got %+v", got)
	}
	if got := filterHookEvents(events, "正文"); len(got) != 3 {
		t.Fatalf("正文也算匹配范围, got %+v", got)
	}
}

// 基线 → 去重 → 唤起 的完整链路（直接调 consumeHookEvents，命令执行另见端到端）。
func TestHookConsumeBaselineDedupAndWake(t *testing.T) {
	a, s, mgr := newTodoDispatchApp(t)
	view, err := s.create(todoRequest{
		Title: "客服邮箱询价监控", Description: "读这封邮件，是询价就整理成报价单草稿汇报给我",
		Executor: execHook, Target: targetManager, Hook: &HookConfig{},
		Schedule: &Schedule{Kind: schedInterval, EveryMinutes: 1},
		Dir:      a.Cfg.Workspace, Command: "Write-Output '{}'",
	})
	if err != nil {
		t.Fatalf("建钩子失败: %v", err)
	}
	task := findTodoTask(t, s, view.ID)
	if task.Hook == nil || task.Target != targetManager || task.Command != "Write-Output '{}'" {
		t.Fatalf("钩子配置没保存好: %+v", task)
	}
	if describeExecutor(task) == "" || !strings.Contains(describeExecutor(task), "钩子") {
		t.Fatalf("describeExecutor 应认得钩子: %q", describeExecutor(task))
	}

	run := func(events ...HookEvent) (*RunRecord, string, error) {
		rec := &RunRecord{ID: "run-" + newID()[:6], TaskID: task.ID, Trigger: "schedule", StartedAt: time.Now().UnixMilli()}
		s.mu.Lock()
		s.data.Records = append(s.data.Records, rec)
		s.mu.Unlock()
		sid, err := s.consumeHookEvents(task, rec, events, len(events))
		return rec, sid, err
	}
	a1 := HookEvent{ID: "100", Title: "旧邮件", Detail: "旧正文"}
	b1 := HookEvent{ID: "101", Title: "旧邮件二", Detail: "旧正文"}

	// 首次检查：建基线、不唤起
	rec, sid, err := run(a1, b1)
	if err != nil || sid != "" {
		t.Fatalf("首次检查不应唤起: sid=%q err=%v", sid, err)
	}
	if !strings.Contains(rec.Summary, "基线") || !strings.Contains(rec.Summary, "2 条") {
		t.Fatalf("首次检查摘要不对: %q", rec.Summary)
	}
	if h := findTodoTask(t, s, task.ID).Hook; !h.Baseline || len(h.Seen) != 2 {
		t.Fatalf("基线应记下 2 个 id: %+v", h)
	}
	// 同一批再来：无新增、不唤起
	rec, sid, err = run(a1, b1)
	if err != nil || sid != "" || !strings.Contains(rec.Summary, "无新增") {
		t.Fatalf("重复事件应判无新增: sid=%q err=%v summary=%q", sid, err, rec.Summary)
	}
	if msgHas(t, a, mgr.ID, "自动化钩子触发") {
		t.Fatal("基线与无新增都不该往长期助理发消息")
	}

	// 新事件：唤起长期助理，消息里带任务描述与事件
	c1 := HookEvent{ID: "102", Title: "询价：保护膜 100 卷", Detail: "发件人 张三 <zs@example.com>\n您好，想问一下价格", Time: "2026-12-04 10:12"}
	rec, sid, err = run(b1, c1)
	if err != nil || sid != mgr.ID {
		t.Fatalf("新事件应唤起长期助理 %s: sid=%q err=%v", mgr.ID, sid, err)
	}
	if !strings.Contains(rec.Summary, "发现 1 条新事件") || !strings.Contains(rec.Summary, "询价：保护膜") {
		t.Fatalf("唤起摘要不对: %q", rec.Summary)
	}
	if !msgHas(t, a, mgr.ID, "自动化钩子触发", "客服邮箱询价监控", "读这封邮件，是询价就整理成报价单草稿汇报给我", "询价：保护膜 100 卷", "zs@example.com", "本次发现 1 条新事件") {
		t.Fatal("长期助理应收到含任务描述与事件内容的消息")
	}
	if h := findTodoTask(t, s, task.ID).Hook; len(h.Seen) != 3 {
		t.Fatalf("唤起后新事件应记入 seen: %+v", h.Seen)
	}
	// 再来一次同一批：不重复唤起
	if _, sid, err = run(b1, c1); err != nil || sid != "" {
		t.Fatalf("已处理的事件不应重复唤起: sid=%q err=%v", sid, err)
	}
	msgs, _ := a.Store.RawMessagesAll(mgr.ID)
	count := 0
	for _, m := range msgs {
		if strings.Contains(m.Text(), "自动化钩子触发") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("长期助理应只收到 1 条钩子消息, got %d", count)
	}

	// 换成「新的工作任务」目标：建独立会话，标题带首条事件
	if _, err := s.update(todoRequest{ID: task.ID, Target: targetTask}); err != nil {
		t.Fatalf("改执行目标失败: %v", err)
	}
	task = findTodoTask(t, s, task.ID)
	before := len(todoAllSessions(t, a))
	rec, sid, err = run(c1, HookEvent{ID: "103", Title: "第二封询价", Detail: "x"})
	if err != nil || sid == "" || sid == mgr.ID {
		t.Fatalf("新工作任务目标应新建会话: sid=%q err=%v", sid, err)
	}
	if len(todoAllSessions(t, a)) != before+1 {
		t.Fatal("应只新建一个会话")
	}
	if !msgHas(t, a, sid, "第二封询价", "客服邮箱询价监控") {
		t.Fatal("新会话应收到事件消息")
	}
	meta, _ := a.Store.Get(sid)
	if !strings.Contains(meta.Title, "客服邮箱询价监控｜") || !strings.Contains(meta.Title, "第二封询价") {
		t.Fatalf("会话标题应带首条事件, got %q", meta.Title)
	}
	if h := findTodoTask(t, s, task.ID).Hook; len(h.Seen) != 4 {
		t.Fatalf("新事件应记入 seen: %+v", h.Seen)
	}
}

func TestHookMessageShape(t *testing.T) {
	task := &TaskItem{Title: "钩子名", Description: "要做的事", Schedule: Schedule{Kind: schedInterval, EveryMinutes: 10},
		Hook: &HookConfig{}}
	events := []HookEvent{}
	for i := 0; i < hookMaxInMessage+3; i++ {
		events = append(events, HookEvent{ID: string(rune('a' + i)), Title: "事件", Detail: "多行\n正文"})
	}
	msg := hookMessage(task, events)
	for _, want := range []string{"【自动化钩子触发】", "钩子：钩子名（每隔 10 分钟）", "任务：要做的事", "本次发现 23 条新事件", "另有 3 条未列出"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("消息缺少 %q:\n%s", want, msg)
		}
	}
	if strings.Count(msg, "多行\n   正文") != hookMaxInMessage {
		t.Fatal("正文应缩进且最多带 hookMaxInMessage 条")
	}
}

// 钩子就是一条命令：命令与工作目录必填（与程序任务同一套校验）；触发条件可选，
// 建的时候没给也行，之后可改可清。没有任何"监控来源"之类的预制类型。
func TestHookIsJustACommand(t *testing.T) {
	a, s, _ := newTodoDispatchApp(t)
	base := todoRequest{
		Title: "监控邮箱新邮件", Description: "示例：收到新邮件就让我看", Executor: execHook,
		Schedule: &Schedule{Kind: schedInterval, EveryMinutes: 10}, Dir: a.Cfg.Workspace,
	}
	noCmd := base
	if _, err := s.create(noCmd); err == nil || !strings.Contains(err.Error(), "检查命令") {
		t.Fatalf("没填命令应报错, got %v", err)
	}
	noDir := base
	noDir.Command, noDir.Dir = "Write-Output '{}'", ""
	if _, err := s.create(noDir); err == nil || !strings.Contains(err.Error(), "工作目录") {
		t.Fatalf("没选工作目录应报错, got %v", err)
	}
	plain := base
	plain.Command = "Write-Output '{}'" // 不带 hook 条件也能建
	v, err := s.create(plain)
	if err != nil {
		t.Fatalf("不带条件的钩子应能建: %v", err)
	}
	if h := findTodoTask(t, s, v.ID).Hook; h == nil || h.Condition != "" {
		t.Fatalf("条件应为空: %+v", h)
	}
	withCond := base
	withCond.Command = "python fetch.py"
	withCond.Hook = &HookConfig{Condition: " 询价, 报价 "}
	v, err = s.create(withCond)
	if err != nil {
		t.Fatalf("带条件的钩子应能建: %v", err)
	}
	if h := findTodoTask(t, s, v.ID).Hook; h.Condition != "询价, 报价" {
		t.Fatalf("条件应去首尾空白: %q", h.Condition)
	}
	// 改条件 / 清条件；改坏命令（清空）要报错而不是把任务改残
	if _, err := s.update(todoRequest{ID: v.ID, Hook: &HookConfig{Condition: "报价"}}); err != nil {
		t.Fatalf("改条件失败: %v", err)
	}
	if h := findTodoTask(t, s, v.ID).Hook; h.Condition != "报价" || h.Baseline || len(h.Seen) != 0 {
		t.Fatalf("改条件后状态不对: %+v", h)
	}
	if _, err := s.update(todoRequest{ID: v.ID, Hook: &HookConfig{Condition: ""}}); err != nil {
		t.Fatalf("清条件失败: %v", err)
	}
	if h := findTodoTask(t, s, v.ID).Hook; h.Condition != "" {
		t.Fatalf("条件应已清空: %q", h.Condition)
	}
	// 命令传空 = 保持不变（与程序任务同一规则：firstNonEmpty 回落原值），不会把任务改残
	if _, err := s.update(todoRequest{ID: v.ID, Command: " "}); err != nil {
		t.Fatalf("命令传空应保持不变而不是报错: %v", err)
	}
	if task := findTodoTask(t, s, v.ID); task.Command != "python fetch.py" {
		t.Fatalf("命令应保持原值: %q", task.Command)
	}
	// 改回 AI 任务时钩子配置随之清掉
	if _, err := s.update(todoRequest{ID: v.ID, Executor: execAssistant}); err != nil {
		t.Fatalf("改回 AI 任务失败: %v", err)
	}
	if task := findTodoTask(t, s, v.ID); task.Hook != nil || task.Command != "" || task.Executor != execAssistant {
		t.Fatalf("改回 AI 任务后不应再带钩子: %+v", task)
	}
}

func hookTestJSON(t *testing.T, s string) any {
	t.Helper()
	v, err := decodeJSON(s)
	if err != nil {
		t.Fatalf("测试 JSON 非法: %v", err)
	}
	return v
}
