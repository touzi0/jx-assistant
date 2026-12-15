package main

// upload_files（browser_click 的程序化上传）路径准入策略的针对性测试。
// 这一层是安全边界：它决定「模型能把这个文件内容交给任意网站吗」，
// 所以每条规则都钉死——工作区放行 / 工作区外只有用户明说才放行 /
// 其余拒绝且错误可读。真机上传行为见 browser_panel_upload_darwin_test.go。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// uploadTestCtx 造一个带临时工作区的会话上下文（Store 在临时目录）。
func uploadTestCtx(t *testing.T) (*toolContext, *SessionMeta) {
	t.Helper()
	a := newCompactTestApp(t)
	ws := t.TempDir()
	a.Cfg.Workspace = ws
	sess := &SessionMeta{ID: "s-upload", Title: "上传准入", Mode: "task", Workspace: ws}
	if err := a.Store.Create(sess); err != nil {
		t.Fatalf("建会话失败: %v", err)
	}
	return &toolContext{app: a, sess: sess, emit: func(Event) {}}, sess
}

func writeFile(t *testing.T, p, body string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("建目录失败: %v", err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("写文件失败: %v", err)
	}
	return p
}

// TestUploadFilesWorkspace 工作区内（含相对路径、目录）一律放行——AI 自己造的
// 产物与用户上传的附件都在这里，这是最常见的上传来源。
func TestUploadFilesWorkspace(t *testing.T) {
	tc, _ := uploadTestCtx(t)
	ws := tc.workspace()
	inside := writeFile(t, filepath.Join(ws, "报告.pdf"), "pdf")
	sub := filepath.Join(ws, ".jxai", "uploads")
	writeFile(t, filepath.Join(sub, "附件.txt"), "x")

	got, err := validateUploadFiles(tc, []string{inside, "报告.pdf", sub})
	if err != nil {
		t.Fatalf("工作区内路径应放行: %v", err)
	}
	if len(got) != 3 { // inside 与「报告.pdf」(相对) 是同一个文件，去重后 2 个 + 目录
		t.Logf("规范化结果: %v", got)
	}
	for _, p := range got {
		if !filepath.IsAbs(p) {
			t.Fatalf("返回的应是绝对路径: %v", got)
		}
	}
	if len(got) != 2 {
		t.Fatalf("同一文件的绝对/相对写法应去重（实得 %v）", got)
	}
}

// TestUploadFilesOutsideDenied 工作区外、用户没提过的路径：拒绝，且错误文案必须
// 说清规则与出路（这是模型读的第一手信息）。
func TestUploadFilesOutsideDenied(t *testing.T) {
	tc, _ := uploadTestCtx(t)
	out := writeFile(t, filepath.Join(t.TempDir(), "简历.pdf"), "x")
	_, err := validateUploadFiles(tc, []string{out})
	if err == nil {
		t.Fatalf("工作区外未授权的路径必须拒绝: %s", out)
	}
	for _, want := range []string{"拒绝上传工作区外", "用户在本会话里明确给出", "工作区内"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("拒绝文案缺 %q: %v", want, err)
		}
	}
	t.Logf("拒绝文案: %v", err)
}

// TestUploadFilesUserMentioned 用户在本会话里明说过的工作区外路径：放行（绝对
// 路径与 ~ 家目录写法都算）。模型自己说的话不算数。
func TestUploadFilesUserMentioned(t *testing.T) {
	tc, sess := uploadTestCtx(t)
	out := writeFile(t, filepath.Join(t.TempDir(), "用户的资料.pdf"), "x")
	if err := tc.app.Store.Append(sess.ID, Message{Role: "user", Content: "把这个文件上传到仓库附件：" + out}); err != nil {
		t.Fatalf("落用户消息失败: %v", err)
	}
	if _, err := validateUploadFiles(tc, []string{out}); err != nil {
		t.Fatalf("用户明确给出的路径应放行: %v", err)
	}

	// 模型自己（assistant 行）写的路径不构成授权
	tc2, sess2 := uploadTestCtx(t)
	out2 := writeFile(t, filepath.Join(t.TempDir(), "模型的资料.pdf"), "x")
	_ = tc2.app.Store.Append(sess2.ID, Message{Role: "assistant", Content: "我要上传 " + out2})
	if _, err := validateUploadFiles(tc2, []string{out2}); err == nil {
		t.Fatalf("assistant 行提到的路径不能当作用户授权")
	}

	// ~ 写法：用户复制粘贴里最常见的家目录写法
	tHome, err := os.UserHomeDir()
	if err != nil {
		t.Skip("取不到用户主目录，~ 分支跳过")
	}
	dir, derr := os.MkdirTemp(tHome, ".jx-upload-probe-")
	if derr != nil {
		t.Skipf("主目录不可写（%v），~ 分支跳过", derr)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	homeFile := writeFile(t, filepath.Join(dir, "家目录文件.txt"), "x")
	rel, _ := filepath.Rel(tHome, homeFile)
	tc3, sess3 := uploadTestCtx(t)
	_ = tc3.app.Store.Append(sess3.ID, Message{Role: "user", Content: "上传 ~/" + filepath.ToSlash(rel) + " 这个"})
	if _, err := validateUploadFiles(tc3, []string{homeFile}); err != nil {
		t.Fatalf("用户用 ~ 写法给出的路径应放行: %v", err)
	}
	t.Logf("~ 写法放行: ~/%s", filepath.ToSlash(rel))
}

// TestUploadFilesRejectsMissing 不存在的文件：拒绝（不把「可能拼错的路径」交给
// 页面，WebKit 拿到不存在的 URL 只会静默给空）。
func TestUploadFilesRejectsMissing(t *testing.T) {
	tc, _ := uploadTestCtx(t)
	if _, err := validateUploadFiles(tc, []string{filepath.Join(tc.workspace(), "没有这个文件.pdf")}); err == nil {
		t.Fatal("不存在的文件应拒绝")
	} else if !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("错误文案应说文件不存在: %v", err)
	}
}

// TestUploadFilesEmptyIsCancel 空清单是合法的「明确取消」：不报错、不登记。
func TestUploadFilesEmptyIsCancel(t *testing.T) {
	tc, _ := uploadTestCtx(t)
	got, err := validateUploadFiles(tc, nil)
	if err != nil || got != nil {
		t.Fatalf("空清单应是合法的取消语义（got=%v err=%v）", got, err)
	}
	got, err = validateUploadFiles(tc, []string{"  "})
	if err == nil {
		t.Fatalf("空字符串路径应报可读错误（got=%v）", got)
	}
}
