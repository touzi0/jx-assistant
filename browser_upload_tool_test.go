package main

// browser_click 的 upload_files 在工具层的接线与准入测试：越界路径必须由工具
// 拦下（不是靠面板自觉），清单要原样落到 panelUploader、普通点击不许登记。
// 真机「页面真的收到文件」的验收在 browser_panel_upload_darwin_test.go（E2E）。

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// uploadCapableTarget 会程序化上传的假面板（其余行为沿用 fakeBrowserTarget）。
type uploadCapableTarget struct {
	*fakeBrowserTarget
	uploaded []string
	lastSel  string
	wait     time.Duration // 工具层给上传收口的时间预算（upload_wait_sec）
}

func (u *uploadCapableTarget) ClickUpload(selector string, trusted bool, files []string, wait time.Duration) (string, error) {
	u.lastSel = selector
	u.uploaded = files
	u.wait = wait
	return "（假面板）已点击 " + selector, nil
}

// uploadToolCtx 造一个「会话已开操作浏览器能力 + 假面板已就位」的工具上下文。
func uploadToolCtx(t *testing.T) (*toolContext, *uploadCapableTarget, string) {
	t.Helper()
	a, main := newDispatchTestApp(t)
	key := browserProfileKey(main.ID)
	up := &uploadCapableTarget{fakeBrowserTarget: &fakeBrowserTarget{started: true, where: "右栏（假）"}}
	a.panelMu.Lock()
	a.panels = map[string]browserTarget{key: up}
	a.panelDispatch = func(f func()) { f() }
	a.panelVisible = key
	a.panelMu.Unlock()
	a.setActiveBrowser(key, up)
	main.Tools = append(main.Tools, capBrowser)
	tc := &toolContext{app: a, sess: main, ctx: context.Background(), emit: func(Event) {}, toolName: "browser_click"}
	return tc, up, main.Workspace
}

// TestClickUploadFilesWiring 工作区内的文件：清单原样交给面板，普通点击不登记。
func TestClickUploadFilesWiring(t *testing.T) {
	tc, up, ws := uploadToolCtx(t)
	f := writeFile(t, filepath.Join(ws, "要上传.txt"), "hello")
	tool := browserClickTool()

	out, err := tool.Run(tc, mustArgs(t, map[string]any{
		"selector":     "input[type=file]",
		"upload_files": []string{f},
	}))
	if err != nil {
		t.Fatalf("工作区内文件应放行: %v", err)
	}
	if len(up.uploaded) != 1 || up.uploaded[0] != f {
		t.Fatalf("文件清单没到面板（实得 %v）", up.uploaded)
	}
	if !strings.Contains(out, "input[type=file]") {
		t.Fatalf("返回应带点击说明: %q", out)
	}
	t.Logf("工具返回: %s", out)

	// 不带 upload_files 的普通点击：不许登记任何上传
	up.uploaded = nil
	if _, err := tool.Run(tc, mustArgs(t, map[string]any{"selector": "#btn"})); err != nil {
		t.Fatalf("普通点击失败: %v", err)
	}
	if up.uploaded != nil {
		t.Fatalf("普通点击不该登记上传（实得 %v）", up.uploaded)
	}
}

// TestClickUploadFilesOutsideDenied 越界路径（/etc/passwd）必须在工具层被拒：
// 错误可读、面板一个文件都没收到。
func TestClickUploadFilesOutsideDenied(t *testing.T) {
	tc, up, _ := uploadToolCtx(t)
	_, err := browserClickTool().Run(tc, mustArgs(t, map[string]any{
		"selector":     "input[type=file]",
		"upload_files": []string{"/etc/passwd"},
	}))
	if err == nil {
		t.Fatal("/etc/passwd 必须被拒绝")
	}
	if !strings.Contains(err.Error(), "拒绝上传工作区外") {
		t.Fatalf("拒绝文案异常: %v", err)
	}
	if up.uploaded != nil {
		t.Fatalf("被拒的上传不该到面板（实得 %v）", up.uploaded)
	}
	t.Logf("拒绝文案: %v", err)
}

// TestClickUploadEmptyCancels 空数组＝明确取消：合法调用、清单为空（面板据此
// 回 @[]，页面收到空列表）。
func TestClickUploadEmptyCancels(t *testing.T) {
	tc, up, _ := uploadToolCtx(t)
	if _, err := browserClickTool().Run(tc, mustArgs(t, map[string]any{
		"selector":     "input[type=file]",
		"upload_files": []string{},
	})); err != nil {
		t.Fatalf("空清单应合法（取消语义）: %v", err)
	}
	if len(up.uploaded) != 0 {
		t.Fatalf("取消时清单应为空（实得 %v）", up.uploaded)
	}
}

// TestBrowserToolSchemas 工具描述里必须能看见两个新参数（工具定义是模型的
// 第一手说明，藏起来等于没有这个能力）。
func TestBrowserToolSchemas(t *testing.T) {
	props := func(tool Tool) map[string]any {
		p, _ := tool.Spec.Function.Parameters["properties"].(map[string]any)
		return p
	}
	if _, ok := props(browserClickTool())["upload_files"]; !ok {
		t.Fatal("browser_click 的 schema 缺 upload_files")
	}
	if _, ok := props(browserScreenshotTool())["full_page"]; !ok {
		t.Fatal("browser_screenshot 的 schema 缺 full_page")
	}
	// 坐标点击 + 聚焦输入（canvas 智能表格）：schema 必须能看见参数
	for _, k := range []string{"x", "y", "clicks"} {
		if _, ok := props(browserClickTool())[k]; !ok {
			t.Fatalf("browser_click 的 schema 缺坐标参数 %s", k)
		}
	}
	if _, ok := props(browserTypeTool())["selector"]; !ok {
		t.Fatal("browser_type 的 schema 缺 selector")
	}
	if req, _ := browserTypeTool().Spec.Function.Parameters["required"].([]string); len(req) != 1 || req[0] != "text" {
		t.Fatalf("browser_type 只应要求 text（selector 可省略=输入聚焦元素），实得: %v", req)
	}
	var d string
	b, _ := json.Marshal(browserClickTool().Spec.Function.Description)
	d = string(b)
	for _, want := range []string{"upload_files", "不弹系统文件面板", "工作区", "clicks", "canvas"} {
		if !strings.Contains(d, want) {
			t.Fatalf("browser_click 描述缺 %q", want)
		}
	}
}
