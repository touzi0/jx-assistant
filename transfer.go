package main

// transfer.go —— 传输进度条：引擎往外传 / 往里收大块数据的统一进度上报。
//
// 设计口径（2026-12-13 用户定调）：凡是「传输大块数据」的场景，用户都只看
// 顶部一条传输进度条——分块热更下载（运行时/技能/组件）、完整安装包下载、
// 远程网页端取交付文件，未来上传类场景同款。为此：
//   · 事件只有一个名字 transfer（不分场景族、不出现 download 专用名），
//     SSE 广播，字段按「一次传输会话」组织；
//   · 方向 dir：down=收（下载），up=发（上传）。上传时远端进度未知，total
//     可以是 0——前端显示「已传输 X」而不是百分比；
//   · 多段 segs：一次传输由多个块组成（分块热更：运行时 → 技能 → 组件，
//     大的排后面，段按容量占比分段渲染）；单段传输（安装包/单文件）不带
//     segs，前端按单进度条渲染；
//   · stage：active=进行中（字节进度事件，~400ms 节流）、done=完成、
//     error=失败（可读原因在 text）。完成/失败后前端自动收起进度条。
// 事件即发即忘（SSE 无回放）：页面刚打开时从 /api/status 的 transfer 快照
// 恢复进行中的传输（transferSnapshot）。
//
// 谁在用：applyBlocksPlan（分块静默更新，update_blocks.go）、
// downloadAndRunInstaller（整包安装包，update.go）、前端 app-core.js 的
// 传输进度条组件（本地与远程页面共用，remote-boot.js 经 window.jxTransferReport
// 上报它自己量到的文件下载进度）。平台无差——Windows 热更同样走这套事件。

import (
	"log"
	"time"
)

// transferSeg 一次传输里的一个段（分块热更的一个块，或单段传输的文件本体）。
type transferSeg struct {
	ID       string `json:"id"`           // 段标识：runtime / skills / 组件 id / installer / 文件名…
	Name     string `json:"name"`         // 人读名（进度条分段标注）
	Size     int64  `json:"size"`         // 段总字节（0=未知：显示已传输量，不显示百分比）
	Received int64  `json:"received"`     // 段已传输字节
	State    string `json:"state"`        // pending|active|applying|done|error|skip
	Err      string `json:"err,omitempty"` // state=error 时的人读原因
}

// transferSession 一次传输会话（事件与 /api/status 快照的载荷形态）。
// 导出字段即 JSON 载荷；非导出字段是运行态。
type transferSession struct {
	ID       string        `json:"id"`               // 会话标识（update-blocks-<n> / installer / …）
	Dir      string        `json:"dir"`              // down | up
	Name     string        `json:"name"`             // 人读标题
	Stage    string        `json:"stage"`            // active | done | error
	Text     string        `json:"text,omitempty"`   // done/error 时的说明
	Received int64         `json:"received"`         // 整体已传输字节（各段求和）
	Total    int64         `json:"total"`            // 整体总字节（0=未知）
	Speed    int64         `json:"speed"`            // 字节/秒（EMA 平滑）
	Segs     []transferSeg `json:"segs,omitempty"`   // 多段传输的分段（单段传输不带）

	segByID  map[string]*transferSeg
	active   *transferSeg
	lastAt   time.Time
	lastRecv int64
	emaSpeed float64
	lastEmit time.Time
}

// 传输事件的载荷字段名（前端契约）：见 transferSession 的 json tag。

// transferBegin 开始一次传输会话（分段计划由调用方给齐——进度条要按容量
// 分段，必须开局就知道整轮要下哪些块）。segs 为空 = 单段传输（安装包、
// 单文件），前端按单进度条渲染。立刻广播起始事件。
// 已有会话在进行（分块热更下载中用户点了整包更新之类）就返回 false：进度条
// 同时只挂一条，后来者不上屏也不打断在途会话，静默继续干自己的活。
func (a *App) transferBegin(id, name, dir string, segs []transferSeg) bool {
	now := time.Now()
	s := &transferSession{ID: id, Dir: dir, Name: name, Stage: "active", Segs: segs, lastAt: now, lastEmit: now}
	if len(segs) > 0 {
		s.segByID = make(map[string]*transferSeg, len(segs))
		list := make([]transferSeg, len(segs))
		for i := range segs {
			list[i] = segs[i]
			if list[i].State == "" {
				list[i].State = "pending"
			}
			s.segByID[segs[i].ID] = &list[i]
		}
		s.Segs = list
		for i := range list {
			s.Total += list[i].Size
		}
	}
	a.transferMu.Lock()
	if a.transfer != nil {
		a.transferMu.Unlock()
		log.Printf("[传输] 已有进行中的传输会话（%s），%s 不另上进度条", a.transfer.ID, id)
		return false
	}
	a.transfer = s
	a.transferMu.Unlock()
	a.transferEmit(true)
	return true
}

// transferEmit force 版（begin/finish 用：绕过节流立即发出）。
func (a *App) transferEmit(force bool) {
	a.transferMu.Lock()
	defer a.transferMu.Unlock()
	a.transferEmitLocked(force)
}

// transferSegStart 某段开始传输（成为字节进度的计入对象；不在会话里的段是
// 预演与实际执行的口径偏差，安全忽略）。
func (a *App) transferSegStart(id string) {
	a.transferMu.Lock()
	defer a.transferMu.Unlock()
	s := a.transfer
	if s == nil {
		return
	}
	seg, ok := s.segByID[id]
	if !ok || seg.State == "done" || seg.State == "error" || seg.State == "skip" {
		return
	}
	seg.State = "active"
	s.active = seg
	s.lastAt, s.lastRecv = time.Now(), 0
	a.transferEmitLocked(false)
}

// transferSegApplying 某段字节收完、进入落盘/换位阶段（下载完了但还在写磁盘，
// 前端给「安装中」态而不是假装已完成）。
func (a *App) transferSegApplying(id string) {
	a.transferMu.Lock()
	defer a.transferMu.Unlock()
	s := a.transfer
	if s == nil {
		return
	}
	if seg, ok := s.segByID[id]; ok && (seg.State == "active" || seg.State == "applying") {
		seg.State = "applying"
		if s.active == seg {
			s.active = nil
		}
		a.transferEmitLocked(false)
	}
}

// transferSegDone 某段完成（含「已下载暂存、重启后生效」的组件块——字节
// 已全部到齐，进度条口径上算完成）。
func (a *App) transferSegDone(id string) {
	a.transferMu.Lock()
	defer a.transferMu.Unlock()
	s := a.transfer
	if s == nil {
		return
	}
	if seg, ok := s.segByID[id]; ok {
		seg.State = "done"
		seg.Err = ""
		if s.active == seg {
			s.active = nil
		}
		a.transferEmitLocked(false)
	}
}

// transferSegError 某段失败（可读原因进段错误位；会话整体由 transferFail /
// 收口判定为 error）。
func (a *App) transferSegError(id, reason string) {
	a.transferMu.Lock()
	defer a.transferMu.Unlock()
	s := a.transfer
	if s == nil {
		return
	}
	if seg, ok := s.segByID[id]; ok {
		seg.State = "error"
		seg.Err = reason
		if s.active == seg {
			s.active = nil
		}
		a.transferEmitLocked(false)
	}
}

// transferTick 字节进度：当前活跃段又收到了 received 字节（累计值）。
// total 是响应头给的总长（Content-Length）：段计划里没登到总长时用它补上。
// 节流：~400ms 一条进度事件，读循环里 32KB 一跳也不会刷屏。
func (a *App) transferTick(received, total int64) {
	a.transferMu.Lock()
	defer a.transferMu.Unlock()
	s := a.transfer
	if s == nil || s.Stage != "active" {
		return
	}
	seg := s.active
	if seg == nil {
		return
	}
	seg.Received = received
	if seg.Size <= 0 && total > 0 {
		seg.Size = total
	}
	s.Received = 0
	for i := range s.Segs {
		s.Received += s.Segs[i].Received
	}
	if s.Total <= 0 {
		s.Total = 0
		for i := range s.Segs {
			s.Total += s.Segs[i].Size
		}
	}
	now := time.Now()
	if dt := now.Sub(s.lastAt).Seconds(); dt > 0.2 {
		inst := float64(s.Received-s.lastRecv) / dt
		if inst >= 0 {
			if s.emaSpeed == 0 {
				s.emaSpeed = inst
			} else {
				s.emaSpeed = s.emaSpeed*0.4 + inst*0.6
			}
		}
		s.Speed = int64(s.emaSpeed)
		s.lastAt, s.lastRecv = now, s.Received
	}
	a.transferEmitLocked(false)
}

// transferEnd 会话成功收口（text 给完成说明，前端短暂展示后自动收起）。
// id 是会话标识：不匹配当前会话（已被别的传输顶替）就不动——绝不误收别人的。
func (a *App) transferEnd(id, text string) { a.transferFinish(id, "done", text) }

// transferFail 会话失败收口（text 给可读原因）。
func (a *App) transferFail(id, text string) { a.transferFinish(id, "error", text) }

// transferFinish 终态收口：任何仍 pending/active 的段按 skip 兜底（预演口径
// 与实际执行的偏差，绝不会让进度条挂着不走的段），广播终态并清掉会话。
// 终态事件带全量分段（含 skip 段），所以广播必须在清掉会话之前完成。
func (a *App) transferFinish(id, stage, text string) {
	a.transferMu.Lock()
	s := a.transfer
	if s == nil || s.ID != id {
		a.transferMu.Unlock()
		return
	}
	for i := range s.Segs {
		switch s.Segs[i].State {
		case "pending", "active", "applying":
			s.Segs[i].State = "skip"
		}
	}
	s.Stage = stage
	s.Text = text
	s.active = nil
	a.broadcast(Event{Type: "transfer", Data: transferPayload(s)})
	a.transfer = nil
	a.transferMu.Unlock()
}

// transferActiveID 指定会话是否还在进行（调用方的 defer 收口判定用）。
func (a *App) transferActiveID(id string) bool {
	a.transferMu.Lock()
	defer a.transferMu.Unlock()
	return a.transfer != nil && a.transfer.ID == id
}

// transferEmitLocked 广播一条 transfer 事件（调用方持锁；400ms 节流，force
// 绕过节流用于会话开始与终态）。broadcast 内部是非阻塞投递（订阅者跟不上
// 丢帧），持锁调用没有死锁或长阻塞风险。
func (a *App) transferEmitLocked(force bool) {
	s := a.transfer
	if s == nil {
		return
	}
	if !force && time.Since(s.lastEmit) < 400*time.Millisecond {
		return
	}
	s.lastEmit = time.Now()
	a.broadcast(Event{Type: "transfer", Data: transferPayload(s)})
}

// transferPayload 会话 → 事件载荷（深拷贝，广播与快照共用同一形状）。
func transferPayload(s *transferSession) map[string]any {
	d := map[string]any{
		"id":       s.ID,
		"dir":      s.Dir,
		"name":     s.Name,
		"stage":    s.Stage,
		"received": s.Received,
		"total":    s.Total,
		"speed":    s.Speed,
	}
	if s.Text != "" {
		d["text"] = s.Text
	}
	if len(s.Segs) > 0 {
		segs := make([]map[string]any, 0, len(s.Segs))
		for i := range s.Segs {
			m := map[string]any{
				"id": s.Segs[i].ID, "name": s.Segs[i].Name,
				"size": s.Segs[i].Size, "received": s.Segs[i].Received,
				"state": s.Segs[i].State,
			}
			if s.Segs[i].Err != "" {
				m["err"] = s.Segs[i].Err
			}
			segs = append(segs, m)
		}
		d["segs"] = segs
	}
	return d
}

// transferSnapshot /api/status 的 transfer 快照（SSE 无回放，页面刚打开时
// 前端从这里恢复进行中的进度条）。无会话返回 nil。
func (a *App) transferSnapshot() map[string]any {
	a.transferMu.Lock()
	defer a.transferMu.Unlock()
	if a.transfer == nil {
		return nil
	}
	return transferPayload(a.transfer)
}
