//go:build darwin

package main

// mac 系统权限引导的后端（D1/P0-2，mac-notes/ai-ux-issues.md 的复盘结论）：
// AI 自主干活的产品形态与 macOS「按目录逐个弹窗」的隐私模型正面冲突——
// 夜间/无人值守时任何首次 TCC 触达都会把任务链无声卡死。解法不是绕权限，
// 而是把授权时机集中到「人在场」的一刻（2026-12-13 开发者口径，两轮纠正
// 后的定稿）：
//   - 引导一律发生在启动之后（安装/打包脚本零权限动作）：每次启动检测
//     （/api/status 的 sysperms 现查），全部所需权限已授权 → 前端一个字
//     都不显示；有缺失 → 对话区顶部一张非阻塞引导卡，只列缺项；
//   - 「立即申请」才主动触发系统弹窗（用户点了按钮才弹，绝不启动时的
//     无声连环弹窗）；「一键申请」按文件夹→屏幕录制顺序触发，目录间留
//     1 秒间隔避免弹窗堆叠；
//   - macOS 无法程序代授 TCC 权限（只能用户点「允许」）、辅助功能连弹窗
//     都程序触发不了（只能引导去设置页勾选）——这两条事实写进界面文案，
//     免得用户以为是软件没做好；
//   - 用户点「跳过，以后再说」记下当时的缺失集合（.perm-guide-dismissed）：
//     同批缺失下次启动不再自动弹（设置页可手动重看）；缺失集合变了（新
//     缺了一项）会再提示一次——按集合比对，不按单项。
//
// 跨平台统一口径：这套「启动时检测 → 缺失才引导」的机制是通用流程（前端
// app-permguide.js 即流程本体），本文件只提供 mac 的数据与动作（sysperms
// 字段、TCC 探测、申请动作）；以后 Windows/安卓的权限引导走同一前端流程，
// 各平台在 *_darwin.go / *_windows.go 等差异文件里供给自己的 sysperms 数据，
// 通用代码（server.go 的注册、前端流程）不写平台特有逻辑。
//
// 状态实时性：授权状态全部现查不缓存（AXIsProcessTrusted /
// CGPreflightScreenCaptureAccess 纯查询；文件夹见下），用户在系统设置里
// 勾完回来，窗口重新获得焦点时前端刷新一次即见，无需重启。
//
// 文件夹（桌面/文稿/下载）的探测取舍——这是本文件最核心的设计判断：
// macOS 没有「零打扰查询文件夹授权」的 API：对「从未请求过」的目录做任何
// open 都会触发系统弹窗并阻塞在弹窗上（这正是 sysperm_darwin.go 刻意不
// 探测文件夹的原因）。而「已授权」的 open 毫秒返回、「已拒绝」的 open 毫秒
// 返回 EPERM——都不弹窗。因此探测策略是记忆驱动的：
//   - 记忆里确认过（授权/拒绝）的目录才真读一次（毫秒级、零弹窗，状态
//     实时：用户在设置里改开关立即反映；tccutil reset 后会阻塞→超时→报
//     「未确认」，同时弹窗已出现，引导卡会指路重新授权——reset 的正当结果）；
//   - 从未确认过的目录报 null（未确认），不读——确认动作留给「立即申请」
//     （用户点了才弹窗）。
// 记忆落 data/.perm-folders-state.json（换 dataDir＝全新引导，符合隔离语义）。
//
// 辅助功能/屏幕录制查询不了的状态（无壳构建 CGO_ENABLED=0、或老系统无
// 符号）按「未知」而非「未授权」上报——误报只会误导用户白跑一趟系统设置
//（与 macapp 桩的 fail-closed/fail-open 语义一致）。

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"jxassistant/macapp"
)

// permFolderKeys 引导覆盖的 TCC 目录域（桌面/文稿/下载各是一个授权项，
// 授权一次覆盖整棵子树）。顺序即「立即申请」的弹窗顺序。
var permFolderKeys = [3]string{"desktop", "documents", "downloads"}

// permFolderDirs 目录域 → 实际路径。启动后第一次用到时解析一次（home
// 探测失败时为空串——按「未知」处理，不硬造路径）。
var permFolderDirs = func() [3]string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return [3]string{}
	}
	return [3]string{filepath.Join(home, "Desktop"), filepath.Join(home, "Documents"), filepath.Join(home, "Downloads")}
}()

// 引导的持久标记（都在 dataDir 下；.json 的两个是状态账本）。
const (
	permFoldersFile     = ".perm-folders-state.json"   // 文件夹授权记忆：{desktop:"granted"|...}
	permDismissFile     = ".perm-guide-dismissed.json" // 用户「跳过」时的缺失集合
	permRequestTimeout  = 90 * time.Second             // 「立即申请」单目录等用户点弹窗的上限
	permProbeTimeout    = 1200 * time.Millisecond      // 状态探测的上限（已授权/已拒绝毫秒级；超过即按未确认）
)

var (
	permMu      sync.Mutex // 串行化记忆文件的读写与「申请」动作（防并发写坏账本）
	permDataDir string     // NewApp 时锚定（permGuideInit）；空＝未初始化（探测按未知）
)

// permGuideInit 锚定数据目录（server.go NewApp 在 isDarwinRuntime 分支里
// 调用；非 darwin 的桩见 sysperm_other.go）。引导一律发生在**启动之后**
//（前端拉 /api/status 现查、用户点「立即申请」才触发系统弹窗）——安装/
// 打包脚本不做任何权限动作（2026-12-13 开发者口径：统一启动时申请，安装
// 只负责安装和 open）。
func permGuideInit(dataDir string) {
	permMu.Lock()
	defer permMu.Unlock()
	permDataDir = dataDir
}

// permGuideDataPath 标记文件的落点（permGuideInit 之前/锚定失败时返回空）。
func permGuideDataPath(name string) string {
	if permDataDir == "" {
		return ""
	}
	return filepath.Join(permDataDir, name)
}

// permReadState 读一个 {键: 字符串} 的标记文件（不存在/损坏返回空 map——
// 引导语义里「没有记忆」就是未确认，损坏不视为错误）。
func permReadState(name string) map[string]string {
	p := permGuideDataPath(name)
	if p == "" {
		return nil
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var m map[string]string
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	return m
}

// permWriteState 原子写标记文件（writeFileAtomic，与项目其余落盘同款）。
func permWriteState(name string, m map[string]any) error {
	p := permGuideDataPath(name)
	if p == "" {
		return errors.New("权限引导数据目录未初始化")
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return writeFileAtomic(p, b)
}

// permErrClass 把 open 的错误归类到引导语义：EPERM/EACCES＝用户拒绝过
//（TCC denied 的返回形态），其他 IO 错误（目录不存在等）不是权限语义，
// 按 unknown 上报（未确认），不误导用户去系统设置白跑。
func permErrClass(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) && (errno == syscall.EPERM || errno == syscall.EACCES) {
		return "denied"
	}
	return "unknown"
}

// permProbeOpen 带超时的目录 open 探测（TCC 挂点即首次 open，见
// tccguard_darwin.go 的机制说明）。返回结果分类：
//   granted（open 成功——已授权或刚在弹窗上点了允许）/ denied（毫秒级
//   EPERM——拒绝过）/ unknown（非权限 IO 错）/ timeout（超时——多半弹窗
//   挂着没人点）。超时后 goroutine 仍阻塞在 syscall 上（Go 阻塞系统调用
//   不可中断，取舍同 tccguard：缓冲 channel 保它最终投递后退出，不泄漏）。
func permProbeOpen(dir string, timeout time.Duration) string {
	if dir == "" {
		return "unknown"
	}
	ch := make(chan string, 1)
	go func() {
		f, err := os.Open(dir)
		if err != nil {
			ch <- permErrClass(err)
			return
		}
		f.Close()
		ch <- "granted"
	}()
	select {
	case cls := <-ch:
		return cls
	case <-time.After(timeout):
		return "timeout"
	}
}

// folderPermStatus 文件夹授权的零打扰快照（/api/status 现查用）：
// map[目录域]→true/false/null（未确认）。只对记忆里确认过的目录真读一次
//（毫秒级、不弹窗，实时反映用户在设置里改的开关）；未确认过的目录不读——
// 读就会触发系统弹窗，确认动作必须留给用户点「立即申请」。三个目录并发
// 探测（探测上限 permProbeTimeout；正常全部毫秒级返回）。
func folderPermStatus() map[string]any {
	permMu.Lock()
	state := permReadState(permFoldersFile)
	permMu.Unlock()
	out := map[string]any{}
	type probe struct {
		idx  int
		cls  string
		done bool
	}
	ch := make(chan probe, len(permFolderKeys))
	pending := 0
	for i, k := range permFolderKeys {
		v, known := state[k]
		// 只有记忆明确是 granted/denied 的目录才敢真读（见文件头取舍）；
		// timeout/unknown/缺失都按「未确认」上报且不触发任何弹窗。
		if !known || (v != "granted" && v != "denied") {
			out[k] = nil
			continue
		}
		pending++
		go func(i int, key string) {
			ch <- probe{idx: i, cls: permProbeOpen(permFolderDirs[i], permProbeTimeout)}
		}(i, k)
	}
	for ; pending > 0; pending-- {
		p := <-ch
		switch p.cls {
		case "granted":
			out[permFolderKeys[p.idx]] = true
		case "denied":
			out[permFolderKeys[p.idx]] = false
		default: // timeout/unknown：当次读不出结论——按未确认展示，引导继续
			out[permFolderKeys[p.idx]] = nil
		}
	}
	return out
}

// requestFolderAccess 「立即申请」：主动读三个目录触发系统弹窗。逐个读
//（弹窗天然串行：上一个没处理完 open 不返回）、目录间留 1 秒间隔避免弹窗
// 堆叠，单个目录等用户点击的上限 permRequestTimeout。结果（granted/denied/
// timeout/unknown）写记忆：granted/denied 视为「已确认」（此后状态探测真读
// 反馈实时变化），timeout/unknown 保持未确认、下次可再申请。
func requestFolderAccess() map[string]string {
	results := map[string]string{}
	for i, k := range permFolderKeys {
		if i > 0 {
			time.Sleep(time.Second) // 弹窗间隔：给用户看清上一条的时间
		}
		results[k] = permProbeOpen(permFolderDirs[i], permRequestTimeout)
	}
	permMu.Lock()
	defer permMu.Unlock()
	// 记忆整表重写（而不是合并）：探测就是最新事实，旧值没有保留意义
	if err := permWriteState(permFoldersFile, map[string]any{
		"desktop": results["desktop"], "documents": results["documents"],
		"downloads": results["downloads"], "ts": time.Now().Unix(),
	}); err != nil {
		log.Printf("[权限引导] 写文件夹记忆失败: %v", err)
	}
	return results
}

// requestScreenCaptureAccess 「立即申请」屏幕录制：CGRequestScreenCaptureAccess
// 主动弹系统询问窗。该调用阻塞到用户处理完弹窗——防 HTTP 请求死等，goroutine
// 里发起、等 permRequestTimeout+30s 上限；超时按 pending 返回（弹窗仍在屏幕
// 上，用户处理后状态由 preflight 现查反映）。无壳构建/老系统无符号返回
// requested=false（前端按「此路不通」引导去系统设置）。
func requestScreenCaptureAccess() map[string]any {
	type r struct {
		granted, known bool
	}
	ch := make(chan r, 1)
	go func() {
		g, k := macapp.ScreenCaptureRequest()
		ch <- r{g, k}
	}()
	select {
	case v := <-ch:
		if !v.known {
			return map[string]any{"requested": false, "reason": "当前构建/系统发起不了屏幕录制申请（只能去系统设置勾选）"}
		}
		return map[string]any{"requested": true, "granted": v.granted}
	case <-time.After(permRequestTimeout + 30*time.Second):
		return map[string]any{"requested": true, "pending": true}
	}
}

// permGuideDismissedMissing 用户上次「跳过」时记下的缺失集合（空=没跳过
// 过；引导卡据此决定「同批缺失不再自动弹」）。
func permGuideDismissedMissing() []string {
	permMu.Lock()
	defer permMu.Unlock()
	p := permGuideDataPath(permDismissFile)
	if p == "" {
		return nil
	}
	var d struct {
		Missing []string `json:"missing"`
	}
	b, err := os.ReadFile(p)
	if err != nil || json.Unmarshal(b, &d) != nil {
		return nil
	}
	return d.Missing
}

// permGuideDismissSave 记下用户跳过时的缺失集合（前端传当前缺失项）。
func permGuideDismissSave(missing []string) error {
	return permWriteState(permDismissFile, map[string]any{"missing": missing, "ts": time.Now().Unix()})
}

// permGuideDismissReset 清除「跳过」记忆（设置页提供；清后缺失项恢复自动提示）。
func permGuideDismissReset() {
	if p := permGuideDataPath(permDismissFile); p != "" {
		_ = os.Remove(p)
	}
}

// handleSysPermRequest POST /api/sysperms/request {target}: 用户点「立即申请」
//（或安装后首启的自动触发）的主动申请入口。target=folders 逐目录读触发
// 弹窗；target=screencapture 弹系统询问窗。文件夹路在无 GUI 会话（launchd
// 后台/SSH）上弹窗无人可点——快速失败不白等（复用 tccguard 的形态判断）。
func (a *App) handleSysPermRequest(w http.ResponseWriter, r *http.Request) {
	var p struct {
		Target string `json:"target"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		writeErr(w, http.StatusBadRequest, "参数解析失败: "+err.Error())
		return
	}
	switch p.Target {
	case "folders":
		if !macapp.HasGUISession() {
			writeErr(w, http.StatusBadRequest, "当前进程不在 GUI 登录会话上（launchd 后台/SSH 拉起），系统的隐私授权弹窗无人可点——请改在有用户登录的会话里运行，或到 系统设置 → 隐私与安全性 → 文件与文件夹 手动授权")
			return
		}
		res := requestFolderAccess()
		writeJSON(w, http.StatusOK, map[string]any{"results": res})
	case "screencapture":
		writeJSON(w, http.StatusOK, requestScreenCaptureAccess())
	case "microphone":
		// 麦克风申请（AVCaptureDevice requestAccessForMediaType，系统弹窗
		// 可靠弹出——与屏幕录制不同，不受「程序唤不起弹窗」的限制）。阻塞
		// 到用户处理完弹窗，有界等待（超时按 pending 返回：弹窗还在屏上，
		// 用户处理后状态由 authorizationStatus 现查反映）。无壳构建发不了
		// 申请：requested=false 前端按「此路不通」引导去系统设置。
		if !macapp.RecSupported {
			writeJSON(w, http.StatusOK, map[string]any{"requested": false,
				"reason": "当前构建发起不了麦克风申请（只能去系统设置勾选）"})
			return
		}
		granted, answered := macapp.RecMicRequest(permRequestTimeout + 30*time.Second)
		if answered {
			writeJSON(w, http.StatusOK, map[string]any{"requested": true, "granted": granted})
		} else {
			writeJSON(w, http.StatusOK, map[string]any{"requested": true, "pending": true})
		}
	default:
		writeErr(w, http.StatusBadRequest, "target 只接受 folders / screencapture / microphone")
	}
}

// handleSysPermGuide POST /api/sysperms/guide：{action:"dismiss", missing:[...]}
// 记下「跳过」；{action:"reset"} 清除（设置页用）。
func (a *App) handleSysPermGuide(w http.ResponseWriter, r *http.Request) {
	var p struct {
		Action string   `json:"action"`
		Missing []string `json:"missing"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		writeErr(w, http.StatusBadRequest, "参数解析失败: "+err.Error())
		return
	}
	switch p.Action {
	case "dismiss":
		if err := permGuideDismissSave(p.Missing); err != nil {
			writeErr(w, http.StatusInternalServerError, "保存忽略状态失败: "+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	case "reset":
		permGuideDismissReset()
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		writeErr(w, http.StatusBadRequest, "action 只接受 dismiss / reset")
	}
}
