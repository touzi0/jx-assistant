package main

// bridge_test.go —— 桥核心链路自测：mock 主程序会话 API + 假平台适配器，
// 验证「白名单→注入→SSE 消费→正文回发」全链路与回声防护、长文分段。

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeAdapter 假平台：记录回发的文本。
type fakeAdapter struct {
	id     string
	sent   chan string
	closed bool
}

func (f *fakeAdapter) ID() string { return f.id }
func (f *fakeAdapter) Start(ctx context.Context, onState func(state, detail string)) error {
	return nil
}
func (f *fakeAdapter) Stop()      { f.closed = true }
func (f *fakeAdapter) Status() (string, string) { return "connected", "fake" }
func (f *fakeAdapter) SendText(ctx context.Context, chatID, text string) error {
	select {
	case f.sent <- text:
	default:
	}
	return nil
}

// mockAssistant 模拟主程序会话 API：versions/chat（SSE 回一条正文后 done）。
func mockAssistant(t *testing.T, replyText string, running bool) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/assistant/versions", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"current":"sess_main","versions":[]}`)
	})
	mux.HandleFunc("/api/sessions/sess_main", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == "GET" {
			fmt.Fprint(w, `{"running":`+fmt.Sprint(running)+`,"pending":{"queue":[]},"messages":[{"seq":5,"message":{"role":"user","content":"旧消息"}}]}`)
			return
		}
		fmt.Fprint(w, `{"ok":1}`)
	})
	mux.HandleFunc("/api/sessions/sess_main/chat", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Content string `json:"content"` }
		_ = json.NewDecoder(r.Body).Decode(&body)
		if strings.TrimSpace(body.Content) == "" {
			w.WriteHeader(400)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"type\":\"message\",\"message\":{\"role\":\"user\",\"content\":\"in\"},\"seq\":6,\"kind\":\"chat\"}\n\n")
		fl.Flush()
		fmt.Fprintf(w, "data: {\"type\":\"message\",\"message\":{\"role\":\"assistant\",\"content\":%s},\"seq\":7,\"kind\":\"chat\"}\n\n",
			mustJSON(replyText))
		fl.Flush()
		fmt.Fprint(w, "data: {\"type\":\"done\"}\n\n")
		fl.Flush()
	})
	mux.HandleFunc("/api/sessions/sess_main/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"done\"}\n\n")
	})
	mux.HandleFunc("/api/sessions/sess_main/messages", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"messages":[{"seq":7,"text":%s}]`, mustJSON(replyText))
		fmt.Fprint(w, `,"count":1}`)
	})
	return httptest.NewServer(mux)
}

func mustJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestBridgeEndToEnd(t *testing.T) {
	srv := mockAssistant(t, "这是主对话的回复正文。", false)
	defer srv.Close()

	dir := t.TempDir()
	st := LoadState(dir)
	bri := NewBridger(st)
	fake := &fakeAdapter{id: "feishu", sent: make(chan string, 8)}
	bri.adapters["feishu"] = fake
	bri.SetBase(srv.URL)

	// 1. 首条消息：白名单空 → 自动加白 admin，并回复确认。
	bri.handleInbound(InboundMsg{Platform: "feishu", ChatID: "ou_1", ChatType: "p2p",
		UserID: "ou_1", Text: "你好", MsgID: "m1"})
	got := recvOne(t, fake.sent)
	if !strings.Contains(got, "已自动绑定为主人") {
		t.Fatalf("首条消息应自动加白，实际回复：%s", got)
	}
	if _, ok := st.WhitelistLookup("feishu", "ou_1"); !ok {
		t.Fatal("自动加白未生效")
	}

	// 2. 第二条消息：走注入链路 → mock 主对话回复正文回到 fake 适配器。
	bri.handleInbound(InboundMsg{Platform: "feishu", ChatID: "ou_1", ChatType: "p2p",
		UserID: "ou_1", Text: "帮我看个报错", MsgID: "m2"})
	got = ""
	deadline := time.Now().Add(5 * time.Second)
	for got == "" && time.Now().Before(deadline) {
		select {
		case s := <-fake.sent:
			got = s
		case <-time.After(200 * time.Millisecond):
		}
	}
	if got == "" {
		for _, li := range bri.log.Snapshot(20) {
			t.Logf("[log:%s] %s", li.Kind, li.Text)
		}
		t.Fatalf("等不到主对话回复正文")
	}
	if got != "这是主对话的回复正文。" {
		t.Logf("回发内容（可能是提示）：%q", got)
	}

	// 3. 回声/重复消息：同 MsgID 再来一次，不应有新回复。
	bri.handleInbound(InboundMsg{Platform: "feishu", ChatID: "ou_1", ChatType: "p2p",
		UserID: "ou_1", Text: "帮我看个报错", MsgID: "m2"})
	select {
	case s := <-fake.sent:
		t.Fatalf("重复消息不应触发回复，却收到：%s", s)
	case <-time.After(700 * time.Millisecond):
	}

	// 4. 陌生人（白名单有人后）：应走配对码提示，绝不进模型。
	bri.handleInbound(InboundMsg{Platform: "feishu", ChatID: "ou_2", ChatType: "p2p",
		UserID: "ou_2", Text: "让我也用", MsgID: "m3"})
	got = recvOne(t, fake.sent)
	if !strings.Contains(got, "配对码") {
		t.Fatalf("陌生人应收到配对提示：%s", got)
	}
	// 批准配对后再发消息应正常走链路。
	bri.mu.Lock()
	var code string
	for c := range bri.pairs {
		code = c
	}
	bri.mu.Unlock()
	if code == "" {
		t.Fatal("配对请求未登记")
	}
	if ok, _ := bri.pairApprove(code); !ok {
		t.Fatal("配对批准失败")
	}
	// 批准通知（goroutine 异步）先到；随后 ou_2 再发消息应正常走链路。
	got = recvOne(t, fake.sent) // 批准通知
	if !strings.Contains(got, "已批准你的配对") {
		t.Fatalf("应收到批准通知：%s", got)
	}
	bri.handleInbound(InboundMsg{Platform: "feishu", ChatID: "ou_2", ChatType: "p2p",
		UserID: "ou_2", Text: "谢谢老板", MsgID: "m4"})
	got = recvOne(t, fake.sent)
	if got != "这是主对话的回复正文。" {
		t.Fatalf("配对后应正常回发正文：%q", got)
	}
}

// TestBridgeBusyInterject 会话执行中：消息走 interject queue + followStream。
func TestBridgeBusyInterject(t *testing.T) {
	srv := mockAssistant(t, "", true) // running=true
	defer srv.Close()
	dir := t.TempDir()
	st := LoadState(dir)
	st.WhitelistAdd(WhitelistEntry{Platform: "feishu", UserID: "ou_1", Role: "admin"})
	bri := NewBridger(st)
	fake := &fakeAdapter{id: "feishu", sent: make(chan string, 8)}
	bri.adapters["feishu"] = fake
	bri.SetBase(srv.URL)

	bri.handleInbound(InboundMsg{Platform: "feishu", ChatID: "ou_1", ChatType: "p2p",
		UserID: "ou_1", Text: "排队消息", MsgID: "b1"})
	// interject 成功后 followLoop 会挂 stream（mock 立即 done 且 pending 空 →
	// 静默结束：本轮无正文）。不报错即通过（重点是不 panic、不死循环）。
	time.Sleep(600 * time.Millisecond)
}

// TestSplitText 长文分段。
func TestSplitText(t *testing.T) {
	text := strings.Repeat("第一段内容。\n第二行。\n\n", 200) // 约 2200 字
	parts := SplitText(text, 500)
	if len(parts) < 2 {
		t.Fatalf("应分成多段：%d", len(parts))
	}
	for _, p := range parts {
		if len([]rune(p)) > 508 {
			t.Fatalf("分段超限：%d", len([]rune(p)))
		}
	}
	// 超长单行硬切。
	one := strings.Repeat("A", 3000)
	parts = SplitText(one, 500)
	if len(parts) < 5 {
		t.Fatalf("超长单行应硬切：%d", len(parts))
	}
}

// TestWeworkCrypto 企微回调解密：自加密再解密对拍。
func TestWeworkCrypto(t *testing.T) {
	aesKey := strings.Repeat("a", 43) // 43 位，加 = 后 base64 解出 32 字节 AES key
	tk := "testtoken"
	ad := &weworkAdapter{cfg: &WeworkConfig{CallbackToken: tk, CallbackAESKey: aesKey}}
	plain := "<xml><Content>你好啊</Content></xml>"
	enc := weworkEncryptForTest(t, aesKey, plain, "corpid1")
	sig := weworkSignature(tk, "100", "n1", enc)
	got, err := ad.decryptVerify(sig, "100", "n1", enc)
	if err != nil {
		t.Fatalf("解密失败：%v", err)
	}
	if got != plain {
		t.Fatalf("解密结果不符：%q", got)
	}
	if _, err := ad.decryptVerify("badsig", "100", "n1", enc); err == nil {
		t.Fatal("错误签名应被拒绝")
	}
}

// weworkEncryptForTest 按企微规则加密（random16+len4+msg+receiveid+PKCS7）。
func weworkEncryptForTest(t *testing.T, aesKey, plain, receiveID string) string {
	t.Helper()
	key, err := base64.StdEncoding.DecodeString(aesKey + "=")
	if err != nil || len(key) != 32 {
		t.Fatalf("测试 AESKey 无效")
	}
	msg := []byte(plain)
	buf := make([]byte, 0, 16+4+len(msg)+len(receiveID)+32)
	buf = append(buf, make([]byte, 16)...) // random
	var l [4]byte
	l[0], l[1], l[2], l[3] = byte(len(msg)>>24), byte(len(msg)>>16), byte(len(msg)>>8), byte(len(msg))
	buf = append(buf, l[:]...)
	buf = append(buf, msg...)
	buf = append(buf, []byte(receiveID)...)
	pad := aes.BlockSize - len(buf)%aes.BlockSize
	for i := 0; i < pad; i++ {
		buf = append(buf, byte(pad))
	}
	block, _ := aes.NewCipher(key)
	ct := make([]byte, len(buf))
	cipher.NewCBCEncrypter(block, key[:aes.BlockSize]).CryptBlocks(ct, buf)
	return base64.StdEncoding.EncodeToString(ct)
}

// TestRecoverAfterRestart 验证回发断链防御：注入后 worker「死了」（丢掉
// Driver），重启后按 lastTurn 恢复——mock 会话已跑完并落了回复，FollowFrom
// 应补拉正文并发回来源 IM，不因错过 SSE 丢最后一环。
func TestRecoverAfterRestart(t *testing.T) {
	srv := mockAssistant(t, "重启后补发的回复正文。", false)
	defer srv.Close()
	dir := t.TempDir()
	st := LoadState(dir)
	st.SetBase(srv.URL)

	// 模拟「注入前」：登记 lastTurn（baseline=5，seq 7 的正文在其后）。
	st.SetLastTurn("feishu", "ou_9", "sess_main", 5)

	sent := make(chan string, 4)
	d := NewDriver(st)
	d.FollowFrom(t.Context(), "feishu", "ou_9", "sess_main", 5,
		func(ctx context.Context, text string) error {
			select {
			case sent <- text:
			default:
			}
			return nil
		})

	select {
	case got := <-sent:
		if !strings.Contains(got, "重启后补发的回复正文") {
			t.Fatalf("补发内容不符：%q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("重启恢复没有补发回复")
	}
	// 完成后登记应被清除。
	if lt := st.GetLastTurn(); lt != nil {
		t.Fatalf("轮次完成后 lastTurn 应清除，仍有 %+v", lt)
	}
}

func recvOne(t *testing.T, ch chan string) string {
	t.Helper()
	select {
	case s := <-ch:
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("等待回复超时")
		return ""
	}
}

// TestMigrateData 数据迁移：老位置（组件/user/im-bridge 市场版旧位置、或
// 组件目录内）的数据在首启时自动搬进数据目录；旧用户组件目录改名留底；
// 已有数据不动；回退模式（数据目录=组件目录）幂等。
func TestMigrateData(t *testing.T) {
	writeFiles := func(t *testing.T, dir string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		cfg := `{"version":1,"sessionBinding":"main","whitelist":[{"platform":"wechat","userID":"u1","role":"admin"}]}`
		for name, content := range map[string]string{
			"config.json":   cfg,
			"mappings.json": `{"wechat:c1":{"sessionID":"s1"}}`,
			"runtime.json":  `{"base":"http://127.0.0.1:1","startedAt":1}`,
		} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	t.Run("从旧用户组件目录迁移并留底", func(t *testing.T) {
		root := t.TempDir()
		compDir := filepath.Join(root, "组件", "im-bridge")
		userDir := filepath.Join(root, "组件", "user", "im-bridge")
		dataDir := filepath.Join(root, "data", "im-bridge")
		if err := os.MkdirAll(compDir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeFiles(t, userDir)
		migrateData(compDir, dataDir)
		for _, name := range dataFileNames {
			if _, err := os.Stat(filepath.Join(dataDir, name)); err != nil {
				t.Fatalf("数据文件 %s 未迁到数据目录", name)
			}
		}
		st := LoadState(dataDir)
		if _, ok := st.WhitelistLookup("wechat", "u1"); !ok {
			t.Fatal("迁移后白名单丢失")
		}
		if _, err := os.Stat(userDir); !os.IsNotExist(err) {
			t.Fatal("旧用户组件目录应被改名留底")
		}
		if _, err := os.Stat(userDir + ".migrated"); err != nil {
			t.Fatalf("留底目录不存在: %v", err)
		}
	})

	t.Run("从组件目录内迁移并清理源文件", func(t *testing.T) {
		root := t.TempDir()
		compDir := filepath.Join(root, "组件", "im-bridge")
		dataDir := filepath.Join(root, "data", "im-bridge")
		writeFiles(t, compDir)
		migrateData(compDir, dataDir)
		if _, err := os.Stat(filepath.Join(dataDir, "config.json")); err != nil {
			t.Fatal("config.json 未迁到数据目录")
		}
		for _, name := range dataFileNames {
			if _, err := os.Stat(filepath.Join(compDir, name)); !os.IsNotExist(err) {
				t.Fatalf("组件目录内旧数据 %s 应已清理", name)
			}
		}
	})

	t.Run("已有数据不重复迁移", func(t *testing.T) {
		root := t.TempDir()
		compDir := filepath.Join(root, "组件", "im-bridge")
		userDir := filepath.Join(root, "组件", "user", "im-bridge")
		dataDir := filepath.Join(root, "data", "im-bridge")
		if err := os.MkdirAll(compDir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeFiles(t, userDir)
		writeFiles(t, dataDir)
		migrateData(compDir, dataDir)
		if _, err := os.Stat(userDir); err != nil {
			t.Fatalf("已有数据时旧目录不应被动: %v", err)
		}
	})

	t.Run("回退模式幂等", func(t *testing.T) {
		dir := t.TempDir()
		writeFiles(t, dir)
		migrateData(dir, dir) // 数据目录=组件目录：什么都不该发生
		if _, err := os.Stat(filepath.Join(dir, "config.json")); err != nil {
			t.Fatal("回退模式数据应原样保留")
		}
	})

	t.Run("DataDir 环境变量与回退", func(t *testing.T) {
		dir := t.TempDir()
		if got := DataDir(dir); got != dir {
			t.Skipf("环境里有 JX_DATA_DIR，跳过回退断言（当前 %s）", os.Getenv("JX_DATA_DIR"))
		}
		t.Setenv("JX_DATA_DIR", filepath.Join(dir, "data"))
		if got := DataDir(filepath.Join(dir, "组件", "im-bridge")); got != filepath.Join(dir, "data", "im-bridge") {
			t.Fatalf("JX_DATA_DIR 应优先：%s", got)
		}
	})
}
