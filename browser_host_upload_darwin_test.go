//go:build darwin

package main

// CDP 形态（后台无头实例 / 有头独立窗口）的程序化上传验收：走 Page 文件选择框
// 拦截 + DOM.setFileInputFiles，与 mac 面板的 WKUIDelegate 通道语义同一套。
//
//   A 直接命中隐藏的 file input：文件塞进去、页面 change 触发、XHR 真的把字节发出去
//   B 点的是按钮（页面自己调 input.click()）：拦截文件选择框，拿浏览器报的那个
//     input 塞文件——这是真实站点（Dropzone 等）的形态
//   C 进度：B 的上传途中读 transfer 快照（＝/api/status 的 transfer 字段）拿到
//     真实百分比，收口后页面侧记账为 done、服务端收齐字节
//
// 需要本机能被 CDP 驱动的 Chrome/Chromium（findBrowserExe 命中 /Applications
// 或 ~/Applications 下的候选路径）；没有时跳过并如实说明——macOS 不自带可被
// 驱动的浏览器，Safari 不支持 CDP。
//
// 运行：JX_CDP_E2E=1 go test -run TestCdpUploadE2E -count=1 -v .
// 本机没有 Chrome 时怎么跑（2026-12-14 的实际做法，测试完就撤）：在
// ~/Applications/Google Chrome.app/Contents/MacOS/Google Chrome 放一个转发到
// 任意 Chromium 的 shell 垫片（本次用 Playwright 自带的 Chromium），
// findBrowserExe 就能命中它——这是测试环境，不是产品路径。

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// cdpUploadPage 验收页：一个隐藏的 file input + 触发它的按钮（真实站点形态），
// 选完文件立刻 XHR 上传到 /upload。
const cdpUploadPage = `<!doctype html>
<html><head><meta charset="utf-8"><title>CDP 上传验收</title></head>
<body style="margin:16px;font:16px/1.6 system-ui">
<input type=file id=hidden style="display:none">
<button id=trigger type=button>选文件并上传</button>
<p><input type=file id=direct></p>
<p>状态: <span id=st>等待</span></p>
<script>
window.__changes = [];
function startUpload(f){
  if(!f) return;
  var fd=new FormData(); fd.append('file', f, f.name);
  var xhr=new XMLHttpRequest(); xhr.open('POST','/upload');
  xhr.upload.addEventListener('progress',function(ev){
    document.getElementById('st').textContent='已传 '+ev.loaded+' / '+ev.total;
  });
  xhr.send(fd);
}
['hidden','direct'].forEach(function(id){
  document.getElementById(id).addEventListener('change', function(e){
    window.__changes.push(id+':'+e.target.files.length);
    startUpload(e.target.files[0]);
  });
});
document.getElementById('trigger').addEventListener('click', function(){
  document.getElementById('hidden').click();
});
</script>
</body></html>`

func TestCdpUploadE2E(t *testing.T) {
	if os.Getenv("JX_CDP_E2E") != "1" {
		t.Skip("设 JX_CDP_E2E=1 才跑（会真实拉起本机 Chromium）")
	}
	if findBrowserExe() == "" {
		t.Skip("本机没有可被 CDP 驱动的 Chrome/Chromium（macOS 不自带，Safari 不支持 CDP）")
	}
	tmp := t.TempDir()
	var received atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(w, cdpUploadPage)
	})
	mux.HandleFunc("/upload", func(w http.ResponseWriter, r *http.Request) {
		var n int64
		buf := make([]byte, 256<<10)
		for {
			k, err := r.Body.Read(buf)
			n += int64(k)
			time.Sleep(16 * time.Millisecond) // 慢速收：本机回环太快就读不到中途进度
			if err != nil {
				break
			}
		}
		received.Store(n)
		_, _ = fmt.Fprintf(w, "ok %d", n)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	app := &App{Cfg: &Config{DataDir: filepath.Join(tmp, "data")}}
	h := newBrowserHost(app, true, filepath.Join(tmp, "profile")) // 后台无头形态
	defer h.Close()

	big := filepath.Join(tmp, "big.bin")
	fh, _ := os.Create(big)
	chunk := make([]byte, 1<<20)
	for i := 0; i < 16; i++ {
		_, _ = fh.Write(chunk)
	}
	_ = fh.Close()

	// 第二个文件：同一批文件再选一次时 Chromium 不再派发 change（这是浏览器
	// 行为，不是缺陷），换一个文件才能验证「按钮触发」这条路真的又传了一轮。
	big2 := filepath.Join(tmp, "big2.bin")
	fh2, _ := os.Create(big2)
	for i := 0; i < 16; i++ {
		_, _ = fh2.Write(chunk)
	}
	_ = fh2.Close()

	if _, title, err := h.Navigate(srv.URL + "/"); err != nil {
		t.Fatalf("打开验收页失败: %v", err)
	} else if title != "CDP 上传验收" {
		t.Fatalf("页面标题异常: %q", title)
	}
	pageState := func() string {
		v, err := h.Evaluate(`JSON.stringify({up:(window.__jxUpload||{}).stage,recv:(window.__jxUpload||{}).received,` +
			`changes:window.__changes||[],hidden:(document.getElementById('hidden').files||[]).length,` +
			`direct:(document.getElementById('direct').files||[]).length})`)
		if err != nil {
			return "读页面状态失败: " + err.Error()
		}
		s, _ := v.(string)
		return s
	}

	// ---------- A 直接命中隐藏的 file input ----------
	note, err := h.ClickUpload("#hidden", false, []string{big}, 60*time.Second)
	t.Logf("[A 隐藏输入框] note=%q err=%v", note, err)
	if err != nil {
		t.Errorf("隐藏输入框上传失败: %v", err)
	} else if !strings.Contains(note, "页面已收到 1 个本地文件") || !strings.Contains(note, "上传完成") {
		t.Errorf("隐藏输入框的说明异常: %q", note)
	}
	t.Logf("[A 证据] 页面状态=%s", pageState())
	if st := pageState(); !strings.Contains(st, `"hidden":1`) || !strings.Contains(st, `"hidden:1"`) {
		t.Errorf("页面没收到文件（change 未触发）: %s", st)
	}

	// ---------- B 点按钮触发（拦截选择框那条路）+ C 途中读进度 ----------
	type outcome struct {
		note string
		err  error
	}
	out := make(chan outcome, 1)
	start := time.Now()
	go func() {
		n, e := h.ClickUpload("#trigger", false, []string{big2}, 90*time.Second)
		out <- outcome{n, e}
	}()
	var mid string
	var res outcome
	finished := false
	for !finished && time.Now().Before(start.Add(2*time.Minute)) {
		select {
		case res = <-out:
			finished = true
		default:
		}
		if mid == "" {
			if snap := app.transferSnapshot(); snap != nil {
				recv, _ := snap["received"].(int64)
				total, _ := snap["total"].(int64)
				speed, _ := snap["speed"].(int64)
				if dir, _ := snap["dir"].(string); dir == "up" && recv > 0 && total > 0 && recv < total {
					mid = fmt.Sprintf("t+%s 快照: dir=%s stage=%v %d/%d 字节 = %.1f%%，速度 %s/s",
						time.Since(start).Round(100*time.Millisecond), dir, snap["stage"], recv, total,
						100*float64(recv)/float64(total), uploadBytesText(speed))
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if mid != "" {
		t.Logf("[C 中途进度] %s", mid)
	} else {
		t.Errorf("B 的上传途中没有读到 active 字节进度")
	}
	if !finished {
		t.Errorf("B 上传 2 分钟未收口")
		return
	}
	t.Logf("[B 按钮触发] 耗时=%s note=%q err=%v", time.Since(start).Round(100*time.Millisecond), res.note, res.err)
	if res.err != nil {
		t.Errorf("按钮触发上传失败: %v", res.err)
	} else if !strings.Contains(res.note, "页面已收到 1 个本地文件") || !strings.Contains(res.note, "上传完成") {
		t.Errorf("按钮触发的说明异常: %q", res.note)
	}
	t.Logf("[C 收口] 页面状态=%s", pageState())
	if st := pageState(); !strings.Contains(st, `"up":"done"`) || !strings.Contains(st, `"hidden:1"`) {
		t.Errorf("页面侧记账不是 done / change 未记录: %s", st)
	}
	if received.Load() < 16<<20 {
		t.Errorf("服务端没收到完整上传：%d 字节", received.Load())
	}
	t.Logf("[C 收口] 服务端收到请求体 %d 字节（≥16MB 才说明字节真的发出去了）", received.Load())
}
