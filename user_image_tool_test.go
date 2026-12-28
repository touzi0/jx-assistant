package main

// 用户发图走「工具路径」（2026-12-22 用户口径：图片不再挂在用户消息里，改由
// 用户消息落库时自动注入的一对 read_image 工具调用承载——与模型自己调
// read_image 同一套信封 / 内联 / 压缩卸载 / 尺寸提示）的针对性测试：
//   - 信封拆分：上传注记里的信封行从用户消息文本里拆出，其余文字原样保留，
//     shrunkFrom（原图规模）经信封往返不丢；
//   - 落库注入：用户消息（无信封）后紧跟 assistant(tool_calls=[read_image]) +
//     tool 结果（与 read_image 同形态），origin=userimage；
//   - 请求组装（视觉）：图片由工具结果内联（用户消息里没有图），张数=1；
//   - 纯文本模型：不给图片块，工具结果里的信封换成路径说明（与旧口径同文）；
//   - 尺寸告知：缩过的图，工具结果交代「原图多少×多少 → 缩到多少×多少」；
//   - 压缩：规则压缩把工具结果折叠成卸载标注（信封退场，不留图片在用户消息）；
//   - 编辑重发：紧跟消息的自动图片调用对可被带回（改字不丢图），删了
//     「用户附件：」块就不带图。

import (
	"fmt"
	"image"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// visionFixture 带「支持视觉」模型提供方的夹具：resolveTarget 解析到视觉
// 模型（内联路径与 inlineNote 的尺寸交代按视觉口径走）。
func visionFixture(t *testing.T) (*App, *SessionMeta) {
	t.Helper()
	a, sess, _ := uploadDedupFixture(t)
	a.Cfg.Providers = []ProviderCfg{{ID: "p", Name: "假渠道", Models: []ModelCfg{{ID: "vm", SupportsImages: true}}}}
	sess.Provider, sess.Model = "p", "vm"
	return a, sess
}

// TestSplitUserImageEnvelopes 信封拆分：注记与正文原样、信封行整行去掉、
// 空行边界不变；shrunkFrom 经信封往返不丢。
func TestSplitUserImageEnvelopes(t *testing.T) {
	att := &Attachment{File: "ab/abc123.png", MediaType: "image/png", Width: 600, Height: 400, Bytes: 3447}
	env := userUploadImageEnvelope(att, ".jxai/uploads/照片.png")
	if strings.Contains(env, "shrunkFrom") {
		t.Fatalf("没缩过的图不应带 shrunkFrom: %s", env)
	}
	content := userImageUploadNote(att, "这张图里画了什么？")
	clean, envs := splitUserImageEnvelopes(content)
	if len(envs) != 1 || envs[0] != imageEnvelope(att, ".jxai/uploads/照片.jpg") {
		t.Fatalf("应拆出 1 个信封: %#v", envs)
	}
	if strings.Contains(clean, "<image attachment=") {
		t.Fatalf("拆后文本不应再含信封: %q", clean)
	}
	if !strings.Contains(clean, "这张图里画了什么？") || !strings.Contains(clean, "【文件上传】") {
		t.Fatalf("正文与上传注记应保留: %q", clean)
	}
	if strings.Contains(clean, "\n\n\n") {
		t.Fatalf("拆掉信封行不应留下多余空行: %q", clean)
	}
	if !strings.HasSuffix(clean, "\n\n这张图里画了什么？") {
		t.Fatalf("「用户附件：」块与正文之间的空行边界应保留: %q", clean)
	}
	// 没有信封的文本原样返回
	if same, none := splitUserImageEnvelopes("纯文字消息"); same != "纯文字消息" || len(none) != 0 {
		t.Fatalf("无信封文本不应被改动: %q %v", same, none)
	}
	// shrunkFrom 经信封往返：原图规模不丢
	fat := &Attachment{File: "cd/def456.jpg", MediaType: "image/jpeg", Width: 2048, Height: 1536, Bytes: 512000, ShrunkFrom: "4032×3024 2.4 MB"}
	senv := userUploadImageEnvelope(fat, `D:\照片\大图.jpg`)
	got, src, ok := attachmentFromEnvelope(senv)
	if !ok || got.ShrunkFrom != fat.ShrunkFrom || got.Width != 2048 || got.Height != 1536 || got.Bytes != 512000 || got.File != fat.File {
		t.Fatalf("信封往返丢属性: %+v ok=%v", got, ok)
	}
	if src != "D:/照片/大图.jpg" {
		t.Fatalf("源路径应转斜杠: %q", src)
	}
}

// TestUserImageGoesThroughToolPath 落库自动注入调用对 + 请求组装（视觉/纯文本）。
func TestUserImageGoesThroughToolPath(t *testing.T) {
	a, sess := visionFixture(t)
	raw := encodePNGBytes(t, genNoiseImage(120, 90, 31))
	src := filepath.Join(t.TempDir(), "截图.png")
	if err := os.WriteFile(src, raw, 0644); err != nil {
		t.Fatal(err)
	}
	_, note, err := a.registerUploadPath(sess, src)
	if err != nil {
		t.Fatalf("路径上传失败: %v", err)
	}
	content := ATTACH_HEAD + "\n" + note + "\n\n这张图里画了什么？"
	a.landUserSide(sess, content, kindChat, "", nil)
	rows, err := a.Store.RawMessagesAll(sess.ID)
	if err != nil || len(rows) != 3 {
		t.Fatalf("应落 3 行（用户消息 + 自动调用对），got %d (%v)", len(rows), err)
	}
	// 1) 用户消息：干净（无信封），正文与上传注记都在
	if strings.Contains(rows[0].Text(), "<image attachment=") {
		t.Fatalf("用户消息不应再带图片信封: %s", rows[0].Text())
	}
	if !strings.Contains(rows[0].Text(), "这张图里画了什么？") || !strings.Contains(rows[0].Text(), "【文件上传】") {
		t.Fatalf("用户消息正文/注记丢失: %s", rows[0].Text())
	}
	// 2) 自动注入的 assistant tool_call：read_image、参数带源路径、origin=userimage
	call := rows[1]
	if call.Role != "assistant" || len(call.ToolCalls) != 1 || call.ToolCalls[0].Function.Name != "read_image" {
		t.Fatalf("应注入一条 read_image 调用: %+v", call)
	}
	tc := call.ToolCalls[0]
	if !strings.HasPrefix(tc.ID, autoImageCallPrefix) || call.Origin != originUserImage {
		t.Fatalf("自动调用应有前缀 id 与 origin=userimage: id=%s origin=%s", tc.ID, call.Origin)
	}
	if !strings.Contains(tc.Function.Arguments, "截图.png") {
		t.Fatalf("调用参数应带源文件路径: %s", tc.Function.Arguments)
	}
	// 3) 工具结果：与 read_image 同形态（信封 + 来源文件 + 格式/尺寸）
	tm := rows[2]
	if tm.Role != "tool" || tm.ToolCallID != tc.ID || tm.Origin != originUserImage {
		t.Fatalf("应注入对应工具结果: %+v", tm)
	}
	if !strings.Contains(tm.Text(), "<image attachment=") || !strings.Contains(tm.Text(), "来源文件：") || !strings.Contains(tm.Text(), "格式：") {
		t.Fatalf("工具结果形态应与 read_image 一致: %s", tm.Text())
	}
	// 4) 视觉模型请求组装：图片由工具结果内联（用户消息里没有图），张数=1
	msgs := a.buildContext(sess, "sys", 0)
	out := inlineImagesForRequest(a, msgs, a.resolveTarget(sess))
	total, b64 := 0, 0
	for _, m := range out {
		n, b := imagePartsCount(m)
		total += n
		b64 += b
	}
	if total != 1 || b64 == 0 {
		t.Fatalf("视觉模型应内联 1 张图（走工具结果路径），got %d", total)
	}
	// 原用户消息仍是纯文本（图片挂在工具结果之后的内联 user 块里——工具信封
	// 内联的既有形态，不是「图片在用户消息里」）
	found := false
	for _, m := range out {
		if m.Role != "user" {
			continue
		}
		s, ok := m.Content.(string)
		if !ok || !strings.Contains(s, "这张图里画了什么") {
			continue
		}
		found = true
		if strings.Contains(s, "<image attachment=") {
			t.Fatalf("请求里的用户消息不应含信封: %s", s)
		}
	}
	if !found {
		t.Fatalf("请求里找不到原用户消息")
	}
	if n, _ := imagePartsCount(out[len(out)-1]); n != 1 {
		t.Fatalf("图片应在工具结果之后的内联 user 块里")
	}
	// 5) 纯文本模型：不给图片块，工具结果里的信封换成路径说明（与老口径同文）
	plain := inlineImagesForRequest(a, msgs, LLMTarget{})
	for _, m := range plain {
		if n, _ := imagePartsCount(m); n != 0 {
			t.Fatalf("纯文本模型不应收到图片块")
		}
	}
	var toolTxt string
	for _, m := range plain {
		if m.Role == "tool" {
			toolTxt = m.Text()
		}
	}
	if strings.Contains(toolTxt, "<image attachment=") {
		t.Fatalf("纯文本模型不应收到信封: %s", toolTxt)
	}
	if !strings.Contains(toolTxt, "当前模型不支持直接看图") {
		t.Fatalf("应换成看不了图的路径说明: %s", toolTxt)
	}
	if !strings.Contains(toolTxt, strings.ReplaceAll(src, `\`, "/")) {
		t.Fatalf("说明里应给源文件路径: %s", toolTxt)
	}
}

// TestUserImageShrinkNotice 缩过的图：工具结果交代尺寸（原图多少 → 缩到多少），
// 与模型自己调 read_image 的 inlineNote 同一句。
func TestUserImageShrinkNotice(t *testing.T) {
	a, sess := visionFixture(t)
	// 3000×2000 纯色 PNG：字节小但边长超上限 → 入库缩边（原图规模记在 ShrunkFrom）
	img := image.NewRGBA(image.Rect(0, 0, 3000, 2000))
	for i := range img.Pix {
		img.Pix[i] = 200
	}
	raw := encodePNGBytes(t, img)
	att, err := a.storeAttachment(raw, "image/png")
	if err != nil {
		t.Fatal(err)
	}
	if att.ShrunkFrom == "" {
		t.Fatalf("测试图应被缩过: %+v", att)
	}
	env := userUploadImageEnvelope(att, ".jxai/uploads/大图.png")
	clean, envs := splitUserImageEnvelopes(ATTACH_HEAD + "\n" + env + "\n\n看大图")
	if len(envs) != 1 || strings.Contains(clean, "shrunkFrom") {
		t.Fatalf("信封拆分异常: %v %q", envs, clean)
	}
	a.landUserImageCalls(sess, envs, nil)
	rows, _ := a.Store.RawMessagesAll(sess.ID)
	if len(rows) != 2 || rows[0].Role != "assistant" || rows[1].Role != "tool" {
		t.Fatalf("应注入调用对，got %d 行", len(rows))
	}
	txt := rows[1].Text()
	shrunk := fmt.Sprintf("已缩到 %d×%d", att.Width, att.Height)
	if !strings.Contains(txt, "原图 "+att.ShrunkFrom) || !strings.Contains(txt, shrunk) {
		t.Fatalf("工具结果应交代原图与缩后尺寸: %s", txt)
	}
	// 请求组装（视觉）后，工具结果文本里仍带尺寸交代（与 read_image 同一句）
	msgs := []Message{TextMessage("user", "看大图"), rows[0].Message, rows[1].Message}
	out := inlineImagesForRequest(a, msgs, a.resolveTarget(sess))
	total := 0
	var note strings.Builder
	for _, m := range out {
		n, _ := imagePartsCount(m)
		total += n
		if s, ok := m.Content.(string); ok {
			note.WriteString(s)
			note.WriteString("\n")
		}
		if parts, ok := m.Content.([]ContentPart); ok {
			for _, p := range parts {
				if p.Type == "text" {
					note.WriteString(p.Text)
					note.WriteString("\n")
				}
			}
		}
	}
	if total != 1 {
		t.Fatalf("视觉模型应内联 1 张图，got %d", total)
	}
	if !strings.Contains(note.String(), "原图 "+att.ShrunkFrom) || !strings.Contains(note.String(), shrunk) {
		t.Fatalf("内联说明应带尺寸交代: %q", note.String())
	}
}

// TestCompactAutoImageToolResult 规则压缩：调用行折叠成动作行，结果行折叠成
// 「图片已卸载」标注（信封退场），压缩视图下的组装不再内联这张图。
func TestCompactAutoImageToolResult(t *testing.T) {
	a, sess := visionFixture(t)
	raw := encodePNGBytes(t, genNoiseImage(80, 60, 33))
	att, err := a.storeAttachment(raw, "image/png")
	if err != nil {
		t.Fatal(err)
	}
	a.landUserImageCalls(sess, []string{userUploadImageEnvelope(att, ".jxai/uploads/图.png")}, nil)
	rows, _ := a.Store.RawMessagesAll(sess.ID)
	if len(rows) != 2 {
		t.Fatalf("应注入调用对，got %d 行", len(rows))
	}
	res := buildToolResIndex(rows)
	a.compactOne(sess.ID, rows[0], res)
	a.compactOne(sess.ID, rows[1], res)
	callView := compactViewOf(t, a, sess.ID, rows[0].Seq)
	if !strings.Contains(callView, "read_image") || !strings.Contains(callView, "图.png") {
		t.Fatalf("调用行压缩视图应是 read_image 动作行: %s", callView)
	}
	toolView := compactViewOf(t, a, sess.ID, rows[1].Seq)
	if strings.Contains(toolView, "<image attachment=") {
		t.Fatalf("压缩视图不应保留信封: %s", toolView)
	}
	if !strings.Contains(toolView, "图片已卸载") {
		t.Fatalf("压缩视图应留卸载标注（回看通道）: %s", toolView)
	}
	// 压缩后的组装（视觉模型）不再内联这张图：原图随压缩退场
	out := inlineImagesForRequest(a, a.buildContext(sess, "SYS", 0), a.resolveTarget(sess))
	for _, m := range out {
		if n, _ := imagePartsCount(m); n != 0 {
			t.Fatalf("压缩视图下不应再内联图片")
		}
	}
}

// TestEditCarriesUserImageEnvelopes 编辑重发：正文仍带「用户附件：」块时，
// 紧跟消息的自动图片调用对里的信封被带回（改字不丢图）；把附件块删了就不带。
func TestEditCarriesUserImageEnvelopes(t *testing.T) {
	a, sess := visionFixture(t)
	raw := encodePNGBytes(t, genNoiseImage(70, 50, 35))
	att, err := a.storeAttachment(raw, "image/png")
	if err != nil {
		t.Fatal(err)
	}
	env := userUploadImageEnvelope(att, ".jxai/uploads/edit.png")
	a.landUserSide(sess, ATTACH_HEAD+"\n"+env+"\n\n改文字前", kindChat, "", nil)
	rows, _ := a.Store.RawMessagesAll(sess.ID)
	if len(rows) != 3 {
		t.Fatalf("应 3 行（用户消息 + 调用对），got %d", len(rows))
	}
	// 改写正文（附件块还在）：信封带回
	clean, envs := editUserContentEnvelopes(rows, rows[0].Seq, ATTACH_HEAD+"\n改文字后")
	if strings.Contains(clean, "<image attachment=") {
		t.Fatalf("清洗后正文不应含信封: %q", clean)
	}
	if len(envs) != 1 || envs[0] != env {
		t.Fatalf("编辑重发应带回信封: %#v", envs)
	}
	// 新正文自己带了信封（老消息文本里残留的信封）：不重复带回
	clean2, envs2 := editUserContentEnvelopes(rows, rows[0].Seq, ATTACH_HEAD+"\n"+env+"\n\n老消息")
	if len(envs2) != 1 || envs2[0] != env || strings.Contains(clean2, "<image attachment=") {
		t.Fatalf("新内容里的信封应拆出且不重复: %v %q", envs2, clean2)
	}
	// 附件块被用户整段删掉：不带图
	if _, none := editUserContentEnvelopes(rows, rows[0].Seq, "只剩文字"); len(none) != 0 {
		t.Fatalf("删了附件块不应带回图: %#v", none)
	}
	// 后面隔着别的行就不是紧邻的调用对了：不带回
	extra := &StoredMessage{Message: TextMessage("assistant", "好的"), Kind: kindChat, Origin: "", CreatedAt: now()}
	if err := a.Store.AppendRow(sess.ID, extra); err != nil {
		t.Fatal(err)
	}
	rows2, _ := a.Store.RawMessagesAll(sess.ID)
	if _, none := editUserContentEnvelopes(rows2, rows2[2].Seq, ATTACH_HEAD+"\n看看"); len(none) != 0 {
		t.Fatalf("非紧邻调用对不应带回信封")
	}
}
