package main

// 对话分享（2026-12-23）：按对话 ID 把单个对话分享出去——别人打开链接只能在
// 这一个对话里看与指挥 AI。
//
// 设计要点（详见《方案-20261223-对话分享-按对话ID分享给他人指挥AI-设计方案.md》）：
//   - 分享密钥 shareKey = 对话号（sessions.id）+ 短密钥（10 位 Base62），28 位；
//     远程访问沿用现有 #pk= 配对通道（网关一行不改，密钥判断本来就在家端），
//     直连 / 局域网 / 服务器版走 /share/<对话号>/<短密钥>。
//   - 访客作用域只有 /share/<sid>/<secret> 与 /api/share/<sid>/<secret>/… 这一小撮
//     路由；别的接口在分享作用域里根本不存在（404）。不靠前端隐藏。
//   - 访客能做什么 = 这个对话自己的权限档（同一个 AI、同一套工具、同一个工作区）；
//     访客不能改权限档（分享页里权限只读展示），不能批越权审批（归分享者），
//     能回答 AI 提问 / 批计划（属对话流程）；访客触发的轮次里跨会话工具调用期
//     直接拒绝（见 agent.go 的 shareBlockedTools）。
//   - 「AI 助理主管主对话」不给分享（带 call_api 全接口通道）。

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	shareSecretLen   = 10
	shareSecretChars = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	shareMaxDays     = 3650
	shareLabelMax    = 60
	shareTouchEvery  = 30 * time.Second // 用量节流：30 秒内只落一次 use_count/last_used_at
	shareTimeLayout  = "2006-01-02 15:04:05"
)

// Share 一条对话分享（shares 表一行）。主键 (session_id, secret)。
type Share struct {
	SessionID  string `json:"sid"`
	Secret     string `json:"secret"`
	Mode       string `json:"mode"`  // chat=可对话 / view=仅查看
	Label      string `json:"label"` // 备注（只给分享者自己看）
	CreatedAt  string `json:"createdAt"`
	ExpiresAt  string `json:"expiresAt"` // 空 = 永久
	LastUsedAt string `json:"lastUsedAt"`
	UseCount   int    `json:"useCount"`
}

// ShareKey 分享密钥 = 对话号 + 短密钥（远程 #pk= 通道直接当配对密钥用）。
func (s *Share) ShareKey() string { return s.SessionID + s.Secret }

// Expired 到点即失效（ExpiresAt 空 = 永久）。
func (s *Share) Expired(t time.Time) bool {
	ea := strings.TrimSpace(s.ExpiresAt)
	if ea == "" {
		return false
	}
	et, err := time.ParseInLocation(shareTimeLayout, ea, time.Local)
	if err != nil {
		return false
	}
	return !t.Before(et)
}

func validShareSecret(s string) bool {
	if len(s) != shareSecretLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(shareSecretChars, s[i]) < 0 {
			return false
		}
	}
	return true
}

// validShareSID 对话号字符白名单（路径安全；sessions.id 正常是 18 位 hex，
// 老库异常 id 也放行——判定只看库里有没有这条分享）。
func validShareSID(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') ||
			(c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// newShareSecret 现场生成一枚 10 位 Base62 短密钥（crypto/rand，约 59.5 bit 熵）。
func newShareSecret() string {
	max := big.NewInt(int64(len(shareSecretChars)))
	out := make([]byte, shareSecretLen)
	for i := range out {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			// 熵源不可用是致命环境问题：退化为时间戳混合（不静默留空）
			out[i] = shareSecretChars[int(time.Now().UnixNano()%int64(len(shareSecretChars)))]
			continue
		}
		out[i] = shareSecretChars[n.Int64()]
	}
	return string(out)
}

/* ---------- Store：shares 表读写 ---------- */

const shareCols = `session_id, secret, mode, label, created_at, expires_at, last_used_at, use_count`

func scanShare(sc interface{ Scan(...any) error }) (*Share, error) {
	sh := &Share{}
	if err := sc.Scan(&sh.SessionID, &sh.Secret, &sh.Mode, &sh.Label,
		&sh.CreatedAt, &sh.ExpiresAt, &sh.LastUsedAt, &sh.UseCount); err != nil {
		return nil, err
	}
	return sh, nil
}

func (s *Store) CreateShare(sh *Share) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO shares(`+shareCols+`) VALUES(?,?,?,?,?,?,?,?)`,
		sh.SessionID, sh.Secret, sh.Mode, sh.Label, sh.CreatedAt, sh.ExpiresAt, sh.LastUsedAt, sh.UseCount)
	return err
}

func (s *Store) ListShares(sessionID string) ([]*Share, error) {
	rows, err := s.db.Query(`SELECT `+shareCols+` FROM shares WHERE session_id=? ORDER BY created_at DESC, secret`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Share{}
	for rows.Next() {
		if sh, err := scanShare(rows); err == nil {
			out = append(out, sh)
		}
	}
	return out, rows.Err()
}

// GetShare 取一条分享；不存在返回 (nil, nil)。
func (s *Store) GetShare(sessionID, secret string) (*Share, error) {
	sh, err := scanShare(s.db.QueryRow(`SELECT `+shareCols+` FROM shares WHERE session_id=? AND secret=?`, sessionID, secret))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return sh, nil
}

// DeleteShare 撤销一条分享（删行即失效）；返回是否删到了行。
func (s *Store) DeleteShare(sessionID, secret string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`DELETE FROM shares WHERE session_id=? AND secret=?`, sessionID, secret)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ActiveShares 全部未过期的分享行（中继试解候选 / 分享密钥查找用）。
func (s *Store) ActiveShares(nowStr string) ([]*Share, error) {
	rows, err := s.db.Query(`SELECT `+shareCols+` FROM shares WHERE expires_at='' OR expires_at>?`, nowStr)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Share{}
	for rows.Next() {
		if sh, err := scanShare(rows); err == nil {
			out = append(out, sh)
		}
	}
	return out, rows.Err()
}

func (s *Store) TouchShare(sessionID, secret, at string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE shares SET use_count=use_count+1, last_used_at=? WHERE session_id=? AND secret=?`,
		at, sessionID, secret)
	return err
}

// SessionReferencesAttachment 该会话的消息里是否引用过这个附件（分享附件
// 作用域：只能取本对话引用到的图，别的一律 404）。
func (s *Store) SessionReferencesAttachment(sessionID, name string) bool {
	var one int
	err := s.db.QueryRow(`SELECT 1 FROM messages WHERE session_id=? AND content LIKE ? ESCAPE '\' LIMIT 1`,
		sessionID, likePattern(`attachment="`+name+`"`)).Scan(&one)
	return err == nil
}

/* ---------- 分享密钥解析 / 用量节流 ---------- */

var (
	shareTouchMu sync.Mutex
	shareTouchAt = map[string]time.Time{}
)

// touchShare 记一次使用（30 秒节流落库；键里的短密钥不写日志）。
func (a *App) touchShare(sh *Share) {
	key := sh.SessionID + "/" + sh.Secret
	t := time.Now()
	shareTouchMu.Lock()
	if last, ok := shareTouchAt[key]; ok && t.Sub(last) < shareTouchEvery {
		shareTouchMu.Unlock()
		return
	}
	// 防止长期运行后 map 无限增长：顺手清掉一小时内没动过的键
	if len(shareTouchAt) > 512 {
		for k, v := range shareTouchAt {
			if t.Sub(v) > time.Hour {
				delete(shareTouchAt, k)
			}
		}
	}
	shareTouchAt[key] = t
	shareTouchMu.Unlock()
	_ = a.Store.TouchShare(sh.SessionID, sh.Secret, t.Format(shareTimeLayout))
}

// resolveShare 校验（对话号, 短密钥）：分享行存在 → 未过期 → 对话存在 → 不是
// 「AI 助理主管主对话」（主对话带 call_api 全接口通道，不给分享）。
func (a *App) resolveShare(sid, secret string) (*Share, *SessionMeta) {
	if !validShareSID(sid) || !validShareSecret(secret) {
		return nil, nil
	}
	sh, err := a.Store.GetShare(sid, secret)
	if err != nil || sh == nil || sh.Expired(time.Now()) {
		return nil, nil
	}
	m, err := a.Store.Get(sid)
	if err != nil || m == nil {
		return nil, nil
	}
	if m.Mode == "assistant" && m.ParentID == "" {
		return nil, nil
	}
	return sh, m
}

// resolveShareKey 按整串 shareKey（对话号+短密钥）找未过期的分享：远程中继
// 分享通道与 /api/p2p-shell 的 X-JX-Share 头用它（不按位置拆，候选来自库里的行）。
func (a *App) resolveShareKey(sk string) (*Share, *SessionMeta) {
	if len(sk) < shareSecretLen+1 {
		return nil, nil
	}
	rows, err := a.Store.ActiveShares(now())
	if err != nil {
		return nil, nil
	}
	nowT := time.Now()
	for _, sh := range rows {
		if subtle.ConstantTimeCompare([]byte(sh.ShareKey()), []byte(sk)) != 1 {
			continue
		}
		if sh.Expired(nowT) {
			return nil, nil
		}
		return a.resolveShare(sh.SessionID, sh.Secret)
	}
	return nil, nil
}

/* ---------- 访客轮次的工具硬拦（agent.go 调用期拒绝） ---------- */

// shareBlockedTools 访客触发的轮次里调用期直接拒绝的工具。不删工具清单——
// 请求形状与 KV 前缀缓存保持稳定；只在这一轮拒绝，往回翻历史时老轮次照常。
// 拦的是一律「分享者本人的东西」：跨会话读写/搜索、别的会话（派发/发消息/停）、
// 待办与个人任务、call_api 全接口通道、求助经理 / 申请权限。
var shareBlockedTools = map[string]bool{
	"list_sessions": true, "search_sessions": true, "read_session_messages": true,
	"read_session_summary": true, "send_to_session": true, "stop_session": true,
	"dispatch_sub": true, "dispatch_task": true, "request_manager": true,
	"request_permission": true, "call_api": true,
	"todo_task_list": true, "todo_task_get": true, "todo_task_create": true,
	"todo_task_update": true, "todo_task_delete": true, "todo_task_run": true,
	"todo_workspace_list": true,
}

const shareBlockedToolNote = "分享访客发起的这一轮不能用这个工具："

// isShareOrigin 行来源是否分享访客：访客正常发的消息（share）/ 访客插话
// （share-interject，见 handleInterject：插话仍要保留 interject 的语义，另起一个值）。
func isShareOrigin(origin string) bool {
	return origin == "share" || origin == "share-interject"
}

// lastUserChatIsShareGuest 本会话最后一条用户消息是否来自分享访客（给「访客轮次」
// 兜底：访客插话在收尾竞态里落进排队队列、下一轮由排队续发落地时，run 上的
// shareTurn 标记可能没来得及打——这里按库里最后一行的 origin 认，跨轮不漏）。
func (a *App) lastUserChatIsShareGuest(sess *SessionMeta) bool {
	if sess == nil {
		return false
	}
	last, err := a.Store.LastUserChat(sess.ID)
	if err != nil || last == nil {
		return false
	}
	return isShareOrigin(last.Origin)
}

// shareTurnHint 访客消息后面那句来源提示（组装期派生，不落库；context.go timeAfter）。
const shareTurnHint = "（本条来自分享访客：对方经分享链接进入，只能看到并操作当前这一个对话；跨会话、派发、个人事务与全接口通道类工具这一轮不可用。回答请直接面向这位访客。）"

/* ---------- 主人侧接口（前端专用；不注册进 apiRoute，不进 call_api 目录） ---------- */

// shareURLs 一条分享的候选链接：本机 / 局域网（多网卡各一条）/ 远程（开了接入才有）。
// 前端再补一条按 location.origin 拼的（服务器多用户版靠它）。
func (a *App) shareURLs(sid, secret string) []map[string]string {
	out := []map[string]string{}
	port := a.listenPort
	if port == 0 {
		port = a.Cfg.Port
	}
	if port > 0 {
		out = append(out, map[string]string{
			"kind": "local", "label": "本机",
			"url": fmt.Sprintf("http://127.0.0.1:%d/share/%s/%s", port, sid, secret),
		})
		for _, ip := range lanIPv4s() {
			out = append(out, map[string]string{
				"kind": "lan", "label": "局域网",
				"url": fmt.Sprintf("http://%s:%d/share/%s/%s", ip, port, sid, secret),
			})
		}
	}
	ra := a.Cfg.RemoteAccess
	if ra.Enabled && ra.Host != "" && ra.MyID != "" {
		out = append(out, map[string]string{
			"kind": "remote", "label": "远程",
			"url": fmt.Sprintf("https://%s:%d/a/%s#pk=%s", ra.Host, ra.Port, ra.MyID, sid+secret),
		})
	}
	return out
}

func (a *App) shareView(sh *Share) map[string]any {
	return map[string]any{
		"sid": sh.SessionID, "secret": sh.Secret, "mode": sh.Mode, "label": sh.Label,
		"createdAt": sh.CreatedAt, "expiresAt": sh.ExpiresAt,
		"lastUsedAt": sh.LastUsedAt, "useCount": sh.UseCount,
		"shareKey": sh.ShareKey(), "urls": a.shareURLs(sh.SessionID, sh.Secret),
		"expired": sh.Expired(time.Now()),
	}
}

// handleListShares GET /api/sessions/{id}/shares —— 该对话的分享列表 + 当前权限档。
func (a *App) handleListShares(w http.ResponseWriter, r *http.Request) {
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	list, err := a.Store.ListShares(m.ID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	views := make([]map[string]any, 0, len(list))
	for _, sh := range list {
		views = append(views, a.shareView(sh))
	}
	writeJSON(w, 200, map[string]any{
		"shares":      views,
		"title":       m.Title,
		"mode":        m.Mode,
		"permission":  m.Permission,
		"shareable":   !(m.Mode == "assistant" && m.ParentID == ""),
		"remoteOn":    a.Cfg.RemoteAccess.Enabled && a.Cfg.RemoteAccess.Host != "",
		"maxDays":     shareMaxDays,
		"secretLen":   shareSecretLen,
		"serverTime":  now(),
	})
}

// handleCreateShare POST /api/sessions/{id}/shares —— 创建一条分享。
// body: {mode:"chat"|"view", days:7（0=永久）, label:""}
func (a *App) handleCreateShare(w http.ResponseWriter, r *http.Request) {
	m := a.sessionFromPath(w, r)
	if m == nil {
		return
	}
	if m.Mode == "assistant" && m.ParentID == "" {
		writeErr(w, 400, "「AI 助理主管主对话」不支持分享（它带全接口编排通道 call_api）")
		return
	}
	var body struct {
		Mode  string `json:"mode"`
		Days  int    `json:"days"`
		Label string `json:"label"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	mode := "chat"
	if strings.EqualFold(strings.TrimSpace(body.Mode), "view") {
		mode = "view"
	}
	days := body.Days
	if days < 0 || days > shareMaxDays {
		writeErr(w, 400, fmt.Sprintf("有效天数需在 0–%d 之间（0 = 永久）", shareMaxDays))
		return
	}
	expires := ""
	if days > 0 {
		expires = time.Now().AddDate(0, 0, days).Format(shareTimeLayout)
	}
	// 短密钥不重复：同一对话撞了就换一枚（概率 ~1e-9，防手滑重复插入）
	var secret string
	for i := 0; i < 5; i++ {
		cand := newShareSecret()
		if old, _ := a.Store.GetShare(m.ID, cand); old == nil {
			secret = cand
			break
		}
	}
	if secret == "" {
		writeErr(w, 500, "生成短密钥失败，请重试")
		return
	}
	sh := &Share{
		SessionID: m.ID, Secret: secret, Mode: mode,
		Label: truncateRunes(body.Label, shareLabelMax), CreatedAt: now(), ExpiresAt: expires,
	}
	if err := a.Store.CreateShare(sh); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	log.Printf("[分享] 已创建对话分享 %s…（%s）", m.ID, mode)
	writeJSON(w, 200, map[string]any{"share": a.shareView(sh)})
}

// handleRevokeShare POST /api/shares/revoke —— 撤销一条分享（即时生效）。
// body: {sid, secret}
func (a *App) handleRevokeShare(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SID    string `json:"sid"`
		Secret string `json:"secret"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.SID == "" || body.Secret == "" {
		writeErr(w, 400, "需要 sid 与 secret")
		return
	}
	ok, err := a.Store.DeleteShare(body.SID, body.Secret)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if !ok {
		writeErr(w, 404, "分享链接不存在或已撤销")
		return
	}
	log.Printf("[分享] 已撤销对话分享 %s…", body.SID)
	writeJSON(w, 200, map[string]any{"ok": 1})
}

/* ---------- 访客侧：/share/<sid>/<secret> 页面 + /api/share/<sid>/<secret>/… 接口 ---------- */

// shareFromPath 分享作用域的统一入口：校验 (sid, secret)，失败回 404；成功记用量。
func (a *App) shareFromPath(w http.ResponseWriter, r *http.Request) (*Share, *SessionMeta) {
	sh, m := a.resolveShare(r.PathValue("sid"), r.PathValue("secret"))
	if sh == nil {
		writeErr(w, 404, "分享链接无效或已失效")
		return nil, nil
	}
	a.touchShare(sh)
	return sh, m
}

// handleSharePage GET /share/{sid}/{secret} —— 访客页（自包含单 HTML）。
// 远程经 /api/p2p-shell（带 X-JX-Share 头）拿到的是同一份 shell。
func (a *App) handleSharePage(w http.ResponseWriter, r *http.Request) {
	sh, _ := a.resolveShare(r.PathValue("sid"), r.PathValue("secret"))
	w.Header().Set("Cache-Control", "no-store")
	if sh == nil {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(404)
		_, _ = w.Write([]byte(shareInvalidHTML()))
		return
	}
	a.touchShare(sh)
	html, err := a.shareShellHTML(sh.SessionID, sh.Secret)
	if err != nil {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(500)
		_, _ = w.Write([]byte("<h3 style=\"font-family:system-ui;padding:40px\">分享页加载失败：" + escHTML(err.Error()) + "</h3>"))
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(html))
}

func escHTML(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#39;")
	return r.Replace(s)
}

// shareInvalidHTML 失效链接的落地页（极简，自包含）。
func shareInvalidHTML() string {
	return `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8">` +
		`<meta name="viewport" content="width=device-width,initial-scale=1"><title>分享链接无效</title>` +
		`<style>body{margin:0;font-family:system-ui,-apple-system,"Microsoft YaHei",sans-serif;background:#f5f6f8;color:#1f2328;display:flex;align-items:center;justify-content:center;min-height:100vh}` +
		`div{background:#fff;border-radius:14px;padding:28px 32px;box-shadow:0 8px 30px rgba(0,0,0,.08);max-width:420px;text-align:center}` +
		`h2{margin:0 0 8px;font-size:18px}p{margin:0;color:#6b7280;font-size:14px;line-height:1.6}</style></head>` +
		`<body><div><h2>分享链接无效或已失效</h2><p>链接可能已被撤销、到期，或对话已被删除。<br>请联系分享者重新生成一个链接。</p></div></body></html>`
}

// handleShareInfo GET /api/share/{sid}/{secret} —— 分享信息（标题/档位/权限档/是否在跑）。
func (a *App) handleShareInfo(w http.ResponseWriter, r *http.Request) {
	sh, m := a.shareFromPath(w, r)
	if sh == nil {
		return
	}
	writeJSON(w, 200, map[string]any{
		"title":      m.Title,
		"mode":       sh.Mode,
		"running":    a.IsRunning(m.ID),
		"status":     m.Status,
		"permission": m.Permission, // 只读展示：分享页不能改权限档
		"expiresAt":  sh.ExpiresAt,
		"createdAt":  sh.CreatedAt,
	})
}

// handleShareRun GET /api/share/{sid}/{secret}/run —— 运行态（轻量）。
func (a *App) handleShareRun(w http.ResponseWriter, r *http.Request) {
	sh, m := a.shareFromPath(w, r)
	if sh == nil {
		return
	}
	writeJSON(w, 200, map[string]any{"running": a.IsRunning(m.ID), "status": m.Status})
}

// shareCaptureWriter 捕获内部 handler 写出的响应（用于给分享视图做脱敏/过滤）。
type shareCaptureWriter struct {
	hdr    http.Header
	status int
	buf    bytes.Buffer
}

func (c *shareCaptureWriter) Header() http.Header { return c.hdr }
func (c *shareCaptureWriter) WriteHeader(code int) {
	if c.status == 0 {
		c.status = code
	}
}
func (c *shareCaptureWriter) Write(b []byte) (int, error) { return c.buf.Write(b) }

// shareRowVisible 访客可见的消息行：对话内容（chat / aiuser）与两类系统通知
// （interrupt 中断卡 / delivery 交付结果）。prompt/env/summary/inherit/audit 等
// 内部材料一律不下发（哪怕库里有）。
func shareRowVisible(row map[string]any) bool {
	kind, _ := row["kind"].(string)
	origin, _ := row["origin"].(string)
	switch kind {
	case kindChat, kindAiUser:
		return true
	case kindReport:
		return origin == "interrupt" || origin == "delivery"
	}
	return false
}

// handleShareSession GET /api/share/{sid}/{secret}/session —— 该对话的消息窗口。
// 复用 handleGetSession（同一套窗口口径 tail / before_seq / after_seq），再对
// 响应做脱敏：去掉 meta（工作区路径/SSH 凭据等）、checkpoints、deliveries、
// pending；消息只留 shareRowVisible 的行。
func (a *App) handleShareSession(w http.ResponseWriter, r *http.Request) {
	sh, m := a.shareFromPath(w, r)
	if sh == nil {
		return
	}
	r.SetPathValue("id", m.ID)
	cap := &shareCaptureWriter{hdr: http.Header{}}
	a.handleGetSession(cap, r)
	status := cap.status
	if status == 0 {
		status = 200
	}
	if status != 200 {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		_, _ = w.Write(cap.buf.Bytes())
		return
	}
	var resp map[string]any
	if err := json.Unmarshal(cap.buf.Bytes(), &resp); err != nil {
		writeErr(w, 500, "会话数据解析失败")
		return
	}
	msgs := []any{}
	if raw, ok := resp["messages"].([]any); ok {
		for _, it := range raw {
			row, ok := it.(map[string]any)
			if !ok {
				continue
			}
			if shareRowVisible(row) {
				msgs = append(msgs, row)
			}
		}
	}
	out := map[string]any{
		"title":      m.Title,
		"mode":       sh.Mode,
		"permission": m.Permission, // 只读展示：分享页不能改
		"running":    resp["running"],
		"status":     resp["status"],
		"messages":   msgs,
	}
	if o, ok := resp["older"]; ok {
		out["older"] = o
	}
	writeJSON(w, 200, out)
}

// handleShareStream GET /api/share/{sid}/{secret}/stream —— 接上正在执行的流（SSE）。
func (a *App) handleShareStream(w http.ResponseWriter, r *http.Request) {
	_, m := a.shareFromPath(w, r)
	if m == nil {
		return
	}
	r.SetPathValue("id", m.ID)
	a.handleSessionStream(w, r)
}

// handleShareChat POST /api/share/{sid}/{secret}/chat —— 访客发消息（SSE 跟随输出）。
// 「仅查看」档 403。落库的这条用户消息带 origin=share（主人端气泡带「访客」标）。
func (a *App) handleShareChat(w http.ResponseWriter, r *http.Request) {
	sh, m := a.shareFromPath(w, r)
	if sh == nil {
		return
	}
	if sh.Mode != "chat" {
		writeErr(w, 403, "这条分享是「仅查看」：只能看，不能发消息")
		return
	}
	r.SetPathValue("id", m.ID)
	r.Header.Set("X-JX-Share-Origin", "1")
	a.handleChat(w, r)
}

// handleShareInterject POST /api/share/{sid}/{secret}/interject —— 执行中发消息。
// 访客一律走插话（steer）：插进正在跑的轮次里，于是「本轮是访客触发的」标记
// （shareTurn，跨会话工具硬拦）一直有效；改成排队会让本轮结束后另起一轮丢标记。
func (a *App) handleShareInterject(w http.ResponseWriter, r *http.Request) {
	sh, m := a.shareFromPath(w, r)
	if sh == nil {
		return
	}
	if sh.Mode != "chat" {
		writeErr(w, 403, "这条分享是「仅查看」：只能看，不能发消息")
		return
	}
	var body struct {
		Content string `json:"content"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Content) == "" {
		writeErr(w, 400, "content 不能为空")
		return
	}
	raw, _ := json.Marshal(map[string]any{"content": body.Content, "mode": "steer"})
	r.Body = io.NopCloser(bytes.NewReader(raw))
	r.SetPathValue("id", m.ID)
	r.Header.Set("X-JX-Share-Origin", "1")
	cap := &shareCaptureWriter{hdr: http.Header{}}
	a.handleInterject(cap, r)
	status := cap.status
	if status == 0 {
		status = 200
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(cap.buf.Bytes())
	// 插话进入正在跑的这一轮 → 这一轮按「访客触发」处理（跨会话工具硬拦）
	if status == 200 {
		if run := a.runOf(m.ID); run != nil {
			run.setShareTurn(true)
		}
	}
}

// handleShareStop POST /api/share/{sid}/{secret}/stop —— 停止当前执行。
func (a *App) handleShareStop(w http.ResponseWriter, r *http.Request) {
	_, m := a.shareFromPath(w, r)
	if m == nil {
		return
	}
	r.SetPathValue("id", m.ID)
	a.handleStop(w, r)
}

// shareQuestionsFor 该会话挂着的提问/计划审批（分享作用域可见的那部分）。
func (a *App) shareQuestionsFor(sessionID string) []*UserQuestion {
	out := []*UserQuestion{}
	for _, q := range a.pendingQuestions() {
		if q.SessionID == sessionID {
			out = append(out, q)
		}
	}
	return out
}

// handleShareListQuestions GET /api/share/{sid}/{secret}/question —— 本会话挂着的 AI 提问。
func (a *App) handleShareListQuestions(w http.ResponseWriter, r *http.Request) {
	_, m := a.shareFromPath(w, r)
	if m == nil {
		return
	}
	writeJSON(w, 200, map[string]any{"questions": a.shareQuestionsFor(m.ID)})
}

// handleShareResolveQuestion POST /api/share/{sid}/{secret}/question —— 访客回答 AI 提问
// / 批计划（属对话流程；越权审批不在这里，归分享者本人）。
// body: {id, answer} 或 {id, stop_timer:true}（停表：转无限等待直到作答）
func (a *App) handleShareResolveQuestion(w http.ResponseWriter, r *http.Request) {
	_, m := a.shareFromPath(w, r)
	if m == nil {
		return
	}
	var body struct {
		ID        string `json:"id"`
		Answer    string `json:"answer"`
		StopTimer bool   `json:"stop_timer"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ID == "" {
		writeErr(w, 400, "需要 id")
		return
	}
	// 归属校验：只能答本会话的提问（别人的提问 id 一概 404）
	owned := false
	for _, q := range a.shareQuestionsFor(m.ID) {
		if q.ID == body.ID {
			owned = true
			break
		}
	}
	if !owned {
		writeErr(w, 404, "提问不存在或已结束")
		return
	}
	if body.StopTimer {
		a.holdQuestion(body.ID)
		writeJSON(w, 200, map[string]string{"ok": "1"})
		return
	}
	if err := a.resolveQuestion(body.ID, body.Answer); err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"ok": "1"})
}

// handleShareAttachment GET /api/share/{sid}/{secret}/attachment?name=… —— 该对话
// 引用到的附件（工具图片信封）。不引用的一律 404（不按路径猜）。
func (a *App) handleShareAttachment(w http.ResponseWriter, r *http.Request) {
	_, m := a.shareFromPath(w, r)
	if m == nil {
		return
	}
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if name == "" || strings.Contains(name, "..") || strings.HasPrefix(name, "/") ||
		strings.ContainsAny(name, "\\\x00") {
		http.NotFound(w, r)
		return
	}
	if !a.Store.SessionReferencesAttachment(m.ID, name) {
		http.NotFound(w, r)
		return
	}
	data, mediaType, err := a.loadAttachment(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", mediaType)
	w.Header().Set("Cache-Control", "private, max-age=600")
	_, _ = w.Write(data)
}

// handleShareEvents GET /api/share/{sid}/{secret}/events —— 全局事件流按本会话过滤。
// 只转发与本会话有关、且访客页需要的几类（标题、状态刷新、提问、审批提示）。
// 这里只发「有人来点我」的轻信号，内容由访客页再拉分享作用域接口取（已脱敏）。
func (a *App) handleShareEvents(w http.ResponseWriter, r *http.Request) {
	_, m := a.shareFromPath(w, r)
	if m == nil {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, 500, "当前连接不支持流式响应")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	ch, unsub := a.subscribe()
	defer unsub()
	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()
	_, _ = w.Write([]byte(": connected\n\n"))
	flusher.Flush()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			_, _ = w.Write([]byte(": ping\n\n"))
			flusher.Flush()
		case ev := <-ch:
			if ev.SessionID != m.ID {
				continue
			}
			switch ev.Type {
			case "session_updated", "done", "stopped", "title",
				"question_required", "question_resolved",
				"approval_required", "approval_resolved":
			default:
				continue
			}
			data, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			if _, err := w.Write(append([]byte("data: "), append(data, '\n', '\n')...)); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

/* ---------- 访客页 shell（自包含单 HTML：CSS + marked + remote-boot + share-page） ---------- */

var (
	shareShellOnce sync.Once
	shareShellBase string
	shareShellErr  error
)

// shareShellTpl 访客页骨架：__SHARE_CSS__ / __SHARE_MARKED__ / __SHARE_BOOT__ /
// __SHARE_PAGE__ / __SHARE_KEY_SCRIPT__ 由 shareShell() 一次性替换。
const shareShellTpl = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover">
<title>对话分享</title>
<style>
__SHARE_CSS__
</style>
<script>
__SHARE_KEY_SCRIPT__
</script>
<script>
__SHARE_BOOT__
</script>
<script>
__SHARE_MARKED__
</script>
</head>
<body>
<div id="sp-root" class="sp-root"><div class="sp-boot">正在加载对话…</div></div>
<script>
__SHARE_PAGE__
</script>
</body>
</html>
`

// shareShell 拼装访客页静态基底（进程内缓存）：CSS / marked / remote-boot /
// share-page 全部内联（远程时页面挂在网关源上，外链必 404——自包含是铁律）。
func (a *App) shareShell() (string, error) {
	shareShellOnce.Do(func() {
		css, err := fs.ReadFile(a.static, "share.css")
		if err != nil {
			shareShellErr = fmt.Errorf("share.css 读取失败: %w", err)
			return
		}
		marked, err := fs.ReadFile(a.static, "marked.lib.js")
		if err != nil {
			shareShellErr = fmt.Errorf("marked.lib.js 读取失败: %w", err)
			return
		}
		boot, err := fs.ReadFile(a.static, "remote-boot.js")
		if err != nil {
			shareShellErr = fmt.Errorf("remote-boot.js 读取失败: %w", err)
			return
		}
		page, err := fs.ReadFile(a.static, "share-page.js")
		if err != nil {
			shareShellErr = fmt.Errorf("share-page.js 读取失败: %w", err)
			return
		}
		s := shareShellTpl
		s = strings.Replace(s, "__SHARE_CSS__", string(css), 1)
		s = strings.Replace(s, "__SHARE_MARKED__", inlineJS(string(marked)), 1)
		s = strings.Replace(s, "__SHARE_BOOT__", inlineJS(string(boot)), 1)
		s = strings.Replace(s, "__SHARE_PAGE__", inlineJS(string(page)), 1)
		shareShellBase = s
	})
	return shareShellBase, shareShellErr
}

// shareShellHTML 填上这一条分享的密钥段（window.JX_SHARE_SID/SECRET/KEY/PREFIX；
// remote-boot 的分享模式按 JX_SHARE_PREFIX 限定隧道白名单，与家端
// shareRelayPathAllowed 同口径）。
func (a *App) shareShellHTML(sid, secret string) (string, error) {
	base, err := a.shareShell()
	if err != nil {
		return "", err
	}
	keyScript := "window.JX_SHARE_SID=" + strconv.Quote(sid) + ";" +
		"window.JX_SHARE_SECRET=" + strconv.Quote(secret) + ";" +
		"window.JX_SHARE_KEY=" + strconv.Quote(sid+secret) + ";" +
		"window.JX_SHARE_PREFIX=" + strconv.Quote("/api/share/"+sid+"/"+secret) + ";"
	return strings.Replace(base, "__SHARE_KEY_SCRIPT__", keyScript, 1), nil
}
