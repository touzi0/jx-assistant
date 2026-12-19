package main

// 用户上传图片直接进上下文（2026-12-19 用户需求：「发图得像发话一样直接进
// 上下文，不必再让模型调一次看图工具」）的针对性测试：
//   - 上传链路：multipart / 路径型两条路的注记都带图片信封（附件库入库即体检，
//     入库失败静默降级、上传不受影响）；
//   - 请求组装：支持视觉的模型把用户消息里的信封就地升级为多模态内容块
//     （文本在前图片在后，模型不调 read_image 就能看图）；
//   - 纯文本模型：信封换成「文件地址 + 看不了图」说明，不发图片块；
//   - 压缩：规则压缩把用户消息文本里的信封卸载成标注（原图不随压缩视图
//     每轮回锅）；
//   - token 估算：多模态 image_url 块计入（自动压缩判定与面板同源口径）。

import (
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// userImageUploadNote 造一条「用户附件：」形态的消息（上传注记 + 信封行 +
// 正文），即前端 composeQuoted 拼出来的真实形态。
func userImageUploadNote(att *Attachment, body string) string {
	return ATTACH_HEAD + "\n" +
		"【文件上传】用户上传了文件 .jxai/uploads/照片.jpg（1234 字节），已保存到工作区（用户上传的文件统一存放在 .jxai/uploads，不占工作区根目录）；需要了解内容时可用只读工具查看。\n" +
		imageEnvelope(att, ".jxai/uploads/照片.jpg") + "\n" +
		"\n" + body
}

// TestInlineUserImagesInRequest 支持视觉的模型：用户消息里的信封就地升级为
// 多模态内容块——图片随消息直接发给模型，文本不再含信封 XML。
func TestInlineUserImagesInRequest(t *testing.T) {
	a := newCompactTestApp(t)
	raw := encodePNGBytes(t, genNoiseImage(120, 90, 7))
	att, err := a.storeAttachment(raw, "image/png")
	if err != nil {
		t.Fatal(err)
	}
	msgs := []Message{
		TextMessage("system", "sys"),
		TextMessage("user", userImageUploadNote(att, "这张图里画了什么？")),
		TextMessage("assistant", "我先看一下"),
	}
	out := inlineImagesForRequest(a, msgs, LLMTarget{SupportsImages: true})
	if len(out) != 3 {
		t.Fatalf("就地升级不应增减消息数，got %d", len(out))
	}
	images, b64 := imagePartsCount(out[1])
	if images != 1 || b64 == 0 {
		t.Fatalf("用户消息应内联 1 张图，got %d 张 %d 字符", images, b64)
	}
	parts := out[1].Content.([]ContentPart)
	if parts[0].Type != "text" || parts[1].Type != "image_url" {
		t.Fatalf("文本块在前图片在后，got %v / %v", parts[0].Type, parts[1].Type)
	}
	if txt := parts[0].Text; strings.Contains(txt, "<image attachment=") {
		t.Fatalf("升级后文本不应再含信封 XML: %q", txt)
	}
	if txt := parts[0].Text; !strings.Contains(txt, "这张图里画了什么") || !strings.Contains(txt, "【文件上传】") {
		t.Fatalf("注记与正文应保留: %q", txt)
	}
	if !strings.HasPrefix(parts[1].ImageURL.URL, "data:image") {
		t.Fatalf("图片块应是 data URL: %q", parts[1].ImageURL.URL[:30])
	}
	// 系统与助手消息不动
	if out[0].Content != "sys" || out[2].Content != "我先看一下" {
		t.Fatalf("其余消息不应被动")
	}
	// 序列化形态能进请求体（协议层同款消息已在生产使用，这里守住形态）
	if _, err := json.Marshal(ChatRequest{Model: "m", Messages: out}); err != nil {
		t.Fatalf("多模态消息序列化失败: %v", err)
	}
}

// TestInlineUserImagesCountAndFail 信封升级共用单次张数上限：第 9 张起换
// 标注不内联；附件读不到的换占位说明。
func TestInlineUserImagesCountAndFail(t *testing.T) {
	a := newCompactTestApp(t)
	raw := encodePNGBytes(t, genNoiseImage(60, 40, 8))
	att, err := a.storeAttachment(raw, "image/png")
	if err != nil {
		t.Fatal(err)
	}
	var envs strings.Builder
	for i := 0; i < 9; i++ {
		envs.WriteString(imageEnvelope(att, ".jxai/uploads/p.jpg"))
		envs.WriteString("\n")
	}
	msgs := []Message{TextMessage("user", ATTACH_HEAD+"\n"+envs.String())}
	out := inlineImagesForRequest(a, msgs, LLMTarget{SupportsImages: true})
	images, _ := imagePartsCount(out[0])
	if images != attachmentMaxPerRequest {
		t.Fatalf("应只内联 %d 张，got %d", attachmentMaxPerRequest, images)
	}
	txt := out[0].Content.([]ContentPart)[0].Text
	if !strings.Contains(txt, "超出单次内联张数上限") {
		t.Fatalf("第 9 张应是张数上限标注: %q", txt)
	}
	// 附件库读不到（文件被删）：信封换占位说明，不是空 data URL
	env := imageEnvelope(&Attachment{File: "ab/notexist.png", MediaType: "image/png"}, ".jxai/uploads/x.png")
	out2 := inlineImagesForRequest(a, []Message{TextMessage("user", env)}, LLMTarget{SupportsImages: true})
	if imgs, _ := imagePartsCount(out2[0]); imgs != 0 {
		t.Fatalf("读不到的附件不应内联")
	}
	// 读不到时消息仍是「文本块」形态（图片位空着，占位说明在文本里）
	parts2, ok := out2[0].Content.([]ContentPart)
	if !ok || len(parts2) != 1 || parts2[0].Type != "text" {
		t.Fatalf("读不到的附件应只剩文本块: %#v", out2[0].Content)
	}
	if txt := parts2[0].Text; !strings.Contains(txt, "本次没有发给你") {
		t.Fatalf("读不到的附件应换成占位说明: %q", txt)
	}
}

// TestUserImageNoteForTextModel 纯文本模型：图片块发不了，信封换成「文件
// 地址 + 看不了图」说明——模型知道图在哪、可以自己调 read_image。
func TestUserImageNoteForTextModel(t *testing.T) {
	a := newCompactTestApp(t)
	raw := encodePNGBytes(t, genNoiseImage(60, 40, 9))
	att, err := a.storeAttachment(raw, "image/png")
	if err != nil {
		t.Fatal(err)
	}
	msgs := []Message{
		TextMessage("user", userImageUploadNote(att, "看看")),
		TextMessage("assistant", "好"),
	}
	out := inlineImagesForRequest(a, msgs, LLMTarget{})
	if len(out) != 2 {
		t.Fatalf("纯文本模型不增减消息，got %d", len(out))
	}
	s := out[0].Content.(string)
	if strings.Contains(s, "<image attachment=") {
		t.Fatalf("纯文本模型不应看到信封 XML: %q", s)
	}
	if !strings.Contains(s, "不支持直接看图") || !strings.Contains(s, ".jxai/uploads/照片.jpg") {
		t.Fatalf("应给地址并说明看不了图: %q", s)
	}
	if !strings.Contains(s, "read_image") {
		t.Fatalf("应指路 read_image 兜底: %q", s)
	}
	if out[1].Content != "好" {
		t.Fatalf("其余消息不应被动")
	}
}

// TestUploadMultipartImageEnvelope multipart 上传：图片注记带信封（附件库有
// 入库副本）；非图片文件不带。
func TestUploadMultipartImageEnvelope(t *testing.T) {
	a, sess, _ := uploadDedupFixture(t)
	raw := encodePNGBytes(t, genNoiseImage(80, 60, 10))
	_, note := postMultipartImage(t, a, sess, "照片.png", raw)
	if !strings.Contains(note, "<image attachment=") {
		t.Fatalf("图片上传注记应带信封: %s", note)
	}
	if !strings.Contains(note, "【文件上传】") {
		t.Fatalf("注记原口径应保留: %s", note)
	}
	// 附件库里有入库副本，且能按信封路径内联
	m := strings.Split(note, "\n")
	envLine := ""
	for _, l := range m {
		if strings.HasPrefix(l, "<image ") {
			envLine = l
		}
	}
	attFile := firstSegment(imgEnvAttRe, envLine)
	if attFile == "" {
		t.Fatalf("信封里取不到附件路径: %s", envLine)
	}
	if _, _, err := a.loadAttachment(attFile); err != nil {
		t.Fatalf("附件库应能读回入库副本: %v", err)
	}
	// 信封行必须是独立一行（前端 splitQuoted 逐行收注记到空行）
	if !strings.HasSuffix(note, "/>") {
		t.Fatalf("信封行应收在注记末尾: %s", note)
	}
	// 非图片：注记不带信封，上传照常成功
	_, note2 := postMultipart(t, a, sess, "名单.txt", "hello")
	if strings.Contains(note2, "<image attachment=") {
		t.Fatalf("非图片注记不应带信封: %s", note2)
	}
	// 超像素图：入库失败降级（上传成功、无信封）
	big := pngHeaderOnly(t, 20000, 20000)
	_, note3 := postMultipartImage(t, a, sess, "巨图.png", big)
	if strings.Contains(note3, "<image attachment=") {
		t.Fatalf("超像素图应降级为普通注记: %s", note3)
	}
}

// postMultipartImage postMultipart 的字节载荷版（图片是二进制，不能走
// string content 那条）。
func postMultipartImage(t *testing.T, a *App, sess *SessionMeta, name string, raw []byte) (string, string) {
	t.Helper()
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		w, _ := mw.CreateFormFile("file", name)
		_, _ = w.Write(raw)
		_ = mw.Close()
		_ = pw.Close()
	}()
	r := httptest.NewRequest("POST", "/api/sessions/"+sess.ID+"/upload", pr)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	r.SetPathValue("id", sess.ID)
	w := httptest.NewRecorder()
	a.handleUpload(w, r)
	if w.Code != 200 {
		t.Fatalf("上传失败: HTTP %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		OK   int    `json:"ok"`
		Path string `json:"path"`
		Note string `json:"note"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应解析失败: %v", err)
	}
	return resp.Path, resp.Note
}

// TestRegisterUploadPathImageEnvelope 路径型上传（桌面拖入/选择、派发附件
// 同一条路）：图片注记带信封，path 用原件路径。
func TestRegisterUploadPathImageEnvelope(t *testing.T) {
	a, sess, ws := uploadDedupFixture(t)
	raw := encodePNGBytes(t, genNoiseImage(70, 50, 11))
	src := filepath.Join(t.TempDir(), "原图.png")
	if err := os.WriteFile(src, raw, 0644); err != nil {
		t.Fatal(err)
	}
	u, note, err := a.registerUploadPath(sess, src)
	if err != nil {
		t.Fatalf("路径上传失败: %v", err)
	}
	if !strings.Contains(note, "<image attachment=") {
		t.Fatalf("路径上传图片注记应带信封: %s", note)
	}
	if !strings.Contains(note, strings.ReplaceAll(u.OrigPath, `\`, "/")) {
		t.Fatalf("信封与注记应交代原件路径: %s", note)
	}
	// 非图片路径：无信封
	txt := filepath.Join(t.TempDir(), "文档.txt")
	writeFileT(t, txt, "内容")
	_, note2, err := a.registerUploadPath(sess, txt)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(note2, "<image attachment=") {
		t.Fatalf("非图片路径注记不应带信封: %s", note2)
	}
	_ = ws
}

// TestCompactUserEnvelopeUnloaded 规则压缩把用户消息文本里的信封卸载成
// 标注——压缩视图里不再有信封（否则每轮请求都把原图重新内联）。
func TestCompactUserEnvelopeUnloaded(t *testing.T) {
	a := newCompactTestApp(t)
	sid := "cenv"
	sess := &SessionMeta{ID: sid, Title: "压缩信封", Mode: "task", Workspace: t.TempDir(), CreatedAt: now(), UpdatedAt: now()}
	if err := a.Store.Create(sess); err != nil {
		t.Fatal(err)
	}
	raw := encodePNGBytes(t, genNoiseImage(60, 40, 12))
	att, err := a.storeAttachment(raw, "image/png")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Store.AppendRow(sid, &StoredMessage{
		Message: TextMessage("user", userImageUploadNote(att, "看图")),
		Kind:    kindChat, CreatedAt: "2026-01-02 10:00:00",
	}); err != nil {
		t.Fatal(err)
	}
	rows, _ := a.Store.RawMessagesAll(sid)
	a.compactOne(sid, rows[0], nil)
	comp := compactViewOf(t, a, sid, rows[0].Seq)
	if strings.Contains(comp, "<image attachment=") {
		t.Fatalf("压缩视图不应再含信封: %s", comp)
	}
	if !strings.Contains(comp, "图片已卸载") {
		t.Fatalf("压缩视图应保留卸载标注: %s", comp)
	}
	if !strings.Contains(comp, "看图") {
		t.Fatalf("用户正文应保留: %s", comp)
	}
}

// compactViewOf 读一行的压缩视图（没有压缩行时报错）。
func compactViewOf(t *testing.T, a *App, sid string, seq int64) string {
	t.Helper()
	m := rowBySeq(t, a, sid, seq)
	if m.Compact == "" {
		t.Fatalf("第 %d 行没有压缩视图", seq)
	}
	return m.Compact
}

// TestEstimateTokensCountsImageParts 多模态消息的 image_url 块计入 token
// 估算（自动压缩判定与上下文面板同源口径）。
func TestEstimateTokensCountsImageParts(t *testing.T) {
	txtOnly := estimateTokens([]Message{TextMessage("user", "看图")})
	msg := Message{Role: "user", Content: []ContentPart{
		{Type: "text", Text: "看图"},
		{Type: "image_url", ImageURL: &ImageURL{URL: "data:image/png;base64," + strings.Repeat("A", 4000)}},
	}}
	got := estimateTokens([]Message{msg})
	if got <= txtOnly {
		t.Fatalf("图片块应计入估算: %d vs %d", got, txtOnly)
	}
	if got-(txtOnly) < 4000/8 {
		t.Fatalf("图片按 base64×0.125 估: %d", got-txtOnly)
	}
}
