package main

// 对话分享（shares.go）的回归测试：
//  1. 分享密钥 = 对话号（18 位 hex）+ 短密钥（10 位 Base62）：拼法、字符集、长度；
//  2. 存储层 CRUD 与过期（ActiveShares 只给未过期的）；
//  3. resolveShare / resolveShareKey：错密钥、过期、删对话、主对话一律不认；
//  4. 访客作用域接口：信息 / 消息窗口（脱敏：不下发 env/prompt/summary 行）/
//     「仅查看」档发消息 403 / 错密钥 404 / 非法路径 404；
//  5. 远程中继分享通道的路径白名单（shareRelayPathAllowed）与试解（openSharePack）：
//     去掉短密钥（只剩对话号）解不开 → 落回原验密失败路径。

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func shareTestApp(t *testing.T) (*App, *SessionMeta) {
	t.Helper()
	a := newCompactTestApp(t)
	a.initRuntime()
	a.Cfg.Workspace = t.TempDir()
	if st, err := fs.Sub(webFS, "web"); err == nil {
		a.static = st
	}
	m := &SessionMeta{
		ID: "3d6e0b2b9169e2eeb7", Title: "分享测试对话", Mode: "chat", Workspace: a.Cfg.Workspace,
		Permission: "workspace-write", Provider: "p", Model: "m", CreatedAt: now(), UpdatedAt: now(),
	}
	if err := a.Store.Create(m); err != nil {
		t.Fatalf("建会话失败: %v", err)
	}
	return a, m
}

func shareTestMux(a *App) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /share/{sid}/{secret}", a.handleSharePage)
	mux.HandleFunc("GET /api/share/{sid}/{secret}", a.handleShareInfo)
	mux.HandleFunc("GET /api/share/{sid}/{secret}/session", a.handleShareSession)
	mux.HandleFunc("POST /api/share/{sid}/{secret}/chat", a.handleShareChat)
	mux.HandleFunc("POST /api/share/{sid}/{secret}/interject", a.handleShareInterject)
	mux.HandleFunc("POST /api/share/{sid}/{secret}/stop", a.handleShareStop)
	mux.HandleFunc("GET /api/share/{sid}/{secret}/question", a.handleShareListQuestions)
	mux.HandleFunc("GET /api/sessions/{id}/shares", a.handleListShares)
	mux.HandleFunc("POST /api/sessions/{id}/shares", a.handleCreateShare)
	mux.HandleFunc("POST /api/shares/revoke", a.handleRevokeShare)
	return mux
}

func TestShareSecretShape(t *testing.T) {
	for i := 0; i < 50; i++ {
		s := newShareSecret()
		if len(s) != shareSecretLen {
			t.Fatalf("短密钥长度应为 %d，got %d (%q)", shareSecretLen, len(s), s)
		}
		if !validShareSecret(s) {
			t.Fatalf("短密钥字符集非法: %q", s)
		}
	}
	if validShareSecret("short") || validShareSecret("!!!!!!!!!!") || validShareSecret("") {
		t.Fatal("validShareSecret 应拒绝长度/字符集不对的值")
	}
	sh := &Share{SessionID: "3d6e0b2b9169e2eeb7", Secret: "Kx7pQ2mZ9a"}
	if got := sh.ShareKey(); got != "3d6e0b2b9169e2eeb7Kx7pQ2mZ9a" {
		t.Fatalf("shareKey 拼法错: %q", got)
	}
	if len(sh.ShareKey()) != 18+shareSecretLen {
		t.Fatalf("shareKey 长度应 = 对话号 + 短密钥: %d", len(sh.ShareKey()))
	}
}

func TestShareStoreCRUDAndExpiry(t *testing.T) {
	a, m := shareTestApp(t)
	sh := &Share{SessionID: m.ID, Secret: "AAAAAAAAAA", Mode: "chat", CreatedAt: now()}
	if err := a.Store.CreateShare(sh); err != nil {
		t.Fatalf("创建分享失败: %v", err)
	}
	got, err := a.Store.GetShare(m.ID, sh.Secret)
	if err != nil || got == nil || got.Mode != "chat" {
		t.Fatalf("读分享失败: %v %+v", err, got)
	}
	// 已过期的一条
	exp := &Share{SessionID: m.ID, Secret: "BBBBBBBBBB", Mode: "view",
		CreatedAt: now(), ExpiresAt: time.Now().Add(-time.Hour).Format(shareTimeLayout)}
	if err := a.Store.CreateShare(exp); err != nil {
		t.Fatalf("创建过期分享失败: %v", err)
	}
	if !exp.Expired(time.Now()) {
		t.Fatal("Expired 应判真")
	}
	active, err := a.Store.ActiveShares(now())
	if err != nil {
		t.Fatalf("ActiveShares 失败: %v", err)
	}
	seen := map[string]bool{}
	for _, s := range active {
		seen[s.Secret] = true
	}
	if !seen["AAAAAAAAAA"] || seen["BBBBBBBBBB"] {
		t.Fatalf("ActiveShares 应只含未过期的: %v", seen)
	}
	// 用量节流写
	if err := a.Store.TouchShare(m.ID, sh.Secret, now()); err != nil {
		t.Fatalf("TouchShare 失败: %v", err)
	}
	got, _ = a.Store.GetShare(m.ID, sh.Secret)
	if got.UseCount != 1 || got.LastUsedAt == "" {
		t.Fatalf("用量未记录: %+v", got)
	}
	// 列表 / 撤销
	list, err := a.Store.ListShares(m.ID)
	if err != nil || len(list) != 2 {
		t.Fatalf("ListShares 应 2 条: %v %d", err, len(list))
	}
	ok, err := a.Store.DeleteShare(m.ID, sh.Secret)
	if err != nil || !ok {
		t.Fatalf("DeleteShare 失败: %v %v", err, ok)
	}
	if again, _ := a.Store.GetShare(m.ID, sh.Secret); again != nil {
		t.Fatal("撤销后不应还能读到")
	}
}

func TestShareResolveGuards(t *testing.T) {
	a, m := shareTestApp(t)
	sh := &Share{SessionID: m.ID, Secret: "CCCCCCCCCC", Mode: "chat", CreatedAt: now()}
	if err := a.Store.CreateShare(sh); err != nil {
		t.Fatal(err)
	}
	if r, mm := a.resolveShare(m.ID, sh.Secret); r == nil || mm == nil {
		t.Fatal("有效分享应解析成功")
	}
	if r, _ := a.resolveShare(m.ID, "DDDDDDDDDD"); r != nil {
		t.Fatal("错短密钥不应解析成功")
	}
	// 只留对话号（去掉短密钥）不算密钥
	if r, _ := a.resolveShare(m.ID, ""); r != nil {
		t.Fatal("空短密钥不应解析成功")
	}
	if r, _ := a.resolveShareKey(m.ID); r != nil {
		t.Fatal("只有对话号（没有短密钥）不应被当成分享密钥")
	}
	if r, _ := a.resolveShareKey(sh.ShareKey()); r == nil {
		t.Fatal("完整 shareKey 应解析成功")
	}
	// 过期
	exp := &Share{SessionID: m.ID, Secret: "EEEEEEEEEE", Mode: "chat", CreatedAt: now(),
		ExpiresAt: time.Now().Add(-time.Minute).Format(shareTimeLayout)}
	if err := a.Store.CreateShare(exp); err != nil {
		t.Fatal(err)
	}
	if r, _ := a.resolveShare(m.ID, exp.Secret); r != nil {
		t.Fatal("过期分享不应解析成功")
	}
	if r, _ := a.resolveShareKey(exp.ShareKey()); r != nil {
		t.Fatal("过期分享的 shareKey 不应解析成功")
	}
	// 「AI 助理主管主对话」不给分享
	main := &SessionMeta{ID: "assistantmain000001", Title: "主管", Mode: "assistant",
		Workspace: a.Cfg.Workspace, Permission: "full", CreatedAt: now(), UpdatedAt: now()}
	if err := a.Store.Create(main); err != nil {
		t.Fatal(err)
	}
	msh := &Share{SessionID: main.ID, Secret: "FFFFFFFFF", Mode: "chat", CreatedAt: now()}
	msh.Secret = "FFFFFFFFFF"
	if err := a.Store.CreateShare(msh); err != nil {
		t.Fatal(err)
	}
	if r, _ := a.resolveShare(main.ID, msh.Secret); r != nil {
		t.Fatal("主对话的分享不应解析成功")
	}
}

func TestShareEndpoints(t *testing.T) {
	a, m := shareTestApp(t)
	// 种几行：用户 / 助手（带工具调用）/ 工具结果 / env 行（访客不可见）
	if err := a.Store.AppendRow(m.ID, &StoredMessage{Message: TextMessage("user", "你好"), Kind: kindChat, CreatedAt: now()}); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.AppendRow(m.ID, &StoredMessage{Message: TextMessage("assistant", "在的"), Kind: kindChat, CreatedAt: now()}); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.AppendRow(m.ID, &StoredMessage{Message: TextMessage("user", "内部快照不该外泄"), Kind: kindEnv, CreatedAt: now()}); err != nil {
		t.Fatal(err)
	}
	h := shareTestMux(a)

	sh := &Share{SessionID: m.ID, Secret: "GGGGGGGGGG", Mode: "chat", CreatedAt: now()}
	if err := a.Store.CreateShare(sh); err != nil {
		t.Fatal(err)
	}
	view := &Share{SessionID: m.ID, Secret: "HHHHHHHHHH", Mode: "view", CreatedAt: now()}
	if err := a.Store.CreateShare(view); err != nil {
		t.Fatal(err)
	}

	// 1) 信息
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/share/"+m.ID+"/"+sh.Secret, nil))
	if rec.Code != 200 {
		t.Fatalf("分享信息应 200，got %d: %s", rec.Code, rec.Body.String())
	}
	var info map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &info)
	if info["mode"] != "chat" || info["permission"] != "workspace-write" {
		t.Fatalf("分享信息字段不对: %v", info)
	}

	// 2) 错密钥 / 只给对话号 → 404
	for _, u := range []string{
		"/api/share/" + m.ID + "/ZZZZZZZZZZ",
		"/api/share/" + m.ID,
		"/api/share/" + m.ID + "/",
	} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", u, nil))
		if rec.Code != 404 && rec.Code != 405 {
			t.Fatalf("%s 应 404/405，got %d", u, rec.Code)
		}
	}

	// 3) 消息窗口：env 行不下发
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/share/"+m.ID+"/"+sh.Secret+"/session?tail=50", nil))
	if rec.Code != 200 {
		t.Fatalf("分享消息窗口应 200，got %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, "内部快照不该外泄") {
		t.Fatal("env 行不该下发给访客")
	}
	if !strings.Contains(body, "在的") {
		t.Fatal("对话内容应下发给访客")
	}
	if strings.Contains(body, `"meta"`) {
		t.Fatal("分享窗口响应不该带 meta（工作区路径等）")
	}

	// 4) 「仅查看」档发消息 → 403
	raw, _ := json.Marshal(map[string]string{"content": "hi"})
	rec = httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/share/"+m.ID+"/"+view.Secret+"/chat", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("仅查看档发消息应 403，got %d: %s", rec.Code, rec.Body.String())
	}

	// 5) 提问列表：空
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/share/"+m.ID+"/"+sh.Secret+"/question", nil))
	if rec.Code != 200 {
		t.Fatalf("提问列表应 200，got %d", rec.Code)
	}

	// 6) 主人侧：列表（含权限档 / shareable）与创建 / 撤销
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/sessions/"+m.ID+"/shares", nil))
	if rec.Code != 200 {
		t.Fatalf("主人侧列表应 200，got %d: %s", rec.Code, rec.Body.String())
	}
	var owner map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &owner)
	if owner["shareable"] != true || owner["permission"] != "workspace-write" {
		t.Fatalf("主人侧列表字段不对: %v", owner)
	}
	raw, _ = json.Marshal(map[string]any{"mode": "chat", "days": 7, "label": "给张工"})
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/sessions/"+m.ID+"/shares", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("创建分享应 200，got %d: %s", rec.Code, rec.Body.String())
	}
	var created map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	shv, _ := created["share"].(map[string]any)
	if shv == nil || shv["expiresAt"] == "" || shv["shareKey"] == "" {
		t.Fatalf("创建分享响应不对: %v", created)
	}
	secret, _ := shv["secret"].(string)
	raw, _ = json.Marshal(map[string]string{"sid": m.ID, "secret": secret})
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/shares/revoke", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("撤销应 200，got %d: %s", rec.Code, rec.Body.String())
	}
	if g, _ := a.Store.GetShare(m.ID, secret); g != nil {
		t.Fatal("撤销后不应还在库里")
	}

	// 7) 访客页 HTML：400/404 用失效页；有效链接返回自包含页（含密钥注入）
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/share/"+m.ID+"/"+sh.Secret, nil))
	if rec.Code != 200 {
		t.Fatalf("访客页应 200，got %d", rec.Code)
	}
	page := rec.Body.String()
	if !strings.Contains(page, "JX_SHARE_KEY") || !strings.Contains(page, m.ID+sh.Secret) {
		t.Fatal("访客页未注入分享密钥")
	}
	if strings.Contains(page, `id="plus-menu"`) {
		t.Fatal("访客页应是独立单页，不该带 app 外壳")
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/share/"+m.ID+"/ZZZZZZZZZZ", nil))
	if rec.Code != 404 {
		t.Fatalf("无效分享页应 404，got %d", rec.Code)
	}
}

func TestShareRelayPathAllowed(t *testing.T) {
	sid, sec := "3d6e0b2b9169e2eeb7", "Kx7pQ2mZ9a"
	allow := []string{
		"/api/p2p-shell",
		"/api/p2p-shell?enc=gzip",
		"/api/share/" + sid + "/" + sec,
		"/api/share/" + sid + "/" + sec + "/session",
		"/api/share/" + sid + "/" + sec + "/chat?x=1",
	}
	for _, p := range allow {
		if !shareRelayPathAllowed(sid, sec, p) {
			t.Fatalf("应放行: %s", p)
		}
	}
	deny := []string{
		"/api/sessions",
		"/api/sessions/" + sid,
		"/api/config",
		"/api/share/" + sid,                      // 去掉短密钥
		"/api/share/" + sid + "/" + sec + "X",   // 密钥改一位
		"/api/share/" + sid + "/" + sec + "/../x",
		"/sites",
		"/attachments/a.png",
		"/share/" + sid + "/" + sec,
	}
	for _, p := range deny {
		if shareRelayPathAllowed(sid, sec, p) {
			t.Fatalf("不该放行: %s", p)
		}
	}
}

func TestShareRelayKeyTrial(t *testing.T) {
	a, m := shareTestApp(t)
	sh := &Share{SessionID: m.ID, Secret: "JJJJJJJJJJ", Mode: "chat", CreatedAt: now()}
	if err := a.Store.CreateShare(sh); err != nil {
		t.Fatal(err)
	}
	h := &hubCtx{app: a}

	// 用完整 shareKey 封一个包（gate.html/remote-boot 就是这么封的）
	sk := sh.ShareKey()
	key := relayKey(sk)
	iv, ct, err := sealJSON(key, map[string]any{
		"pk": sk, "ts": time.Now().Unix(),
		"frame": map[string]any{"t": "req", "id": "1", "method": "GET",
			"path": "/api/share/" + m.ID + "/" + sh.Secret, "headers": map[string]string{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := h.openSharePack(iv, ct); !ok {
		t.Fatal("完整 shareKey 的包应被分享通道试解命中")
	}

	// 去掉短密钥（只留对话号）→ 解不开（连不上设备）
	key2 := relayKey(m.ID)
	iv2, ct2, _ := sealJSON(key2, map[string]any{
		"pk": m.ID, "ts": time.Now().Unix(),
		"frame": map[string]any{"t": "req", "id": "2", "method": "GET", "path": "/api/p2p-shell"},
	})
	if _, pack2, ok := h.openSharePack(iv2, ct2); ok || pack2 != nil {
		t.Fatal("只有对话号的包不该被分享通道认")
	}

	// 短密钥错一位 → 解不开
	bad := m.ID + "JJJJJJJJJK"
	iv3, ct3, _ := sealJSON(relayKey(bad), map[string]any{
		"pk": bad, "ts": time.Now().Unix(),
		"frame": map[string]any{"t": "req", "id": "3", "method": "GET", "path": "/api/p2p-shell"},
	})
	if _, _, ok := h.openSharePack(iv3, ct3); ok {
		t.Fatal("短密钥错一位不应被认")
	}
}

// TestShareTurnBlocksCrossSessionTools 访客轮次的整链路：
//   - 经分享接口发消息 → 用户消息落库带 origin=share；
//   - 该轮里模型调 list_sessions（跨会话工具）→ 调用期被拒（工具结果里是拒绝话术），
//     模型拿到的是「不能用」而不是别的会话清单；
//   - 模型请求体里附了一句「本条来自分享访客」；
//   - 同一个会话改由主人自己发消息（/api/sessions/{id}/chat）→ 同一工具照常放行。
func TestShareTurnBlocksCrossSessionTools(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		n := len(bodies)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		if n%2 == 1 { // 奇数跳：调 list_sessions
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"type\":\"function\",\"function\":{\"name\":\"list_sessions\",\"arguments\":\"{}\"}}]}}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			fl.Flush()
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"好的\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	t.Cleanup(srv.Close)

	a := newCompactTestApp(t)
	a.initRuntime()
	a.sessLocks = map[string]*sync.Mutex{}
	a.Cfg.Workspace = t.TempDir()
	a.Cfg.Providers = []ProviderCfg{{ID: "fakep", Name: "假渠道", BaseURL: srv.URL, Models: []ModelCfg{{ID: "fake-m"}}}}
	a.Components = &ComponentRegistry{}
	if st, err := fs.Sub(webFS, "web"); err == nil {
		a.static = st
	}
	m := &SessionMeta{ID: "3d6e0b2b9169e2eeb7", Title: "分享轮次", Mode: "task", Workspace: a.Cfg.Workspace,
		Permission: "workspace-write", CreatedAt: now(), UpdatedAt: now()}
	if err := a.Store.Create(m); err != nil {
		t.Fatal(err)
	}
	sh := &Share{SessionID: m.ID, Secret: "KKKKKKKKKK", Mode: "chat", CreatedAt: now()}
	if err := a.Store.CreateShare(sh); err != nil {
		t.Fatal(err)
	}

	post := func(path, content string, shareHdr bool) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(map[string]string{"content": content})
		req := httptest.NewRequest("POST", path, strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		if shareHdr {
			req.Header.Set("X-JX-Share-Origin", "1")
		}
		rec := httptest.NewRecorder()
		a.Routes().ServeHTTP(rec, req)
		return rec
	}

	// ① 访客经分享接口发消息
	rec := post("/api/share/"+m.ID+"/"+sh.Secret+"/chat", "帮我看看我别的对话", false)
	if rec.Code != 200 {
		t.Fatalf("分享发消息应 200，got %d: %s", rec.Code, rec.Body.String())
	}
	all, _ := a.Store.RawMessagesAll(m.ID)
	originSeen, blockSeen := false, false
	for _, msg := range all {
		if msg.Role == "user" && msg.Origin == "share" {
			originSeen = true
		}
		txt, _ := msg.Content.(string)
		if strings.Contains(txt, shareBlockedToolNote+"list_sessions") {
			blockSeen = true
		}
	}
	if !originSeen {
		t.Fatal("访客消息应落库带 origin=share")
	}
	if !blockSeen {
		t.Fatal("访客轮次里 list_sessions 应被硬拦")
	}
	mu.Lock()
	hintSeen := false
	for _, b := range bodies {
		if strings.Contains(b, "本条来自分享访客") {
			hintSeen = true
		}
	}
	mu.Unlock()
	if !hintSeen {
		t.Fatal("模型请求里缺少「本条来自分享访客」提示")
	}

	// ② 主人自己发消息（普通接口）：同一工具照常执行，不该出现那句拒绝
	rec = post("/api/sessions/"+m.ID+"/chat", "主人自己问", false)
	if rec.Code != 200 {
		t.Fatalf("主人发消息应 200，got %d: %s", rec.Code, rec.Body.String())
	}
	all2, _ := a.Store.RawMessagesAll(m.ID)
	blockedAgain := false
	for _, msg := range all2 {
		txt, _ := msg.Content.(string)
		if strings.Contains(txt, shareBlockedToolNote+"list_sessions") {
			blockedAgain = true
		}
	}
	// 之前的访客轮次那条拒绝还在历史里；这里数「拒绝行」的条数应仍为 1
	cnt := 0
	for _, msg := range all2 {
		txt, _ := msg.Content.(string)
		if strings.Contains(txt, shareBlockedToolNote+"list_sessions") {
			cnt++
		}
	}
	if cnt != 1 {
		t.Fatalf("主人轮次不该再被拦（拒绝行应只有访客那 1 条，got %d，blockedAgain=%v）", cnt, blockedAgain)
	}
	_ = blockedAgain
}

// TestShareP2PShellBranch：远程通道上「/api/p2p-shell 带 X-JX-Share 头」回的是
// 这一个对话的访客页壳（含分享密钥注入），不是 app 外壳；密钥无效/过期 → 404。
func TestShareP2PShellBranch(t *testing.T) {
	a, m := shareTestApp(t)
	sh := &Share{SessionID: m.ID, Secret: "LLLLLLLLLL", Mode: "chat", CreatedAt: now()}
	if err := a.Store.CreateShare(sh); err != nil {
		t.Fatal(err)
	}
	call := func(sk string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/api/p2p-shell", nil)
		if sk != "" {
			req.Header.Set("X-JX-Share", sk)
		}
		rec := httptest.NewRecorder()
		a.Routes().ServeHTTP(rec, req)
		return rec
	}
	rec := call(sh.ShareKey())
	if rec.Code != 200 {
		t.Fatalf("带有效分享密钥取外壳应 200，got %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "JX_SHARE_KEY") || !strings.Contains(body, m.ID+sh.Secret) {
		t.Fatal("带 X-JX-Share 时应对返回访客页壳并注入分享密钥")
	}
	if strings.Contains(body, `id="plus-menu"`) {
		t.Fatal("分享通道不该拿到 app 外壳")
	}
	if rec := call(sh.ShareKey() + "X"); rec.Code != 404 {
		t.Fatalf("无效分享密钥应 404，got %d", rec.Code)
	}
	if rec := call(m.ID); rec.Code != 404 {
		t.Fatalf("只有对话号应 404，got %d", rec.Code)
	}
	// 不带 X-JX-Share：仍是 app 外壳（业主通道原样）
	rec = call("")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `id="plus-menu"`) {
		t.Fatalf("无分享头时应回 app 外壳，got %d", rec.Code)
	}
}

// TestShareInterjectMarksGuest 访客在会话执行中插话：
//   - 走 share 的 interject 一律 steer，落队为 share-interject（保留插话语义 + 认出访客）；
//   - 该轮 run 被标为「访客触发」（跨会话工具硬拦的依据）。
func TestShareInterjectMarksGuest(t *testing.T) {
	a, m := shareTestApp(t)
	sh := &Share{SessionID: m.ID, Secret: "MMMMMMMMMM", Mode: "chat", CreatedAt: now()}
	if err := a.Store.CreateShare(sh); err != nil {
		t.Fatal(err)
	}
	h := shareTestMux(a)
	// 造一个「正在执行」的 run（不真的跑模型）
	run, ok := a.beginRun(m.ID)
	if !ok {
		t.Fatal("beginRun 失败")
	}
	defer a.finishRun(m.ID)

	raw, _ := json.Marshal(map[string]string{"content": "访客插话一句"})
	req := httptest.NewRequest("POST", "/api/share/"+m.ID+"/"+sh.Secret+"/interject", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("访客插话应 200，got %d: %s", rec.Code, rec.Body.String())
	}
	if !run.isShareTurn() {
		t.Fatal("访客插话后该轮应标为访客触发（isShareTurn）")
	}
	st := a.pendingOf(m.ID)
	if len(st.Steer) != 1 {
		t.Fatalf("插话应进 steer 队列，got %d 条（%+v）", len(st.Steer), st)
	}
	if st.Steer[0].Origin != "share-interject" {
		t.Fatalf("访客插话 origin 应为 share-interject，got %q", st.Steer[0].Origin)
	}
	// 「仅查看」档：插话 403
	view := &Share{SessionID: m.ID, Secret: "NNNNNNNNNN", Mode: "view", CreatedAt: now()}
	if err := a.Store.CreateShare(view); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/share/"+m.ID+"/"+view.Secret+"/interject", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("仅查看档插话应 403，got %d", rec.Code)
	}
}
