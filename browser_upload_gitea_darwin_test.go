//go:build darwin

package main

// 真实场景验收：用本产品自己的上传通道，把 17.9 MB 的安装包传到本机 Gitea 的
// Release 附件上——整条链路都是产品代码（browser_open/Navigate + browser_click
// 的 JS 点击 + upload_files 交文件 + 上传进度观测），不走 API、不走 Playwright。
//
// 步骤：登录 → 新建发布 → 把安装包交给 Dropzone 的隐藏 file input（ClickUpload，
// 后台 goroutine 等收口）→ 主 goroutine 中途读 transfer 快照拿百分比与速度 →
// 上传收口后点「发布版本」→ 回 Release 页核对附件 → 匿名直链 HEAD 校验字节数。
//
// 运行：JX_PANEL_E2E=1 JX_GITEA_UPLOAD=1 JX_GITEA_USER=AI JX_GITEA_PASS=… \
//       go test -run TestGiteaUploadE2E -count=1 -v .
// 一次只跑一个用例（runloop 每个进程只起一次，见 browser_upload_progress_darwin_test.go）。
// 可选 JX_GITEA_TAG 指定 tag（缺省按时间生成，避免撞已有发布）。

import (
	"crypto/tls"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"jxassistant/macapp"
)

func TestGiteaUploadE2E(t *testing.T) {
	if os.Getenv("JX_GITEA_UPLOAD") != "1" {
		t.Skip("设 JX_GITEA_UPLOAD=1 才跑（会真的往本机 Gitea 建 Release 并上传）")
	}
	panelE2ERunner(t, giteaUploadRun)
}

func giteaUploadRun(t *testing.T) {
	const base = "https://jxaizz.com:3000"
	tag := strings.TrimSpace(os.Getenv("JX_GITEA_TAG"))
	if tag == "" {
		tag = fmt.Sprintf("upload-verify-%d", time.Now().Unix())
	}
	pkg := filepath.Join("打包", "输出", "坚祥数字助理-mac-arm64-20261213-7-minimal.dmg")
	fi, err := os.Stat(pkg)
	if err != nil {
		t.Errorf("找不到验收用的安装包 %s: %v", pkg, err)
		return
	}
	absPkg, _ := filepath.Abs(pkg)

	tmp := t.TempDir()
	app := &App{Cfg: &Config{DataDir: filepath.Join(tmp, "data")}}
	p := newBrowserPanel(app, func(f func()) { macapp.DispatchAsync(f) }, 0, "giteaupload").(*browserPanel)
	if err := p.SetRect(10, 10, 1100, 800, 2, true); err != nil {
		t.Errorf("面板创建失败: %v", err)
		return
	}

	// ---------- 1 登录 ----------
	if _, _, err := p.Navigate(base + "/user/login"); err != nil {
		t.Errorf("打开登录页失败: %v", err)
		return
	}
	if _, err := p.TypeJS("#user_name", os.Getenv("JX_GITEA_USER"), true, false); err != nil {
		t.Errorf("填用户名失败: %v", err)
		return
	}
	if _, err := p.TypeJS("#password", os.Getenv("JX_GITEA_PASS"), true, false); err != nil {
		t.Errorf("填密码失败: %v", err)
		return
	}
	note, err := p.ClickJS("form button.ui.primary.button", false)
	t.Logf("[1 登录] note=%q err=%v", note, err)
	if err != nil {
		t.Errorf("点登录失败: %v", err)
		return
	}
	if u, title, _, _ := p.Content(); strings.Contains(u, "/user/login") {
		t.Errorf("登录没成功（仍在登录页）：%s %q", u, title)
		return
	}

	// ---------- 2 新建发布 ----------
	if _, _, err := p.Navigate(base + "/admin/jx-assistant/releases/new"); err != nil {
		t.Errorf("打开新建发布页失败: %v", err)
		return
	}
	if _, err := p.TypeJS("input[name=tag_name]", tag, true, false); err != nil {
		t.Errorf("填 tag 失败: %v", err)
		return
	}
	if _, err := p.TypeJS("input[name=title]", "上传通道验收 "+tag, true, false); err != nil {
		t.Errorf("填标题失败: %v", err)
		return
	}
	t.Logf("[2 新建发布] tag=%s 页面=%s", tag, p.stateURL())

	// ---------- 3 传附件（不等收口：主 goroutine 中途读进度）----------
	type uploadOutcome struct {
		note string
		err  error
	}
	out := make(chan uploadOutcome, 1)
	start := time.Now()
	go func() {
		n, e := p.ClickUpload("input.dz-hidden-input", false, []string{absPkg}, 5*time.Minute)
		out <- uploadOutcome{note: n, err: e}
	}()

	var midLines []string
	var lastPct float64
	sawMid := false
	var res uploadOutcome
	finished := false
	for !finished && time.Now().Before(start.Add(10*time.Minute)) {
		select {
		case res = <-out:
			finished = true
		default:
		}
		if snap := app.transferSnapshot(); snap != nil {
			stage, _ := snap["stage"].(string)
			dir, _ := snap["dir"].(string)
			recv, _ := snap["received"].(int64)
			total, _ := snap["total"].(int64)
			speed, _ := snap["speed"].(int64)
			if stage == "active" && dir == "up" && total > 0 && recv > 0 && recv < total {
				sawMid = true
				lastPct = 100 * float64(recv) / float64(total)
				if len(midLines) < 5 {
					midLines = append(midLines, fmt.Sprintf("t+%s 快照: dir=%s stage=%s %d/%d 字节 = %.1f%%，速度 %s/s",
						time.Since(start).Round(200*time.Millisecond), dir, stage, recv, total, lastPct, uploadBytesText(speed)))
				}
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	if !finished {
		t.Errorf("上传 10 分钟仍未收口")
		p.Close()
		return
	}
	for _, l := range midLines {
		t.Logf("[3 中途进度] %s", l)
	}
	t.Logf("[3 上传结果] 耗时=%s sawMidProgress=%v note=%q err=%v", time.Since(start).Round(time.Second), sawMid, res.note, res.err)
	if res.err != nil {
		t.Errorf("上传失败: %v", res.err)
		return
	}
	if !strings.Contains(res.note, "上传完成") {
		t.Errorf("上传返回里没有「上传完成」：%q", res.note)
	}
	if !sawMid {
		t.Errorf("上传途中没有读到 active 的字节进度（百分比/速度）")
	}

	// ---------- 4 发布 + 核对附件 ----------
	// Gitea 是两段式：附件先 POST 到 /releases/attachments 换 uuid（隐藏字段
	// input[name=files]），点「发布版本」才挂到 Release 上。页面一刷新 uuid 就丢。
	note, err = p.ClickJS("button.ui.small.primary.button", false)
	t.Logf("[4 发布] note=%q err=%v", note, err)
	if err != nil {
		t.Errorf("点「发布版本」失败: %v", err)
		return
	}
	time.Sleep(1500 * time.Millisecond)
	relURL := base + "/admin/jx-assistant/releases/tag/" + tag
	if _, _, err := p.Navigate(relURL); err != nil {
		t.Errorf("打开 Release 页失败: %v", err)
		return
	}
	body, _ := p.Evaluate(`document.body ? document.body.innerText : ""`)
	pageText, _ := body.(string)
	t.Logf("[4 Release 页] %s", firstLines(pageText, 6))
	want := filepath.Base(absPkg)
	if !strings.Contains(pageText, want) {
		t.Errorf("Release 页上没看到附件 %s：\n%s", want, firstLines(pageText, 12))
	}

	// 匿名直链校验字节数（不带登录态——用 Go 的 http 客户端，页面之外的事实）
	dl := base + "/admin/jx-assistant/releases/download/" + tag + "/" + urlEscapePath(want)
	client := &http.Client{
		Timeout:   60 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
	}
	resp, err := client.Get(dl)
	if err != nil {
		t.Errorf("匿名下载校验失败: %v", err)
		return
	}
	defer resp.Body.Close()
	gotLen := resp.ContentLength
	t.Logf("[4 匿名直链] %s → HTTP %d，content-length=%d，本机文件=%d", dl, resp.StatusCode, gotLen, fi.Size())
	if resp.StatusCode != http.StatusOK {
		t.Errorf("匿名直链不是 200: %d", resp.StatusCode)
	}
	if gotLen != fi.Size() {
		t.Errorf("服务端附件大小与本机文件不一致：%d vs %d", gotLen, fi.Size())
	}
	p.Close()
}

// stateURL 面板当前页地址（日志用）。
func (p *browserPanel) stateURL() string {
	u, _ := p.uiReadNav()
	return u
}

// firstLines 取前 n 行非空文本（日志里看页面内容）。
func firstLines(s string, n int) string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		out = append(out, strings.TrimSpace(line))
		if len(out) >= n {
			break
		}
	}
	return strings.Join(out, " | ")
}

// urlEscapePath 文件名里的中文/空格按 URL 编码（直链校验用）。
func urlEscapePath(name string) string {
	var b strings.Builder
	for _, c := range []byte(name) {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", c)
	}
	return b.String()
}
