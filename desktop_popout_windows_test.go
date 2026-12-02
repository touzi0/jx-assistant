//go:build windows

package main

import (
	"net/url"
	"strings"
	"testing"
)

// 独立窗口的地址拼装：同一套前端 + 指定会话 + 桌面形态 + popout 标记，前端据此
// 直接落到该会话并把右栏浏览器视图按网页形态处理（app-core.js / app.js）。
func TestPopoutURL(t *testing.T) {
	cases := []struct {
		base, sid, want string
	}{
		{"http://127.0.0.1:9000", "abc123", "http://127.0.0.1:9000?session=abc123&shell=desktop&popout=1"},
		{"http://127.0.0.1:9000/?x=1", "abc123", "http://127.0.0.1:9000/?x=1&session=abc123&shell=desktop&popout=1"},
		{"http://127.0.0.1:9000", "a b&c", "http://127.0.0.1:9000?session=" + url.QueryEscape("a b&c") + "&shell=desktop&popout=1"},
	}
	for _, c := range cases {
		if got := popoutURL(c.base, c.sid); got != c.want {
			t.Errorf("popoutURL(%q, %q) = %q, want %q", c.base, c.sid, got, c.want)
		}
	}
}

// 窗口标题：会话标题在前、软件名在后；空标题兜底；与主窗口的纯软件名标题不同串
// （单实例唤起/提醒闪窗按主窗口标题 FindWindow，不能被独立窗口截胡）。
func TestPopoutTitle(t *testing.T) {
	if got := popoutTitle("报表整理"); got != "报表整理 - "+desktopAppTitle {
		t.Errorf("popoutTitle 带会话标题 = %q", got)
	}
	if got := popoutTitle("  "); got != desktopAppTitle+" - 对话" {
		t.Errorf("popoutTitle 空标题 = %q", got)
	}
	if got := popoutTitle(strings.Repeat("长", 60)); !strings.HasSuffix(got, "… - "+desktopAppTitle) {
		t.Errorf("超长标题应截断带省略号: %q", got)
	}
	if popoutTitle("x") == desktopAppTitle {
		t.Errorf("独立窗口标题不得与主窗口标题相同")
	}
}

// 拖出松手处落位的夹取：屏内原样、越界贴边、窗比桌面大时按桌面左上角。
func TestPopoutClamp(t *testing.T) {
	cases := []struct {
		px, py, ww, wh, vx, vy, vw, vh int
		wx, wy                         int
		note                           string
	}{
		{500, 300, 1100, 760, 0, 0, 1920, 1080, 500, 300, "屏内原样"},
		{1500, 900, 1100, 760, 0, 0, 1920, 1080, 820, 320, "右下越界贴边"},
		{-200, 100, 1100, 760, -1920, 0, 3840, 1080, -200, 100, "副屏（负坐标）内原样"},
		{-3000, 50, 1100, 760, -1920, 0, 3840, 1080, -1920, 50, "左侧越界贴虚拟桌面左缘"},
		{900, 900, 3000, 2000, 0, 0, 1920, 1080, 0, 0, "窗比桌面大：贴左上角"},
	}
	for _, c := range cases {
		wx, wy := popoutClamp(c.px, c.py, c.ww, c.wh, c.vx, c.vy, c.vw, c.vh)
		if wx != c.wx || wy != c.wy {
			t.Errorf("%s: popoutClamp(...) = (%d,%d), want (%d,%d)", c.note, wx, wy, c.wx, c.wy)
		}
	}
}
