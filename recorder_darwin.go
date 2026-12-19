//go:build darwin

package main

// 演示记录器的 macOS 实现：业务逻辑照搬 recorder_windows.go（起停时机、
// 事件聚合、分段语义、stats 结构、材料落点、与 /api/demo-record/* 端点的
// 契约完全一致——Windows 文件按任务约束一行不动，本文件是 mac 侧的平行
// 实现，两边的共性纯逻辑在 recorder.go）。三个采集层都经 macapp（cgo ObjC
// 桥）：
//   全局键鼠：CGEventTap（ListenOnly、专用线程的 runloop）。回调（C 侧）只
//   组事件 → 无阻塞投递进 channel；修饰键的按下/抬起从 flagsChanged 的事件
//   flags 还原成「VK+Up」形态（与 Windows 低级钩子同构），worker 的修饰键
//   状态机逐行同款。自家面板/其他进程注入的事件在 C 侧按事件来源过滤
//   （对照 Windows 的 LLMHF_INJECTED）——AI 的点击不混进用户的演示。
//   截屏：ScreenCaptureKit 优先（会话内缓存主屏 filter）、dlsym
//   CGWindowListCreateImage 兜底；RGBA 交 Go 编 PNG，触发时机照 Windows
//   （点击/回车/Tab/窗口切换/起录首帧，逐字节去重，上限 400 张）。
//   录音：AVAudioEngine inputNode tap 采原生格式 float32 → 本文件降混 +
//   重采样到 16kHz/单声道/16bit（一次采集两用：全量落 audio.wav + 喂 VAD
//   停顿分段，VAD/分段/SRT/随录随转全走 recorder.go 与 Windows 的既有链路，
//   不另写识别）。无麦克风时降级为纯键鼠+截图（与 Windows 同语义）。
//   停录不等识别：停录只停 tap/采集并写 audio.wav，在途段由识别 worker
//   后台转完再重建 INDEX.md（recorderCollectASR，照 Windows）。
//   权限三查（辅助功能/屏幕录制/麦克风，起录前现查纯查询、麦克风未确认时
//   触发系统弹窗）：任一缺失返回可读错误指路系统设置，不崩不静默；
//   mac 特有盲区 Secure Input（键盘事件不进 tap）由 worker 周期探测、
//   记 note 事件如实说明。
//   无壳构建（CGO_ENABLED=0）：macapp 桩报不可用，recorderSupported=false
//   （端点/状态/环境公告提前拦下，与 AxTrusted fail-closed 同语义）。

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"log"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"jxassistant/macapp"
)

// ---------- 全局唯一记录会话（照 recorder_windows.go 的形态） ----------

// demoRec 一次演示记录的全部运行态。tap 回调只碰 evCh（无阻塞投递）；
// 其余字段要么创建后只读（dir/start），要么只归 worker 或 stop 串行访问。
type demoRec struct {
	dir    string
	start  time.Time
	events *os.File
	evCh   chan recEvent
	doneCh chan struct{} // worker 退出

	evCount    atomic.Int64
	shots      atomic.Int64
	lastMS     atomic.Int64

	audioOK bool
	audio   *recAudioSession // 录音+VAD+随录随转会话（audioOK=true 时非 nil）

	lastHash      []byte // 上一张截图内容哈希（worker 专属）
	shotErrLogged bool   // 截图失败只记一次日志（worker 专属）
	secureNoted   bool   // Secure Input 备注只记一次（worker 专属）
}

var (
	recMu      sync.Mutex // 串行化 start/stop
	activeRecP atomic.Pointer[demoRec]
)

func recorderSupported() bool { return macapp.RecSupported }

func loadActiveRec() *demoRec { return activeRecP.Load() }

// pushEvent tap 投递链末端投事件：channel 满时直接丢弃（tap 回调绝不能阻塞，
// 与 Windows 低级钩子同款取舍）。
func pushEvent(ev recEvent) {
	if r := loadActiveRec(); r != nil {
		select {
		case r.evCh <- ev:
		default:
		}
	}
}

// recTapSink CGEventTap → recEvent 的换装（在 tap 线程上被调，只做查表与
// 投递）。VK/Up 内部字段语义与 Windows 相同：VK=HIToolbox keycode。
func recTapSink(ev macapp.RecTapEvent) {
	r := loadActiveRec()
	if r == nil {
		return
	}
	t := int(time.Since(r.start).Milliseconds())
	switch ev.Kind {
	case 0, 1: // keyDown / keyUp（flagsChanged 已在 C 侧还原成这两种）
		pushEvent(recEvent{T: t, VK: uint32(ev.A), Up: ev.Kind == 1})
	case 2: // mouseDown（mouseUp/mouseMoved 照 Windows 语义在 C 侧直接丢）
		pushEvent(recEvent{T: t, Type: "click", Button: macMouseButtonName(ev.A), X: ev.X, Y: ev.Y})
	case 4: // scrollWheel（C 侧已滤惯性滚动；本侧再并同向连击）
		if ev.A != 0 {
			pushEvent(recEvent{T: t, Type: "wheel", Delta: ev.A})
		}
	}
}

// macMouseButtonName CGButtonNumber → 事件日志的按键名（0左 1右 2中 3/4侧）。
func macMouseButtonName(b int) string {
	switch b {
	case 0:
		return "左"
	case 1:
		return "右"
	case 2:
		return "中"
	default:
		return "侧"
	}
}

// ---------- 权限三查（起录前；文案直接给用户看） ----------

const recPermPathHead = "去 系统设置 → 隐私与安全性 → "

// recPermMissing 起录前的权限缺失清单（纯查询零弹窗；麦克风走单独的申请
// 流程，不在这里）。返回可读的缺失项文案（已含指路）。
func recPermMissing() []string {
	var missing []string
	if !macapp.AxTrusted() {
		missing = append(missing, "「辅助功能」（全局监听键鼠操作）未授权——"+recPermPathHead+"辅助功能，把「坚祥数字助理」的开关打开后回来重试")
	}
	if granted, known := macapp.ScreenCapturePreflight(); known && !granted {
		missing = append(missing, "「屏幕录制」（按操作自动截屏）未授权——"+recPermPathHead+"屏幕录制，把「坚祥数字助理」的开关打开后回来重试")
	}
	return missing
}

// recMicReady 麦克风授权：已授权直接过；未确认（从未问过）触发系统弹窗并
// 等用户答复（上限 90 秒——用户点的起录正是「人在场」的弹窗时机）；已拒绝
// 给指路。返回 nil=可以录，否则可读错误。
func recMicReady() error {
	switch macapp.RecMicStatus() {
	case 3: // 已授权
		return nil
	case 0: // 未确认：触发系统弹窗（首次起录时弹，此后系统记住）
		if granted, answered := macapp.RecMicRequest(90 * time.Second); answered && granted {
			return nil
		} else if answered {
			return fmt.Errorf("你在麦克风授权弹窗上点了「不允许」——%s麦克风，把「坚祥数字助理」的开关打开后回来重试", recPermPathHead)
		}
		return fmt.Errorf("麦克风授权弹窗 90 秒内没有处理——再点一次「开始录制」，在弹窗上点「允许」即可")
	case 1, 2: // 受限 / 已拒绝
		return fmt.Errorf("「麦克风」（录制讲解音频）未授权——%s麦克风，把「坚祥数字助理」的开关打开后回来重试", recPermPathHead)
	}
	return nil
}

// recorderPermHint 空闲状态文案用：当前缺失的权限一句话（不在录时给出，
// 让用户起录前就知道要补什么；都在录则返回空）。
func recorderPermHint() string {
	missing := recPermMissing()
	if st := macapp.RecMicStatus(); st != 3 {
		// 麦克风只在「已拒绝/受限」时报缺（未确认会在起录时弹窗解决，不吓用户）
		if st == 1 || st == 2 {
			missing = append(missing, "「麦克风」（录制讲解音频）未授权——"+recPermPathHead+"麦克风，把「坚祥数字助理」的开关打开")
		}
	}
	return strings.Join(missing, "；")
}

// ---------- 启停 ----------

func recorderStart(dir string) error {
	recMu.Lock()
	defer recMu.Unlock()
	if !macapp.RecSupported {
		return fmt.Errorf("本构建不支持演示记录器（无壳构建 CGO_ENABLED=0 没有键鼠监听与录音实现）；请让用户直接口述操作步骤")
	}
	if loadActiveRec() != nil {
		return fmt.Errorf("已有在录的演示记录（%s），先点停止按钮收录后再开新的", filepath.ToSlash(loadActiveRec().dir))
	}
	// 权限三查：辅助功能/屏幕录制先行（都纯查询）；缺任一立即给可读错误，
	// 不触发麦克风弹窗（避免“弹了窗又起录失败”的糊涂体验）。
	if missing := recPermMissing(); len(missing) > 0 {
		return fmt.Errorf("演示记录器启动失败，还缺以下权限：%s", strings.Join(missing, "；"))
	}
	if err := recMicReady(); err != nil {
		return fmt.Errorf("演示记录器启动失败：%s", err)
	}
	f, err := os.Create(filepath.Join(dir, recorderEventsFn))
	if err != nil {
		return fmt.Errorf("创建事件日志失败: %w", err)
	}
	r := &demoRec{
		dir: dir, events: f,
		evCh:   make(chan recEvent, 512),
		doneCh: make(chan struct{}),
	}
	// start 先置位：事件/音频/VAD/cue 时间轴全以它为原点（与 Windows 同序）。
	r.start = time.Now()
	macapp.RecShotReset() // SCK 主屏 filter 每会话重锁（换/插显示器后跟上）
	if err := macapp.RecTapStart(recTapSink); err != nil {
		f.Close()
		return fmt.Errorf("演示记录器启动失败: %w", err)
	}
	if recAudioStart(r) {
		r.audioOK = true
	}
	activeRecP.Store(r)
	go r.work()
	return nil
}

func recorderStop() (*recorderStats, error) {
	recMu.Lock()
	defer recMu.Unlock()
	if !macapp.RecSupported {
		return nil, fmt.Errorf("当前没有在录的演示记录（且本构建不支持演示记录器）")
	}
	r := loadActiveRec()
	if r == nil {
		return nil, fmt.Errorf("当前没有在录的演示记录")
	}
	activeRecP.Store(nil) // 先摘牌：tap 回调立即停止投递新事件
	macapp.RecTapStop()   // 摘 tap、收线程（毫秒级；上限 3 秒兜底）
	audioOK := false
	if r.audio != nil {
		audioOK = recAudioFinish(r) // 停采→尾段定稿→写 audio.wav（不等识别）
	}
	close(r.evCh)
	select {
	case <-r.doneCh:
	case <-time.After(5 * time.Second):
	}
	stats := &recorderStats{
		Dir: r.dir, MS: int(r.lastMS.Load()), Events: int(r.evCount.Load()),
		Shots: int(r.shots.Load()), AudioOK: audioOK,
	}
	if s := r.audio; s != nil {
		recorderCollectASR(stats, s)
	}
	return stats, nil
}

// recorderCollectASR 与 recorder_windows.go 的同名逻辑一致（Windows 文件按
// 任务约束不动，mac 平行实现；停录不等识别的后台收尾都靠它）：记下停录
// 那一刻的识别进度，还有段没转完就起后台 goroutine 等 worker 退出后经
// recorderASRDone 重建 INDEX.md 并广播。
func recorderCollectASR(stats *recorderStats, s *recAudioSession) {
	stats.Cues = s.cueCount()
	stats.asrDone = s.asrDone
	stats.ASRPending = s.pending.Load() > 0
	if !stats.ASRPending {
		return
	}
	go func() {
		<-s.asrDone
		if recorderASRDone != nil {
			recorderASRDone(stats, s.cueCount())
			return
		}
		_ = buildRecorderIndex(stats)
	}()
}

func recorderStatusText() string {
	if !macapp.RecSupported {
		return "当前构建不支持演示记录器（无壳构建没有键鼠监听与录音实现）。"
	}
	r := loadActiveRec()
	if r == nil {
		if hint := recorderPermHint(); hint != "" {
			return "当前没有在录的演示记录；缺权限暂时无法录制：" + hint
		}
		return "当前没有在录的演示记录。"
	}
	return fmt.Sprintf("记录中：%s（已 %s；事件 %d 条，截图 %d 张，音频%s）",
		filepath.ToSlash(r.dir), time.Since(r.start).Round(time.Second),
		r.evCount.Load(), r.shots.Load(), map[bool]string{true: "在录", false: "未开启"}[r.audioOK])
}

// recorderActiveInfo 结构化状态（/api/demo-record/status 用）：是否在录 + 材料目录。
func recorderActiveInfo() (bool, string) {
	if r := loadActiveRec(); r != nil {
		return true, filepath.ToSlash(r.dir)
	}
	return false, ""
}

// ---------- 键表：keycode → 字符/键名（HIToolbox 虚拟键码） ----------

// macANSILetter 字母键的 keycode → 小写字符（Shift/Caps 决定大小写）。
var macANSILetter = map[uint32]rune{
	0x00: 'a', 0x0B: 'b', 0x08: 'c', 0x02: 'd', 0x0E: 'e', 0x03: 'f', 0x05: 'g',
	0x04: 'h', 0x22: 'i', 0x26: 'j', 0x28: 'k', 0x25: 'l', 0x2E: 'm', 0x2D: 'n',
	0x1F: 'o', 0x23: 'p', 0x0C: 'q', 0x0F: 'r', 0x01: 's', 0x11: 't', 0x20: 'u',
	0x09: 'v', 0x0D: 'w', 0x07: 'x', 0x10: 'y', 0x06: 'z',
}

// macANSIChar 非字母键的不按 Shift 字符（数字/标点；空格走这里）。
var macANSIChar = map[uint32]string{
	0x31: " ", 0x1D: "0", 0x12: "1", 0x13: "2", 0x14: "3", 0x15: "4", 0x17: "5",
	0x16: "6", 0x1A: "7", 0x1C: "8", 0x19: "9", 0x18: "=", 0x1B: "-", 0x2A: "\\",
	0x21: "[", 0x1E: "]", 0x29: ";", 0x27: "'", 0x2B: ",", 0x2F: ".", 0x2C: "/", 0x32: "`",
	// 小键盘
	0x52: "0", 0x53: "1", 0x54: "2", 0x55: "3", 0x56: "4", 0x57: "5",
	0x58: "6", 0x59: "7", 0x5B: "8", 0x5C: "9", 0x41: ".", 0x43: "*", 0x45: "+",
	0x4B: "/", 0x4E: "-", 0x51: "=",
}

// macANSIShift 非字母键按 Shift 的上档字符（数字排上档 + 标点上档）。
var macANSIShift = map[uint32]string{
	0x1D: ")", 0x12: "!", 0x13: "@", 0x14: "#", 0x15: "$", 0x17: "%",
	0x16: "^", 0x1A: "&", 0x1C: "*", 0x19: "(", 0x18: "+", 0x1B: "_", 0x2A: "|",
	0x21: "{", 0x1E: "}", 0x29: ":", 0x27: "\"", 0x2B: "<", 0x2F: ">", 0x2C: "?", 0x32: "~",
}

// macKeyName 特殊键的可读名（打印字符不在此表，走打字聚合；修饰键由状态机
// 单独处理，不在表里）。keycode 来自 HIToolbox/Events.h。
var macKeyName = map[uint32]string{
	0x24: "Enter", 0x30: "Tab", 0x33: "Backspace", 0x35: "Esc", 0x75: "Delete",
	0x73: "Home", 0x77: "End", 0x74: "PageUp", 0x79: "PageDown",
	0x7B: "Left", 0x7C: "Right", 0x7D: "Down", 0x7E: "Up",
	0x7A: "F1", 0x78: "F2", 0x63: "F3", 0x76: "F4", 0x60: "F5", 0x61: "F6",
	0x62: "F7", 0x64: "F8", 0x65: "F9", 0x6D: "F10", 0x67: "F11", 0x6F: "F12",
	0x69: "F13", 0x6B: "F14", 0x71: "F15", 0x6A: "F16", 0x40: "F17",
	0x4F: "F18", 0x50: "F19", 0x5A: "F20",
	0x72: "Help", 0x6E: "Menu", 0x5F: "KeypadComma", 0x47: "NumLock",
	0x4C: "KeypadEnter",
}

// macKeyChar 按键 → 可打印字符（含 Shift 上档与 CapsLock）。优先按「当前
// 键盘布局」翻译（UCKeyTranslate，经 macapp——非美式布局/中文拼音布局都
// 跟随系统），无布局数据或无字符再走 ANSI 兜底表。mac 的 macKeyChar 与
// Windows keyChar 同职责：可打印 → 打字聚合。
func macKeyChar(kc uint32, shift, caps bool) (string, bool) {
	if s := macapp.RecKeyChar(kc, shift, caps); s != "" {
		return s, true
	}
	if c, ok := macANSIChar[kc]; ok {
		if shift {
			if s, ok2 := macANSIShift[kc]; ok2 {
				return s, true
			}
		}
		return c, true
	}
	if c, ok := macANSILetter[kc]; ok {
		// Shift 与 CapsLock 恰好其一 → 大写（同物理键盘语义）
		if shift != caps {
			return string(c - 32), true
		}
		return string(c), true
	}
	return "", false
}

// macKeyDisplayName 具名按键的展示名（Windows keyDisplayName 的 mac 对位）。
func macKeyDisplayName(kc uint32, shift bool) string {
	if name, ok := macKeyName[kc]; ok {
		return name
	}
	if c, printable := macKeyChar(kc, shift, false); printable {
		return c
	}
	return fmt.Sprintf("Key(0x%02X)", kc)
}

// ---------- worker：慢活全在这（写盘 / 截图 / 打字聚合 / 窗口轮询） ----------

// recComboUpper 组合键里的单字母统一大写（Ctrl+S 而非 Ctrl+s；与 Windows
// 同款——多字符键名如 F5、Tab 不动）。recorder.go 无此函数（Windows 的在
// recorder_windows.go，本文件平行实现）。
func recComboUpper(s string) string {
	if len(s) == 1 && s[0] >= 'a' && s[0] <= 'z' {
		return string(s[0] - 32)
	}
	return s
}

func (r *demoRec) append(ev recEvent) {
	if ev.T > int(r.lastMS.Load()) {
		r.lastMS.Store(int64(ev.T))
	}
	if ev.Shot == "" {
		ev.VK, ev.Up = 0, false // 内部字段不落盘
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return
	}
	if _, err := r.events.Write(append(line, '\n')); err == nil {
		r.evCount.Add(1)
	}
}

// shoot 截屏存盘：与 Windows 同款（与上一张逐字节相同则跳过、到上限停截
// 不拦事件）；RGBA → Go PNG 编码，文件名/落点一致。
func (r *demoRec) shoot(t int) {
	if int(r.shots.Load()) >= recorderMaxShots {
		return
	}
	pix, w, h, err := macapp.RecShootScreen()
	if err != nil || w <= 0 || h <= 0 {
		if !r.shotErrLogged {
			r.shotErrLogged = true
			log.Printf("演示记录截图失败（后续失败静默跳过）：%v", err)
		}
		return
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	copy(img.Pix, pix)
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return
	}
	raw := buf.Bytes()
	sum := sha256.Sum256(raw)
	if r.lastHash != nil && bytes.Equal(sum[:], r.lastHash) {
		return
	}
	r.lastHash = sum[:]
	name := fmt.Sprintf("%03d.png", r.shots.Add(1))
	if err := os.WriteFile(filepath.Join(r.dir, name), raw, 0644); err != nil {
		return
	}
	r.append(recEvent{T: t, Type: "shot", Shot: name})
}

func (r *demoRec) work() {
	defer func() {
		_ = r.events.Close()
		close(r.doneCh)
	}()

	// 修饰键状态机（与 Windows 同构）：mac 的修饰键按下/抬起是 flagsChanged
	// 事件、已在 C 侧还原成「VK+Up」，keycode 认左右（0x38/0x3C Shift、
	// 0x3B/0x3E Ctrl、0x3A/0x3D Option、0x36/0x37 Cmd）；CapsLock 状态位直接
	// 取自事件 flags（Up=0 即 caps 亮——状态制，不怕漏事件错位）。
	shift, ctrl, opt, cmd, caps := false, false, false, false, false
	var typing strings.Builder
	typingT := 0
	lastKeyAt := time.Time{}
	lastWin := ""
	// key 事件自动重复合并：按住不放 mac 同样每 ~30ms 重发 keyDown，同名
	// 组合 400ms 内只记一条（照 Windows 的窗口滚动语义）。
	lastKeyName, lastKeyT := "", -1<<30
	appendKey := func(ev recEvent) {
		if ev.Key == lastKeyName && ev.T-lastKeyT < 400 {
			lastKeyT = ev.T
			return
		}
		lastKeyName, lastKeyT = ev.Key, ev.T
		r.append(ev)
	}

	flushTyping := func() {
		if typing.Len() > 0 {
			r.append(recEvent{T: typingT, Type: "text", Text: typing.String()})
			typing.Reset()
		}
	}

	// 滚轮合并（mac 专属）：触控板两指滚动会成串发小 delta 事件（一记一条
	// 会把 events.jsonl 刷成滚轮墙），同向 400ms 内合并成一条、delta 累加；
	// Windows 没有惯性/触控板滚动，逐条记录即所见即所得，无此需求。
	var wheelPend *recEvent
	flushWheel := func() {
		if wheelPend != nil {
			r.append(*wheelPend)
			wheelPend = nil
		}
	}

	// 起始窗口 + 首帧截图：给「演示前长什么样」留个底（照 Windows）
	if w := macapp.RecFrontTitle(); w != "" {
		lastWin = w
		r.append(recEvent{T: 0, Type: "window", Title: w})
	}
	r.shoot(0)

	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case ev, ok := <-r.evCh:
			if !ok {
				flushTyping()
				flushWheel()
				return
			}
			switch {
			case ev.Type == "click":
				flushTyping()
				flushWheel()
				r.append(ev)
				r.shoot(ev.T)
			case ev.Type == "wheel":
				flushTyping()
				if wheelPend != nil && (wheelPend.Delta > 0) == (ev.Delta > 0) && ev.T-wheelPend.T < 400 {
					wheelPend.Delta += ev.Delta
				} else {
					flushWheel()
					c := ev
					wheelPend = &c
				}
			case ev.VK != 0: // 键盘原始事件 → 修饰键状态 / 打字聚合 / 具名按键
				vk := ev.VK
				switch vk {
				case 0x38, 0x3C: // Shift（左/右）
					shift = !ev.Up
				case 0x3B, 0x3E: // Ctrl（左/右）
					ctrl = !ev.Up
				case 0x3A, 0x3D: // Option/Alt（左/右）
					opt = !ev.Up
				case 0x36, 0x37: // Cmd（右/左）
					cmd = !ev.Up
				case 0x39: // CapsLock：状态来自事件 flags（Up=false=亮）
					caps = !ev.Up
				default:
					if ev.Up {
						continue
					}
					lastKeyAt = time.Now()
					if ctrl || opt || cmd {
						// 组合键：具名整键记录（如 Cmd+S、Ctrl+Option+P）
						if name := macKeyDisplayName(vk, shift); name != "" {
							flushTyping()
							m := ""
							if ctrl {
								m += "Ctrl+"
							}
							if opt {
								m += "Option+"
							}
							if shift {
								m += "Shift+"
							}
							if cmd {
								m += "Cmd+"
							}
							appendKey(recEvent{T: ev.T, Type: "key", Key: recComboUpper(m + name)})
						}
						continue
					}
					if c, printable := macKeyChar(vk, shift, caps); printable {
						if typing.Len() == 0 {
							typingT = ev.T
						}
						typing.WriteString(c)
						continue
					}
					if name := macKeyDisplayName(vk, shift); name != "" {
						flushTyping()
						// Shift+非打印键是常用操作（Shift+Tab 换栏、Shift+Enter 换行）：
						// 带 Shift 前缀记（照 Windows）；Shift+可打印键＝大写字符，
						// 走打字聚合不算组合。
						k := name
						if shift {
							k = "Shift+" + name
						}
						appendKey(recEvent{T: ev.T, Type: "key", Key: k})
						if vk == 0x24 || vk == 0x30 { // Enter / Tab：常意味着提交或换栏，补一张截图
							r.shoot(ev.T)
						}
					}
				}
			default:
				r.append(ev)
			}
		case <-ticker.C:
			// 打字停顿 >1.2s：聚合落盘（不打断长输入的中途状态，照 Windows）
			if typing.Len() > 0 && time.Since(lastKeyAt) > 1200*time.Millisecond {
				flushTyping()
			}
			flushWheel() // 400ms 无后续滚轮 → 定稿（与 ticker 同拍，天然合并窗）
			// 前台窗口轮询：切换窗口本身就是关键事件（AX 前台应用+聚焦窗口
			// 标题；Windows 的 activeWindowTitle 对位）
			if w := macapp.RecFrontTitle(); w != "" && w != lastWin {
				lastWin = w
				t := int(time.Since(r.start).Milliseconds())
				flushTyping()
				r.append(recEvent{T: t, Type: "window", Title: w})
				r.shoot(t)
			}
			// Secure Input（mac 特有）：开启时键盘事件根本不进 tap（密码框/
			// 授权弹窗聚焦），材料会呈现「用户没敲键盘」的假象——记一条
			// note 事件如实说明（探测：IsSecureEventInputEnabled 经 dlsym）。
			if !r.secureNoted && macapp.RecSecureInput() {
				r.secureNoted = true
				r.append(recEvent{T: int(time.Since(r.start).Milliseconds()), Type: "note",
					Text: "Secure Input 开启中（密码等安全输入场景），键盘事件暂停捕获——这段输入不会出现在记录里"})
			}
		}
	}
}

// ---------- 录音（AVAudioEngine → 16k/单声道/16bit，VAD+随录随转共用） ----------
//
// 一次采集两用（与 Windows 的 waveIn 路线同构）：原生格式 float32 帧（渲
// 线程回调）→ 本文件降混+重采样到 16kHz/单声道/16bit PCM → 全量累积（停录
// 写 audio.wav）＋ 按 100ms 整帧喂 VAD 停顿分段（recVAD 在 recorder.go，与
// Windows/文件重放共用）。定稿段经 recorderASR（voiceasr.go → 语音组件本地
// 模型）识别成文字，逐段落 讲解.srt。时间轴与事件/截图同源（都取
// time.Since(r.start)）。渲线程回调与停录收尾用小锁串行（转换+VAD 是 µs 级，
// 渲线程上安全；停录先停引擎再锁，无循环等待）。

// recAudioSession 一次录制的音频会话：采集换装、VAD 状态、识别队列与字幕
// 段。字幕段（cues）由识别 worker 写、停录收尾读，cueMu 串行；pcm/frame/
// conv/vad 只在锁内访问（渲线程回调与收尾互斥）。
type recAudioSession struct {
	r     *demoRec
	pcm   bytes.Buffer // 全量 PCM（audio.wav 本体）
	frame []byte       // 3200 字节整帧化缓冲（VAD 帧长 100ms）
	conv  recResampler // 原生格式 → 16k/mono/s16
	vad   *recVAD

	mu sync.Mutex // 帧换装与 VAD 状态的串行（渲线程回调 ↔ 停录收尾）

	asrCh   chan recSegment
	asrDone chan struct{}
	pending  atomic.Int32 // 已入队 + 识别中的段数（SRT 落盘后才减）
	cueMu    sync.Mutex
	cues     []srtCue
}

// recAudioStart 开麦采集：设备打不开（无麦克风/驱动拒绝）返回 false——录音
// 失败不拦记录本身（照 Windows 的降级语义）。麦克风权限已在 recorderStart
// 三查里过关。
func recAudioStart(r *demoRec) bool {
	s := &recAudioSession{
		r: r, vad: newRecVAD(),
		asrCh:   make(chan recSegment, 16),
		asrDone: make(chan struct{}),
	}
	if err := macapp.RecAudioStart(s.onFrame); err != nil {
		log.Printf("演示记录音频采集未开启（降级为键鼠+截图）：%v", err)
		return false
	}
	r.audio = s
	go s.asrWorker()
	return true
}

// onFrame 渲线程回调（交织 float32 原生格式）：降混+重采样 → 3200 字节整帧
// 喂 VAD；定稿的段交识别队列。锁内完成（拷贝+换算 µs 级），绝不能慢。
func (s *recAudioSession) onFrame(inter []float32, channels int, rate float64) {
	out := s.conv.convert(inter, channels, rate)
	if len(out) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pcm.Write(out)
	s.frame = append(s.frame, out...)
	for len(s.frame) >= recFrameBytes {
		var f []byte
		f = append(f, s.frame[:recFrameBytes]...)
		if seg := s.vad.feed(f); seg != nil {
			s.enqueue(seg)
		}
		s.frame = append(s.frame[:0], s.frame[recFrameBytes:]...)
	}
}

// enqueue 把 VAD 定稿的一段交识别队列（噪声毛刺/无识别线的不交；与 Windows
// 同款：pending 在这里加、worker 落盘后减；队列满丢段保录制）。
func (s *recAudioSession) enqueue(seg *recSegment) {
	if seg.dropped || recorderASR == nil {
		return
	}
	s.pending.Add(1)
	select {
	case s.asrCh <- *seg:
	default:
		s.pending.Add(-1)
	}
}

// asrWorker 串行消费识别队列（与 Windows 同款）：文本到手即追加字幕段并
// 整文件重写 讲解.srt，然后才把 pending 减回去。停录后继续跑：把在途段
// 转完才退出（关 asrCh 即收尾信号），退出后 asrDone 关闭——
// recorderCollectASR 的后台收尾靠它衔接。
func (s *recAudioSession) asrWorker() {
	defer close(s.asrDone)
	for seg := range s.asrCh {
		text, err := recorderASR(seg.wav)
		if err != nil {
			log.Printf("演示记录语音识别失败（%d-%dms 段丢弃）：%v", seg.startMs, seg.endMs, err)
			s.pending.Add(-1)
			continue
		}
		if strings.TrimSpace(text) != "" {
			s.cueMu.Lock()
			s.cues = append(s.cues, srtCue{StartMs: seg.startMs, EndMs: seg.endMs, Text: strings.TrimSpace(text)})
			cues := append([]srtCue(nil), s.cues...)
			s.cueMu.Unlock()
			if err := writeSRTFile(filepath.Join(s.r.dir, recorderSrtFn), cues); err != nil {
				log.Printf("演示记录字幕落盘失败：%v", err)
			}
		}
		s.pending.Add(-1)
	}
}

// cueCount 已写出的字幕段数。
func (s *recAudioSession) cueCount() int {
	s.cueMu.Lock()
	defer s.cueMu.Unlock()
	return len(s.cues)
}

// recAudioFinish 停录收尾（**不等语音识别**，照 Windows）：停采集引擎 →
// 锁内取尾段（VAD finalize：不足 3s 静音的余段照转）→ 关识别队列（worker
// 把在途段转完自行退出）→ 立刻写 audio.wav。返回音频是否落盘。
func recAudioFinish(r *demoRec) bool {
	s := r.audio
	if s == nil {
		return false
	}
	macapp.RecAudioStop() // 停引擎、摘 tap（回调不再来；在途回调被锁挡住）
	s.mu.Lock()
	seg := s.vad.finalize() // 尾段兜底：余下语音没有 3s 静音也照转
	pcm := s.pcm.Bytes()
	s.mu.Unlock()
	s.enqueue(seg)
	close(s.asrCh)
	if len(pcm) == 0 {
		return false
	}
	return os.WriteFile(filepath.Join(r.dir, recorderAudioFn), recPcmToWav(pcm), 0644) == nil
}

// ---------- 重采样：原生格式 float32 → 16kHz/单声道/16bit ----------

// recResampler 流式降混+重采样器。降混＝声道平均；重采样＝整数比（48k→16k
// 箱式平均 3:1、32k→16k 2:1——主流麦克风的比率，箱式顺带压掉混叠能量）、
// 其余比率（44.1k 等）相位累加 + 线性插值（carry 保住跨回调的插值端点）。
// 质量取舍：语音 VAD（能量判据）与 16k 识别模型对这个级别的重采样不敏感，
// 不为此引 CoreAudio 的 AudioConverter（流式回调契约繁琐）——一次写对、
// 全平台可测。
type recResampler struct {
	srcRate float64
	pos     float64   // 小数比路径的相位（相对 carry 首样本；跨回调保持）
	carry   []float64 // 跨回调的样本尾（插值左端点 / 整数比的余数样本）
}

// convert 一段交织 float32（channels/rate 描述）→ 16k/mono/s16 LE 字节。
// 采样率变化（设备切换）时重置相位。
func (rs *recResampler) convert(inter []float32, channels int, rate float64) []byte {
	if channels <= 0 || rate <= 0 || len(inter) == 0 || len(inter)%channels != 0 {
		return nil
	}
	if rs.srcRate != rate {
		rs.srcRate, rs.carry, rs.pos = rate, nil, 0
	}
	// 降混到单声道
	n := len(inter) / channels
	mono := make([]float64, n)
	for i := 0; i < n; i++ {
		var acc float64
		for c := 0; c < channels; c++ {
			acc += float64(inter[i*channels+c])
		}
		mono[i] = acc / float64(channels)
	}
	rs.carry = append(rs.carry, mono...)
	ratio := rate / 16000.0
	var out []byte
	if r := math.Round(ratio); r >= 2 && r-ratio < 1e-9 && ratio-r < 1e-9 {
		// 整数比（2/3/…）：整组样本平均 → 1 输出（简单抗混叠）
		ri := int(r)
		for len(rs.carry) >= ri {
			var acc float64
			for i := 0; i < ri; i++ {
				acc += rs.carry[i]
			}
			out = append(out, recF2S16(acc/float64(ri))...)
			rs.carry = rs.carry[ri:]
		}
		return out
	}
	// 小数比：线性插值；相位（pos）与 carry 尾样本跨回调保持——收尾时把
	// carry 缩到最后 1 个样本，pos 同步重定基（不减掉这段就会每回调丢相位）
	for int(rs.pos)+1 < len(rs.carry) {
		i := int(rs.pos)
		frac := rs.pos - float64(i)
		v := rs.carry[i] + (rs.carry[i+1]-rs.carry[i])*frac
		out = append(out, recF2S16(v)...)
		rs.pos += ratio
	}
	rs.pos -= float64(len(rs.carry) - 1)
	rs.carry = append(rs.carry[:0], rs.carry[len(rs.carry)-1:]...)
	return out
}

// recF2S16 float64 → int16 LE 2 字节（钳到 ±1）。
func recF2S16(v float64) []byte {
	if v > 1 {
		v = 1
	} else if v < -1 {
		v = -1
	}
	s := int16(v * 32767)
	return []byte{byte(s), byte(s >> 8)}
}
