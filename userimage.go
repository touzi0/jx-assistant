package main

// 用户发来的图片走「工具路径」（2026-12-22 用户口径）：上传时图片仍入附件库、
// 上传注记尾部仍带图片信封；用户消息**落库那一刻**把信封从文本里拆出来，自动
// 注入一对合成工具调用——assistant(tool_calls=[read_image]) + tool(结果，
// 正文与 AI 自己调 read_image 时完全同形态：图片信封 + 缩放/尺寸交代 + 来源
// 文件/格式行）。图片从此归属工具结果链路：
//   - 请求组装 inlineImagesForRequest 把工具结果里的信封内联为视觉块（模型仍
//     不必自己调 read_image，体验与之前一致）；
//   - 规则压缩 / 模型摘要按工具结果卸载（stripImageEnvelopes：压缩视图留卸载
//     标注与回看通道，原图退场）、张数上限（attachmentMaxPerRequest）、token
//     估算、历史查询口径全部复用既有工具路径——后端不再有「图片在用户消息里」
//     这条特殊支路；
//   - 略缩过的图由 inlineNote 交代「原图多少×多少 → 缩到多少×多少」（尺寸告知；
//     12-19 版把信封直接升级进用户消息时没有这句）。
//
// 兼容：12-19 版落库的老会话用户消息文本里仍有信封，请求组装时走
// inlineUserImages / noteUserEnvelopes 的旧路径兜底（不改老数据）。

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const (
	// originUserImage 是自动注入的图片工具调用对（assistant+tool 两行）的 origin
	// 标记：前端据此不把它画成普通工具行（缩略图归回用户气泡里，观感与之前一致）；
	// 编辑重发时也靠它把被删区间里的图片调用对带回（carriedUserImageEnvelopes）。
	originUserImage = "userimage"
	// autoImageCallPrefix 是自动注入工具调用的 call id 前缀：请求组装据此认出
	// 「这条 tool 结果是用户发来的图」（纯文本模型换成路径说明；超张数上限/
	// 读不到时换成标注），不误伤模型自己调的 read_image。
	autoImageCallPrefix = "call-uimg-"
)

// userUploadImageEnvelope 上传链路写进注记的图片信封：在 imageEnvelope 的属性
// 基础上附带缩放事实（shrunkFrom = 原图尺寸+字节数）。用户消息落库时信封被
// 拆出来生成自动 read_image 工具结果，那一步要靠它还原「原图多少→缩后多少」
// 的尺寸说明——附件库里只有缩后的副本，原图规模这里不记就丢了。这个信封只
// 在「上传响应 → 前端拼消息 → 落库前」这一程里存在，落库时就被拆走，不进历史。
func userUploadImageEnvelope(att *Attachment, srcPath string) string {
	extra := ""
	if att.ShrunkFrom != "" {
		extra = fmt.Sprintf(`shrunkFrom="%s"`, strings.ReplaceAll(att.ShrunkFrom, `"`, `'`))
	}
	return imageEnvelopeWith(att, srcPath, extra)
}

// imgEnvAttrRe 解析图片信封标签里的属性（attachment / mediaType / width /
// height / bytes / path / shrunkFrom）。
var imgEnvAttrRe = regexp.MustCompile(`([A-Za-z]+)="([^"]*)"`)

// attachmentFromEnvelope 从信封标签还原附件描述与源文件路径（生成自动
// read_image 工具结果用）。只解析属性、不读附件库文件——真正读字节在请求
// 内联（inlineSized）时做。缺 attachment/mediaType 的信封视为不可解析。
func attachmentFromEnvelope(tag string) (*Attachment, string, bool) {
	attrs := map[string]string{}
	for _, m := range imgEnvAttrRe.FindAllStringSubmatch(tag, -1) {
		attrs[m[1]] = m[2]
	}
	if attrs["attachment"] == "" || attrs["mediaType"] == "" {
		return nil, "", false
	}
	atoi := func(k string) int {
		n, _ := strconv.Atoi(attrs[k])
		return n
	}
	att := &Attachment{
		File:       attrs["attachment"],
		MediaType:  attrs["mediaType"],
		Width:      atoi("width"),
		Height:     atoi("height"),
		Bytes:      atoi("bytes"),
		ShrunkFrom: attrs["shrunkFrom"],
	}
	return att, attrs["path"], true
}

// splitUserImageEnvelopes 把用户消息文本里的图片信封行拆出来：返回去掉信封
// 的文本与信封原文列表。上传注记的信封独占一行（`note + "\n" + 信封`），整行
// 只有一个信封时整行去掉（不留空行，前端 splitQuoted 的「用户附件：」块与
// 正文之间的空行边界不变）；行内混着文字时只抽掉信封那段。无信封时原样返回。
func splitUserImageEnvelopes(content string) (string, []string) {
	if !strings.Contains(content, "<image attachment=") {
		return content, nil
	}
	var envs []string
	lines := strings.Split(content, "\n")
	kept := make([]string, 0, len(lines))
	for _, ln := range lines {
		if strings.Contains(ln, "<image attachment=") {
			envs = append(envs, imageEnvelopeRe.FindAllString(ln, -1)...)
			rest := imageEnvelopeRe.ReplaceAllString(ln, "")
			if strings.TrimSpace(rest) == "" {
				continue // 整行只有信封：整行去掉
			}
			kept = append(kept, rest)
			continue
		}
		kept = append(kept, ln)
	}
	clean := strings.Join(kept, "\n")
	if strings.TrimSpace(clean) == "" {
		clean = "（用户发来图片）" // 兜底：消息只有信封时也得有非空正文（空 content 会被网关拒）
	}
	return clean, envs
}

// landUserImageCalls 把用户消息里拆出的图片信封自动注入为合成工具调用对：
// 每张图一对——assistant(tool_calls=[read_image(path)]) + tool(结果)。结果正文
// 与 read_image 工具结果同形态（imageEnvelope + inlineNote 的缩放/尺寸说明 +
// 「来源文件 / 格式 / 尺寸」行），图片随之进入工具结果链路（请求组装内联、
// 压缩卸载、张数上限、历史查询全部同工具口径）。两行 kind=chat、
// origin=userimage；emit 为空走全局广播（与 landToolPair 同口径）。
func (a *App) landUserImageCalls(sess *SessionMeta, envs []string, emit func(Event)) {
	if len(envs) == 0 {
		return
	}
	target := a.resolveTarget(sess)
	ev := func(e Event) {
		if emit != nil {
			emit(e)
		} else {
			a.broadcast(e)
		}
	}
	for _, tag := range envs {
		att, src, ok := attachmentFromEnvelope(tag)
		if !ok {
			continue
		}
		callID := autoImageCallPrefix + newID()
		args, _ := json.Marshal(map[string]string{"path": src})
		asm := a.appendRow(sess, StoredMessage{
			Message: Message{Role: "assistant", ToolCalls: []ToolCall{{ID: callID, Type: "function",
				Function: ToolCallFunc{Name: "read_image", Arguments: string(args)}}}},
			Kind: kindChat, Origin: originUserImage, CreatedAt: now(),
		})
		res := imageEnvelope(att, src) + inlineNote(att, target)
		res = fmt.Sprintf("%s\n来源文件：%s\n格式：%s，尺寸 %dx%d，%s",
			res, src, att.MediaType, att.Width, att.Height, humanSize(int64(att.Bytes)))
		tsm := a.appendRow(sess, StoredMessage{
			Message: Message{Role: "tool", Content: res, ToolCallID: callID},
			Kind:    kindChat, Origin: originUserImage, CreatedAt: now(),
		})
		ev(Event{Type: "message", Message: &asm.Message, Seq: asm.Seq, Kind: kindChat, Origin: originUserImage})
		ev(Event{Type: "message", Message: &tsm.Message, Seq: tsm.Seq, Kind: kindChat, Origin: originUserImage})
	}
}

// userImagePathHint 纯文本模型（看不了图）时用户发来的图片的说明行：给文件
// 地址 + 看不了图 + read_image/OCR 指路——与 12-19 版用户消息里的说明同一句
// 话（「按现状给路径提示」），老用户消息信封与自动注入的工具结果信封共用。
func userImagePathHint(tag string) string {
	ref := "data/attachments/" + firstSegment(imgEnvAttRe, tag)
	if p := firstSegment(imgEnvPathRe, tag); looksLikeFilePath(p) {
		ref = p
	}
	return fmt.Sprintf("（收到用户发来的图片，文件位于 %s；当前模型不支持直接看图——需要看内容时用 read_image 读取该文件或改用 OCR，或让用户换用支持视觉的模型）", ref)
}

// carriedUserImageEnvelopes 取紧跟 seq 之后那组自动图片调用对（origin=userimage）
// 里的图片信封：编辑重发会删掉 seq 之后的全部记录，把这组调用对带回、重新注入，
// 用户改文字后图片不丢。只认紧挨着的 userimage 行（遇到别的行即停）。
func carriedUserImageEnvelopes(rows []*StoredMessage, seq int64) []string {
	var envs []string
	want := seq + 1
	for _, r := range rows {
		if r.Seq < want {
			continue
		}
		if r.Seq != want || r.Origin != originUserImage {
			break
		}
		want++
		if r.Role == "tool" {
			envs = append(envs, imageEnvelopeRe.FindAllString(r.Text(), -1)...)
		}
	}
	return envs
}

// editUserContentEnvelopes 编辑重发（handleEdit）的图片信封处理：新内容里带的
// 信封拆出来走自动工具调用；新内容没有信封时，正文仍带「用户附件：」块（附件
// 没被用户删掉）就把被删区间里紧跟本条消息的自动图片调用对带回——用户改文字
// 后图片不丢（信封就存在结果行里）；用户把「用户附件：」块整段删了（自己去
// 掉附件）就不再带图。返回清洗后的正文与要重新注入的信封。
func editUserContentEnvelopes(rows []*StoredMessage, seq int64, content string) (string, []string) {
	clean, envs := splitUserImageEnvelopes(content)
	if len(envs) == 0 && strings.Contains(clean, ATTACH_HEAD) {
		envs = carriedUserImageEnvelopes(rows, seq)
	}
	return clean, envs
}
