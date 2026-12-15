//go:build darwin

package main

// 程序化文件上传（browser_click 的 upload_files）与三处加固的真机验收：起
// macapp 桌面壳 + 真实 WKWebView 面板，对本地测试页验证——
//   A 单文件上传：页面真的收到文件（files[0].name + change 事件）
//   B 多文件上传：多个都到
//   C 页面只收单选时给两个：取第一个并如实报丢弃
//   D 明确取消（空清单）：页面收到空列表、不崩、页面照常可用
//   E 隐藏的 file input（display:none）经 <button> 触发也能上传
//   F 文件选择框不影响普通点击；点了不是文件输入的元素要如实说「没触发」
//   G 来源校验：同源 iframe 收得到、跨源 iframe 一律收不到（文件没外泄）
//   H 整页截图（rect + afterScreenUpdates）尺寸对；可视区截图不回归
//   I JS 异常文本取 WKJavaScriptExceptionMessage（不再是「A JavaScript exception occurred」）
//
// 运行：JX_PANEL_E2E=1 go test -run TestPanelUploadE2E -count=1 -v .
// 不需要辅助功能授权（上传走 JS 点击 + WebKit 自己的文件通道）。
// 线程纪律与 TestMain 见 browser_panel_input_darwin_test.go 文件头。

import (
	"bytes"

	"fmt"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"jxassistant/macapp"
)

// uploadE2EPage 验收页：单文件/多文件/accept 限制/隐藏输入各一个（都挂 change
// 记录器），一个触发隐藏输入的按钮、一个普通按钮，两个用来做来源校验的 iframe，
// 末尾拉长页面高度供整页截图。
const uploadE2EPage = `<!doctype html>
<html><head><meta charset="utf-8"><title>上传验收页</title></head>
<body style="margin:16px;font:16px/1.6 system-ui">
<p><input type=file id=single></p>
<p><input type=file id=multi multiple></p>
<p><input type=file id=accept accept=".png"></p>
<p><input type=file id=hidden style="display:none"><button id=trigger type=button>选文件</button></p>
<p><button id=plain type=button>普通按钮</button></p>
<iframe id=ifrSame width=240 height=90></iframe>
<iframe id=ifrCross width=240 height=90></iframe>
<script>
window.__changes = [];
['single','multi','accept','hidden'].forEach(function(id){
  document.getElementById(id).addEventListener('change', function(e){
    var fs = Array.prototype.slice.call(e.target.files).map(function(f){ return f.name; });
    window.__changes.push(id + ':' + e.target.files.length + ':' + fs.join('|'));
  });
});
document.getElementById('trigger').addEventListener('click', function(){
  document.getElementById('hidden').click();
});
window.__msgs = [];
window.addEventListener('message', function(e){ window.__msgs.push(String(e.data)); });
</script>
<div style="height:2600px"></div>
</body></html>`

// uploadE2ESubPage 子 frame 页：自己点自己的 file input，然后把收到的文件数
// 报给父页（跨源时只能靠 postMessage——正好也能证明父页读不到子 frame 的 DOM）。
const uploadE2ESubPage = `<!doctype html>
<html><head><meta charset="utf-8"><title>子frame</title></head>
<body><input type=file id=sf>
<script>
setTimeout(function(){
  try { document.getElementById('sf').click(); } catch (e) {}
  setTimeout(function(){
    parent.postMessage('sub:' + document.getElementById('sf').files.length, '*');
  }, 400);
}, 80);
</script></body></html>`

// uploadE2EFormPage 真实的 multipart 上传表单（case J：验证服务端收到字节）。
const uploadE2EFormPage = `<!doctype html>
<html><head><meta charset="utf-8"><title>表单上传</title></head>
<body>
<form id=f method=post enctype=multipart/form-data action="/upload">
  <input type=file id=up name=file>
  <button id=go type=submit>提交</button>
</form>
</body></html>`

// uploadE2ESubLocal 同源 iframe 子页：只有 file input，等父页替它点（父页在
// evaluateJavaScript 的手势链里点，子 frame 自己 setTimeout 点不会有手势）。
const uploadE2ESubLocal = `<!doctype html>
<html><head><meta charset="utf-8"><title>同源子frame</title></head>
<body><input type=file id=sf></body></html>`

// TestPanelUploadE2E 真机验收入口（闸门与 TestPanelInputE2E 同款）。
func TestPanelUploadE2E(t *testing.T) {
	if os.Getenv("JX_PANEL_E2E") != "1" {
		t.Skip("设 JX_PANEL_E2E=1 才跑（真机 GUI 会话验收）")
	}
	if !macapp.HasGUISession() {
		t.Skip("无 GUI 会话（WindowServer 不可达），真机验收跳过")
	}
	if panelE2ERunloop != 1 {
		t.Fatalf("AppKit runloop 未启动（状态 %d）", panelE2ERunloop)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer macapp.RequestStop()
		panelUploadE2ERun(t)
	}()
	<-done
}

func panelUploadE2ERun(t *testing.T) {
	tmp := t.TempDir()
	app := &App{Cfg: &Config{DataDir: filepath.Join(tmp, "data")}}
	p := newBrowserPanel(app, func(f func()) { macapp.DispatchAsync(f) }, 0, "uploade2e").(*browserPanel)
	if err := p.SetRect(10, 10, 1000, 700, 2, true); err != nil {
		t.Errorf("面板创建失败: %v", err)
		return
	}
	t.Logf("本机辅助功能授权: %v（上传不需要它——JS 点击 + WebKit 文件通道）", macapp.AxTrusted())

	// 测试文件
	f1 := writeFile(t, filepath.Join(tmp, "alpha.txt"), "alpha")
	f2 := writeFile(t, filepath.Join(tmp, "beta.txt"), "beta")

	page := writeFile(t, filepath.Join(tmp, "upload.html"), uploadE2EPage)
	// 同源 iframe 用的子页：只有 file input，不自动点（父页在手势链里替它点）
	_ = writeFile(t, filepath.Join(tmp, "sub-click.html"), uploadE2ESubLocal)
	if _, title, err := p.Navigate("file://" + page); err != nil {
		t.Errorf("打开测试页失败: %v", err)
		return
	} else if title != "上传验收页" {
		t.Errorf("测试页标题异常: %q", title)
	}

	changes := func() string {
		v, err := p.Evaluate(`JSON.stringify(window.__changes||[])`)
		if err != nil {
			return "读 changes 失败: " + err.Error()
		}
		s, _ := v.(string)
		return s
	}
	files := func(id string) string {
		v, err := p.Evaluate(`(function(){var e=document.getElementById('` + id + `');return JSON.stringify({n:e.files.length,names:Array.prototype.slice.call(e.files).map(function(f){return f.name})});})()`)
		if err != nil {
			return "读 files 失败: " + err.Error()
		}
		s, _ := v.(string)
		return s
	}

	// ---------- A 单文件上传：页面真的收到文件 ----------
	note, err := p.ClickUpload("#single", false, []string{f1}, 0)
	t.Logf("[A 单文件] note=%q err=%v", note, err)
	if err != nil {
		t.Errorf("单文件上传报错: %v", err)
	} else if !strings.Contains(note, "页面已收到 1 个本地文件") || !strings.Contains(note, "alpha.txt") {
		t.Errorf("单文件上传说明异常: %q", note)
	}
	t.Logf("[A 证据] #single.files=%s changes=%s", files("single"), changes())
	if got := files("single"); !strings.Contains(got, `"n":1`) || !strings.Contains(got, "alpha.txt") {
		t.Errorf("页面没收到文件: %s", got)
	}
	if got := changes(); !strings.Contains(got, "single:1:alpha.txt") {
		t.Errorf("change 事件没带文件: %s", got)
	}

	// ---------- B 多文件 ----------
	note, err = p.ClickUpload("#multi", false, []string{f1, f2}, 0)
	t.Logf("[B 多文件] note=%q err=%v", note, err)
	if err != nil {
		t.Errorf("多文件上传报错: %v", err)
	} else if !strings.Contains(note, "页面已收到 2 个本地文件") {
		t.Errorf("多文件上传说明异常: %q", note)
	}
	t.Logf("[B 证据] #multi.files=%s changes=%s", files("multi"), changes())
	if got := files("multi"); !strings.Contains(got, `"n":2`) {
		t.Errorf("多文件没都到: %s", got)
	}
	if got := changes(); !strings.Contains(got, "multi:2:alpha.txt|beta.txt") {
		t.Errorf("多文件 change 记录异常: %s", got)
	}

	// ---------- C 单选页面给两个：取第一个，如实报丢弃 ----------
	note, err = p.ClickUpload("#accept", false, []string{f1, f2}, 0)
	t.Logf("[C 单选丢弃] note=%q err=%v", note, err)
	if err != nil {
		t.Errorf("单选上传报错: %v", err)
	} else if !strings.Contains(note, "页面已收到 1 个本地文件") || !strings.Contains(note, "另 1 个已丢弃") {
		t.Errorf("单选丢弃说明异常: %q", note)
	}
	// accept=".png" 的过滤不在 WebKit 暴露的参数里（WKOpenPanelParameters 只有
	// 多选/选目录两个开关）：txt 也照样能进——如实记录事实，不改写页面行为。
	t.Logf("[C 事实] accept=.png 的输入框收到: %s（accept 过滤 WebKit 不暴露，见报告）", files("accept"))

	// ---------- D 明确取消：空清单 ----------
	note, err = p.ClickUpload("#single", false, nil, 0)
	t.Logf("[D 取消] note=%q err=%v", note, err)
	if err != nil {
		t.Errorf("取消报错（不该失败）: %v", err)
	} else if !strings.Contains(note, "空清单") {
		t.Errorf("取消说明异常: %q", note)
	}
	// 页面收到空列表＝files 被清空（WebKit 的行为：取消会把既有选择清掉）
	t.Logf("[D 证据] 取消后 #single.files=%s changes=%s", files("single"), changes())
	if got, e := p.Evaluate(`1+1`); e != nil || toFloat(got) != 2 {
		t.Errorf("取消后页面不可用: %v %v", got, e)
	}

	// ---------- E 隐藏 file input 经 <button> 触发 ----------
	if _, err := p.Evaluate(`window.__changes = []`); err != nil {
		t.Errorf("清 changes 失败: %v", err)
	}
	note, err = p.ClickUpload("#trigger", false, []string{f1}, 0)
	t.Logf("[E 隐藏输入] note=%q err=%v", note, err)
	if err != nil {
		t.Errorf("隐藏输入上传报错: %v", err)
	} else if !strings.Contains(note, "页面已收到 1 个本地文件") {
		t.Errorf("隐藏输入上传说明异常: %q", note)
	}
	t.Logf("[E 证据] #hidden.files=%s changes=%s", files("hidden"), changes())
	if got := changes(); !strings.Contains(got, "hidden:1:alpha.txt") {
		t.Errorf("隐藏输入没收到文件: %s", got)
	}

	// ---------- F 点到不是文件输入的元素：如实说没触发 ----------
	note, err = p.ClickUpload("#plain", false, []string{f1}, 0)
	t.Logf("[F 没触发] note=%q err=%v", note, err)
	if err != nil {
		t.Errorf("普通按钮上传调用报错: %v", err)
	} else if !strings.Contains(note, "没有触发页面的文件选择框") {
		t.Errorf("未触发时应如实说明: %q", note)
	}

	// ---------- H 整页截图 vs 可视区截图 ----------
	view, err := p.Screenshot()
	if err != nil {
		t.Errorf("可视区截图回归失败: %v", err)
	}
	full, err := p.ScreenshotFullPage()
	if err != nil {
		t.Errorf("整页截图失败: %v", err)
	}
	if view != nil && full != nil {
		vw, vh := pngSize(t, view)
		fw, fh := pngSize(t, full)
		t.Logf("[H] 可视区 %dx%d px，整页 %dx%d px（页面 2600+ 点高，视口 700 点）", vw, vh, fw, fh)
		if fh <= vh*2 {
			t.Errorf("整页图应该明显高于可视区图（可视 %d，整页 %d）", vh, fh)
		}
		if fw < 900 {
			t.Errorf("整页图宽度异常: %d", fw)
		}
	}

	// ---------- I JS 异常文本 ----------
	_, jerr := p.Evaluate(`throw new Error('探针真异常')`)
	t.Logf("[I] 异常文本: %v", jerr)
	if jerr == nil {
		t.Error("抛异常的脚本应该返回错误")
	} else if !strings.Contains(jerr.Error(), "探针真异常") {
		t.Errorf("错误文本没拿到真实异常消息（还停留在 localizedDescription）: %v", jerr)
	}

	// ---------- 回归：content / evaluate / scroll / 普通点击 ----------
	if u, ti, body, err := p.Content(); err != nil {
		t.Errorf("Content 回归失败: %v", err)
	} else {
		t.Logf("[回归] url=%s title=%q 正文前 40 字=%q", u, ti, clipRunes(body, 40))
	}
	if v, err := p.Evaluate(`1+1`); err != nil || toFloat(v) != 2 {
		t.Errorf("Evaluate 回归失败: %v %v", v, err)
	}
	if note, err := p.ScrollJS("down", 3); err != nil {
		t.Errorf("ScrollJS 回归失败: %v", err)
	} else {
		t.Logf("[回归] 滚动: %s", note)
	}
	if note, err := p.ClickJS("#plain", false); err != nil {
		t.Errorf("ClickJS 回归失败: %v", err)
	} else {
		t.Logf("[回归] 普通点击: %s", note)
	}

	// ---------- G 来源校验（frame 维度） ----------
	// 用 http 同源页面做（file:// 的 iframe 在 WebKit 里是不透明源，父页读不到
	// contentDocument，点不进去）：srv 同时给顶层页和同源子页，srv2 给跨源子页。
	//   · 同源子 frame：父页在 evaluateJavaScript 的同一手势链里点 iframe 内的
	//     file input，请求来自子 frame（main=0）且与顶层同源 → 放行、文件真到了；
	//   · 跨源子 frame：子页自己点自己的 input。本机实测（探针
	//     .jxai/tmp/upload-probe/probe_frame.m）：没有手势链的子 frame 点击根本
	//     不会发起文件选择请求，所以这里验证的是**结果**——跨源页面拿不到我们的
	//     文件、登记原封不动。我们这层的来源校验是纵深防御（jx_same_origin_frame，
	//     拒绝路径带 NSLog），触发不到它也不代表文件会外泄。
	msgs := func() string {
		v, err := p.Evaluate(`JSON.stringify(window.__msgs||[])`)
		if err != nil {
			return "读 msgs 失败: " + err.Error()
		}
		s, _ := v.(string)
		return s
	}
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(uploadE2ESubPage))
	}))
	defer srv2.Close()
	frameTop := `<!doctype html><html><head><meta charset="utf-8"><title>frame 验收</title></head><body>
<iframe id=ifrSame src="/sub-click" width=240 height=90></iframe>
<iframe id=ifrCross src="` + srv2.URL + `/sub" width=240 height=90></iframe>
<script>window.__msgs=[];addEventListener('message',function(e){window.__msgs.push(String(e.data))});</script>
</body></html>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/sub-click":
			_, _ = w.Write([]byte(uploadE2ESubLocal))
		default:
			_, _ = w.Write([]byte(frameTop))
		}
	}))
	defer srv.Close()
	if _, _, err := p.Navigate(srv.URL + "/top"); err != nil {
		t.Errorf("打开 frame 验收页失败: %v", err)
		return
	}
	p.stateMu.Lock()
	id := p.panelId
	p.stateMu.Unlock()
	ready := false
	for i := 0; i < 40; i++ {
		if v, err := p.Evaluate(`(function(){var d=document.getElementById('ifrSame').contentDocument;return !!(d&&d.getElementById('sf'));})()`); err == nil {
			if ok, _ := v.(bool); ok {
				ready = true
				break
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	if !ready {
		t.Errorf("同源 iframe 未就绪，无法验证子 frame 上传")
	} else {
		macapp.PanelSetUpload(id, []string{f1})
		if _, err := p.Evaluate(`document.getElementById('ifrSame').contentDocument.getElementById('sf').click()`); err != nil {
			t.Errorf("在子 frame 内点 file input 失败: %v", err)
		}
		frameFiles := ""
		for i := 0; i < 20; i++ {
			if v, err := p.Evaluate(`document.getElementById('ifrSame').contentDocument.getElementById('sf').files.length`); err == nil {
				frameFiles = toStringVal(v)
				if frameFiles == "1" {
					break
				}
			}
			time.Sleep(150 * time.Millisecond)
		}
		st, used, _ := macapp.PanelUploadState(id)
		t.Logf("[G 子 frame 同源] 子 frame files=%s 登记状态=(state=%d used=%d)", frameFiles, st, used)
		if frameFiles != "1" || st != 2 || used != 1 {
			t.Errorf("同源子 frame 应收到文件（files=%s state=%d used=%d）", frameFiles, st, used)
		}
	}
	macapp.PanelClearUpload(id)

	// 跨源 iframe（子页自己点自己的 input，无手势链）
	macapp.PanelSetUpload(id, []string{f1})
	waitMsgs(t, p, `sub:0`, 8*time.Second, "跨源 iframe 拿不到任何文件（子页回报文件数）")
	cst, cused, _ := macapp.PanelUploadState(id)
	t.Logf("[G 跨源] msgs=%s 登记状态=(state=%d used=%d)", msgs(), cst, cused)
	if cused != 0 {
		t.Errorf("跨源页面居然拿到了文件（used=%d）", cused)
	}
	// ---------- J 真实 HTTP 上传：服务端真的收到字节 ----------
	// 前面 A–F 证明「页面收到了 File 对象」，这一段证明「字节真的到了服务器」：
	// 本地起一个真 http 服务，页面上是标准的 multipart 表单，程序化塞文件后提交。
	got := make(chan string, 1)
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.URL.Path != "/upload" {
			_, _ = w.Write([]byte(uploadE2EFormPage))
			return
		}
		if err := r.ParseMultipartForm(8 << 20); err != nil {
			got <- "解析表单失败: " + err.Error()
			_, _ = w.Write([]byte("<p>fail</p>"))
			return
		}
		f, fh, err := r.FormFile("file")
		if err != nil {
			got <- "取文件失败: " + err.Error()
			_, _ = w.Write([]byte("<p>fail</p>"))
			return
		}
		defer f.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(f)
		got <- fmt.Sprintf("name=%s size=%d body=%q", fh.Filename, fh.Size, buf.String())
		_, _ = w.Write([]byte("<p>ok</p>"))
	}))
	defer upSrv.Close()
	if _, _, err := p.Navigate(upSrv.URL + "/form"); err != nil {
		t.Errorf("打开发布表单页失败: %v", err)
	}
	if note, err := p.ClickUpload("#up", false, []string{f1}, 0); err != nil {
		t.Errorf("表单页上传失败: %v", err)
	} else {
		t.Logf("[J 表单] %s", note)
	}
	if _, err := p.Evaluate(`document.getElementById('go').click()`); err != nil {
		t.Errorf("提交表单失败: %v", err)
	}
	select {
	case s := <-got:
		t.Logf("[J 服务端] %s", s)
		if !strings.Contains(s, "name=alpha.txt") || !strings.Contains(s, `body="alpha"`) {
			t.Errorf("服务端收到的内容不对: %s", s)
		}
	case <-time.After(10 * time.Second):
		t.Errorf("服务端没收到上传（等 10 秒超时）")
	}
}

// waitMsgs 等 window.__msgs 里出现 want 这一条（子 frame 的 postMessage 回执）。
func waitMsgs(t *testing.T, p *browserPanel, want string, d time.Duration, why string) {
	deadline := time.Now().Add(d)
	last := ""
	for time.Now().Before(deadline) {
		if v, err := p.Evaluate(`JSON.stringify(window.__msgs||[])`); err == nil {
			if s, ok := v.(string); ok {
				last = s
				if strings.Contains(s, want) {
					return
				}
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Errorf("%s（等 %q，实际 %s）", why, want, last)
}

// toStringVal JSON 反序列化后的标量转字符串（数字是 float64：3 → "3"）。
func toStringVal(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	}
	return fmt.Sprintf("%v", v)
}

// pngSize 读 PNG 的像素尺寸（附件管线也这么读，这里独立解一遍免得依赖附件入库）。
func pngSize(t *testing.T, buf []byte) (int, int) {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(buf))
	if err != nil {
		t.Errorf("PNG 解码失败: %v", err)
		return 0, 0
	}
	b := img.Bounds()
	return b.Dx(), b.Dy()
}
