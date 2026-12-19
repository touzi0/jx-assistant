package main

// 「定时一次执行成功即自动完成」的测试（2026-12-19 拍板：「执行过了就算完成」）：
//   - once 成功（AI 任务转交、程序任务跑通都算）→ 自动落 done+doneAt+AutoDone；
//   - 失败不自动归档：留在待执行（lastStatus=failed），交用户决定；
//   - daily / interval / manual 一律不自动归档（重复任务与纯清单语义）；
//   - update 落的完成一律是人工标记（清 AutoDone），重开时 AutoDone 随 Done 清零；
//   - 派发正文带「办完后用 todo_task_update 标完成」的提示（once 已自动标，
//     这句主要留给重复类与 manual 待办）。
//
// 断言统一用程序任务承载：dispatch 的自动归档分支在执行成功之后、与任务类型
// 无关（AI 任务的成功判定本就是「转交成功」，转交路径的既有测试在
// todo_dispatch_test.go）；AI 任务路径会 kick 执行体、异步装配技能运行时，
// 与测试的 TempDir 清理竞态（既有现象），这里刻意避开。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// once 的程序任务跑通 → 自动归档（done+autoDone+doneAt），视图不带下次执行
// 时间，列表文本注明系统自动归档。
func TestTodoOnceCommandSuccessAutoDone(t *testing.T) {
	a, s, _ := newTodoDispatchApp(t)
	view, err := s.create(todoRequest{
		Title: "跑个脚本", Description: "x",
		Executor: execCommand, Dir: a.Cfg.Workspace, Command: "Write-Output ok",
		Schedule: &Schedule{Kind: schedOnce, At: time.Now().Add(-time.Minute).UnixMilli()},
	})
	if err != nil {
		t.Fatalf("建程序任务失败: %v", err)
	}
	task := findTodoTask(t, s, view.ID)
	if _, err := s.dispatch(task, "schedule", task.Schedule.At); err != nil {
		t.Fatalf("程序任务应跑通: %v", err)
	}
	after := findTodoTask(t, s, view.ID)
	if !after.Done || !after.AutoDone || after.DoneAt <= 0 {
		t.Fatalf("once 执行成功应自动归档: done=%v autoDone=%v doneAt=%d", after.Done, after.AutoDone, after.DoneAt)
	}
	if after.LastStatus != "ok" {
		t.Fatalf("lastStatus 应为 ok: %q", after.LastStatus)
	}
	// 视图不带下次执行时间（已完成），列表文本带自动归档说明
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.find(view.ID); ok {
		vv := s.toView(cur, time.Now().UnixMilli())
		if vv.NextRunAt != 0 {
			t.Fatalf("已自动完成的任务不该带下次执行时间: %d", vv.NextRunAt)
		}
		if line := taskLine(vv); !strings.Contains(line, "系统自动归档") {
			t.Fatalf("列表文本应注明系统自动归档: %s", line)
		}
	}
}

// once 执行失败（执行体返回错误：目录建任务后被删，runTaskCommand 的 Stat
// 失败——即「目录被改名/移动后到点跑」的真实场景）→ 不自动归档：留在待执行、
// lastStatus=failed，交用户决定重试或标完成。
// （注：Windows 受限令牌沙箱的 wait 不携带真实退出码，exit 1 判不了失败——
// 那是沙箱的既有局限，与本改动无关，见 jobs.go 的说明。）
func TestTodoOnceFailureNotAutoDone(t *testing.T) {
	a, s, _ := newTodoDispatchApp(t)
	dir := filepath.Join(a.Cfg.Workspace, "会被删掉的目录")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatalf("建目录失败: %v", err)
	}
	view, err := s.create(todoRequest{
		Title: "会挂的脚本", Description: "x",
		Executor: execCommand, Dir: dir, Command: "Write-Output hi",
		Schedule: &Schedule{Kind: schedOnce, At: time.Now().Add(-time.Minute).UnixMilli()},
	})
	if err != nil {
		t.Fatalf("建程序任务失败: %v", err)
	}
	if err := os.Remove(dir); err != nil {
		t.Fatalf("删目录失败: %v", err)
	}
	task := findTodoTask(t, s, view.ID)
	if _, err := s.dispatch(task, "schedule", task.Schedule.At); err == nil {
		t.Fatal("目录无效应判失败")
	}
	after := findTodoTask(t, s, view.ID)
	if after.Done || after.AutoDone || after.LastStatus != "failed" {
		t.Fatalf("失败的 once 不该自动归档: done=%v autoDone=%v status=%q", after.Done, after.AutoDone, after.LastStatus)
	}
}

// 重复类与 manual：执行成功也不自动归档（执行多少次都留在待执行）。
func TestTodoRecurringAndManualNeverAutoDone(t *testing.T) {
	a, s, _ := newTodoDispatchApp(t)
	kinds := []struct {
		name     string
		schedule Schedule
	}{
		{"daily", Schedule{Kind: schedDaily, Time: "08:00"}},
		{"interval", Schedule{Kind: schedInterval, EveryMinutes: 30}},
		{"manual", Schedule{Kind: schedManual}},
	}
	for _, k := range kinds {
		view, err := s.create(todoRequest{
			Title: k.name + " 脚本", Description: "x",
			Executor: execCommand, Dir: a.Cfg.Workspace, Command: "Write-Output ok",
			Schedule: &k.schedule,
		})
		if err != nil {
			t.Fatalf("建 %s 任务失败: %v", k.name, err)
		}
		task := findTodoTask(t, s, view.ID)
		if _, err := s.dispatch(task, "schedule", time.Now().UnixMilli()); err != nil {
			t.Fatalf("%s 执行失败: %v", k.name, err)
		}
		after := findTodoTask(t, s, view.ID)
		if after.Done || after.AutoDone {
			t.Fatalf("%s 任务不该被自动归档: %+v", k.name, after)
		}
		if after.LastStatus != "ok" {
			t.Fatalf("%s lastStatus 应为 ok: %q", k.name, after.LastStatus)
		}
	}
}

// update 落的完成一律是人工标记（AutoDone=false）：自动归档后再人工标，来源换成
// 人工；重开时 AutoDone 随 Done 清零。
func TestTodoUpdateDoneIsManualMarkAndReopenClearsAutoDone(t *testing.T) {
	a, s, _ := newTodoDispatchApp(t)
	view, err := s.create(todoRequest{
		Title: "自动归档后重标", Description: "x",
		Executor: execCommand, Dir: a.Cfg.Workspace, Command: "Write-Output ok",
		Schedule: &Schedule{Kind: schedOnce, At: time.Now().Add(-time.Minute).UnixMilli()},
	})
	if err != nil {
		t.Fatalf("建任务失败: %v", err)
	}
	task := findTodoTask(t, s, view.ID)
	if _, err := s.dispatch(task, "schedule", task.Schedule.At); err != nil {
		t.Fatalf("执行失败: %v", err)
	}
	if after := findTodoTask(t, s, view.ID); !after.AutoDone {
		t.Fatalf("应先自动归档: %+v", after)
	}
	// 人工再标一次：仍是完成，但来源换成人工（AutoDone 清）
	if _, err := s.update(todoRequest{ID: view.ID, Done: todoBoolPtr(true)}); err != nil {
		t.Fatalf("人工标记失败: %v", err)
	}
	if after := findTodoTask(t, s, view.ID); !after.Done || after.AutoDone {
		t.Fatalf("update 落的完成应视为人工标记: done=%v autoDone=%v", after.Done, after.AutoDone)
	}
	// 重开：Done/DoneAt/AutoDone 全清
	if _, err := s.update(todoRequest{ID: view.ID, Done: todoBoolPtr(false)}); err != nil {
		t.Fatalf("重开失败: %v", err)
	}
	if after := findTodoTask(t, s, view.ID); after.Done || after.DoneAt != 0 || after.AutoDone {
		t.Fatalf("重开应清完成状态: %+v", after)
	}
}

// 派发正文带完成标记提示（给重复类/手动待办的通用提示；once 已自动标）。
func TestTodoDispatchTextHasCompletionHint(t *testing.T) {
	text := dispatchText(&TaskItem{Title: "标题", Description: "描述正文"}, &RunRecord{Trigger: "schedule"})
	for _, want := range []string{"【待办任务派发｜定时触发】", "标题", "描述正文", "todo_task_update", "标为完成"} {
		if !strings.Contains(text, want) {
			t.Fatalf("派发正文缺 %q: %s", want, text)
		}
	}
}
