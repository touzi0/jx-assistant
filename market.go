package main

// 技能/组件/插件市场（客户端半边）：从市场服务器（jxai-server，独立仓库 D:\智能体工作区\jxaiserver）拉
// 清单，一键安装/更新/卸载，按类型路由到三套既有体系：
//
//	skill     → addUserSkill / deleteUserSkill（技能/user/<id>/；更新=先删再装）
//	component → 组件/<id>/ 落盘 + Components.Rescan（前端随后 CX.refresh 热加载）
//	plugin    → ccplugin 体系的 ccInstallFromPath / Uninstall（市场归属名 jx-market）
//
// 安装记账 data/market_installed.json：技能与组件本体没有可靠的版本来源，
// 安装时记账是「已装版本 / 可更新」判定的唯一事实；插件的版本以 ccplugin
// 安装记录为准。市场地址在 config.marketURL（设置页「网络」分区填写），
// 未配置时返回建议值（与中继网关同 host 时市场就在同一台 jxai-server 上）。
//
// 与服务端的协议契约（两侧文件头注释为准，改动需同步）：
//   - 清单 GET /market/manifest.json（匿名只读，60s 缓存）；
//   - 下载 GET /market/items/<type>/<id>/<ver>.zip；安装成功后 POST /api/market/report-install；
//   - 全部请求带 X-Jxai-User 头（值=发布者姓名，没设就不带）——服务端用它记
//     下载/安装明细（market_events.jsonl）与条目归属 owner；
//   - 发布/下架见 market_publish.go（用户端点 /api/market/publish、/api/market/unpublish，
//     这两个端点除 X-Jxai-User 外还带 X-Jxai-Device 设备头——服务端三要素审计
//     「用户名+设备名+IP」，缺设备头 403；归属校验在服务端；下架=进服务端回收站）；
//   - 更新申请（2026-12「人人可发布更新」）：非本人条目的上传由服务端转成更新申请
//     （响应 request:{…}），GET /api/market/requests 拉本人提交过的申请（市场页
//     「我的申请」页签）；清单版本低于本机记账版本 = 服务端回滚/撤回，客户端跟着退。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// marketPluginHome 市场安装的 Claude 插件归属的市场名（安装键 name@jx-market；
// 服务端发布插件时条目 id 即 ccSanitizeName(plugin 名)，两端键对齐）。
const marketPluginHome = "jx-market"

type marketEntryIn struct { // 服务器清单条目
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Version     string   `json:"version"`
	Description string   `json:"description"`
	Tags        []string `json:"tags"`
	Zip         string   `json:"zip"`
	SHA256      string   `json:"sha256"`
	Size        int64    `json:"size"`
	// Owner 上传者（jxai-server 从 X-Jxai-User 头记录并回传）。归属校验在
	// 服务端（发布/下架都由它判「只能动自己发的」）；客户端拿它与本机发布者
	// 姓名比对只是为了决定显不显示「更新发布 / 删除」按钮（纯 UX，不是安全边界）。
	// 老条目为空 → 谁的卡片上都没有管理按钮。
	Owner string `json:"owner,omitempty"`
	// Changelog / PublishedBy 本版的更新说明与实际发布人（jxai-server 2026-12 随清单下发，
	// 老服务器没有）。归属 owner 不变时 publishedBy 表示「这一版是谁贡献的」（更新申请
	// 被管理员批准后发布的包）——卡片上与 owner 不同才显示「最近贡献」。
	Changelog   string `json:"changelog,omitempty"`
	PublishedBy string `json:"publishedBy,omitempty"`
}

type marketManifestIn struct {
	Name       string          `json:"name"`
	UpdatedAt  string          `json:"updatedAt"`
	Skills     []marketEntryIn `json:"skills"`
	Components []marketEntryIn `json:"components"`
	Plugins    []marketEntryIn `json:"plugins"`
	Mcps       []marketEntryIn `json:"mcps"`
}

// marketEntryOut 清单条目 + 本机安装态（前端渲染用）。
type marketEntryOut struct {
	marketEntryIn
	Installed        bool   `json:"installed"`
	InstalledVersion string `json:"installedVersion,omitempty"`
	Update           bool   `json:"update"`
	// BuiltIn 只对组件有意义：该 id 在本机是内置组件（随包分发、随静默更新
	// 升级）。前端据此不给「安装/卸载」（市场不该覆盖内置组件），只提示去
	// 设置 → 组件 关开关。
	BuiltIn bool `json:"builtin,omitempty"`
	// Mine 条目归属 owner 等于本机发布者姓名（纯 UX：决定卡片显示「发布更新」还是
	// 「提交更新」；真正的分流在服务端——它按 用户名+设备 双因子判创建者，不是本人
	// 的一律转成更新申请，客户端判错了也只是按钮文案不同，服务端消息会说明结果）。
	Mine bool `json:"mine,omitempty"`
	// CanRequest 可提交更新申请：已安装、非本人条目、清单带版本号（申请要基于一个市场
	// 版本提出）。四类一致（MCP 2026-12-14 补上客户端上传后也走同一条更新申请）。
	CanRequest bool `json:"canRequest,omitempty"`
	// Downgrade 清单版本低于本机记账版本（服务端回滚/撤回后清单指回旧版）：客户端要
	// 跟着退，按钮文案显示「回退」而不是「更新」。版本号不是 SemVer 时比不出方向，按升级处理。
	Downgrade bool `json:"downgrade,omitempty"`
}

// marketRequestOut 我提交的更新申请（透传服务端 GET /api/market/requests；字段名以
// jxai-server marketrequest.go 为准，改动需同步）。目标条目 id 的字段名是 item
// （避免与申请自身的 id 撞名）。status ∈ pending / approved / rejected / merged / superseded。
type marketRequestOut struct {
	ID               int    `json:"id"`
	Type             string `json:"type"`
	Item             string `json:"item"`
	Name             string `json:"name"`
	BaseVersion      string `json:"baseVersion"`
	ProposedVersion  string `json:"proposedVersion"`
	Status           string `json:"status"`
	Message          string `json:"message"`
	Reason           string `json:"reason"`
	ResultingVersion string `json:"resultingVersion"`
	CreatedAt        string `json:"createdAt"`
	ReviewedAt       string `json:"reviewedAt"`
}

// marketMe 本机发布者身份（用于前端显隐「更新发布 / 删除」按钮的 UX 比对；
// 真正的归属校验在服务端，见 X-Jxai-User 头与 market_publish.go）。
type marketMe struct {
	Name string `json:"name"`
}

type marketView struct {
	Configured bool             `json:"configured"`
	URL        string           `json:"url,omitempty"`
	Name       string           `json:"name,omitempty"`
	Suggested  string           `json:"suggested,omitempty"` // 未配置时的建议值（中继网关同 host）
	Me         *marketMe        `json:"me,omitempty"`        // 本机发布者身份（空=还没设置姓名，前端不显示发布者管理按钮）
	Error      string           `json:"error,omitempty"`
	UpdatedAt  string           `json:"updatedAt,omitempty"`
	Skills     []marketEntryOut `json:"skills"`
	Components []marketEntryOut `json:"components"`
	Plugins    []marketEntryOut `json:"plugins"`
	Mcps       []marketEntryOut `json:"mcps"`
	// Requests 本机发布者提交过的更新申请（市场页「我的申请」页签；服务端旁路接口，
	// 拉不到就是空数组——不拖垮市场页）。
	Requests []marketRequestOut `json:"requests"`
}

type marketInstallRec struct {
	Version     string `json:"version"`
	Key         string `json:"key,omitempty"` // plugin: name@market；component: 组件目录名；skill: 技能 id
	InstalledAt string `json:"installedAt"`
	// SHA256 装时记下清单里的包哈希：后续「本机内容被改过」检测的基线（本期只记账，
	// 不做检测——技能目录算不出稳定哈希）。
	SHA256 string `json:"sha256,omitempty"`
}

type marketCacheEntry struct {
	url string
	at  time.Time
	man *marketManifestIn
}

var (
	marketHTTPClient     = newCompanyHTTPClient(15 * time.Second)
	marketDownloadClient = newCompanyHTTPClient(5 * time.Minute)
)

func (a *App) marketRecsPath() string { return filepath.Join(a.Cfg.DataDir, "market_installed.json") }

func (a *App) loadMarketRecs() map[string]marketInstallRec {
	a.marketMu.Lock()
	defer a.marketMu.Unlock()
	recs := map[string]marketInstallRec{}
	data, err := os.ReadFile(a.marketRecsPath())
	if err == nil {
		_ = json.Unmarshal(data, &recs)
	}
	return recs
}

func (a *App) saveMarketRec(typ, id string, rec marketInstallRec) error {
	a.marketMu.Lock()
	defer a.marketMu.Unlock()
	recs := map[string]marketInstallRec{}
	data, err := os.ReadFile(a.marketRecsPath())
	if err == nil {
		_ = json.Unmarshal(data, &recs)
	}
	recs[typ+":"+id] = rec
	out, err := json.MarshalIndent(recs, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(a.Cfg.DataDir, 0755); err != nil {
		return err
	}
	return writeFileAtomic(a.marketRecsPath(), out)
}

func (a *App) removeMarketRec(typ, id string) {
	a.marketMu.Lock()
	defer a.marketMu.Unlock()
	recs := map[string]marketInstallRec{}
	data, err := os.ReadFile(a.marketRecsPath())
	if err == nil {
		_ = json.Unmarshal(data, &recs)
	}
	if _, ok := recs[typ+":"+id]; !ok {
		return
	}
	delete(recs, typ+":"+id)
	if out, err := json.MarshalIndent(recs, "", "  "); err == nil {
		_ = writeFileAtomic(a.marketRecsPath(), out)
	}
}

// marketManifestURL 市场地址规范化（2026-11-03 用户口径）：设置里只填服务器地址
// （域名/IP + 端口，如 https://jxaizz.com:2227），路径后缀由程序自动拼——
// /market/manifest.json；已带后缀或反代子路径（如 /jxai）的旧值原样兼容。
func marketManifestURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return raw
	}
	path := strings.TrimRight(u.Path, "/")
	for _, suf := range []string{"/market/manifest.json", "/market"} {
		if strings.HasSuffix(path, suf) { // 只剥一层：基地址上不该叠两层后缀
			path = strings.TrimRight(strings.TrimSuffix(path, suf), "/")
			break
		}
	}
	return u.Scheme + "://" + u.Host + path + "/market/manifest.json"
}

// fetchMarketManifest 拉市场清单（60s 缓存；force 用于安装前取最新）。带上
// 身份头（设置了发布者姓名时）——服务端把它记进下载/安装明细（events.go）。
func (a *App) fetchMarketManifest(rawURL string, force bool) (*marketManifestIn, error) {
	rawURL = marketManifestURL(rawURL)
	a.marketMu.Lock()
	if !force && a.marketCache.man != nil && a.marketCache.url == rawURL &&
		time.Since(a.marketCache.at) < time.Minute {
		m := a.marketCache.man
		a.marketMu.Unlock()
		return m, nil
	}
	a.marketMu.Unlock()
	req, err := a.marketRequest(context.Background(), http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := marketHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return nil, err
	}
	var m marketManifestIn
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("清单不是合法 JSON: %w", err)
	}
	a.marketMu.Lock()
	a.marketCache = marketCacheEntry{url: rawURL, at: time.Now(), man: &m}
	a.marketMu.Unlock()
	return &m, nil
}

// marketZipURL 清单里的 zip 路径是绝对路径（/market/items/...），拼上清单 URL
// 的 origin；也兼容清单直接写完整 URL 的情况。
func marketZipURL(baseURL, zipPath string) (string, error) {
	if strings.HasPrefix(zipPath, "http://") || strings.HasPrefix(zipPath, "https://") {
		return zipPath, nil
	}
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("市场地址不合法: %s", baseURL)
	}
	return u.Scheme + "://" + u.Host + zipPath, nil
}

func marketEntriesOf(m *marketManifestIn, typ string) []marketEntryIn {
	switch typ {
	case "skill":
		return m.Skills
	case "component":
		return m.Components
	case "plugin":
		return m.Plugins
	case "mcp":
		return m.Mcps
	}
	return nil
}

func marketTypeOK(t string) bool {
	return t == "skill" || t == "component" || t == "plugin" || t == "mcp"
}

/* ---------- 视图：清单 + 本机安装态 ---------- */

// marketMe 本机发布者身份（姓名为空 = 还没设置：前端不显示发布者管理按钮，
// 发布请求也会在本地被拦下先提示补姓名；重名视同同一人——真凭证上线前过渡）。
func (a *App) marketMe() *marketMe {
	name := strings.TrimSpace(a.Cfg.PublisherName)
	if name == "" {
		return nil
	}
	return &marketMe{Name: name}
}

func (a *App) buildMarketView() marketView {
	v := marketView{Skills: []marketEntryOut{}, Components: []marketEntryOut{}, Plugins: []marketEntryOut{}, Mcps: []marketEntryOut{}, Requests: []marketRequestOut{}, Me: a.marketMe()}
	raw := strings.TrimSpace(a.Cfg.MarketURL)
	if raw == "" {
		if a.Cfg.RemoteAccess.Host != "" && a.Cfg.RemoteAccess.Port > 0 {
			v.Suggested = fmt.Sprintf("https://%s:%d",
				a.Cfg.RemoteAccess.Host, a.Cfg.RemoteAccess.Port)
		}
		return v
	}
	v.Configured = true
	v.URL = raw
	man, err := a.fetchMarketManifest(raw, false)
	if err != nil {
		v.Error = fmt.Sprintf("市场清单获取失败: %v", err)
		return v
	}
	v.Name, v.UpdatedAt = man.Name, man.UpdatedAt
	recs := a.loadMarketRecs()
	v.Skills = a.decorateEntries("skill", man.Skills, recs)
	v.Components = a.decorateEntries("component", man.Components, recs)
	v.Plugins = a.decorateEntries("plugin", man.Plugins, recs)
	v.Mcps = a.decorateEntries("mcp", man.Mcps, recs)
	v.Requests = a.fetchMyRequests(raw)
	return v
}

// fetchMyRequests 拉本机发布者提交过的更新申请（GET /api/market/requests，身份头同
// 发布）。旁路数据：没设发布者姓名 / 老服务端没这个端点（404）/ 网络失败，一律
// 静默为空数组——市场页不能因为「我的申请」拉不到就打不开。
func (a *App) fetchMyRequests(rawURL string) []marketRequestOut {
	out := []marketRequestOut{}
	if a.marketUser() == "" {
		return out
	}
	origin, err := marketOrigin(rawURL)
	if err != nil {
		return out
	}
	req, err := a.marketRequest(context.Background(), http.MethodGet, origin+"/api/market/requests", nil)
	if err != nil {
		return out
	}
	resp, err := marketHTTPClient.Do(req)
	if err != nil {
		return out
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return out
	}
	var body struct {
		Requests []marketRequestOut `json:"requests"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&body) == nil && len(body.Requests) > 0 {
		out = body.Requests
	}
	return out
}

func (a *App) decorateEntries(typ string, in []marketEntryIn, recs map[string]marketInstallRec) []marketEntryOut {
	out := make([]marketEntryOut, 0, len(in))
	me := a.marketUser()
	for _, e := range in {
		o := marketEntryOut{marketEntryIn: e}
		rec, hasRec := recs[typ+":"+e.ID]
		switch typ {
		case "skill":
			if userDir, err := a.userSkillsDir(); err == nil {
				o.Installed = dirExists(filepath.Join(userDir, sanitizeSkillID(e.ID)))
			}
			if o.Installed {
				o.InstalledVersion = rec.Version
			}
		case "component":
			_, ok := a.Components.Manifest(e.ID)
			if !ok && hasRec {
				_, ok = a.Components.Manifest(rec.Key) // 发布方 -id 与组件清单 id 不一致时按记账找
			}
			o.Installed = ok
			o.BuiltIn = a.Components.IsBuiltin(e.ID) || (rec.Key != "" && a.Components.IsBuiltin(rec.Key))
			if o.Installed {
				o.InstalledVersion = rec.Version
			}
		case "plugin":
			st, ok := a.CCPlugins.stateOf(e.ID + "@" + marketPluginHome)
			if !ok && hasRec {
				st, ok = a.CCPlugins.stateOf(rec.Key)
			}
			o.Installed = ok && st != nil && st.Version != ""
			if o.Installed && st != nil {
				o.InstalledVersion = st.Version
				if !hasRec { // 手动装到 jx-market 名下的边角：没有记账时以实际版本兜底
					rec.Version = st.Version
				}
			}
		case "mcp":
			// 已装标记按来源（市场条目 id → source 标记）：条目里的全部连接器
			// 都注册自 market:<id> 即视为已装
			if a.MCPServers != nil {
				o.Installed = a.MCPServers.HasSource("market:" + e.ID)
			}
			if o.Installed {
				o.InstalledVersion = rec.Version
			}
		}
		o.Update = o.Installed && hasRec && rec.Version != "" && rec.Version != e.Version
		if o.Update {
			// 清单比本机低 = 服务端回滚/撤回了这一版，客户端跟着退（不可比的老版本号按升级处理）
			if c, ok := compareVersions(e.Version, rec.Version); ok && c < 0 {
				o.Downgrade = true
			}
		}
		o.Mine = me != "" && e.Owner == me
		o.CanRequest = o.Installed && !o.Mine && e.Version != ""
		out = append(out, o)
	}
	return out
}

/* ---------- 安装 ---------- */

// marketDownloadZip 下载包体到临时文件并校验 sha256（带身份头，服务端记下载
// 明细）；调用方用 cleanup 清理。
func (a *App) marketDownloadZip(zipURL string, e marketEntryIn) (zipPath string, cleanup func(), err error) {
	req, rerr := a.marketRequest(context.Background(), http.MethodGet, zipURL, nil)
	if rerr != nil {
		return "", nil, rerr
	}
	resp, err := marketDownloadClient.Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("下载失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", nil, fmt.Errorf("下载失败: HTTP %d", resp.StatusCode)
	}
	tmp, err := os.MkdirTemp("", "jxmkd-")
	if err != nil {
		return "", nil, err
	}
	fail := func(e error) (string, func(), error) {
		os.RemoveAll(tmp)
		return "", nil, e
	}
	zipPath = filepath.Join(tmp, "pkg.zip")
	f, err := os.Create(zipPath)
	if err != nil {
		return fail(err)
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, 500<<20))
	f.Close()
	if err != nil {
		return fail(fmt.Errorf("下载写入失败: %w", err))
	}
	if e.SHA256 != "" && !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), e.SHA256) {
		return fail(fmt.Errorf("包校验失败（sha256 不符，下载可能不完整或被篡改）"))
	}
	return zipPath, func() { os.RemoveAll(tmp) }, nil
}

// findRootWith 在解压目录里找包含目标文件的根（根上或唯一子目录）。
// __MACOSX（ditto 塞进 zip 的 AppleDouble 资源叉目录）不算业务子目录——
// 不忽略它会把「唯一子目录」判定顶掉，根部永远找不到（实测 2026-12-13：
// ditto --sequesterRsrc 打的 mac 运行时包被 darwinRuntimeBlockReject 拒掉，
// 原因就是 __MACOSX 与 _runtime 并列）。
func findRootWith(dir, file string) (string, error) {
	if _, err := os.Stat(filepath.Join(dir, file)); err == nil {
		return dir, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	subs := []string{}
	for _, en := range entries {
		if en.IsDir() && !strings.HasPrefix(en.Name(), ".") && en.Name() != "__MACOSX" {
			subs = append(subs, en.Name())
		}
	}
	if len(subs) == 1 {
		sub := filepath.Join(dir, subs[0])
		if _, err := os.Stat(filepath.Join(sub, file)); err == nil {
			return sub, nil
		}
	}
	return "", fmt.Errorf("压缩包里找不到 %s（需在根部或其唯一子目录里）", file)
}

// installMarketSkillZip 装一个市场技能 zip 到 技能/user/<id>/（手动安装与
// autoUpdateMarketItems 共用；zip 由调用方经 marketDownloadZip 过 sha256 校验）。
// 更新走「新版先装到旁边、再两次换名」：解压与复制全在 技能/user/.<id>.new 里做完
// （期间旧版原位可用），然后 旧目录→.<id>.bak、.new→<id>、删 .bak，任一步失败都
// 把旧目录换回来——「技能不在位」的窗口从整段解压缩缩到两次 rename，无人值守的
// 自动更新不会让技能在复制途中消失；进程若恰好在两次换名之间被杀，下次 listSkills
// 发现「<id> 不在、.<id>.bak 在」会自动还原（recoverInterruptedSkillUpdates）。
func (a *App) installMarketSkillZip(entry marketEntryIn, zipPath string) (*userSkillEntry, error) {
	skillID := sanitizeSkillID(entry.ID)
	if skillID == "" || builtinSkillIDs[skillID] {
		return nil, fmt.Errorf("%s 不能作为市场技能 id（为空或与自带技能重名）", skillID)
	}
	userDir, err := a.userSkillsDir()
	if err != nil {
		return nil, err
	}
	root, tmp, err := extractSkillZip(zipPath)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	// 内容体检（与手动安装口 addUserSkill 同一份判定）：空 SKILL.md / 只有 frontmatter
	// 的包进来「列表没描述、read_skill 读不出」，在落位前拦下
	if raw, err := os.ReadFile(filepath.Join(root, "SKILL.md")); err != nil {
		return nil, fmt.Errorf("SKILL.md 读取失败: %w", err)
	} else if err := checkSkillMDBody("SKILL.md", raw); err != nil {
		return nil, err
	}
	staging := filepath.Join(userDir, "."+skillID+".new")
	bak := filepath.Join(userDir, "."+skillID+".bak")
	_ = os.RemoveAll(staging)
	if err := copyDir(root, staging); err != nil {
		_ = os.RemoveAll(staging)
		return nil, fmt.Errorf("安装技能失败: %w", err)
	}
	if err := swapDir(staging, filepath.Join(userDir, skillID), bak); err != nil {
		return nil, err
	}
	fm := skillMeta(filepath.Join(userDir, skillID))
	return &userSkillEntry{
		ID: skillID, Name: fm.Name, DisplayName: fm.DisplayName, Version: fm.Version,
		Description: fm.Description, Enabled: true,
	}, nil
}

// swapDir 把暂存目录 staging 换到 dst：dst 已存在时先挪到 bak，再把 staging 改名到位，
// 最后删 bak；任一步失败都恢复到换名前的状态（旧目录在位、暂存清掉），调用方只需
// 处理一个 error。技能与用户组件的更新共用。
func swapDir(staging, dst, bak string) error {
	hadOld := dirExists(dst)
	if hadOld {
		_ = os.RemoveAll(bak)
		if err := os.Rename(dst, bak); err != nil {
			_ = os.RemoveAll(staging)
			return fmt.Errorf("挪开旧版本失败: %w", err)
		}
	}
	if err := os.Rename(staging, dst); err != nil {
		_ = os.RemoveAll(staging)
		if hadOld {
			_ = os.Rename(bak, dst) // 新版没落位：旧版换回来，技能不丢
		}
		return fmt.Errorf("新版落位失败（已保留旧版）: %w", err)
	}
	_ = os.RemoveAll(bak)
	return nil
}

// recoverInterruptedSkillUpdates 启动/扫描时的自愈：市场技能更新在「旧目录已挪到
// .<id>.bak、新版还没换名到位」之间被打断（断电/被杀），技能目录就空了——发现
// 「<id> 不在、.<id>.bak 在」就把备份换回去；复制到一半的 .<id>.new 残留直接清掉
// （没换名就不算装过）。entries 是调用方刚 ReadDir 的结果（省一次目录读）；动过
// 目录返回 true，调用方需重读。
func recoverInterruptedSkillUpdates(userDir string, entries []os.DirEntry) bool {
	changed := false
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || !strings.HasPrefix(name, ".") {
			continue
		}
		if strings.HasSuffix(name, ".new") {
			_ = os.RemoveAll(filepath.Join(userDir, name))
			changed = true
			continue
		}
		if !strings.HasSuffix(name, ".bak") {
			continue
		}
		id := strings.TrimSuffix(strings.TrimPrefix(name, "."), ".bak")
		if id == "" || dirExists(filepath.Join(userDir, id)) {
			continue
		}
		if err := os.Rename(filepath.Join(userDir, name), filepath.Join(userDir, id)); err == nil {
			log.Printf("[市场] 技能 %s 更新中断，已从备份还原", id)
			changed = true
		}
	}
	return changed
}

// 技能「在用」记账：read_skill 把某个用户技能的正文读进会话时记一笔时间——自动更新
// 据此延后：模型刚读了技能说明，接下来大概率正按它跑脚本，这时换目录会让脚本跑到
// 一半文件没了。只拦自动更新，手动点「更新」不拦。
const skillInUseWindow = 30 * time.Minute

var (
	skillUseMu sync.Mutex
	skillUseAt = map[string]time.Time{}
)

func (a *App) markSkillUsed(id string) {
	skillUseMu.Lock()
	skillUseAt[id] = time.Now()
	skillUseMu.Unlock()
}

func (a *App) skillRecentlyUsed(id string) bool {
	skillUseMu.Lock()
	defer skillUseMu.Unlock()
	at, ok := skillUseAt[id]
	return ok && time.Since(at) < skillInUseWindow
}

// installMarketComponent 把市场组件装进**用户组件区** 组件/user/<id>/ 并重扫；
// id 以组件自己的 manifest.id 为准（缺省用条目 id）。
// 两档分明：内置组件（组件/<id>）由程序携带、随静默更新热更新，市场不得覆盖
// ——同名一律拒绝，要停用去设置 → 组件 关开关；用户组件与主程序升级无关，
// 不进打包、不上 git、不参与热更新，装/卸/开关都在设置 → 组件 里。
func (a *App) installMarketComponent(e marketEntryIn, root string) (marketInstallRec, error) {
	id := ""
	var m ComponentManifest
	if data, err := os.ReadFile(filepath.Join(root, "manifest.json")); err == nil && json.Unmarshal(data, &m) == nil {
		id = strings.TrimSpace(m.ID)
	}
	if id == "" {
		id = e.ID
	}
	if strings.ContainsAny(id, `\/:*?"<>|`) || id == "." || id == ".." || id == userComponentsSubdir {
		return marketInstallRec{}, fmt.Errorf("组件 id 不能当目录名: %s", id)
	}
	if a.Components.IsBuiltin(id) {
		return marketInstallRec{}, fmt.Errorf("「%s」是内置组件（随包分发、随程序静默更新升级），不能从市场安装覆盖；不需要时在 设置 → 组件 里关掉开关", id)
	}
	// 先杀该组件的 worker：exe 形态的 worker 占着目录时 RemoveAll 直接失败，
	// py 形态会继续用旧代码服务到进程死亡——两种形态都先杀干净再换目录
	if a.Bridge != nil {
		a.Bridge.KillComponent(id)
	}
	// 新版先复制到旁边 .<id>.new（期间旧组件目录原位），再两次换名落位——与技能更新
	// 同一套 swapDir：复制失败旧组件不动，换名失败旧组件换回来（注册表扫目录时跳过
	// 点开头的目录，暂存目录不会被当成组件）
	dst := filepath.Join(a.Components.UserDir(), id)
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return marketInstallRec{}, err
	}
	staging := filepath.Join(a.Components.UserDir(), "."+id+".new")
	bak := filepath.Join(a.Components.UserDir(), "."+id+".bak")
	_ = os.RemoveAll(staging)
	if err := copyDir(root, staging); err != nil {
		_ = os.RemoveAll(staging)
		return marketInstallRec{}, fmt.Errorf("复制组件文件失败: %w", err)
	}
	if err := swapDir(staging, dst, bak); err != nil {
		return marketInstallRec{}, err
	}
	a.Components.Rescan()
	if _, ok := a.Components.Manifest(id); !ok {
		return marketInstallRec{}, fmt.Errorf("组件安装后未被识别（manifest.json 异常）")
	}
	return marketInstallRec{Version: e.Version, Key: id, InstalledAt: time.Now().Format(time.RFC3339), SHA256: e.SHA256}, nil
}

// uninstallMarketComponent 卸载用户组件区里的组件；内置组件不动（市场装不了
// 也就无从卸起，兜底再拒一次）。
func (a *App) uninstallMarketComponent(e marketEntryIn, rec marketInstallRec) error {
	id := rec.Key
	if id == "" {
		id = e.ID
	}
	if a.Components.IsBuiltin(id) {
		return fmt.Errorf("「%s」是内置组件，不能卸载；不需要时在 设置 → 组件 里关掉开关", id)
	}
	if _, ok := a.Components.Manifest(id); !ok {
		return nil // 已不在（手动删过）：直接收尾
	}
	if a.Bridge != nil {
		a.Bridge.KillComponent(id)
	}
	if err := a.Components.Remove(id); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

/* ---------- HTTP ---------- */

func (a *App) handleMarketView(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("refresh") == "1" && strings.TrimSpace(a.Cfg.MarketURL) != "" {
		_, _ = a.fetchMarketManifest(strings.TrimSpace(a.Cfg.MarketURL), true) // 市场页「刷新」：绕过 60s 缓存
	}
	writeJSON(w, 200, a.buildMarketView())
}

func (a *App) handleMarketInstall(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !marketTypeOK(body.Type) || strings.TrimSpace(body.ID) == "" {
		writeErr(w, 400, "需要 type（skill/component/plugin）与 id")
		return
	}
	raw := strings.TrimSpace(a.Cfg.MarketURL)
	if raw == "" {
		writeErr(w, 400, "未配置市场服务器（设置 · 网络访问 · 市场服务器）")
		return
	}
	man, err := a.fetchMarketManifest(raw, true) // 安装前取最新清单
	if err != nil {
		writeErr(w, 502, "市场清单获取失败: "+err.Error())
		return
	}
	var entry marketEntryIn
	found := false
	for _, e := range marketEntriesOf(man, body.Type) {
		if e.ID == body.ID {
			entry, found = e, true
			break
		}
	}
	if !found {
		writeErr(w, 404, fmt.Sprintf("市场里没有 %s %s", body.Type, body.ID))
		return
	}
	zipURL, err := marketZipURL(raw, entry.Zip)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	zipPath, cleanup, err := a.marketDownloadZip(zipURL, entry)
	if err != nil {
		writeErr(w, 502, err.Error())
		return
	}
	defer cleanup()

	var rec marketInstallRec
	resp := map[string]any{"ok": 1, "type": body.Type, "id": entry.ID, "name": entry.Name, "version": entry.Version}
	rec, extra, err := a.installMarketEntry(entry, body.Type, zipPath)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	for k, v := range extra {
		resp[k] = v
	}
	if err := a.saveMarketRec(body.Type, entry.ID, rec); err != nil {
		log.Printf("[市场] 安装记账落盘失败（安装本身已成功）: %v", err)
	}
	a.reportMarketInstall(raw, body.Type, entry) // 安装成功上报（失败静默，不影响安装结果）
	writeJSON(w, 200, resp)
}

// installMarketEntry 把一份已下载并校验过的包装进本机（四类共用）：手动「安装 /
// 更新」与每小时自动更新走的都是这一条——装法只有一份，四类不许各写一套。
// 返回安装记账与响应里额外要带的字段（技能条目 / 组件清单 / 插件 key / 注册的
// 连接器名）。zipPath 由调用方负责清理。
func (a *App) installMarketEntry(entry marketEntryIn, typ, zipPath string) (marketInstallRec, map[string]any, error) {
	extra := map[string]any{}
	now := func() string { return time.Now().Format(time.RFC3339) }
	switch typ {
	case "skill":
		ent, err := a.installMarketSkillZip(entry, zipPath)
		if err != nil {
			return marketInstallRec{}, nil, err
		}
		extra["skill"] = ent
		return marketInstallRec{Version: entry.Version, Key: ent.ID, InstalledAt: now(), SHA256: entry.SHA256}, extra, nil
	case "component":
		tmp, err := os.MkdirTemp("", "jxmkc-")
		if err != nil {
			return marketInstallRec{}, nil, err
		}
		defer os.RemoveAll(tmp)
		if err := unzip(zipPath, tmp); err != nil {
			return marketInstallRec{}, nil, fmt.Errorf("解压失败: %w", err)
		}
		root, err := findRootWith(tmp, "manifest.json")
		if err != nil {
			return marketInstallRec{}, nil, err
		}
		rec, err := a.installMarketComponent(entry, root)
		if err != nil {
			return marketInstallRec{}, nil, err
		}
		extra["components"] = a.Components.List()
		return rec, extra, nil
	case "plugin":
		key, err := a.CCPlugins.ccInstallFromPath(zipPath, marketPluginHome) // 安装器直接吃 zip
		if err != nil {
			return marketInstallRec{}, nil, err
		}
		extra["plugin"] = key
		return marketInstallRec{Version: entry.Version, Key: key, InstalledAt: now(), SHA256: entry.SHA256}, extra, nil
	case "mcp":
		// 解包读 mcp.json → 按行业三形态解析 → 注册为独立连接器（来源标
		// market:<条目id>，卸载按来源整组注销）。带文件的包（有 install-manifest.json）
		// 先把桥代码落位、建 venv 装依赖，再注册——mcp.json 里的相对路径所指的
		// 文件此刻已经存在（mcpinstall.go）；纯配置包这一步零动作。
		tmp, err := os.MkdirTemp("", "jxmkm-")
		if err != nil {
			return marketInstallRec{}, nil, err
		}
		defer os.RemoveAll(tmp)
		if err := unzip(zipPath, tmp); err != nil {
			return marketInstallRec{}, nil, fmt.Errorf("解压失败: %w", err)
		}
		root, err := findRootWith(tmp, "mcp.json")
		if err != nil {
			return marketInstallRec{}, nil, fmt.Errorf("包里缺少 mcp.json（不是有效的 MCP 连接器包）")
		}
		data, err := os.ReadFile(filepath.Join(root, "mcp.json"))
		if err != nil {
			return marketInstallRec{}, nil, err
		}
		defs, err := parseMCPServersDoc(data, entry.ID)
		if err != nil {
			return marketInstallRec{}, nil, err
		}
		// 先验配置再落文件：配置坏掉的包不该先花几分钟装依赖
		notes, err := a.MCPServers.InstallFromPackage(root)
		if err != nil {
			return marketInstallRec{}, nil, fmt.Errorf("连接器文件落位失败: %w", err)
		}
		names, err := a.MCPServers.UpsertFromDefs(defs, "market:"+entry.ID, entry.Name)
		if err != nil {
			return marketInstallRec{}, nil, err
		}
		extra["servers"] = names
		if len(notes) > 0 {
			extra["notes"] = notes // 带文件包装完的后续步骤（如 Blender 端装插件）
		}
		return marketInstallRec{Version: entry.Version, Key: strings.Join(names, ","), InstalledAt: now()}, extra, nil
	}
	return marketInstallRec{}, nil, fmt.Errorf("不支持的市场类型 %q", typ)
}

// reportMarketInstall 向市场服务器上报一次成功安装（POST /api/market/report-install，
// 身份头带发布者姓名）——服务端记 install 明细，与管理页的下载/安装统计对上。
// 上报失败只落日志：明细是旁路数据，不拖垮安装主链路。
func (a *App) reportMarketInstall(marketRawURL, typ string, e marketEntryIn) {
	if a.marketUser() == "" {
		return // 没设发布者姓名：服务端记不到人，省一次空跑
	}
	origin, err := marketOrigin(marketRawURL)
	if err != nil {
		return
	}
	payload, _ := json.Marshal(map[string]string{"type": typ, "id": e.ID, "version": e.Version})
	req, err := a.marketRequest(context.Background(), http.MethodPost, origin+"/api/market/report-install", bytes.NewReader(payload))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	go func() {
		resp, err := marketHTTPClient.Do(req)
		if err != nil {
			log.Printf("[市场] 安装上报失败（忽略）: %v", err)
			return
		}
		resp.Body.Close()
	}()
}

func (a *App) handleMarketUninstall(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !marketTypeOK(body.Type) || strings.TrimSpace(body.ID) == "" {
		writeErr(w, 400, "需要 type（skill/component/plugin）与 id")
		return
	}
	recs := a.loadMarketRecs()
	rec, hasRec := recs[body.Type+":"+body.ID]
	resp := map[string]any{"ok": 1}
	switch body.Type {
	case "skill":
		if err := a.deleteUserSkill(sanitizeSkillID(body.ID)); err != nil {
			writeErr(w, 400, err.Error())
			return
		}
	case "component":
		if !hasRec {
			writeErr(w, 400, "该组件不是市场安装的：内置组件只能开关（设置 → 组件），手动放入 组件/user/ 的组件在同一页删除")
			return
		}
		if err := a.uninstallMarketComponent(marketEntryIn{ID: body.ID}, rec); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		resp["components"] = a.Components.List()
	case "plugin":
		key := rec.Key
		if key == "" {
			key = body.ID + "@" + marketPluginHome
		}
		if err := a.CCPlugins.Uninstall(key); err != nil && !strings.Contains(err.Error(), "未安装") {
			writeErr(w, 400, err.Error())
			return
		}
	case "mcp":
		// 按来源整组注销（条目装进来的全部连接器一次撤下）
		names := a.MCPServers.RemoveBySource("market:" + body.ID)
		resp["removed"] = names
	}
	a.removeMarketRec(body.Type, body.ID)
	writeJSON(w, 200, resp)
}

/* ---------- 企业技能库 / AI 标准流程 / 组件 / 插件 / MCP 自动更新 ---------- */

// marketAutoMu 自动更新防重入：手动「立即检查更新」与每小时轮询同拍触发时
// 共享一轮（TryLock 跳过），避免同一内容被并发下载安装。
var marketAutoMu sync.Mutex

// marketItemInstalled 本机是否装着市场条目（自动更新只更新「装着的东西」，
// 手工删掉的不自动重装——与 decorateEntries 的判定口径一致）。
func (a *App) marketItemInstalled(typ string, e marketEntryIn, rec marketInstallRec) bool {
	switch typ {
	case "skill":
		userDir, err := a.userSkillsDir()
		return err == nil && dirExists(filepath.Join(userDir, sanitizeSkillID(e.ID)))
	case "component":
		if a.Components == nil || a.Components.IsBuiltin(e.ID) {
			return false // 内置组件随程序更新，市场不碰
		}
		if _, ok := a.Components.Manifest(e.ID); ok {
			return true
		}
		if rec.Key != "" {
			_, ok := a.Components.Manifest(rec.Key)
			return ok
		}
		return false
	case "plugin":
		if a.CCPlugins == nil {
			return false
		}
		if st, ok := a.CCPlugins.stateOf(e.ID + "@" + marketPluginHome); ok && st != nil && st.Version != "" {
			return true
		}
		if rec.Key != "" {
			st, ok := a.CCPlugins.stateOf(rec.Key)
			return ok && st != nil && st.Version != ""
		}
		return false
	case "mcp":
		return a.MCPServers != nil && a.MCPServers.HasSource("market:"+e.ID)
	}
	return false
}

// autoUpdateMarketItems 市场已装内容自动更新（**四类一致**：技能 / 组件 / 插件 /
// MCP）：checkUpdateOnce 每次检查客户端更新时顺带跑（每小时轮询、手动「立即检查」
// 同一条路）。对比市场最新清单与安装记账（market_installed.json），已装且记账
// 版本 ≠ 市场版本就自动下载新版覆盖安装——与手动点「更新」完全同一条链路
// （installMarketEntry：sha256 校验、装失败保留旧版、记账、上报服务端）。
// 逐个更新、失败只记日志：单个失败不拖垮其他，下一轮检查自然重试；本机自己
// 装的东西没有市场记账，天然不被触碰；市场不可达（如公司外用笔记本）也只是
// 静默跳过，不影响客户端更新检查本身。
//
// 唯一的类型差异是技能多一条「半小时内被用过就跳过」的护栏（怕改到正在跑的
// 技能）；组件的内置项由 marketItemInstalled 直接排除。
func (a *App) autoUpdateMarketItems() {
	if !marketAutoMu.TryLock() {
		return
	}
	defer marketAutoMu.Unlock()
	raw := strings.TrimSpace(a.Cfg.MarketURL)
	if raw == "" {
		return
	}
	man, err := a.fetchMarketManifest(raw, true)
	if err != nil {
		log.Printf("[市场] 已装内容更新检查失败（忽略，下轮再试）: %v", err)
		return
	}
	recs := a.loadMarketRecs()
	groups := []struct {
		typ  string
		list []marketEntryIn
	}{
		{"skill", man.Skills}, {"component", man.Components}, {"plugin", man.Plugins}, {"mcp", man.Mcps},
	}
	for _, g := range groups {
		for _, e := range g.list {
			rec, hasRec := recs[g.typ+":"+e.ID]
			if !hasRec || rec.Version == "" || rec.Version == e.Version {
				continue
			}
			if !a.marketItemInstalled(g.typ, e, rec) {
				continue // 记账在、本机已没有（手动删过）：不自动重装，等用户自己决定
			}
			if g.typ == "skill" && a.skillRecentlyUsed(e.ID) {
				log.Printf("[市场] 技能 %s 半小时内被用过，本轮不自动更新（下轮再试；手动更新不受限）", e.ID)
				continue
			}
			zipURL, err := marketZipURL(raw, e.Zip)
			if err != nil {
				log.Printf("[市场] %s %s 新版 %s 地址不合法（忽略）: %v", g.typ, e.ID, e.Version, err)
				continue
			}
			zipPath, cleanup, err := a.marketDownloadZip(zipURL, e)
			if err != nil {
				log.Printf("[市场] %s %s 新版 %s 下载失败（忽略，下轮再试）: %v", g.typ, e.ID, e.Version, err)
				continue
			}
			newRec, _, err := a.installMarketEntry(e, g.typ, zipPath)
			cleanup()
			if err != nil {
				log.Printf("[市场] %s %s 自动更新失败，已保留旧版 %s（下轮再试）: %v", g.typ, e.ID, rec.Version, err)
				continue
			}
			if err := a.saveMarketRec(g.typ, e.ID, newRec); err != nil {
				log.Printf("[市场] %s %s 更新记账落盘失败（更新本身已成功）: %v", g.typ, e.ID, err)
			}
			a.reportMarketInstall(raw, g.typ, e)
			// 清单版本比本机低 = 服务端回滚/撤回了这一版，日志写明是回退而不是升级
			if c, ok := compareVersions(e.Version, rec.Version); ok && c < 0 {
				log.Printf("[市场] %s %s 已按市场回退 %s → %s", g.typ, e.Name, rec.Version, e.Version)
			} else {
				log.Printf("[市场] %s %s 已自动更新 %s → %s", g.typ, e.Name, rec.Version, e.Version)
			}
		}
	}
}
