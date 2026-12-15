//go:build darwin

package main

// 上传能力的两项扩展的真机验收（mac 壳 + 真实 WKWebView 面板 + 真实 HTTP 服务）：
//   A 后台形态（右栏收起 / 面板从未显示）上传：文件真的到页面（input.files 非空、
//     change 事件触发）——这就是 AI 在「右栏没开」时用 browser_click(upload_files)
//     走的同一条路；
//   B 上传进度：页面自己的 XHR 往本机慢速服务传 24 MB，中途从 transfer 快照
//     （＝/api/status 的 transfer 字段、前端顶部进度条的数据源）读到真实百分比与
//     速度，传完进度消失（快照归 nil）。
//
// 运行：JX_PANEL_E2E=1 go test -run TestPanelUploadBackgroundE2E -count=1 -v .
//       JX_PANEL_E2E=1 go test -run TestPanelUploadProgressE2E -count=1 -v .
// 一次只跑一个用例：AppKit runloop 每个进程只起一次（TestMain 收尾会 RequestStop），
// 同一进程里跑第二个会被停掉的 runloop 拖死。
// 不需要辅助功能授权（JS 点击 + WebKit 自己的文件通道）。

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"jxassistant/macapp"
)

// uploadProgressPage 上传进度验收页：选完文件立刻用 XHR 把 FormData 发给
// /upload（真实站点最常见的做法，Gitea 的 Dropzone 同款）。
const uploadProgressPage = `<!doctype html>
<html><head><meta charset="utf-8"><title>进度验收页</title></head>
<body style="margin:16px;font:16px/1.6 system-ui">
<p><input type=file id=file></p>
<p>状态: <span id=st>等待选择文件</span></p>
<script>
document.getElementById('file').addEventListener('change', function(e){
  var f = e.target.files[0];
  if (!f) return;
  var fd = new FormData();
  fd.append('file', f, f.name);
  var xhr = new XMLHttpRequest();
  xhr.open('POST', '/upload');
  xhr.upload.addEventListener('progress', function(ev){
    document.getElementById('st').textContent = '已传 ' + ev.loaded + ' / ' + ev.total;
  });
  xhr.addEventListener('load', function(){
    document.getElementById('st').textContent = '完成: ' + xhr.responseText;
  });
  xhr.send(fd);
});
</script>
</body></html>`

// slowUploadServer 慢速接收端：本机回环传 24 MB 只需几十毫秒，进度还没轮询就
// 传完了——按每 256 KB 睡 16 ms（约 16 MB/s）读请求体，把上传拉长到秒级，让
// 「中途读数」稳定可复现。received 记服务端实际读到的请求体字节。
func slowUploadServer(received *atomic.Int64) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, uploadProgressPage)
	})
	mux.HandleFunc("/upload", func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 256<<10)
		var n int64
		for {
			k, err := r.Body.Read(buf)
			n += int64(k)
			time.Sleep(16 * time.Millisecond)
			if err != nil {
				break
			}
		}
		received.Store(n)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = fmt.Fprintf(w, "ok %d", n)
	})
	return httptest.NewServer(mux)
}

// panelE2ERunner 统一的门禁 + runloop 收尾（各验收入口共用）。
func panelE2ERunner(t *testing.T, run func(t *testing.T)) {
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
		run(t)
	}()
	<-done
}

// TestPanelUploadBackgroundE2E 后台形态（右栏收起）也能把文件交给页面。
// 面板实例在右栏收起时并不销毁（AI 的页面与登录态都在），可见性只影响显示
// ——这里两个子场景都验：先可见后收起、以及从未显示过的面板。
func TestPanelUploadBackgroundE2E(t *testing.T) {
	panelE2ERunner(t, panelUploadBackgroundRun)
}

func panelUploadBackgroundRun(t *testing.T) {
	tmp := t.TempDir()
	app := &App{Cfg: &Config{DataDir: filepath.Join(tmp, "data")}}
	page := writeFile(t, filepath.Join(tmp, "u.html"), uploadE2EPage)
	f1 := writeFile(t, filepath.Join(tmp, "alpha.txt"), "alpha")
	f2 := writeFile(t, filepath.Join(tmp, "beta.txt"), "beta")

	filesJSON := func(p *browserPanel, id string) string {
		v, err := p.Evaluate(`(function(){var e=document.getElementById('` + id + `');` +
			`return JSON.stringify({n:e.files.length,names:Array.prototype.slice.call(e.files).map(function(f){return f.name})});})()`)
		if err != nil {
			return "读 files 失败: " + err.Error()
		}
		s, _ := v.(string)
		return s
	}
	changes := func(p *browserPanel) string {
		v, err := p.Evaluate(`JSON.stringify(window.__changes||[])`)
		if err != nil {
			return "读 changes 失败: " + err.Error()
		}
		s, _ := v.(string)
		return s
	}

	// ---------- A1 先可见、再收起右栏（用户真的把右栏关了）----------
	p := newBrowserPanel(app, func(f func()) { macapp.DispatchAsync(f) }, 0, "uploadbg1").(*browserPanel)
	if err := p.SetRect(10, 10, 1000, 700, 2, true); err != nil {
		t.Errorf("面板创建失败: %v", err)
		return
	}
	if _, _, err := p.Navigate("file://" + page); err != nil {
		t.Errorf("打开测试页失败: %v", err)
		return
	}
	if err := p.SetRect(0, 0, 1000, 700, 2, false); err != nil { // 右栏收起
		t.Errorf("收起右栏失败: %v", err)
		return
	}
	if where := p.Where(); !strings.Contains(where, "后台 WebKit 实例") {
		t.Errorf("收起后 Where 应如实说后台实例，实得 %q", where)
	}
	note, err := p.ClickUpload("#single", false, []string{f1}, 0)
	t.Logf("[A1 右栏收起] Where=%q note=%q err=%v", p.Where(), note, err)
	if err != nil {
		t.Errorf("右栏收起时上传报错: %v", err)
	} else if !strings.Contains(note, "页面已收到 1 个本地文件") {
		t.Errorf("右栏收起时页面没收到文件: %q", note)
	}
	got := filesJSON(p, "single")
	t.Logf("[A1 证据] #single.files=%s changes=%s", got, changes(p))
	if !strings.Contains(got, `"n":1`) || !strings.Contains(got, "alpha.txt") {
		t.Errorf("右栏收起时页面 files 为空: %s", got)
	}
	if ch := changes(p); !strings.Contains(ch, "single:1:alpha.txt") {
		t.Errorf("右栏收起时 change 事件没带文件: %s", ch)
	}

	// ---------- A2 从未显示过的面板（AI 在右栏没开时直接 browser_open）----------
	p2 := newBrowserPanel(app, func(f func()) { macapp.DispatchAsync(f) }, 0, "uploadbg2").(*browserPanel)
	if _, _, err := p2.Navigate("file://" + page); err != nil {
		t.Errorf("[A2] 打开测试页失败: %v", err)
		return
	}
	note, err = p2.ClickUpload("#multi", false, []string{f1, f2}, 0)
	t.Logf("[A2 从未显示] Where=%q note=%q err=%v", p2.Where(), note, err)
	if err != nil {
		t.Errorf("[A2] 上传报错: %v", err)
	} else if !strings.Contains(note, "页面已收到 2 个本地文件") {
		t.Errorf("[A2] 页面没收到两个文件: %q", note)
	}
	got = filesJSON(p2, "multi")
	t.Logf("[A2 证据] #multi.files=%s changes=%s", got, changes(p2))
	if !strings.Contains(got, `"n":2`) {
		t.Errorf("[A2] 页面 files 数量不对: %s", got)
	}
	p2.Close()
}

// TestPanelUploadProgressE2E 上传进度：中途读到真实百分比与速度，传完归零。
func TestPanelUploadProgressE2E(t *testing.T) {
	panelE2ERunner(t, panelUploadProgressRun)
}

func panelUploadProgressRun(t *testing.T) {
	tmp := t.TempDir()
	app := &App{Cfg: &Config{DataDir: filepath.Join(tmp, "data")}}

	var received atomic.Int64
	srv := slowUploadServer(&received)
	defer srv.Close()

	// 24 MB 的上传文件（内容无所谓，量的是字节进度）
	big := filepath.Join(tmp, "big.bin")
	fh, err := os.Create(big)
	if err != nil {
		t.Errorf("造测试文件失败: %v", err)
		return
	}
	chunk := make([]byte, 1<<20)
	for i := range chunk {
		chunk[i] = byte(i)
	}
	for i := 0; i < 24; i++ {
		if _, err := fh.Write(chunk); err != nil {
			t.Errorf("写测试文件失败: %v", err)
			return
		}
	}
	_ = fh.Close()

	p := newBrowserPanel(app, func(f func()) { macapp.DispatchAsync(f) }, 0, "uploadprog").(*browserPanel)
	if err := p.SetRect(10, 10, 1000, 700, 2, true); err != nil {
		t.Errorf("面板创建失败: %v", err)
		return
	}
	if _, title, err := p.Navigate(srv.URL + "/"); err != nil {
		t.Errorf("打开进度验收页失败: %v", err)
		return
	} else if title != "进度验收页" {
		t.Errorf("页面标题异常: %q", title)
	}

	// wait=0：立刻返回（工具层「先交文件、再看进度」的形态），进度靠快照读
	start := time.Now()
	note, err := p.ClickUpload("#file", false, []string{big}, 0)
	t.Logf("[交接] note=%q err=%v", note, err)
	if err != nil {
		t.Errorf("上传交接失败: %v", err)
		return
	}
	if !strings.Contains(note, "页面已收到 1 个本地文件") {
		t.Errorf("交接说明异常: %q", note)
	}

	var midLines []string
	seenActive := 0
	pctSeen := make([]float64, 0, 8)
	for time.Now().Before(start.Add(90 * time.Second)) {
		snap := app.transferSnapshot()
		if snap != nil {
			stage, _ := snap["stage"].(string)
			dir, _ := snap["dir"].(string)
			recv, _ := snap["received"].(int64)
			total, _ := snap["total"].(int64)
			speed, _ := snap["speed"].(int64)
			if dir != "up" {
				t.Errorf("[中途] 传输方向应为 up，实得 %q", dir)
			}
			if stage == "active" && total > 0 && recv > 0 && recv < total {
				seenActive++
				pct := 100 * float64(recv) / float64(total)
				pctSeen = append(pctSeen, pct)
				if len(midLines) < 6 {
					midLines = append(midLines, fmt.Sprintf("t+%s 快照: dir=%s stage=%s %d/%d 字节 = %.1f%% 速度 %d B/s（%s/s）",
						time.Since(start).Round(100*time.Millisecond), dir, stage, recv, total, pct, speed,
						uploadBytesText(speed)))
				}
			}
		}
		if pageState, err := p.Evaluate(uploadProgressProbe); err == nil {
			if s, ok := pageState.(string); ok && len(midLines) == 0 && strings.Contains(s, `"stage":"active"`) {
				t.Logf("[中途] 页面侧 window.__jxUpload=%s", s)
			}
		}
		if seenActive > 0 && app.transferSnapshot() == nil {
			break // 传完：进度消失
		}
		time.Sleep(150 * time.Millisecond)
	}
	for _, l := range midLines {
		t.Logf("[中途证据] %s", l)
	}
	if seenActive == 0 {
		t.Errorf("上传途中没有读到 active 的字节进度（无法证明「中途能读到百分比」）")
	} else {
		t.Logf("[中途证据] 共读到 %d 次 active 字节进度，百分比样本 %v", seenActive, pctSeen)
	}

	// 收口：进度消失 + 服务端收齐 + 页面侧记账为 done
	var finalSnap map[string]any
	for i := 0; i < 100; i++ {
		finalSnap = app.transferSnapshot()
		if finalSnap == nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if finalSnap != nil {
		t.Errorf("上传完成后进度没有消失：%v", finalSnap)
	}
	pageState := ""
	if v, err := p.Evaluate(uploadProgressProbe); err == nil {
		pageState, _ = v.(string)
	}
	t.Logf("[收口] 页面侧 window.__jxUpload=%s", pageState)
	if !strings.Contains(pageState, `"stage":"done"`) {
		t.Errorf("页面侧记账不是 done: %s", pageState)
	}
	fi, _ := os.Stat(big)
	t.Logf("[收口] 服务端收到请求体 %d 字节；本机文件 %d 字节", received.Load(), fi.Size())
	if received.Load() <= fi.Size() {
		t.Errorf("服务端没收到完整上传（收到 %d，文件 %d）", received.Load(), fi.Size())
	}
}
