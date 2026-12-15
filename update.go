// 更新检查：定期拉取发布源（默认 Gitea releases/latest API），tag_name 比本
// 程序版本新就经事件流给所有客户端推「新版本可用」；最新版本信息同时进
// /api/status（客户端刚打开也能看到，弥补 SSE 无回放）。检查结果落
// data/update.json——升级过版本后只提醒一次，重启不复读。
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// UpdateState 最近一次检查到的发布信息（内存态，/api/status 直接引用）。
type UpdateState struct {
	Available   bool   `json:"available"`             // 最新版本比当前新
	Latest      string `json:"latest,omitempty"`      // 最新版本号（tag_name，去 v 前缀）
	Notes       string `json:"notes,omitempty"`       // 发布说明（body 截断）
	DownloadURL string `json:"downloadUrl,omitempty"` // 安装包直链（完整安装路：横幅「确认更新」与设置页按钮共用）
	PublishedAt string `json:"publishedAt,omitempty"`
	Current     string `json:"current"`             // 当前运行版本
	CheckedAt   string `json:"checkedAt,omitempty"` // 最近一次成功检查时间
	LastError   string `json:"lastError,omitempty"` // 最近一次检查/应用失败原因（发布源不可达等）
	// 分块静默更新（update_blocks.go）
	BlocksMode     bool              `json:"blocksMode,omitempty"`     // 发布源带分块清单（走静默分块路）
	PendingRestart bool              `json:"pendingRestart,omitempty"` // engine 已交换，重启后生效
	PendingVersion string            `json:"pendingVersion,omitempty"`
	Applied        map[string]string `json:"applied,omitempty"` // 已静默应用的组件块 id→版本
	// ComponentsPending 运行中占着目录、已下载暂存、等下次启动落地的组件块
	// （id→版本）。设置页只在有内容时安静显示一行，不当错误报。
	ComponentsPending map[string]string `json:"componentsPending,omitempty"`
}

var (
	updateMu       sync.Mutex
	updateState    = UpdateState{Current: appVersion}
	updateStop     chan struct{}
	updateNotified string // 已广播过的版本：同一版本只推一次
	updateCheckMu  sync.Mutex
)

func updateStatePath(a *App) string { return filepath.Join(a.Cfg.DataDir, "update.json") }

// versionCompare 版本号两套体系：新的「日期+V序号」（20261008V1，同日发多版用
// V2 V3）与旧的点分号（0.1.9）。日期体系恒新于旧体系（体系切换只升不降）；同为
// 日期体系先比 8 位日期再比 V 序号（V10 > V9）；同为旧体系按点分数字段比较
// （非数字段按 0 处理，长度不齐补零——"0.2" == "0.2.0"）。
func versionCompare(a, b string) int {
	ad, an, aok := parseDateVersion(a)
	bd, bn, bok := parseDateVersion(b)
	switch {
	case aok && bok:
		if ad != bd {
			if ad > bd {
				return 1
			}
			return -1
		}
		if an != bn {
			if an > bn {
				return 1
			}
			return -1
		}
		return 0
	case aok:
		return 1 // 新体系 > 旧体系
	case bok:
		return -1
	}
	nums := func(s string) [3]int {
		s = strings.TrimPrefix(strings.TrimSpace(s), "v")
		var out [3]int
		for i, p := range strings.Split(s, ".") {
			if i >= 3 {
				break
			}
			n, _ := strconv.Atoi(strings.TrimSpace(p))
			out[i] = n
		}
		return out
	}
	an2, bn2 := nums(a), nums(b)
	for i := 0; i < 3; i++ {
		if an2[i] > bn2[i] {
			return 1
		}
		if an2[i] < bn2[i] {
			return -1
		}
	}
	return 0
}

// parseDateVersion 解析「日期-序号」版本号（20261013-1 → 20261013, 1）；旧写法「日期+V序号」（20261008V10 → 20261008, 10）一并识别——存量已装版本报 V 格式，混比时仍走精确的日期+序号比较。
var dateVersionRe = regexp.MustCompile(`^(\d{8})(?:[Vv]|-)(\d+)$`)

func parseDateVersion(s string) (date, serial int64, ok bool) {
	m := dateVersionRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, 0, false
	}
	d, err1 := strconv.ParseInt(m[1], 10, 64)
	n, err2 := strconv.ParseInt(m[2], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return d, n, true
}

// versionNonNumericWarn 检测版本号会不会在点分比较路径下出现非数字段（如
// "1.3.17-hot" 的 "17-hot" 段）：versionCompare 对非数字段按 0 处理，
// "1.3.17-hot" 会被判成 1.3.0——发布方以为发了、客户端按「不比当前新」静默
// 跳过，双方都不知道（2026-12-13 实测事故）。日期体系（20261213-1 /
// 20261008V1）不受影响，返回空串。只用于跳过时的日志提示，不改变
// versionCompare 的既有判定（Windows 线上依赖它）。
func versionNonNumericWarn(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || dateVersionRe.MatchString(v) {
		return ""
	}
	for _, p := range strings.Split(strings.TrimPrefix(v, "v"), ".") {
		if p = strings.TrimSpace(p); p != "" {
			if _, err := strconv.Atoi(p); err != nil {
				return fmt.Sprintf("版本号含非数字后缀 %q（按 0 处理可能导致误判，建议用纯数字版本号：点分如 1.3.17，或日期-序号如 20261213-1）", p)
			}
		}
	}
	return ""
}

// dottedVersionZeros 点分体系下 versionCompare 的等效三段值（非数字段按 0，
// 与 nums 同口径），仅用于跳过日志里解释「为什么判成不比当前新」。
func dottedVersionZeros(v string) string {
	s := strings.TrimPrefix(strings.TrimSpace(v), "v")
	parts := strings.Split(s, ".")
	out := []string{"0", "0", "0"}
	for i := range out {
		if i < len(parts) {
			if n, err := strconv.Atoi(strings.TrimSpace(parts[i])); err == nil {
				out[i] = strconv.Itoa(n)
			}
		}
	}
	return strings.Join(out, ".")
}

// darwinUpdateChannel macOS 的更新目录与 Windows 桌面主通道分开（对齐手机端
// jx-link 独立发布的做法）：服务端下发的 /updates/latest 是 Windows 桌面通道
//（engine/组件分块），darwin 改读同一服务的 /updates/mac/latest——服务端
// 尚未发布 mac 版时该地址 404，checkUpdateOnce 对 404 按静默「无更新」处理，
// 先行指向零副作用、发版即生效。自配的第三方发布源（Gitea releases 等）不改写。
func darwinUpdateChannel(url string) string {
	if !isDarwinRuntime || url == "" || url == "off" {
		return url
	}
	const desk = "/updates/latest"
	if strings.HasSuffix(url, desk) {
		return strings.TrimSuffix(url, desk) + "/updates/mac/latest"
	}
	return url
}

// StartUpdateChecker 启动后台轮询：启动 30s 后首查（不拖慢启动），之后每小时一次
// （原来是 6h，用户要求「更新提示改每小时检查」：发版当天客户端一小时内就能看到横幅）。
//
// mac 最小包的自举就挂在这条常规路上（2026-12-13 用户定调：不另开下载通道，
// 检查更新 → blocks 下载 → 应用）：缺运行时时首查提前到 2s（一启动就开始补），
// 且首轮没补上的用 15s/60s/5m 的短退避加急补查（网络失败自动重试、发布滞后
// 也能尽快追上），之后交回每小时轮询。
func StartUpdateChecker(a *App) {
	url := a.updateCheckURL()
	if url == "" || url == "off" {
		return
	}
	if a.Cfg.UpdateURL == "" && url != "" {
		log.Printf("[更新] 未配置更新源，默认走总服务器 mac 通道：%s（最小包自举/热更都从这条来；配置 updateURL 可改指企业服务器）", url)
	}
	updateStop = make(chan struct{})
	go func() {
		first := 30 * time.Second
		if isDarwinRuntime && a.darwinRuntimeMissing() {
			first = 2 * time.Second
		}
		select {
		case <-time.After(first):
		case <-updateStop:
			return
		}
		a.checkUpdateOnce(url)
		// mac 自举加急：仍缺运行时（本轮失败或清单还没发 runtime 块）时短退避
		// 补查三轮，有限次不无限重试；都过了就靠每小时轮询兜底。
		if isDarwinRuntime {
			for _, d := range []time.Duration{15 * time.Second, 60 * time.Second, 5 * time.Minute} {
				if !a.darwinRuntimeMissing() {
					break
				}
				select {
				case <-time.After(d):
				case <-updateStop:
					return
				}
				a.checkUpdateOnce(url)
			}
		}
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				a.checkUpdateOnce(url)
			case <-updateStop:
				return
			}
		}
	}()
}

// updateCheckURL 本实例的更新检查地址：配置的 updateURL 优先（mac 平台自动换
// /updates/mac/latest 通道，见 darwinUpdateChannel）；mac 安装形态没配更新源
// 时（最小包首启的常态）回退总服务器 mac 通道（registryURL 推导）——自举的
// 数据源。"off" 显式关更新，优先级最高，绝不回退。只算地址不打日志（nudge
// 也会走这里，说明日志由 StartUpdateChecker 出一次）。
func (a *App) updateCheckURL() string {
	url := darwinUpdateChannel(a.Cfg.UpdateURL)
	if url == "" && isDarwinRuntime && darwinInstalledForm() && !a.Cfg.CompanyLinkOff {
		return darwinDefaultUpdateURL(a.Cfg.RegistryURL)
	}
	return url
}

// darwinInstalledForm 本进程是否「安装形态」：exe 旁没有 go.mod（真实 .app、
// 裸安装目录）且不在 go run/test 的临时构建目录里。开发目录跑的实例不自动
// 接入总服务器通道（免得把块拉进仓库数据区）。
func darwinInstalledForm() bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	dir := strings.ToLower(filepath.Dir(exe))
	if strings.Contains(dir, "go-build") || strings.Contains(dir, string(filepath.Separator)+"temp"+string(filepath.Separator)) {
		return false
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(exe), "go.mod")); err == nil {
		return false
	}
	return true
}

// darwinDefaultUpdateURL 从 registryURL（总服务器地址）推导 mac 更新通道
// /updates/mac/latest。后缀收敛与 marketManifestURL 同思路：用户/同步器写入
// 的 registryURL 可能带 /market/manifest.json、/updates/latest 这类后缀，剥掉
// 再拼目标路径；解析不了（没有 scheme/host）按没配处理。
func darwinDefaultUpdateURL(reg string) string {
	reg = strings.TrimSpace(reg)
	if reg == "" || reg == "off" {
		return ""
	}
	u, err := url.Parse(reg)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	path := strings.TrimRight(u.Path, "/")
	for _, suf := range []string{"/updates/mac/latest", "/updates/latest", "/updates", "/market/manifest.json", "/market", "/announce"} {
		if strings.HasSuffix(path, suf) {
			path = strings.TrimRight(strings.TrimSuffix(path, suf), "/")
			break // 只剥一层
		}
	}
	return u.Scheme + "://" + u.Host + path + "/updates/mac/latest"
}

// darwinRuntimeMissing mac 内置运行时是否缺席（可写主目录与只读基线都没有）：
// 自举的判定条件（最小包启动常态为 true；完整包基线在场为 false）。
func (a *App) darwinRuntimeMissing() bool {
	for _, p := range a.runtimeExeCandidates() {
		if fileExists(p) {
			return false
		}
	}
	return true
}

// darwinBootstrapNudge 技能调用发现「运行时还没有」时的自举点火：立即点一次
// 更新检查（60s 节流防抖；检查互斥与 applyBlocksPlan 的 in-flight 防重入都已
// 在既有机制里）。用户什么都不用做——检查拉起 blocks 下载，进度条上见。
var bootstrapNudgeAt int64 // unix 秒（atomic）

func (a *App) darwinBootstrapNudge() {
	if !isDarwinRuntime || !a.darwinRuntimeMissing() {
		return
	}
	now := time.Now().Unix()
	if last := atomic.LoadInt64(&bootstrapNudgeAt); last > 0 && now-last < 60 {
		return
	}
	atomic.StoreInt64(&bootstrapNudgeAt, now)
	url := a.updateCheckURL()
	if url == "" || url == "off" {
		return
	}
	go a.checkUpdateOnce(url)
}

func StopUpdateChecker() {
	if updateStop != nil {
		close(updateStop)
		updateStop = nil
	}
}

// releaseInfo Gitea releases API（/releases/latest）用到的字段。
type releaseInfo struct {
	TagName     string         `json:"tag_name"`
	Name        string         `json:"name"`
	Body        string         `json:"body"`
	HTMLURL     string         `json:"html_url"`
	PublishedAt string         `json:"published_at"`
	Assets      []releaseAsset `json:"assets"`
}

// releaseAsset 发布附件（安装包等）。
type releaseAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	// Size 附件字节数（自家服务端与 Gitea 都下发）：传输进度条按各块体积
	// 分段渲染，计划阶段就要知道每个块多大。缺省 0=未知（显示已传输量）。
	Size int64 `json:"size,omitempty"`
}

// pickInstaller 平台分派（挑安装包附件）：Windows 挑 .exe（update_installer_
// other.go），darwin 挑 .dmg/.pkg（update_installer_darwin.go）。挑不到返回
// 空串——客户端就没有可下载物，横幅只提示不发版。

// publicizeURL 检测到下载地址指向私网/回环地址时，改用发布源的公网
// scheme+host 重组（路径与查询原样保留）；本来就是公网地址则原样返回。
func publicizeURL(raw, sourceURL string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	if !isPrivateHost(u.Hostname()) {
		return raw
	}
	b, err := url.Parse(sourceURL)
	if err != nil || b.Host == "" || isPrivateHost(b.Hostname()) {
		return raw
	}
	u.Scheme = b.Scheme
	u.Host = b.Host
	return u.String()
}

func (a *App) checkUpdateOnce(url string) {
	// 手动检查与每小时轮询可能同拍触发；已有一轮在跑就跳过（结果共享）
	if !updateCheckMu.TryLock() {
		return
	}
	defer updateCheckMu.Unlock()
	// 顺带检查市场已装内容更新（market.go：技能 / 组件 / 插件 / MCP 四类一致）：
	// 发布源检查与市场内容更新互不依赖，异步跑——发布源不可达时市场更新照常进行，反之亦然
	go a.autoUpdateMarketItems()
	// 检查更新即清理：旧的整包安装包在这时删掉（启动 30s 首查 + 每小时轮询
	// 天然就是清理时机，见 handleUpdateInstaller 的说明）。下载进行中跳过。
	go cleanupInstallerCache(installerCacheDir(a))
	client := newCompanyHTTPClient(20 * time.Second)
	resp, err := client.Get(url)
	if err != nil {
		setUpdateError(err.Error())
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// 404 = 发布源还没有任何 release：静默视为「无更新」，不算错误
		if resp.StatusCode == http.StatusNotFound {
			setUpdateError("")
			return
		}
		setUpdateError("发布源返回 HTTP " + strconv.Itoa(resp.StatusCode))
		return
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		setUpdateError(err.Error())
		return
	}
	var rel releaseInfo
	if err := json.Unmarshal(raw, &rel); err != nil || rel.TagName == "" {
		setUpdateError("发布源响应不是 releases/latest 格式")
		return
	}
	setUpdateError("")
	// 分块静默更新（update_blocks.go）：附件里有 blocks.json 时先取清单——
	// 自动模式下分块发布整版走静默路（engine 交换出 update_ready 就绪横幅、
	// 组件静默落地），「新版本可用·确认更新」整包横幅一律抑制，不再只看
	// engine 块是否更新：组件-only 发布（engine 同版、只发 voice 等组件块）
	// 同样没有用户可做的事，横幅上的「确认更新」没有安装包可下，只会把用户
	// 引去打开发布页（2026-11-21 用户反馈：弹出发布页窗口吓人——更新就更新，
	// 不该开窗口）。清单缺失/失败完全回退整包路；engine 块应用失败由
	// applyBlocksPlan 补发 update_available 回退整包横幅。
	// mac（2026-12-13 收窄）：blocks 不再整体禁用——component/skills/runtime
	// 块全部落数据区可写位置（组件主目录 / 技能主目录），不碰 .app，照常
	// 静默应用；engine 块仍禁（换 .app 内二进制破坏签名 seal，防线在
	// applyBlocksPlan）。唯一的横幅例外：清单带比本机新的 engine 版本时主
	// 程序升级只能走整包，横幅不被抑制（用户得知道有整包可装）；blocks
	// 本身照常应用——技能/组件立即热更，engine 部分由整包横幅接管。
	blocks := fetchUpdateBlocks(rel, url)
	if blocks != nil {
		updateMu.Lock()
		updateState.BlocksMode = true
		updateMu.Unlock()
	}
	silentBlocks := blocks != nil && a.silentUpdateEnabled()
	suppressBanner := silentBlocks
	if isDarwinRuntime && suppressBanner && blocks.Engine != nil && versionCompare(blocks.Engine.Version, appVersion) > 0 {
		suppressBanner = false // engine 有新版、mac 只能整包：横幅保留，blocks 照常应用
	}
	applyUpdateInfo(a, rel, url, suppressBanner)
	if silentBlocks {
		a.applyBlocksPlan(blocks, rel, url)
	}
}

// silentUpdateEnabled 更新方式：auto（默认）=分块静默应用；manual=只提醒不动手。
func (a *App) silentUpdateEnabled() bool { return a.Cfg.UpdateMode != "manual" }

func setUpdateError(msg string) {
	updateMu.Lock()
	defer updateMu.Unlock()
	updateState.LastError = msg
	if msg == "" {
		updateState.CheckedAt = time.Now().Format("2006-01-02 15:04")
	}
}

func applyUpdateInfo(a *App, rel releaseInfo, sourceURL string, suppressBanner bool) {
	latest := strings.TrimPrefix(strings.TrimSpace(rel.TagName), "v")
	notes := strings.TrimSpace(rel.Body)
	if len(notes) > 500 {
		notes = notes[:500] + "…"
	}
	download := pickInstaller(rel.Assets, sourceURL)
	updateMu.Lock()
	updateState.Latest = latest
	updateState.Notes = notes
	updateState.DownloadURL = download
	updateState.PublishedAt = rel.PublishedAt
	// suppressBanner 时连 Available 一起关：整包横幅与左下角「更新」胶囊都以
	// 它为开关，只压事件不压状态的话，刷新页面又会从 /api/status 弹回来
	updateState.Available = !suppressBanner && versionCompare(latest, appVersion) > 0
	shouldNotify := updateState.Available && updateNotified != latest
	if shouldNotify {
		updateNotified = latest
	}
	updateMu.Unlock()

	// 提醒过一次就落盘记 version：重启后不重复弹（版本再次更新才会重新提醒）。
	// 事件只当「门铃」，前端收到后拉 /api/status 取含 downloadUrl 的全量信息。
	if shouldNotify && !alreadyNotifiedVersion(a, latest) {
		markNotifiedVersion(a, latest)
		log.Printf("[更新] 发现新版本 %s（当前 %s），已通知在线客户端", latest, appVersion)
		a.broadcast(Event{Type: "update_available", Title: latest})
	}
}

func notifiedVersionPath(a *App) string { return filepath.Join(a.Cfg.DataDir, "update.json") }

func alreadyNotifiedVersion(a *App, v string) bool {
	raw, err := os.ReadFile(notifiedVersionPath(a))
	if err != nil {
		return false
	}
	var m map[string]string
	if json.Unmarshal(raw, &m) != nil {
		return false
	}
	return m["notified"] == v
}

func markNotifiedVersion(a *App, v string) {
	raw, _ := json.Marshal(map[string]string{"notified": v, "at": time.Now().Format(time.RFC3339)})
	_ = os.MkdirAll(a.Cfg.DataDir, 0755)
	_ = os.WriteFile(notifiedVersionPath(a), raw, 0644)
}

/* ---------- 整包安装包：静默下载 + 运行 + 检查更新时清理 ---------- */

// 整包路（横幅「确认更新」/设置页按钮）的工作方式：后端静默下载发布附件到
// data/update-cache/，完成后直接运行安装包——用户不接触浏览器与下载目录，
// 全程只有横幅行内提示（update_installer 事件），失败绝不弹窗换页。旧安装包
// 不设保留期：checkUpdateOnce 每轮（启动 30s 首查 + 每小时）清理整个目录，
// 正在运行中的安装器文件被系统占用删不掉，跳过即可。
var installerBusy atomic.Bool

// installerCacheDir 整包安装包的落盘目录。
func installerCacheDir(a *App) string { return filepath.Join(a.Cfg.DataDir, "update-cache") }

// cleanupInstallerCache 删除整包安装包缓存（下载进行中整体跳过；单个文件
// 删除失败——如安装器正被运行——静默跳过，下一轮再删）。目录也一并回收：
// darwin 整包更新在 upd-<pid>/ 暂存新 .app 与接力脚本，正常流程几分钟内
// 完成并自清，但「helper 正在用（等旧进程退出/替换中）」绝不能删——按
// 目录 mtime 只回收明显过期（≥1 小时）的残留，使用中的一律跳过。
func cleanupInstallerCache(dir string) {
	if installerBusy.Load() {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "upd-") {
			if info, ierr := e.Info(); ierr == nil && time.Since(info.ModTime()) < time.Hour {
				continue
			}
		}
		_ = os.RemoveAll(filepath.Join(dir, e.Name()))
	}
}

// handleUpdateInstaller POST /api/update/installer：静默下载当前版本的完整
// 安装包并运行。响应只是「已开始」，进度与结果经 update_installer 事件到达
// （data: {stage: downloading|launched|error, text}）。
func (a *App) handleUpdateInstaller(w http.ResponseWriter, r *http.Request) {
	updateMu.Lock()
	dl := updateState.DownloadURL
	updateMu.Unlock()
	if dl == "" {
		writeErr(w, http.StatusBadRequest, "发布源没有可下载的安装包")
		return
	}
	if !installerBusy.CompareAndSwap(false, true) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "busy": true})
		return
	}
	go func() {
		defer installerBusy.Store(false)
		if err := a.downloadAndRunInstaller(dl); err != nil {
			log.Printf("[更新] 安装包下载失败: %v", err)
			a.broadcast(Event{Type: "update_installer", Data: map[string]any{"stage": "error", "text": err.Error()}})
		}
	}()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// downloadAndRunInstaller 下载发布附件到缓存目录（.part 落盘后改名，防半截
// 文件被运行）；下载完成后按平台分派（launchInstallerFinal）：Windows 交给
// 系统默认程序运行（exe 即安装器接管），darwin 走 dmg 挂载/校验/替换接力。
// 下载过程经传输进度条上报（transfer 事件，与分块热更同一套）——横幅文字
// 说「在干什么」，进度条给「到了哪」。
func (a *App) downloadAndRunInstaller(dl string) error {
	dir := installerCacheDir(a)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	name := installerFileName(dl)
	a.broadcast(Event{Type: "update_installer", Data: map[string]any{"stage": "downloading"}})
	inst := a.transferBegin("installer", "完整安装包", "down", []transferSeg{{ID: "installer", Name: "安装包"}})
	defer func() {
		if inst {
			a.transferFail("installer", "安装包下载未完成")
		}
	}()
	client := newCompanyHTTPClient(15 * time.Minute)
	resp, err := client.Get(dl)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("发布源返回 HTTP %d", resp.StatusCode)
	}
	part := filepath.Join(dir, name+".part")
	f, err := os.Create(part)
	if err != nil {
		return err
	}
	a.transferSegStart("installer")
	tr := &transferCountingReader{r: resp.Body, app: a, total: resp.ContentLength}
	size, copyErr := io.Copy(f, tr)
	closeErr := f.Close()
	if copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		_ = os.Remove(part)
		return copyErr
	}
	a.transferSegApplying("installer")
	final := filepath.Join(dir, name)
	if err := os.Rename(part, final); err != nil {
		return err
	}
	log.Printf("[更新] 安装包已就绪（%s，%.1f MB），开始安装", final, float64(size)/1048576)
	// 平台分派：Windows 交给系统默认程序（exe 安装器接管）；darwin 走
	// 挂载/校验/替换接力（update_installer_darwin.go），成功时它已自行安排
	// 退出与重启
	if err := a.launchInstallerFinal(final); err != nil {
		return err
	}
	a.broadcast(Event{Type: "update_installer", Data: map[string]any{"stage": "launched", "text": final}})
	a.transferEnd("installer", "安装包已就绪，安装程序已启动")
	return nil
}

// installerFileName 从发布附件直链取文件名（URL 解码；Gitea 附件路径含中文
// 文件名的百分号编码）。取不到退回固定名。
func installerFileName(dl string) string {
	if u, err := url.Parse(dl); err == nil {
		if i := strings.LastIndexByte(u.Path, '/'); i >= 0 && len(u.Path) > i+1 {
			n := u.Path[i+1:]
			if dec, err := url.PathUnescape(n); err == nil {
				return dec
			}
			return n
		}
	}
	return "installer-package.exe"
}
