// 分块静默更新：发布源 release 附件里带 blocks.json 时，不再走「下载完整
// 安装包手动装」的整包路，而是按块（engine=主程序 exe、components/<id>=组件
// 目录）下载校验后静默应用，用户无感知。
//
//	engine：Windows 允许改名正在运行的 exe（但不能删/覆盖）。趁旧进程还活着
//	  做两次原子改名：旧 exe → xxx.exe.old、新 exe → xxx.exe。此后磁盘上的
//	  正牌文件已是新版，内存里仍跑旧版——用户下次自然重启即生效，无需任何
//	  常驻助手。新版启动时自清 .old（FinalizeEngineSwap）。想立即生效走
//	  /api/update/restart：临时生成 PowerShell 助手逃出 kill-on-close Job
//	  （processguard 加了 BREAKAWAY_OK，仅此一处用），等旧进程退出后拉起新 exe。
//	组件：整目录替换（先把旧目录改名挪开、再把新目录落位），Rescan 后前端
//	  CX.refresh() 热生效。运行中占着目录的（语音的输入法进程、起着的 worker）
//	  挪不动——那就**不硬来**：包下载暂存进 data/updates/pending，旧版照常服务，
//	  下次主程序启动时（此刻没有任何进程占用组件目录）一次落地，见
//	  ApplyPendingComponentBlocks。2026-11-16 用户口径：语音听写/输入法不能因为
//	  一次更新被打断，"先等着，重启就跟着更新"。
//
// blocks.json 是「快照式清单」：记录截至本次发布每块应是哪个版本（不是变更
// 单）。落后多版的客户端一步对齐到每块最新——V3 只改主程序时清单里 voice 仍
// 写 V2 发的版本，V1 用户一次拿到 engine@V3 + voice@V2，V2 用户只下主程序。
//
// 兼容：发布源没有 blocks.json 附件时完全不进本文件的路，整包横幅行为不变；
// 任何分块失败记 LastError 并回退整包横幅。完整安装包始终是并行存在的兜底路
// （设置页「下载完整安装包」）。
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// updateBlocksFile 分块清单在 release 附件里的固定名字。
const updateBlocksFile = "blocks.json"

// updateBlocks 分块清单（快照式：每块当前应是什么版本）。
type updateBlocks struct {
	Engine     *updateBlock           `json:"engine,omitempty"`
	Components map[string]updateBlock `json:"components,omitempty"`
	// Runtime 共享便携 Python 运行时（技能\_runtime 整目录替换）；
	// Skills 内置技能包（白名单内技能整目录替换）。两者都只动技能区里
	// 写死的路径，用户技能（技能\user）永不参与——见 update_runtime.go。
	Runtime *updateBlock `json:"runtime,omitempty"`
	Skills  *updateBlock `json:"skills,omitempty"`
	// Builtin 内置组件（Cua 驱动 / Windows-MCP 依赖）：{app}\内置组件 整目录替换。
	// 与 components 不同——那些是程序内的默认组件，这块只服务内置 MCP 连接器。
	Builtin *updateBlock `json:"builtin,omitempty"`
}

// updateBlock 单个块：file 是 release 附件名（按名在 assets 里查下载直链）。
type updateBlock struct {
	Version string `json:"version"`
	File    string `json:"file"`
	SHA256  string `json:"sha256,omitempty"`
}

// updateBlockState 分块更新的落盘记账（data/updates/state.json）。
type updateBlockState struct {
	EnginePending string            `json:"enginePending,omitempty"` // 已交换待重启生效的 engine 版本
	EngineArgv    []string          `json:"engineArgv,omitempty"`    // 交换时的启动参数（立即重启时沿用）
	SwappedAt     string            `json:"swappedAt,omitempty"`
	Applied       map[string]string `json:"applied,omitempty"` // 已应用的组件块：id → 版本
	Runtime       string            `json:"runtime,omitempty"` // 已应用的运行时块版本（py3.14.8）
	Skills        string            `json:"skills,omitempty"`  // 已应用的内置技能包版本
	Builtin       string            `json:"builtin,omitempty"` // 已应用的内置组件版本（Cua / Windows-MCP 依赖）
	// ComponentsPending 运行中占着目录、替换不掉而暂存待下次启动落地的组件块：
	// id → 暂存信息。旧目录与旧 worker 一律不动（用户正在用的语音输入法不该被
	// 一次更新打断），重启主程序时没有任何进程占用，替换一次就成。
	ComponentsPending map[string]pendingComponentBlock `json:"componentsPending,omitempty"`
}

// pendingComponentBlock 一个已下载暂存、等下次启动落地的组件块。
type pendingComponentBlock struct {
	Version string `json:"version"`         // 包里的组件版本（落地后写进 manifest）
	File    string `json:"file,omitempty"`  // release 附件名
	SHA256  string `json:"sha256,omitempty"`// 包校验和（同包不重复下载）
	Dir     string `json:"dir"`             // 已解压待用的组件根目录（data/updates/pending/<id>）
	At      string `json:"at,omitempty"`
	Reason  string `json:"reason,omitempty"` // 上次替换没成的说人话原因（被占用等）
}

var (
	updateApplyMu  sync.Mutex // 串行化分块应用（轮询与手动检查可能同拍触发）
	updateApplying bool
	// 大块下载（voice 模型 zip 几百兆）：30 分钟上限、1GB 封顶
	updateBlockDownload = newCompanyHTTPClient(30 * time.Minute)
)

func (a *App) updatesStatePath() string {
	return filepath.Join(a.Cfg.DataDir, "updates", "state.json")
}

func (a *App) loadUpdateBlockState() updateBlockState {
	var st updateBlockState
	if data, err := os.ReadFile(a.updatesStatePath()); err == nil {
		_ = json.Unmarshal(data, &st)
	}
	return st
}

func (a *App) saveUpdateBlockState(st updateBlockState) error {
	out, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(a.updatesStatePath()), 0755); err != nil {
		return err
	}
	return writeFileAtomic(a.updatesStatePath(), out)
}

// currentExePath 本程序 exe 真身路径（解析软链；安装版锚它做原地交换）。
func currentExePath() string {
	p, err := os.Executable()
	if err != nil {
		return ""
	}
	if rp, err := filepath.EvalSymlinks(p); err == nil {
		return rp
	}
	if ap, err := filepath.Abs(p); err == nil {
		return ap
	}
	return p
}

// runningFromOldExe 判断当前进程是不是从交换残名（xxx.exe.old 或换名让路产生的
// xxx.exe.old-<unix>）启动的——这是「内存版本旧于磁盘正位文件」唯一合法场景；
// 否则说明交换被外部覆盖，pending 已悬空（FinalizeEngineSwap 据此清账）。
func runningFromOldExe(exePath string) bool {
	base := filepath.Base(exePath)
	if i := strings.Index(base, ".old"); i > 0 {
		rest := base[i+len(".old"):]
		if rest == "" || (strings.HasPrefix(rest, "-") && strings.Trim(rest[1:], "0123456789") == "") {
			return true
		}
	}
	return false
}

// findReleaseAssetURL 按附件名找下载直链（找不到返回空串）。
func findReleaseAssetURL(assets []releaseAsset, name, sourceURL string) string {
	for _, a := range assets {
		if a.Name == name {
			return publicizeURL(a.BrowserDownloadURL, sourceURL)
		}
	}
	return ""
}

// fetchUpdateBlocks 下载并解析分块清单；附件里没有 blocks.json 返回 nil（调用
// 方据此走原整包路），下载/解析失败记日志并同样返回 nil（回退整包横幅）。
func fetchUpdateBlocks(rel releaseInfo, sourceURL string) *updateBlocks {
	url := findReleaseAssetURL(rel.Assets, updateBlocksFile, sourceURL)
	if url == "" {
		return nil
	}
	client := newCompanyHTTPClient(20 * time.Second)
	resp, err := client.Get(url)
	if err != nil {
		log.Printf("[更新] 分块清单下载失败（回退整包路）: %v", err)
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		log.Printf("[更新] 分块清单返回 HTTP %d（回退整包路）", resp.StatusCode)
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		log.Printf("[更新] 分块清单读取失败: %v", err)
		return nil
	}
	var b updateBlocks
	if err := json.Unmarshal(raw, &b); err != nil {
		log.Printf("[更新] 分块清单不是合法 JSON: %v", err)
		return nil
	}
	return &b
}

// downloadUpdateFile 下载一个更新块 zip 到临时文件并校验 sha256（空 sha 跳过
// 校验——自家服务端发布时都算）；调用方用 cleanup 清理。
func (a *App) downloadUpdateFile(url, sha string) (zipPath string, cleanup func(), err error) {
	resp, err := updateBlockDownload.Get(url)
	if err != nil {
		return "", nil, fmt.Errorf("下载失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", nil, fmt.Errorf("下载失败: HTTP %d", resp.StatusCode)
	}
	tmp, err := os.MkdirTemp("", "jxupd-")
	if err != nil {
		return "", nil, err
	}
	fail := func(e error) (string, func(), error) {
		os.RemoveAll(tmp)
		return "", nil, e
	}
	zipPath = filepath.Join(tmp, "block.zip")
	f, err := os.Create(zipPath)
	if err != nil {
		return fail(err)
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
		}
	}()
	h := sha256.New()
	// 字节进度报给传输进度条（transfer.go）：当前活跃段累计，无会话时零开销。
	tr := &transferCountingReader{r: io.LimitReader(resp.Body, 1<<30), app: a, total: resp.ContentLength}
	if _, err := io.Copy(io.MultiWriter(f, h), tr); err != nil {
		f.Close()
		return fail(fmt.Errorf("下载写入失败: %w", err))
	}
	f.Close()
	if sha != "" && !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), sha) {
		return fail(fmt.Errorf("包校验失败（sha256 不符，下载可能不完整或被篡改）"))
	}
	ok = true
	return zipPath, func() { os.RemoveAll(tmp) }, nil
}

// transferCountingReader 包一层响应体，把累计收到的字节报给传输进度条。
// 32KB 一跳、锁内 400ms 节流，读循环上的开销可忽略。
type transferCountingReader struct {
	r     io.Reader
	app   *App
	total int64 // Content-Length（-1=未知）：段计划没登到总长时用它补
	n     int64
}

func (t *transferCountingReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	t.n += int64(n)
	t.app.transferTick(t.n, t.total)
	return n, err
}

// applyBlocksPlan 应用分块更新计划（调用方已确认 silent 模式）。engine 与各
// 组件互相独立：单块失败记LastError继续其余；engine 失败补发 update_available
// 让整包横幅兜底。
func (a *App) applyBlocksPlan(blocks *updateBlocks, rel releaseInfo, sourceURL string) {
	if updateApplying {
		return // 上一轮还在下载大块：跳过本轮（下个轮询周期再看）
	}
	updateApplyMu.Lock()
	updateApplying = true
	defer func() { updateApplyMu.Unlock(); updateApplying = false }()

	// mac 防线：engine 块在 darwin 上永不应用——换 .app 内二进制会破坏签名
	// seal（TCC 授权全部重弹）。checkUpdateOnce 对「engine 有新版」已改为不
	// 走静默路（保留整包横幅），这里再拦一道：未来任何调用点把 engine 块带
	// 进来也动不了 .app。主程序升级一律走整包（dmg 挂载替换接力）。
	if isDarwinRuntime && blocks.Engine != nil {
		log.Printf("[更新] mac 跳过 engine 块 %s（换 .app 内二进制会破坏签名 seal，主程序升级走整包安装）", blocks.Engine.Version)
		blocks.Engine = nil
	}

	// 传输进度条：先按「本机缺什么」把本轮要下的块列成分段计划（与各 apply
	// 的跳过判定同一口径，见 blocksTransferSegs），下载应用全程经 transfer
	// 事件上报——用户在顶部一条按容量分段的进度条上看到整体进度，段装好
	// 即渐进可用（runtime 段落完 PDF/OCR/Office 立即可用，语音段最后）。
	// 全部已是最新（无段）不开传输、零事件零打扰。engine 块几十 MB 且自带
	// 就绪横幅，不进分段。
	compIDs := a.planComponentBlocks(blocks.Components)
	if segs := a.blocksTransferSegs(blocks, rel, compIDs); len(segs) > 0 {
		// 返回 false = 已有别的传输在途（如安装包下载）：本轮不上屏，静默照常应用
		_ = a.transferBegin("update-blocks", "功能组件补齐", "down", segs)
		defer a.transferCloseBlocks()
	}

	// 技能区两块先行：runtime（共享运行时）与 skills（内置技能）。
	// 只动 <技能库>\_runtime 与白名单内置技能目录，用户技能永不参与。
	if err := a.applyRuntimeBlock(blocks.Runtime, rel, sourceURL); err != nil {
		a.transferSegError("runtime", err.Error())
	}
	if err := a.applySkillsBlock(blocks.Skills, rel, sourceURL); err != nil {
		a.transferSegError("skills", err.Error())
	}
	// 内置组件块：操作电脑的二进制（Cua / Windows-MCP 依赖）
	a.applyBuiltinBlock(blocks.Builtin, rel, sourceURL)
	// 组件块：各自独立，失败不影响 engine
	if len(compIDs) > 0 {
		a.applyComponentBlocks(blocks.Components, compIDs, rel, sourceURL)
	}
	// engine 块：待生效版本已是目标则不重复下载交换。清单版本不比当前新时
	// 跳过必须留日志——版本号带非数字后缀（如 1.3.17-hot）时点分比较按 0 计，
	// 曾经无声无息跳过、双方都不知道（2026-12-13 实测事故）。
	if e := blocks.Engine; e != nil && e.Version != "" {
		if c := versionCompare(e.Version, appVersion); c <= 0 {
			if warn := versionNonNumericWarn(e.Version); warn != "" {
				log.Printf("[更新] 主程序块跳过：块版本 %s 判定不比当前 %s 新（点分比较非数字段按 0 处理 → %s ≤ %s）。%s",
					e.Version, appVersion, dottedVersionZeros(e.Version), dottedVersionZeros(appVersion), warn)
			} else {
				log.Printf("[更新] 主程序块已是最新：清单版本 %s 不比当前 %s 新，跳过", e.Version, appVersion)
			}
		} else {
			st := a.loadUpdateBlockState()
			if st.EnginePending != "" && versionCompare(e.Version, st.EnginePending) <= 0 {
				a.syncPendingToState() // 已交换过（等重启），只补横幅状态
				return
			}
			if err := a.applyEngineBlock(*e, rel, sourceURL); err != nil {
				log.Printf("[更新] 主程序分块更新失败（回退整包横幅）: %v", err)
				setUpdateError("主程序静默更新失败: " + err.Error())
				// 静默路把整包横幅连 Available 一起抑制了，回退时重新打开——但只在
				// 发布里真有安装包可下时开：组件-only 发布没有附件，开着也只是
				// 一条没有可执行动作的空横幅
				updateMu.Lock()
				updateState.Available = updateState.DownloadURL != ""
				updateMu.Unlock()
				a.broadcast(Event{Type: "update_available", Title: e.Version})
				return
			}
			log.Printf("[更新] 主程序已静默更新到 %s（当前进程仍为 %s，重启后生效）", e.Version, appVersion)
			a.syncPendingToState()
			a.broadcast(Event{Type: "update_ready", Title: e.Version})
		}
	}
}

// applyEngineBlock 下载 engine zip → 校验 → 解出 exe 暂存 exe.new → 原地交换。
func (a *App) applyEngineBlock(b updateBlock, rel releaseInfo, sourceURL string) error {
	url := findReleaseAssetURL(rel.Assets, b.File, sourceURL)
	if url == "" {
		return fmt.Errorf("附件里找不到 %s", b.File)
	}
	zipPath, cleanup, err := a.downloadUpdateFile(url, b.SHA256)
	if err != nil {
		return err
	}
	defer cleanup()
	tmp, err := os.MkdirTemp("", "jxexe-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := unzip(zipPath, tmp); err != nil {
		return fmt.Errorf("解压失败: %w", err)
	}
	exeSrc, err := findEngineExe(tmp)
	if err != nil {
		return err
	}
	if err := verifyEngineCarriesVersion(exeSrc, b.Version); err != nil {
		return err
	}
	exePath := currentExePath()
	if exePath == "" {
		return fmt.Errorf("取不到本程序路径")
	}
	// 暂存到 exe 旁（保证同卷可改名）：.new 在交换前只是普通文件，随时可清理
	staged := exePath + ".new"
	if err := copyFileAtomic(staged, exeSrc); err != nil {
		return fmt.Errorf("暂存新程序失败: %w", err)
	}
	// 原地交换：旧 → .old（运行中可改名），.new → 正名。第二步失败回滚第一步。
	old := exePath + ".old"
	if err := os.Remove(old); err != nil && !os.IsNotExist(err) {
		// 上一个 .old 还被占（古董实例仍从它跑着）：换名让路，不挡本次交换
		old = fmt.Sprintf("%s.old-%d", exePath, time.Now().Unix())
	}
	if err := os.Rename(exePath, old); err != nil {
		return fmt.Errorf("旧程序改名失败: %w", err)
	}
	if err := os.Rename(staged, exePath); err != nil {
		_ = os.Rename(old, exePath)
		return fmt.Errorf("新程序就位失败: %w", err)
	}
	st := a.loadUpdateBlockState()
	st.EnginePending = b.Version
	st.EngineArgv = os.Args
	st.SwappedAt = time.Now().Format(time.RFC3339)
	return a.saveUpdateBlockState(st)
}

// findEngineExe 在解压目录里找唯一的一个 .exe（发布脚本保证 zip 内只有一个）。
func findEngineExe(dir string) (string, error) {
	var found []string
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.EqualFold(filepath.Ext(p), ".exe") {
			found = append(found, p)
		}
		return nil
	})
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return "", fmt.Errorf("engine 包里没有 exe")
	default:
		return "", fmt.Errorf("engine 包里有多个 exe（应有且仅有一个）")
	}
}

// verifyEngineCarriesVersion 校验 engine 包里的 exe 真带本版版本串。版本号经
// -X main.appVersion=<版本> 注入为 ASCII 字面量，正常产物必命中；扫不到＝
// 载荷与版本号不符（旧 exe 被当成新版发布）。2026-11-19 内测源事故：17 号
// 二进制被标成 20261119-2 发布，客户端交换→重启→发现仍是旧版→清账→再检查
// 再交换，无限循环、版本永远升不上去。发布侧脚本（发布静默更新.ps1）出包时
// 有同款自检，这里防的是服务器端 publish-update 不校验载荷的手滑：坏包拒装、
// 回退整包横幅，磁盘上正跑的旧版分毫不动。
func verifyEngineCarriesVersion(path, version string) error {
	if strings.TrimSpace(version) == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("读 engine 包里的 exe 失败: %w", err)
	}
	if !bytes.Contains(raw, []byte(version)) {
		return fmt.Errorf("engine 包里的 exe 不含版本串 %s（载荷与版本号不符，疑似旧程序被当成新版发布）", version)
	}
	return nil
}

// FinalizeEngineSwap 新版启动时结算上一次 engine 交换：确认版本、清残留、同步
// 横幅状态。幂等，任何失败不阻断启动（下次启动再来一遍）。
func (a *App) FinalizeEngineSwap() {
	exePath := currentExePath()
	if exePath != "" {
		_ = os.Remove(exePath + ".new") // 上次下载了但没换成的残留
	}
	st := a.loadUpdateBlockState()
	if st.EnginePending != "" {
		switch {
		case st.EnginePending == appVersion:
			log.Printf("[更新] 静默更新已生效：当前版本 %s（%s 完成交换）", appVersion, st.SwappedAt)
		case versionCompare(st.EnginePending, appVersion) < 0:
			// 本机已比 pending 新（完整包覆盖安装等）：清账即可
		case runningFromOldExe(exePath):
			// 磁盘已换、内存仍旧（从 .old 等异常路径启动）：保留 pending，
			// 重启后自然生效
			a.syncPendingToState()
			return
		default:
			// 正位 exe 在跑却比 pending 旧：交换后被外部覆盖了（典型：静默换好
			// 新版后又跑了旧版完整安装包，2026-10-15 案例——安装包盖掉已换新的
			// exe，pending 却还在，横幅永远提示重启到新版本、点了也只会拉起旧
			// 版）。清掉悬空 pending 并立即重新检查更新，让静默更新重新换一次。
			log.Printf("[更新] 检测到待生效版本 %s 的交换已被覆盖（当前正位程序为 %s），清除悬空状态并重新检查更新", st.EnginePending, appVersion)
			if url := a.updateCheckURL(); url != "" && url != "off" {
				go a.checkUpdateOnce(url)
			}
		}
		st.EnginePending = ""
		st.EngineArgv = nil
		st.SwappedAt = ""
		_ = a.saveUpdateBlockState(st)
	}
	if exePath != "" {
		_ = os.Remove(exePath + ".old") // 旧进程已不在，此刻删得动
		// .old-<unix> 是交换时 .old 被仍在运行的旧实例占着、换名让路产生的
		// 残留（连发两版静默更新必产生一个），此前自清只认精确的 .old，
		// 带时间戳的一直没人清（实测 20261014-1 换 -2 后留下 .old-1791972527）。
		// 按前缀一并扫掉；仍被古董实例占用的删不动就留着，下次启动再试。
		// 旧名前缀一并扫（2026-11-19 换名后按新名扫不到旧名残件，名单由
		// exe_rename_windows.go 提供，非 Windows 为空）。
		if dir := filepath.Dir(exePath); dir != "" {
			prefixes := append([]string{filepath.Base(exePath) + ".old"}, legacyExeResiduePrefixes()...)
			if entries, err := os.ReadDir(dir); err == nil {
				for _, e := range entries {
					if e.IsDir() {
						continue
					}
					for _, prefix := range prefixes {
						if strings.HasPrefix(e.Name(), prefix) {
							_ = os.Remove(filepath.Join(dir, e.Name()))
							break
						}
					}
				}
			}
		}
	}
	a.syncPendingToState()
}

// syncPendingToState 把落盘 pending 同步进 /api/status 的横幅状态。
func (a *App) syncPendingToState() {
	st := a.loadUpdateBlockState()
	pending := st.EnginePending != "" && versionCompare(st.EnginePending, appVersion) > 0
	updateMu.Lock()
	updateState.PendingRestart = pending
	if pending {
		updateState.PendingVersion = st.EnginePending
	} else {
		updateState.PendingVersion = ""
	}
	updateState.Applied = st.Applied
	// 待下次启动落地的组件块：设置页只在有内容时安静显示一行，不当错误报
	if len(st.ComponentsPending) > 0 {
		m := make(map[string]string, len(st.ComponentsPending))
		for id, p := range st.ComponentsPending {
			m[id] = p.Version
		}
		updateState.ComponentsPending = m
	} else {
		updateState.ComponentsPending = nil
	}
	updateMu.Unlock()
}

// planComponentBlocks 算需要静默更新的组件块（id 升序）。两类都要：
//   - 本机已装且版本落后的：升级（本地比清单新则不动，用户手动装的更新版不回退）；
//   - 本机没有的：补装。清单带块＝发布版本应持有该组件——与安装包 stage\组件
//     整目录随包装回是同一语义。2026-11-06 客户事故的教训：内置功能组件化后
//     （skill-market / sites-platform 的入口全靠组件注入），老客户升级 engine
//     却拿不到新组件目录，入口随升级消失、连市场入口也没了（想再装组件得先有
//     市场入口，死锁）。想彻底不要某组件用**开关关闭**——关掉不丢数据、记账
//     保持关、补装也不会把开关打开；手动删目录只在两次组件发版之间有效
//     （发新版清单带块就会装回，与安装包升级同款行为）。
func (a *App) planComponentBlocks(blocks map[string]updateBlock) []string {
	ids := make([]string, 0, len(blocks))
	for id, b := range blocks {
		if b.Version == "" {
			continue // 防呆：没版本的块不碰
		}
		// 用户组件（组件/user/）不参与热更新：它由用户从市场/发行渠道自己
		// 装、自己卸，版本归用户；清单里的同名条目即使有块也不去覆盖它。
		if _, ok := a.Components.Manifest(id); ok && !a.Components.IsBuiltin(id) {
			log.Printf("[更新] 组件 %s 在本机是用户组件（组件/user/），不参与内置热更新", id)
			continue
		}
		if m, ok := a.Components.Manifest(id); ok {
			if c := versionCompare(b.Version, m.Version); c <= 0 {
				// 本地已是清单版本或更新（用户手动装的更新版不回退）。跳过必须
				// 留可读日志——2026-12-13 实测：清单版本写成 1.3.17-hot 时点分
				// 比较把 "17-hot" 按 0 计成 1.3.0，静默跳过、日志一个字没有，
				// 发布方以为发了、客户端没生效。
				if warn := versionNonNumericWarn(b.Version); warn != "" {
					log.Printf("[更新] 组件 %s 跳过热更新：块版本 %s 判定不比本机 %s 新（点分比较非数字段按 0 处理 → %s ≤ %s）。%s",
						id, b.Version, m.Version, dottedVersionZeros(b.Version), dottedVersionZeros(m.Version), warn)
				} else {
					log.Printf("[更新] 组件 %s 已是最新：清单版本 %s 不比本机 %s 新，跳过", id, b.Version, m.Version)
				}
				continue
			}
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

/* ---------- 分块下载的传输进度条（transfer.go 事件的数据源） ---------- */

// transferSegNames 未安装组件的人读名（本地没有 manifest 可查时的兜底表；
// 已装的走本地 manifest 名）。只列会走「整段下载」的大件，其余用 id 原样。
var transferSegNames = map[string]string{
	"voice": "语音组件",
}

// transferSegName 段的人读名：本地 manifest 名 > 兜底表 > id 原样。
func (a *App) transferSegName(id string) string {
	if m, ok := a.Components.Manifest(id); ok && m.Name != "" {
		return m.Name
	}
	if n, ok := transferSegNames[id]; ok {
		return n
	}
	return id
}

// releaseAssetSize 按附件名查字节数（计划阶段给段定容量；查不到 0=未知）。
func releaseAssetSize(assets []releaseAsset, name string) int64 {
	for _, x := range assets {
		if x.Name == name {
			return x.Size
		}
	}
	return 0
}

// blocksTransferSegs 本轮分块下载的分段计划：与各 apply 函数的跳过判定同一
// 口径（runtimeBlockSkipReason / skills 标记 / planComponentBlocks 的 ids），
// 只放「本机确实要下的块」，顺序 = 应用顺序（运行时 → 技能 → 组件，大的排
// 后面）。预演与实际执行之间若有出入（同一轮里磁盘状态变了），收口时统一按
// skip 兜底，进度条不会挂着不走的段。
func (a *App) blocksTransferSegs(blocks *updateBlocks, rel releaseInfo, compIDs []string) []transferSeg {
	valid := func(b *updateBlock) bool {
		return b != nil && strings.TrimSpace(b.Version) != "" && strings.TrimSpace(b.File) != ""
	}
	var segs []transferSeg
	if b := blocks.Runtime; valid(b) {
		if rt, err := a.runtimeRootDir(); err == nil && a.runtimeBlockSkipReason(b, rt) == "" {
			segs = append(segs, transferSeg{ID: "runtime", Name: "Python 运行时", Size: releaseAssetSize(rel.Assets, b.File)})
		}
	}
	if b := blocks.Skills; valid(b) {
		if a.skillsBlockNeeded(b) {
			segs = append(segs, transferSeg{ID: "skills", Name: "内置技能", Size: releaseAssetSize(rel.Assets, b.File)})
		}
	}
	for _, id := range compIDs {
		b := blocks.Components[id]
		segs = append(segs, transferSeg{ID: id, Name: a.transferSegName(id), Size: releaseAssetSize(rel.Assets, b.File)})
	}
	return segs
}

// transferCloseBlocks applyBlocksPlan 的收口（defer 调用）：还有没走完的段
// （跳过口径与预演的偏差、或中断）按失败给出可读原因；全部完成则给「已就绪」
// 的成功文案。失败文案聚合每段的原因，一次说清，不弹窗。
func (a *App) transferCloseBlocks() {
	a.transferMu.Lock()
	s := a.transfer
	if s == nil || s.ID != "update-blocks" {
		a.transferMu.Unlock()
		return
	}
	var errs []string
	for i := range s.Segs {
		if s.Segs[i].State == "error" && s.Segs[i].Err != "" {
			errs = append(errs, s.Segs[i].Name+"："+s.Segs[i].Err)
		} else if s.Segs[i].State == "applying" {
			s.Segs[i].State = "done" // 已在换位落盘的路上，中断按完成口径收口
		}
	}
	a.transferMu.Unlock()
	text := "功能组件已就绪"
	stage := "done"
	if len(errs) > 0 {
		stage = "error"
		text = "部分组件未能更新（下轮检查自动重试）：" + strings.Join(errs, "；")
	}
	a.transferFinish("update-blocks", stage, text)
}

// applyComponentBlocks 逐个应用组件块：换成了广播 components_updated 让前端
// CX.refresh() 热生效；换不掉的（目录被运行中的进程占着）只暂存、广播
// components_pending 安静提一句，旧版继续服务。
// ids 由调用方（applyBlocksPlan）经 planComponentBlocks 算好传入——分段计划
// 与执行用同一份名单，跳过日志每轮只出一条。
func (a *App) applyComponentBlocks(blocks map[string]updateBlock, ids []string, rel releaseInfo, sourceURL string) {
	applied := []string{}
	staged := []string{}
	for _, id := range ids {
		b := blocks[id]
		m, _ := a.Components.Manifest(id)
		err := a.applyComponentBlock(id, b, rel, sourceURL)
		var st *errComponentStaged
		if errors.As(err, &st) {
			// 运行中被占用：新包已暂存，旧版照常跑，等下次启动落地。这不算失败
			// ——不写 LastError、不弹错误，只在状态里安静留一句。字节已全部
			// 到齐，传输进度条上该段按完成收口。
			a.transferSegDone(id)
			if st.New {
				log.Printf("[更新] %s", st.Error())
				staged = append(staged, id+"→"+st.Version)
			}
			continue
		}
		if err != nil {
			log.Printf("[更新] 组件 %s 分块更新失败: %v", id, err)
			setUpdateError("组件 " + id + " 静默更新失败: " + err.Error())
			a.transferSegError(id, err.Error())
			continue
		}
		log.Printf("[更新] 组件 %s 已静默更新 %s → %s", id, m.Version, b.Version)
		a.transferSegDone(id)
		applied = append(applied, id+"→"+b.Version)
	}
	a.syncPendingToState() // 待下次启动的组件一起刷进 /api/status
	if len(staged) > 0 {
		a.broadcast(Event{Type: "components_pending", Title: strings.Join(staged, "、")})
	}
	if len(applied) == 0 {
		return
	}
	// 记账：state.Applied 供状态页展示（只记真正换成功的）；市场记账同步版本
	// （有记录才更新，不给内置组件凭空造「市场可卸载」资格）
	st := a.loadUpdateBlockState()
	if st.Applied == nil {
		st.Applied = map[string]string{}
	}
	appliedIDs := make([]string, 0, len(applied))
	for _, item := range applied {
		if i := strings.Index(item, "→"); i > 0 {
			appliedIDs = append(appliedIDs, item[:i])
			st.Applied[item[:i]] = blocks[item[:i]].Version
		}
	}
	_ = a.saveUpdateBlockState(st)
	recs := a.loadMarketRecs()
	for _, id := range appliedIDs {
		if _, has := recs["component:"+id]; has {
			_ = a.saveMarketRec("component", id, marketInstallRec{
				Version: blocks[id].Version, Key: id,
				InstalledAt: time.Now().Format(time.RFC3339),
			})
		}
	}
	a.broadcast(Event{Type: "components_updated", Title: strings.Join(applied, "、")})
}

// applyComponentBlock 应用一个组件块：没有暂存就先下载校验解压到暂存区，然后
// 试着整目录替换。
//
// 替换不成就**不硬来**：把原因记进 pending 记账、返回 errComponentStaged，旧版
// 组件与它的 worker/输入法进程一根手指头都不碰，等下次主程序启动时落地。为什么
// 不「杀进程换完再拉起来」：语音组件的听写 worker 与独立输入法正被用户使用，
// 杀了就是打断用户（2026-11-16 用户口径：先等着，重启跟着更新就行）。
func (a *App) applyComponentBlock(id string, b updateBlock, rel releaseInfo, sourceURL string) error {
	if strings.ContainsAny(id, `\/:*?"<>|`) || id == "." || id == ".." || id == userComponentsSubdir {
		return fmt.Errorf("组件 id 不能当目录名: %s", id)
	}
	// 已暂存同一版（或更新）：本轮什么都不做——不重复下载、不重复试替换，等
	// 下次启动一次性落地。每轮轮询都重下几百兆语音包是不可接受的。
	st := a.loadUpdateBlockState()
	stageDir := a.pendingComponentDir(id)
	if p, ok := st.ComponentsPending[id]; ok {
		if dirExists(p.Dir) && versionCompare(p.Version, b.Version) >= 0 {
			return &errComponentStaged{ID: id, Version: p.Version, Reason: p.Reason}
		}
		// 清单又发新版（或暂存被清掉了）：旧暂存作废，重新下一份
		_ = os.RemoveAll(stageDir)
		delete(st.ComponentsPending, id)
		if err := a.saveUpdateBlockState(st); err != nil {
			return err
		}
	}
	// 即将开始下载（此前可能有暂存命中直达这里——段没起也没关系，钩子幂等）
	a.transferSegStart(id)
	if _, err := a.stageComponentBlock(id, b, rel, sourceURL); err != nil {
		return err
	}
	// 字节已收齐校验过，进入换位落盘（传输进度条的「安装中」态）
	a.transferSegApplying(id)
	// mac：组件目录在数据区（可写），worker 不占目录——py worker 不杀就会
	// 带着旧代码一直服务到死。换位前先停该组件的全部 worker，下次请求
	// Bridge.get 按需重启即用新版本（此刻已下载校验完、马上换位，服务中断
	// 窗口最短；换位失败回滚后 worker 重启照样用旧目录，无损）。Windows 保持
	// 原行为不动：换不成自动暂存、下次启动落地。
	if isDarwinRuntime && a.Bridge != nil {
		a.Bridge.KillComponent(id)
	}
	dst := filepath.Join(a.Components.BuiltinDir(), id)
	if err := replaceComponentDir(dst, stageDir); err != nil {
		reason := componentBusyReason(err)
		st = a.loadUpdateBlockState()
		if st.ComponentsPending == nil {
			st.ComponentsPending = map[string]pendingComponentBlock{}
		}
		st.ComponentsPending[id] = pendingComponentBlock{
			Version: b.Version, File: b.File, SHA256: b.SHA256, Dir: stageDir,
			At: time.Now().Format(time.RFC3339), Reason: reason,
		}
		if serr := a.saveUpdateBlockState(st); serr != nil {
			return fmt.Errorf("暂存记账写盘失败: %v（替换失败原因：%s）", serr, reason)
		}
		return &errComponentStaged{ID: id, Version: b.Version, New: true, Reason: reason}
	}
	// 换成了：暂存区（已被改名用掉或复制过）与 pending 记账一起清掉
	_ = os.RemoveAll(stageDir)
	st = a.loadUpdateBlockState()
	if _, ok := st.ComponentsPending[id]; ok {
		delete(st.ComponentsPending, id)
		_ = a.saveUpdateBlockState(st)
	}
	a.Components.Rescan()
	if _, ok := a.Components.Manifest(id); !ok {
		return fmt.Errorf("组件更新后未被识别（manifest.json 异常）")
	}
	return nil
}

// pendingComponentDir 组件暂存区目录（data/updates/pending/<id>）：解压好的
// 组件根就放这儿，等下次启动搬进 组件/。
func (a *App) pendingComponentDir(id string) string {
	return filepath.Join(a.Cfg.DataDir, "updates", "pending", id)
}

// stageComponentBlock 下载 → 校验 → 解压 → 找根 → 校验 manifest → 落到暂存区，
// 返回暂存目录（组件根，内含 manifest.json）。
func (a *App) stageComponentBlock(id string, b updateBlock, rel releaseInfo, sourceURL string) (string, error) {
	url := findReleaseAssetURL(rel.Assets, b.File, sourceURL)
	if url == "" {
		return "", fmt.Errorf("附件里找不到 %s", b.File)
	}
	zipPath, cleanup, err := a.downloadUpdateFile(url, b.SHA256)
	if err != nil {
		return "", err
	}
	defer cleanup()
	tmp, err := os.MkdirTemp("", "jxcomp-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	if err := unzip(zipPath, tmp); err != nil {
		return "", fmt.Errorf("解压失败: %w", err)
	}
	root, err := findRootWith(tmp, "manifest.json")
	if err != nil {
		return "", err
	}
	var m ComponentManifest
	if data, err := os.ReadFile(filepath.Join(root, "manifest.json")); err != nil || json.Unmarshal(data, &m) != nil {
		return "", fmt.Errorf("包里没有合法的 manifest.json")
	}
	if strings.TrimSpace(m.ID) != id {
		return "", fmt.Errorf("包内组件 id（%s）与清单条目（%s）不一致", m.ID, id)
	}
	dst := a.pendingComponentDir(id)
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return "", err
	}
	if err := os.RemoveAll(dst); err != nil {
		return "", fmt.Errorf("清旧暂存失败: %w", err)
	}
	// 解压临时目录与暂存区多半同卷：直接改名省一次几百兆的拷贝，跨卷退回复制
	if err := os.Rename(root, dst); err != nil {
		if cerr := copyDir(root, dst); cerr != nil {
			return "", fmt.Errorf("暂存组件包失败: %w", cerr)
		}
	}
	return dst, nil
}

// replaceComponentDir 用 src 目录内容整体替换 dst：
//  1. 先把旧目录改名挪开——Windows 上目录里有打开的句柄就挪不动，这时替换当场
//     作废、旧目录分毫未损，调用方据此判定「被占用」走暂存待启动路；
//  2. 再把 src 落到 dst（同卷直接改名，跨卷退回复制），失败回滚挪开的旧目录；
//  3. 清掉挪开的旧目录（仍被占用就留着，启动时由 cleanupComponentAsideDirs 收）。
//
// 刻意不做「先 RemoveAll 再复制」：删到一半失败会把旧组件留成半残——2026-11-14
// 的 voice 就是这么坏的（目录被删空、manifest 还在，组件直接消失，日志里只剩
// 「asr.log 被占用」）。改名只动目录项，失败也不会破坏任何文件。
func replaceComponentDir(dst, src string) error {
	aside := ""
	if dirExists(dst) {
		clearReadonlyTree(dst)
		aside = fmt.Sprintf("%s.old-%d", dst, time.Now().Unix())
		if err := os.Rename(dst, aside); err != nil {
			return fmt.Errorf("旧组件目录挪不开: %w", err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		if aside != "" {
			_ = os.Rename(aside, dst)
		}
		return err
	}
	var err error
	if rerr := os.Rename(src, dst); rerr != nil {
		err = copyDir(src, dst)
	}
	if err != nil {
		_ = os.RemoveAll(dst)
		if aside != "" {
			_ = os.Rename(aside, dst) // 回滚：老版本重新就位，别让组件凭空消失
		}
		return fmt.Errorf("写入新组件文件失败: %w", err)
	}
	if aside != "" {
		_ = os.RemoveAll(aside)
	}
	return nil
}

// componentBusyReason 把替换失败的原因说人话：Windows 的占用报错原文（The process
// cannot access the file because it is being used by another process / 拒绝访问）
// 用户看不懂，状态里要能一眼分清是「被占用」还是别的原因。
func componentBusyReason(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.ToLower(err.Error())
	for _, k := range []string{"being used by another process", "process cannot access",
		"sharing violation", "lock violation", "拒绝访问", "另一个进程", "正被占用"} {
		if strings.Contains(msg, strings.ToLower(k)) {
			return "组件文件正被运行中的进程占用，关掉软件后会自动更新"
		}
	}
	return err.Error()
}

// errComponentStaged 组件包已下载暂存、等下次主程序启动时落地。不是失败：调用方
// 据此既不记错误也不广播失败，New 表示本轮刚下载暂存（false = 之前已暂存，本轮
// 什么都没做）。
type errComponentStaged struct {
	ID      string
	Version string
	New     bool
	Reason  string
}

func (e *errComponentStaged) Error() string {
	if e.New {
		return fmt.Sprintf("组件 %s %s 已下载暂存，下次启动软件时自动更新（%s）", e.ID, e.Version, e.Reason)
	}
	return fmt.Sprintf("组件 %s %s 已在暂存区等下次启动更新", e.ID, e.Version)
}

// ApplyPendingComponentBlocks 启动时落地「运行中被占用」的组件暂存包。
//
// 调用点必须在任何组件 worker 与语音输入法进程起来之前（NewApp 里 InitComponents
// 之后、Bridge 创建之前）：此刻组件目录没有任何进程占用，替换一次就成。失败不
// 阻断启动——记账保留，下次启动再试，日志里留原因。
func (a *App) ApplyPendingComponentBlocks() {
	st := a.loadUpdateBlockState()
	if len(st.ComponentsPending) == 0 {
		return
	}
	ids := make([]string, 0, len(st.ComponentsPending))
	for id := range st.ComponentsPending {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	changed := false
	for _, id := range ids {
		p := st.ComponentsPending[id]
		if !dirExists(p.Dir) {
			log.Printf("[更新] 组件 %s 的暂存包已不在（%s），取消待更新记账", id, p.Dir)
			delete(st.ComponentsPending, id)
			changed = true
			continue
		}
		// 本机已是同版或更新（完整安装包覆盖安装 / 用户手动装过）、或这个 id 现在
		// 是用户组件（组件/user）：暂存包作废，只清账
		if m, ok := a.Components.Manifest(id); ok {
			if !a.Components.IsBuiltin(id) {
				log.Printf("[更新] 组件 %s 现在是用户组件，丢弃内置暂存包", id)
				_ = os.RemoveAll(p.Dir)
				delete(st.ComponentsPending, id)
				changed = true
				continue
			}
			if versionCompare(m.Version, p.Version) >= 0 {
				log.Printf("[更新] 组件 %s 本机已是 %s（暂存的是 %s），清掉暂存包", id, m.Version, p.Version)
				_ = os.RemoveAll(p.Dir)
				delete(st.ComponentsPending, id)
				changed = true
				continue
			}
		}
		dst := filepath.Join(a.Components.BuiltinDir(), id)
		if err := replaceComponentDir(dst, p.Dir); err != nil {
			log.Printf("[更新] 组件 %s 暂存包启动应用失败（保留，下次启动再试）: %v", id, err)
			continue
		}
		delete(st.ComponentsPending, id)
		if st.Applied == nil {
			st.Applied = map[string]string{}
		}
		st.Applied[id] = p.Version
		changed = true
		_ = os.RemoveAll(p.Dir)
		log.Printf("[更新] 组件 %s 已按暂存包更新到 %s（启动时落地，无进程占用）", id, p.Version)
	}
	if changed {
		_ = a.saveUpdateBlockState(st)
		a.Components.Rescan()
	}
	cleanupComponentAsideDirs(a.Components.BuiltinDir())
}

// cleanupComponentAsideDirs 清掉历史上替换组件时改名让路留下的 <id>.old-<时间戳>
// 目录（旧版注释说「下次启动再清」，此前其实没人清）。
func cleanupComponentAsideDirs(root string) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || !strings.Contains(e.Name(), ".old-") {
			continue
		}
		p := filepath.Join(root, e.Name())
		if err := os.RemoveAll(p); err != nil {
			log.Printf("[更新] 组件旧目录残留清不掉（下次启动再试）: %s", p)
		}
	}
}

// clearReadonlyTree 递归去掉只读位：Windows 上带只读属性的文件删不掉，
// os.RemoveAll 会整块失败（同步工具、解压器、杀软都可能给组件文件打上只读）。
func clearReadonlyTree(dir string) {
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if info.Mode().Perm()&0200 == 0 {
			_ = os.Chmod(p, 0644)
		}
		return nil
	})
}

/* ---------- HTTP：手动入口 ---------- */

// handleUpdateCheck POST /api/update/check：立即触发一次更新检查（不等每小时
// 轮询）。检查在后台跑（含大块下载），响应只是「已开始」；结果经事件流与
// /api/status 到达。
func (a *App) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	url := darwinUpdateChannel(strings.TrimSpace(a.Cfg.UpdateURL))
	if url == "" || url == "off" {
		writeErr(w, http.StatusBadRequest, "更新检查已关闭（更新检查源为 off）")
		return
	}
	go a.checkUpdateOnce(url)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "checking": true})
}

// handleUpdateRestart POST /api/update/restart：engine 已交换待生效时，拉起
// 重启助手并整体退出（助手等本进程退出后按原启动参数拉起新 exe）。
func (a *App) handleUpdateRestart(w http.ResponseWriter, r *http.Request) {
	st := a.loadUpdateBlockState()
	if st.EnginePending == "" || versionCompare(st.EnginePending, appVersion) <= 0 {
		writeErr(w, http.StatusBadRequest, "当前没有待重启生效的更新")
		return
	}
	if err := spawnRestartHelper(a, st); err != nil {
		writeErr(w, http.StatusInternalServerError, "重启助手启动失败: "+err.Error())
		return
	}
	log.Printf("[更新] 立即重启以应用 %s（旧进程即将退出，助手接力）", st.EnginePending)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	// 给响应留出送达时间再退（桌面窗口关闭同款路径：会话在 SQLite，孤儿有补扫兜底）
	go func() {
		time.Sleep(800 * time.Millisecond)
		os.Exit(0)
	}()
}
