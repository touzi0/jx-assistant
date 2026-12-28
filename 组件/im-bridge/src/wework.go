package main

// wework.go —— 企业微信通道：企业自建应用。
// 收消息：回调模式（企业微信服务器 POST 加密 XML 到配置的回调 URL——
//   回调必须公网可达；本组件在本机 ListenHost:ListenPort 起回调服务，
//   用公网反代（nginx / frp / Cloudflare Tunnel 等）转到这个端口即可）。
// 发消息：应用消息 API（qyapi message/send，可主动推、无 24h 窗口）。
//
// 凭据：企业微信管理后台 → 应用管理 → 自建应用：CorpID（企业ID）、
// AgentID、Secret；「接收消息」设置里生成 Token 与 EncodingAESKey，
// 回调 URL 填公网地址（反代到本组件监听端口）。

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

type weworkAdapter struct {
	cfg  *WeworkConfig
	deps *AdapterDeps
	ctx    context.Context
	cancel context.CancelFunc
	hc     *http.Client
	srv    *http.Server

	mu        sync.Mutex
	accessToken string
	tokenAt     time.Time
	state       string
	detail      string
	onState     func(state, detail string)
}

func newWework(cfg *WeworkConfig, deps *AdapterDeps) Adapter {
	return &weworkAdapter{cfg: cfg, deps: deps, hc: &http.Client{Timeout: 20 * time.Second}}
}

func (a *weworkAdapter) ID() string { return "wework" }

func (a *weworkAdapter) Start(ctx context.Context, onState func(state, detail string)) error {
	c := a.cfg
	if c.CorpID == "" || c.AgentID == 0 || c.Secret == "" || c.CallbackToken == "" || c.CallbackAESKey == "" {
		return fmt.Errorf("需要 CorpID、AgentID、Secret、回调 Token 与 EncodingAESKey")
	}
	host := c.ListenHost
	if host == "" {
		host = "127.0.0.1"
	}
	port := c.ListenPort
	if port == 0 {
		port = 18086
	}
	mctx, cancel := context.WithCancel(context.Background())
	a.ctx, a.cancel = mctx, cancel
	a.onState = onState

	mux := http.NewServeMux()
	mux.HandleFunc("/", a.handleCallback)
	a.srv = &http.Server{Addr: fmt.Sprintf("%s:%d", host, port), Handler: mux}
	a.setState("connecting", fmt.Sprintf("回调服务监听 %s:%d（等公网反代接入）", host, port))
	go func() {
		if err := a.srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			a.setState("error", fmt.Sprintf("回调服务启动失败：%v", err))
			return
		}
		a.setState("stopped", "")
	}()
	// 顺手验证凭据：拉一次 access_token。
	if _, err := a.token(mctx); err != nil {
		a.setState("error", fmt.Sprintf("凭据验证失败：%v", err))
	} else {
		a.setState("connected", fmt.Sprintf("回调服务 %s:%d 运行中，API 凭据有效", host, port))
	}
	return nil
}

func (a *weworkAdapter) Stop() {
	if a.cancel != nil {
		a.cancel()
	}
	if a.srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = a.srv.Shutdown(ctx)
	}
	a.setState("stopped", "")
}

func (a *weworkAdapter) setState(state, detail string) {
	a.mu.Lock()
	a.state, a.detail = state, detail
	a.mu.Unlock()
	if a.onState != nil {
		a.onState(state, detail)
	}
}

func (a *weworkAdapter) Status() (string, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.state, a.detail
}

// ---------- 回调（企业微信 → 桥） ----------

// handleCallback GET=URL 验证（解密 echostr 回明文）；POST=加密消息。
func (a *weworkAdapter) handleCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	msgSignature := q.Get("msg_signature")
	timestamp := q.Get("timestamp")
	nonce := q.Get("nonce")
	if msgSignature == "" {
		http.Error(w, "missing signature", 400)
		return
	}
	if r.Method == "GET" {
		echoEnc := q.Get("echostr")
		if plain, err := a.decryptVerify(msgSignature, timestamp, nonce, echoEnc); err == nil {
			_, _ = w.Write([]byte(plain))
			return
		}
		http.Error(w, "verify failed", 403)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "bad body", 400)
		return
	}
	var env struct {
		XMLName    xml.Name `xml:"xml"`
		Encrypt    string   `xml:"Encrypt"`
	}
	if err := xml.Unmarshal(body, &env); err != nil || env.Encrypt == "" {
		http.Error(w, "bad xml", 400)
		return
	}
	plain, err := a.decryptVerify(msgSignature, timestamp, nonce, env.Encrypt)
	if err != nil {
		http.Error(w, "decrypt failed", 403)
		return
	}
	var msg struct {
		XMLName    xml.Name `xml:"xml"`
		ToUserName string   `xml:"ToUserName"`
		FromUser   string   `xml:"FromUserName"`
		MsgType    string   `xml:"MsgType"`
		Content    string   `xml:"Content"`
		MsgID      int64    `xml:"MsgId"`
		AgentID    int64    `xml:"AgentID"`
	}
	if err := xml.Unmarshal([]byte(plain), &msg); err != nil {
		_, _ = w.Write([]byte("success"))
		return
	}
	if msg.MsgType == "text" && strings.TrimSpace(msg.Content) != "" {
		a.deps.OnMsg(InboundMsg{
			Platform: "wework", ChatID: msg.FromUser, ChatType: "p2p",
			UserID: msg.FromUser, Text: strings.TrimSpace(msg.Content),
			MsgID: fmt.Sprintf("ww:%d", msg.MsgID),
		})
	}
	_, _ = w.Write([]byte("success")) // 企微要求 5 秒内回 success；处理异步化不阻塞
}

// decryptVerify 验签 + AES-256-CBC 解密，返回明文。
func (a *weworkAdapter) decryptVerify(signature, timestamp, nonce, encryptB64 string) (string, error) {
	cipherText, err := base64.StdEncoding.DecodeString(encryptB64)
	if err != nil {
		return "", err
	}
	if calc := weworkSignature(a.cfg.CallbackToken, timestamp, nonce, encryptB64); calc != signature {
		return "", fmt.Errorf("签名不匹配")
	}
	key, err := base64.StdEncoding.DecodeString(a.cfg.CallbackAESKey + "=")
	if err != nil || len(key) != 32 {
		return "", fmt.Errorf("EncodingAESKey 无效")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	if len(cipherText)%aes.BlockSize != 0 || len(cipherText) < aes.BlockSize {
		return "", fmt.Errorf("密文长度非法")
	}
	pt := make([]byte, len(cipherText))
	cipher.NewCBCDecrypter(block, key[:aes.BlockSize]).CryptBlocks(pt, cipherText)
	pt = weworkPKCS7Unpad(pt)
	if len(pt) < 20 {
		return "", fmt.Errorf("明文过短")
	}
	msgLen := binary.BigEndian.Uint32(pt[16:20])
	if int(20+msgLen) > len(pt) {
		return "", fmt.Errorf("明文长度字段非法")
	}
	return string(pt[20 : 20+msgLen]), nil
}

func weworkPKCS7Unpad(data []byte) []byte {
	if len(data) == 0 {
		return data
	}
	pad := int(data[len(data)-1])
	if pad <= 0 || pad > 32 || pad > len(data) {
		return data
	}
	return data[:len(data)-pad]
}

// weworkSignature sha1(sort(token, timestamp, nonce, encrypt))
func weworkSignature(token, timestamp, nonce, encrypt string) string {
	arr := []string{token, timestamp, nonce, encrypt}
	sort.Strings(arr)
	h := sha1.Sum([]byte(strings.Join(arr, "")))
	return fmt.Sprintf("%x", h)
}

// ---------- 应用消息 API（桥 → 企业成员） ----------

func (a *weworkAdapter) token(ctx context.Context) (string, error) {
	a.mu.Lock()
	if a.accessToken != "" && time.Since(a.tokenAt) < 100*time.Minute {
		t := a.accessToken
		a.mu.Unlock()
		return t, nil
	}
	a.mu.Unlock()
	u := fmt.Sprintf("https://qyapi.weixin.qq.com/cgi-bin/gettoken?corpid=%s&corpsecret=%s",
		a.cfg.CorpID, a.cfg.Secret)
	req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
	resp, err := a.hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var r struct {
		ErrCode     int    `json:"errcode"`
		ErrMsg      string `json:"errmsg"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return "", err
	}
	if r.ErrCode != 0 || r.AccessToken == "" {
		return "", fmt.Errorf("gettoken 失败（%d）：%s", r.ErrCode, r.ErrMsg)
	}
	a.mu.Lock()
	a.accessToken, a.tokenAt = r.AccessToken, time.Now()
	a.mu.Unlock()
	return r.AccessToken, nil
}

// SendText 主动发应用消息（无窗口限制；仅企业内成员可见）。
func (a *weworkAdapter) SendText(ctx context.Context, chatID, text string) error {
	tk, err := a.token(ctx)
	if err != nil {
		return fmt.Errorf("企业微信凭据失效：%v", err)
	}
	for _, seg := range SplitText(text, 2000) {
		body, _ := json.Marshal(map[string]any{
			"touser":  chatID,
			"msgtype": "text",
			"agentid": a.cfg.AgentID,
			"text":    map[string]any{"content": seg},
		})
		req, err := http.NewRequestWithContext(ctx, "POST",
			"https://qyapi.weixin.qq.com/cgi-bin/message/send?access_token="+tk,
			bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := a.hc.Do(req)
		if err != nil {
			return fmt.Errorf("企业微信发送失败：%v", err)
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		var r struct {
			ErrCode int    `json:"errcode"`
			ErrMsg  string `json:"errmsg"`
		}
		_ = json.Unmarshal(data, &r)
		if r.ErrCode != 0 {
			return fmt.Errorf("企业微信发送失败（%d）：%s", r.ErrCode, r.ErrMsg)
		}
	}
	return nil
}
