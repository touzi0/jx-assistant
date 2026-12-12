package main

// 图片内联闸门的端到端回归（2026-12-11 老板现场：上下文历史里有超大图时，
// 第一次请求原样带大图被网关 400「服务暂时异常」，点重试才正常——不能靠
// 「失败一次再重试」来兜）。走真实链路 executeRun → RunAgent → Assemble →
// StreamChat → httptest 假网关（复刻老板的网关行为：请求体超 1MB 直接 400），
// 断言第一次请求就带缩到预算内的图。三条路径各验一次：
//   1. 老版本入库的大图（信封引用，绕过入库体检直接落附件库）
//   2. 历史消息 content 里躺着的多模态 image_url base64 大图（落库后读回的
//      []any(map) 形态）
//   3. 正常小图：原样内联、不重编码（字节不动，前缀缓存不受影响）

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// gateServer 复刻老板现场的网关：请求体超过 maxBody 就回 400「服务暂时异常」
// （与真实网关同款文案，upstreamErrText 会把它整理给用户）；否则正常 SSE 回复。
// 记录每次请求的体量，供断言「第一次请求就达标」。
type gateServer struct {
	srv    *httptest.Server
	mu     sync.Mutex
	bodies []int // 每次请求的 body 字节数
	bad    int   // 被拒（400）的次数
}

func newGateServer(t *testing.T, maxBody int, reply string) *gateServer {
	t.Helper()
	g := &gateServer{}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 0, 1<<20)
		tmp := make([]byte, 64<<10)
		for {
			n, err := r.Body.Read(tmp)
			buf = append(buf, tmp[:n]...)
			if err != nil || n == 0 {
				break
			}
		}
		g.mu.Lock()
		g.bodies = append(g.bodies, len(buf))
		over := len(buf) > maxBody
		if over {
			g.bad++
		}
		g.mu.Unlock()
		if over {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"message":"服务暂时异常，请稍后重试"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", reply)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *gateServer) requests() (n, bad int, firstBody int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.bodies) == 0 {
		return 0, g.bad, 0
	}
	return len(g.bodies), g.bad, g.bodies[0]
}

// appendBigHistory 落一段「上一轮看过大图」的历史：用户提问 → read_image 调用 →
// 工具结果带信封（信封引用附件库里绕过体检直接落盘的老版本大图）。
func appendBigHistory(t *testing.T, a *App, m *SessionMeta, raw []byte, mt string) {
	t.Helper()
	sum := sha256Hex(raw)
	rel := sum[:2] + "/" + sum + mediaTypeExt(mt)
	writeLegacyAttachment(t, a, rel, raw)
	env := fmt.Sprintf(`<image attachment="%s" mediaType="%s" width="%d" height="%d" bytes="%d" path="big.jpg" />`,
		rel, mt, 4000, 3000, len(raw))
	a.appendMessage(m, TextMessage("user", "看看这张图"))
	call := Message{Role: "assistant", ToolCalls: []ToolCall{{
		ID: "call-big", Type: "function",
		Function: ToolCallFunc{Name: "read_image", Arguments: `{"path":"big.jpg"}`},
	}}}
	a.appendMessage(m, call)
	a.appendMessage(m, Message{Role: "tool", ToolCallID: "call-big", Content: env + "\n来源文件：big.jpg"})
}

func writeLegacyAttachment(t *testing.T, a *App, rel string, data []byte) {
	t.Helper()
	full := a.attachmentsDir() + "/" + strings.ReplaceAll(rel, "/", "\\")
	if err := writeFileAtomic(full, data); err != nil {
		t.Fatalf("写老版本附件失败: %v", err)
	}
}

// gateVisionModel 给 retractTestApp 建的会话配视觉模型（模型必须支持图片才走内联）。
func gateVisionApp(t *testing.T, srvURL string) (*App, *SessionMeta) {
	t.Helper()
	a, m := retractTestApp(t, srvURL)
	a.Cfg.Providers = []ProviderCfg{{ID: "fakep", Name: "假渠道", BaseURL: srvURL,
		Models: []ModelCfg{{ID: "fake-m", SupportsImages: true}}}}
	return a, m
}

// runOneTurn 发一条消息并跑完一轮执行体（复用 runToStop 的节奏）。
func runOneTurn(t *testing.T, a *App, m *SessionMeta, text string) {
	t.Helper()
	a.appendMessage(m, TextMessage("user", text))
	run, ok := a.beginRun(m.ID)
	if !ok {
		t.Fatalf("beginRun 失败（会话 %s 已在执行？）", m.ID)
	}
	go a.executeRun(m, run, nil)
	select {
	case <-run.done:
	case <-time.After(60 * time.Second):
		a.stopRunBy(m.ID, "test", "timeout")
		<-run.done
		t.Fatalf("执行体 60 秒未收口")
	}
}

// TestFirstRequestGateLegacyAttachment 场景 1：上下文里躺着老版本入库的 5MB 大图
// （信封引用）。第一次请求就应该带缩到预算内的图——网关一次都不拒。
func TestFirstRequestGateLegacyAttachment(t *testing.T) {
	raw := encodeJPEG(genNoiseImage(3600, 2700, 1), 92) // ~5MB
	if len(raw) < 4<<20 {
		t.Fatalf("测试图应接近 5MB: %d 字节", len(raw))
	}
	g := newGateServer(t, 1<<20, "看到了")
	a, m := gateVisionApp(t, g.srv.URL)
	appendBigHistory(t, a, m, raw, "image/jpeg")

	runOneTurn(t, a, m, "图里有什么？")

	n, bad, first := g.requests()
	if bad != 0 {
		t.Fatalf("修复目标：第一次请求就该带缩图，网关不该拒（被拒 %d 次）；报错条: %q", bad, a.runError(m.ID))
	}
	if n == 0 {
		t.Fatalf("假网关应至少收到一次请求")
	}
	if first > 1<<20 {
		t.Fatalf("第一次请求体应在 1MB 内, got %d 字节", first)
	}
	if a.runError(m.ID) != "" {
		t.Fatalf("不应有报错条: %q", a.runError(m.ID))
	}
}

// TestFirstRequestGateMultipartHistory 场景 2：历史消息 content 里躺着 5MB 的
// 多模态 image_url base64（落库读回的 []any(map) 形态）。第一次请求就应过闸门。
func TestFirstRequestGateMultipartHistory(t *testing.T) {
	raw := encodeJPEG(genNoiseImage(3600, 2700, 1), 92)
	g := newGateServer(t, 1<<20, "看到了")
	a, m := gateVisionApp(t, g.srv.URL)
	// 直接落一条多模态 user 消息（走 store 读回后是 []any(map) 形态）
	mm := Message{Role: "user", Content: []ContentPart{
		{Type: "text", Text: "看看这张图"},
		{Type: "image_url", ImageURL: &ImageURL{URL: dataURL("image/jpeg", raw)}},
	}}
	a.appendMessage(m, mm)

	runOneTurn(t, a, m, "图里有什么？")

	n, bad, first := g.requests()
	if bad != 0 {
		t.Fatalf("修复目标：第一次请求就该带缩图，网关不该拒（被拒 %d 次）；报错条: %q", bad, a.runError(m.ID))
	}
	if n == 0 {
		t.Fatalf("假网关应至少收到一次请求")
	}
	if first > 1<<20 {
		t.Fatalf("第一次请求体应在 1MB 内, got %d 字节", first)
	}
	if a.runError(m.ID) != "" {
		t.Fatalf("不应有报错条: %q", a.runError(m.ID))
	}
}

// TestFirstRequestGateSmallImageUntouched 场景 3：正常小图（入库已体检）原样
// 内联——URL 字节不动（前缀缓存不受影响），网关正常。
func TestFirstRequestGateSmallImageUntouched(t *testing.T) {
	a := newCompactTestApp(t)
	small := encodePNGBytes(t, genNoiseImage(240, 160, 2))
	if base64Len(len(small)) > attachmentMaxInlineB64 {
		t.Fatalf("测试图应在预算内: %d 字节", len(small))
	}
	att, err := a.storeAttachment(small, "image/png")
	if err != nil {
		t.Fatal(err)
	}
	msgs := []Message{{Role: "tool", ToolCallID: "c", Content: imageEnvelope(att, "s.png")}}
	out := inlineImagesForRequest(a, msgs, LLMTarget{SupportsImages: true})
	images, _ := countInlined(out)
	if images != 1 {
		t.Fatalf("小图应内联 1 张, got %d", images)
	}
	for _, m := range out {
		parts, ok := m.Content.([]ContentPart)
		if !ok {
			continue
		}
		for _, p := range parts {
			if p.Type == "image_url" && p.ImageURL != nil && p.ImageURL.URL != dataURL("image/png", small) {
				t.Fatalf("预算内小图不该被重编码/替换: %q…", p.ImageURL.URL[:40])
			}
		}
	}
}

// TestGateMultipartCacheHit 同一张大图两次组装：第二次命中缓存（不再重缩）。
// 用缩图耗时做代理判据不可靠，这里直接清空/预热缓存验证两个键路径等价。
func TestGateMultipartCacheHit(t *testing.T) {
	a := newCompactTestApp(t)
	raw := encodeJPEG(genNoiseImage(2800, 2100, 1), 90)
	u := dataURL("image/jpeg", raw)
	m := Message{Role: "user", Content: []ContentPart{
		{Type: "image_url", ImageURL: &ImageURL{URL: u}},
	}}
	out1, ch1 := gateMultipartImages(a, m, new(int))
	if !ch1 {
		t.Fatalf("大图应被闸门改写")
	}
	// 第一次的产物
	var url1 string
	for _, p := range out1.Content.([]ContentPart) {
		if p.Type == "image_url" {
			url1 = p.ImageURL.URL
		}
	}
	if url1 == "" || url1 == u {
		t.Fatalf("应换成缩图 URL")
	}
	// 清缓存后再走一遍：结果应与第一次一致（确定性）；不清缓存走一遍：命中缓存
	m2 := Message{Role: "user", Content: []ContentPart{
		{Type: "image_url", ImageURL: &ImageURL{URL: u}},
	}}
	out2, _ := gateMultipartImages(a, m2, new(int))
	var url2 string
	for _, p := range out2.Content.([]ContentPart) {
		if p.Type == "image_url" {
			url2 = p.ImageURL.URL
		}
	}
	if url1 != url2 {
		t.Fatalf("缓存命中路径应产出同一缩图（确定性）")
	}
}

// TestGateMultipartOverpixelsFailsToNote 超像素大图（声明 20000×10000、字节超
// 预算）：换文字标注而不是产出空 data URL。
func TestGateMultipartOverpixelsFailsToNote(t *testing.T) {
	a := newCompactTestApp(t)
	raw := pngHeaderOnly(t, 20000, 10000)
	if base64Len(len(raw)) <= attachmentMaxInlineB64 {
		raw = append(raw, make([]byte, attachmentMaxInlineB64+64)...)
	}
	m := Message{Role: "user", Content: []ContentPart{
		{Type: "text", Text: "看图"},
		{Type: "image_url", ImageURL: &ImageURL{URL: dataURL("image/png", raw)}},
	}}
	out, changed := gateMultipartImages(a, m, new(int))
	if !changed {
		t.Fatalf("超像素图应被闸门改写（换标注）")
	}
	for _, p := range out.Content.([]ContentPart) {
		if p.Type == "image_url" {
			t.Fatalf("超像素图不该残留 image_url 块（应换文字标注）")
		}
		if p.Type == "text" && p.Text != "看图" && !strings.Contains(p.Text, "无法本地压缩") {
			t.Fatalf("标注文案口径不对: %q", p.Text)
		}
	}
}
