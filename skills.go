package main

// 技能（Skill）体系：文件类能力以「技能」形态组织——每个技能一个独立目录
// （SKILL.md 标准说明 + manifest.json 依赖清单 + scripts/ 脚本）。目录分两层：
//
//   - 只读源：随包分发的 技能/（.app 的 Contents/MacOS/技能、Windows 安装
//     目录旁的 技能/）。mac 装进 /Applications 后整棵只读——内置技能与
//     技能/_runtime 运行时基线都从这里**只读共享**（任务口径：运行时基线
//     不参与热更、永不改动）。
//   - 可写主目录（SkillsDir）：配置指定 > 可执行文件旁（可写时）> 数据目录
//     下的 技能/（安装目录只读时的落点）。用户技能（user/）、市场安装、
//     技能与运行时的热更新落点**只写这里**；读经 resolveSkillDir 合并两处，
//     同名可写优先（用户/热更版本覆盖包内基线）。
//
// 开发模式（仓库目录跑，exe 旁技能目录可写）主目录=仓库 技能/，一切照旧：
// 读写同目录、无只读源。浏览器/电脑操作与权限强相关，保持为组件不在此列。
//
// 运行环境自包含：技能一律使用随包分发的便携运行时（技能/_runtime/python），
// 不探测、不依赖用户机器上的系统 Python——面向非编程用户，发行包必须
// 自带全部运行时与依赖，安装即离线全功能。开发目录缺 _runtime 时首次
// 使用联网装配一次（下载 embeddable Python + 镜像装 wheel），此后离线
// 可用；打包脚本会校验运行时依赖齐全，缺一不出包。
// 技能母本内嵌在可执行文件里（_runtime 因下划线前缀被 go:embed 天然排除），
// 主目录与只读源都没有技能目录时（裸 exe 形态）首次启动自动释放。

import (
	"archive/zip"
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// 内嵌技能母本只嵌白名单内置技能目录（与 builtinSkillOrder 一致，新内置技能
// 两处同步加）：绝不能写 `//go:embed 技能` 整目录——那会把开发机的 技能/user/
// （内部用户技能，含密钥）一起嵌进 exe，随静默更新/裸 exe 分发泄漏
// （2026-10-30 事故排查：旧引擎 exe 内嵌了 11 个内部技能，jx-assistant.exe.old
// 二进制里仍有它们的名字）。user 永不入包、永不入 exe。
//
//go:embed 技能/pdf 技能/ocr 技能/office 技能/downloader 技能/apkinfo 技能/web-search-local 技能/image-edit
var skillsFS embed.FS

// SkillManifest 是技能目录里 manifest.json 的结构：声明运行依赖。
type SkillManifest struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	Description string `json:"description"`
	Entry       string `json:"entry"`
	Python      struct {
		MinVersion string   `json:"minVersion"`
		Modules    []string `json:"modules"`
		Wheels     []string `json:"wheels"`
	} `json:"python"`
	Variants map[string]struct {
		Modules []string `json:"modules"`
		Wheels  []string `json:"wheels"`
	} `json:"variants"`
}

var (
	provisionMu   sync.Mutex
	provisionedPy *pythonRuntime
)

// SkillsDir 解析「可写技能主目录」：配置指定 > 随包分发的 技能/（存在且
// 可写，读写同目录）> 数据目录下的 技能/。用户技能、市场安装、技能与
// 运行时的热更新一律写主目录（写失败如实报错，绝不静默回落去改只读源）。
//
// 可执行文件旁的 技能/ 存在但不可写（mac .app 装进 /Applications 的安装
// 形态，见 打包/打包Mac版.py——引擎与资源都在 Contents/MacOS）：主目录
// 落 <DataDir>/技能/，包内目录转 readonlySkillsDir() 只读源——读经
// resolveSkillDir 合并（可写优先），写永远只进主目录。目录不存在时
// （最小包形态——技能母本内嵌、运行时启动后热更自举；或裸 exe）：
// 主目录**直接落数据区**，不因「exe 旁可写」就落过去——可写位置的
// .app（~/Applications 安装）会把 216MB 自举运行时写进 .app，破坏签名
// seal、违背「补齐资产落数据目录、不写进 .app」的发行口径（2026-12-13
// 最小包实测：冒烟校验 python fork/exec 路径落 .app 内）。裸 exe 同理
// 落数据区（cwd/data 下），内嵌母本由 materializeSkills 释放到主目录。
func (a *App) SkillsDir() (string, error) {
	a.skillsMu.Lock()
	defer a.skillsMu.Unlock()
	if a.skillsReady && a.skillsDirOurs != "" {
		return a.skillsDirOurs, nil
	}
	dir := a.Cfg.SkillsDir
	ro := ""
	if dir == "" {
		dir = filepath.Join("技能")
		if exe, err := os.Executable(); err == nil {
			candidate := filepath.Join(filepath.Dir(exe), "技能")
			switch {
			case dirExists(candidate) && dirWritable(candidate):
				// 随包分发的技能目录可写（完整包装在可写位置）：读写同
				// 目录，历史行为不变
				dir = candidate
			case dirExists(candidate):
				// 存在但写不进去：只读安装形态。包内目录当只读源共享
				// （读合并见 resolveSkillDir），可写主目录落数据区。
				ro = candidate
				dir = filepath.Join(a.Cfg.DataDir, "技能")
			default:
				// exe 旁没有技能目录（最小包 / 裸 exe）：数据区兜底（旧行为
				// 是「父目录可写就落 exe 旁」，2026-12-13 起收口——见上）
				dir = filepath.Join(a.Cfg.DataDir, "技能")
			}
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if ro != "" {
		if roAbs, rerr := filepath.Abs(ro); rerr == nil {
			ro = roAbs
		}
	}
	if !dirExists(abs) && ro == "" {
		if err := materializeSkills(abs); err != nil {
			return "", fmt.Errorf("释放内嵌技能失败: %w", err)
		}
	}
	a.skillsDirOurs = abs
	a.skillsRODir = ro
	a.skillsReady = true
	return abs, nil
}

// readonlySkillsDir 只读技能源（包内随包分发的 技能/）：仅「exe 旁技能
// 目录存在但不可写」的安装形态有值；开发模式、显式配置 skillsDir、可写
// 安装目录（Windows 便携/安装）一律为空——读写同目录，行为与历史完全
// 一致。配置显式指定 skillsDir 时不启用只读源：用户指定了技能目录就是
// 全部（单目录语义，读它写它）。
func (a *App) readonlySkillsDir() string {
	a.skillsMu.Lock()
	if a.skillsReady {
		ro := a.skillsRODir
		a.skillsMu.Unlock()
		return ro
	}
	a.skillsMu.Unlock()
	_, _ = a.SkillsDir() // 未解析过：先触发一次解析（锁内置位缓存）
	a.skillsMu.Lock()
	defer a.skillsMu.Unlock()
	return a.skillsRODir
}

// resolveSkillDir 解析技能相对路径（如 "pdf"、"user/foo"、"_runtime"）的
// 实际目录——读路径合并：可写主目录优先（用户装的、市场装的、热更过的
// 覆盖包内基线——同名时用户的版本说了算），主目录没有而只读源有则用
// 只读源（随包分发的基线只读共享）。两边都没有时返回主目录拼接：调用
// 方读它得到「不存在」的如实错误，写它落到可写位置。rel 由调用方用
// 白名单/清洗过的名字构造，不经用户输入直拼。
func (a *App) resolveSkillDir(rel string) string {
	main, err := a.SkillsDir()
	if err != nil {
		return ""
	}
	cand := filepath.Join(main, rel)
	if st, serr := os.Stat(cand); serr == nil && st.IsDir() {
		return cand
	}
	if ro := a.readonlySkillsDir(); ro != "" {
		cand = filepath.Join(ro, rel)
		if st, serr := os.Stat(cand); serr == nil && st.IsDir() {
			return cand
		}
	}
	return filepath.Join(main, rel)
}

// runtimeExeCandidates 共享运行时解释器候选（按优先级）：可写主目录的
// _runtime（运行时热更与联网装配的落点，applyRuntimeBlock / ensureSkillRuntime）
// → 只读源的 _runtime（随包分发的基线，永不改动）。组件桥（语音 worker）、
// Windows-MCP 连接器、各平台技能解释器发现（darwinPythonExe 等）都用这
// 一份顺序——运行时共享原则：组件与技能永远用同一份。
func (a *App) runtimeExeCandidates() []string {
	var out []string
	if dir, err := a.SkillsDir(); err == nil {
		out = append(out, runtimePyInside(filepath.Join(dir, "_runtime")))
	}
	if ro := a.readonlySkillsDir(); ro != "" {
		out = append(out, runtimePyInside(filepath.Join(ro, "_runtime")))
	}
	return out
}

// exeInReadonlyRuntime 解释器是否位于只读技能源下（包内运行时基线）：是
// 则 pip 绝不能往它自己的 site-packages 写（只读文件系统必然失败），依赖
// 补装一律走 --user（用户 site 在解释器 sys.path 里，基线本体一个字节不动）。
// 判定依据 filepath.Rel：在树内的相对路径不以 ".." 开头（跨目录会算出
// ../.. 形态，不属树内）。
func (a *App) exeInReadonlyRuntime(exe string) bool {
	ro := a.readonlySkillsDir()
	if ro == "" || exe == "" {
		return false
	}
	rel, err := filepath.Rel(ro, exe)
	return err == nil && rel != "." && !filepath.IsAbs(rel) && !strings.HasPrefix(rel, "..")
}

// leakedInternalSkills 曾随旧安装包/旧引擎误分发的内部技能目录名（2026-10-30
// 排查坐实：20261028-1 及更早的安装包把开发机 技能/user/ 整目录随包发给了
// 客户，旧引擎 exe 的内嵌母本里也是同一批——名单扫描自 jx-assistant.exe.old
// 二进制）。清理只按这份名单动手：名单外的用户技能（用户自建/市场装的其他
// 技能）一个不动。名单里的技能要给用户用，一律走市场正式发布。
var leakedInternalSkills = []string{
	"3d-design", "SKILL", "com-probe", "erp-order-fet", "jingzhi-device-inspection",
	"jxmes-master", "jxmes-ops", "miniapp-publish", "parametric-3d-printing",
	"server-publish-update", "微信操作",
}

// purgeLeakedUserSkills 清理：删掉 user/ 下命中泄漏名单的目录（其中部分
// 技能含密钥，不能留在客户机）；**有市场安装记账的跳过**——同 id 从市场正式
// 装的（jxmes-master 等在市场有正式条目）是用户要的，不属于误发。由迁移
// 机制调用（migrations.go，20261030.purge-leaked-skills，跑一次记账）。
func (a *App) purgeLeakedUserSkills(dir string) {
	userDir := filepath.Join(dir, "user")
	recs := a.loadMarketRecs()
	removed := []string{}
	for _, id := range leakedInternalSkills {
		target := filepath.Join(userDir, id)
		if !dirExists(target) {
			continue
		}
		if _, market := recs["skill:"+id]; market {
			continue // 市场正式安装的：记账在，不删
		}
		if err := os.RemoveAll(target); err == nil {
			removed = append(removed, id)
		}
	}
	if len(removed) > 0 {
		log.Printf("[技能] 已清理曾随旧安装包误分发的内部技能: %s（目录 %s；含密钥的内部技能不随包分发，需要请从市场安装；市场正式安装的不受影响）", strings.Join(removed, "、"), userDir)
	}
}

// migrateBuiltinFromUser 存量机器自愈：内置技能早期以用户技能形态分发过
// （技能/user/<id>/，如 web-search-local 2026-10 前装在各机的 user 下），
// 提升内置后把旧副本挪到 技能/<id>/。目标已存在（静默更新先发了新版）时
// 只把旧副本的 config.json（用户配的搜索引擎 key）补过去、不覆盖新版本体。
// 挪不动（文件被占用等）就留着下次再试。由迁移机制调用（migrations.go，
// 20261030.builtin-skill-from-user，跑一次记账）。
func (a *App) migrateBuiltinFromUser(dir string) {
	for _, id := range builtinSkillOrder {
		src := filepath.Join(dir, "user", id)
		if !dirExists(src) {
			continue
		}
		dst := filepath.Join(dir, id)
		if !dirExists(dst) {
			if os.Rename(src, dst) == nil {
				continue
			}
			if copyDir(src, dst) == nil {
				_ = os.RemoveAll(src)
				continue
			}
			continue
		}
		if data, err := os.ReadFile(filepath.Join(src, "config.json")); err == nil {
			if _, err := os.Stat(filepath.Join(dst, "config.json")); os.IsNotExist(err) {
				_ = os.WriteFile(filepath.Join(dst, "config.json"), data, 0644)
			}
		}
		_ = os.RemoveAll(src)
	}
}

// migrateSkillsFromReadonly 一次性迁移（migrations.go，20261213.skills-
// from-readonly）：只读包内技能目录里的**用户技能**复制到可写主目录。
// 场景：mac 的 .app 曾放在可写位置（桌面/下载文件夹）跑、技能装进了包内
// 技能目录，后来挪进 /Applications（只读）——主目录切换到数据区后，这些
// 技能要搬过来才继续可见、可更新、可卸载（只读源删不动）。复制不删源
//（只读删不动；读合并同名时主目录优先，源只是无害的影子）。
// 泄漏名单技能没有市场记账的不搬（搬运即二次扩散，口径同 purgeLeakedUserSkills）。
func (a *App) migrateSkillsFromReadonly() error {
	ro := a.readonlySkillsDir()
	if ro == "" {
		return nil // 没有只读源（开发/可写安装/显式配置）：无事可做
	}
	roUser := filepath.Join(ro, "user")
	entries, err := os.ReadDir(roUser)
	if err != nil {
		return nil // 只读源没有 user/（正常打包：SKILLS_SKIP_DIRS 排除）
	}
	main, err := a.SkillsDir()
	if err != nil {
		return err // 主目录解析失败：基础设施问题，不记账下次重试
	}
	recs := a.loadMarketRecs()
	moved, failed := []string{}, []string{}
	for _, e := range entries {
		id := e.Name()
		if !e.IsDir() || strings.HasPrefix(id, ".") || builtinSkillIDs[id] {
			continue
		}
		leaked := false
		for _, name := range leakedInternalSkills {
			if name == id {
				leaked = true
				break
			}
		}
		if leaked {
			if _, market := recs["skill:"+id]; !market {
				continue // 误发名单且非市场正式安装：不搬
			}
		}
		dst := filepath.Join(main, "user", id)
		if dirExists(dst) {
			continue // 主目录已有（本迁移或用户后装）：主目录优先，不覆盖
		}
		if err := os.MkdirAll(filepath.Join(main, "user"), 0755); err != nil {
			return err // 主目录建不出来：下次启动重试（幂等）
		}
		if err := copyDir(filepath.Join(roUser, id), dst); err == nil {
			moved = append(moved, id)
		} else {
			log.Printf("[迁移] 技能 %s 从只读源复制失败（下次启动重试）: %v", id, err)
			failed = append(failed, id)
		}
	}
	if len(moved) > 0 {
		log.Printf("[迁移] 已把只读包内技能目录的用户技能复制到可写主目录（→ %s）: %s", filepath.Join(main, "user"), strings.Join(moved, "、"))
	}
	if len(failed) > 0 {
		// 有失败的整单不记账（幂等：成功的下轮跳过），下次启动续搬
		return fmt.Errorf("迁移用户技能失败 %d 个: %s", len(failed), strings.Join(failed, "、"))
	}
	return nil
}

func dirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

func dirWritable(p string) bool {
	if dirExists(p) {
		tmp := filepath.Join(p, ".wtest")
		if err := os.WriteFile(tmp, []byte("1"), 0644); err != nil {
			return false
		}
		_ = os.Remove(tmp)
		return true
	}
	parent := filepath.Dir(p)
	if !dirExists(parent) {
		return false
	}
	return dirWritable(parent)
}

// materializeSkills 把内嵌的技能母本写到目标目录。
// materializeSkills 把内嵌技能母本释放到磁盘（exe 旁没有 技能/ 目录时的
// 兜底，如裸 exe 形态）。fs.WalkDir 全量递归——手写的两层循环只认
// 「技能/<名>/scripts/」布局，技能/user/<名>/ 这类分组子目录会把目录当
// 文件读而整体失败（实测：释放 技能/user/com-probe 时报「is a directory」）。
func materializeSkills(dest string) error {
	return fs.WalkDir(skillsFS, "技能", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		return writeEmbeddedFile(filepath.Join(dest, filepath.FromSlash(strings.TrimPrefix(p, "技能/"))), p)
	})
}

func writeEmbeddedFile(dest, embeddedPath string) error {
	src, err := skillsFS.Open(embeddedPath)
	if err != nil {
		return err
	}
	defer src.Close()
	data, err := io.ReadAll(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
		return err
	}
	return os.WriteFile(dest, data, 0644)
}

// readSkillManifest 读取技能的 manifest.json（读路径合并：主目录优先，
// 只读源兜底，见 resolveSkillDir——热更过的内置技能落在主目录，覆盖包内
// 基线）。返回的 skillDir 是实际目录（入口脚本等按它寻址，只读源里的
// 技能只读执行，不写）。
func (a *App) readSkillManifest(skillID string) (*SkillManifest, string, error) {
	skillDir := a.resolveSkillDir(skillID)
	data, err := os.ReadFile(filepath.Join(skillDir, "manifest.json"))
	if err != nil {
		return nil, "", fmt.Errorf("技能 %s 缺少 manifest.json: %w", skillID, err)
	}
	m := &SkillManifest{}
	if err := json.Unmarshal(data, m); err != nil {
		return nil, "", err
	}
	return m, skillDir, nil
}

// readSkillGuide 读取技能的 SKILL.md 正文（给模型看的标准说明；读路径
// 合并，主目录优先）。
func (a *App) readSkillGuide(skillID string) (string, error) {
	data, err := os.ReadFile(filepath.Join(a.resolveSkillDir(skillID), "SKILL.md"))
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// skillRuntimeNotice：技能运行时的装配进度只写引擎日志，不再弹进对话。
// 这些通知原先经 tool_wait 显示成聊天里的「技能运行时就绪（后续离线可用）」
// 一类提示——任何一次技能调用都会看到（首次装配时还会连报多条），判定为
// 噪声，已按用户要求下线；装配失败仍由各步的 error 返回如实报错。
func skillRuntimeNotice(msg string) {
	log.Printf("[技能运行时] %s", msg)
}

// runtimePyInside 共享便携运行时（技能/_runtime）里的解释器路径：
// Windows 布局 _runtime/python/python.exe；macOS 布局 _runtime/macos/bin/python3；
// Linux 布局 _runtime/linux/bin/python3（python-build-standalone 同款形态）。
// 组件桥（componentbridge）与运行时热更新（update_runtime）也走它——
// 运行时共享原则：组件与技能永远用同一份。
func runtimePyInside(rtDir string) string {
	if isDarwinRuntime {
		return filepath.Join(rtDir, "macos", "bin", "python3")
	}
	if isLinuxRuntime {
		return filepath.Join(rtDir, "linux", "bin", "python3")
	}
	return filepath.Join(rtDir, "python", "python.exe")
}

// ensureSkillRuntime 保证「技能的 Python 运行时 + 全部依赖模块」可用：
// 桌面 Windows 用随包分发的 技能/_runtime/python（自包含原则，不碰系统
// Python），已装配直接复用；缺失时联网装配（结果进程级缓存）。
// 安卓用内置 Linux 运行时（Termux 快照）的 python3——缺依赖经 pip 现场补装，
// 每次调用都核对本次技能的依赖（探测结果有缓存，常态零开销）。
// macOS 优先内置 mac 运行时（技能/_runtime/macos），缺失退系统 python3、
// 缺依赖 pip 镜像补装（skills_darwin.go）。
// Linux 同款口径（skills_linux.go）：内置 linux 运行时优先，缺失退系统
// python3，缺依赖 pip 镜像补装（系统解释器走 --user + PEP 668 重试）。
func (a *App) ensureSkillRuntime(modules, wheels []string) (*pythonRuntime, error) {
	provisionMu.Lock()
	defer provisionMu.Unlock()
	if provisionedPy != nil && !isAndroidRuntime && pyModulesReady(provisionedPy, modules) {
		return provisionedPy, nil
	}
	emit := skillRuntimeNotice
	if isAndroidRuntime {
		py, err := ensureTermuxSkillRuntime(modules, wheels, emit)
		if err != nil {
			return nil, err
		}
		provisionedPy = py
		return py, nil
	}
	if isDarwinRuntime {
		py, err := a.ensureDarwinSkillRuntime(modules, wheels, emit)
		if err != nil {
			return nil, err
		}
		provisionedPy = py
		return py, nil
	}
	if isLinuxRuntime {
		py, err := a.ensureLinuxSkillRuntime(modules, wheels, emit)
		if err != nil {
			return nil, err
		}
		provisionedPy = py
		return py, nil
	}
	dir, err := a.SkillsDir()
	if err != nil {
		return nil, err
	}
	rtDir := filepath.Join(dir, "_runtime", "python")
	// 只读基线共享（安装目录只读的形态，如 mac .app / Windows Program Files）：
	// 基线模块齐就直接用它——绝不往只读目录写、也不复制几百 MB 到主目录；
	// 缺依赖才落到主目录联网装配一份独立的（基线原样保留，此后优先用主目录）。
	if ro := a.readonlySkillsDir(); ro != "" {
		if base := filepath.Join(ro, "_runtime", "python", "python.exe"); fileExists(base) {
			cand := &pythonRuntime{Exe: base, Version: "便携运行时（只读基线）"}
			if pyModulesReady(cand, modules) {
				provisionedPy = cand
				return cand, nil
			}
		}
	}
	py, err := provisionPythonRuntime(rtDir, modules, wheels, emit)
	if err != nil {
		return nil, err
	}
	provisionedPy = py
	return py, nil
}

// pyModulesReady 缓存的运行时是否已具备本次请求的全部依赖模块。带依赖的
// 请求（office/pdf 等）不能被「裸运行时」缓存短路：run_python 会先取基础
// 运行时（modules 为空），若就此命中缓存，后续带依赖的请求补装永远走不到
// （顺序敏感的隐患）。hasModule 有结果缓存，全命中时零开销；缺模块则不命中
// 缓存、落到 provisionPythonRuntime 幂等补装（已装过的 wheel 会跳过）。
func pyModulesReady(py *pythonRuntime, modules []string) bool {
	for _, m := range modules {
		if !py.hasModule(m) {
			return false
		}
	}
	return true
}

// ensureTermuxSkillRuntime 安卓：技能解释器 = 内置 Linux 运行时的 python3
// （office/pdf 依赖已烘焙进快照，见 android/runtime/make-runtime.ps1）。
// 快照缺的纯 Python 依赖现场走 pip 补装（USTC 镜像已烘焙）；带 C 扩展且
// PyPI 无安卓轮子的依赖装不上就如实报错（该能力需要加进快照才能支持）。
func ensureTermuxSkillRuntime(modules, wheels []string, emit func(string)) (*pythonRuntime, error) {
	prefix := termuxPrefixOrEmpty()
	if prefix == "" {
		return nil, fmt.Errorf("内置 Linux 运行时未就绪（首启装配中或装配失败，详见引擎日志），技能暂不可用；稍后重试")
	}
	py := &pythonRuntime{
		Exe:     filepath.Join(prefix, "bin", "python3"),
		Version: "内置运行时",
		Env:     termuxEnv(prefix),
	}
	missing := []string{}
	for _, m := range modules {
		if !py.hasModule(m) {
			missing = append(missing, m)
		}
	}
	if len(missing) == 0 {
		return py, nil
	}
	emit(fmt.Sprintf("内置运行时缺依赖（%s），正在经 pip 补装（镜像源，需联网）…", strings.Join(wheels, " ")))
	ctx, cancel := context.WithTimeout(context.Background(), provisionTimeout)
	defer cancel()
	args := append([]string{"install", "--quiet", "-i", pipMirror}, wheels...)
	out, err := runToolChildEnv(ctx, filepath.Join(prefix, "bin", "pip"), args, "", 0, py.Env)
	if err != nil {
		return nil, fmt.Errorf("补装技能依赖失败: %v\n%s", err, tailRunes(out, 800))
	}
	py.clearModuleCache()
	for _, m := range modules {
		if !py.hasModule(m) {
			return nil, fmt.Errorf("依赖 %s 补装后仍不可用（PyPI 可能没有安卓轮子），请把该技能名与模块名反馈给开发者加进运行时快照", m)
		}
	}
	emit("内置运行时依赖已补齐")
	return py, nil
}

// pythonVersion 便携运行时的版本（唯一事实来源）。升级运行时只改这一处：
// 装配下载的 embeddable 包、启动自检的"本地版本该是多少"、分块更新的
// runtime 块版本标记，全都由它推导。改这里之后记得发一版 runtime 分块
// （打包\发布静默更新.ps1 -Runtime），否则客户端启动自检会把旧运行时删掉
// 再按联网装配。
const pythonVersion = "3.14.8"

// pythonEmbedURLs 便携 Python embeddable 的下载源，依次回退：官方源在国内
// 经常超时（2026-10 实测 HEAD 挂起），华为云镜像托管同一文件、秒下。
var pythonEmbedURLs = []string{
	"https://www.python.org/ftp/python/" + pythonVersion + "/python-" + pythonVersion + "-embed-amd64.zip",
	"https://mirrors.huaweicloud.com/python/" + pythonVersion + "/python-" + pythonVersion + "-embed-amd64.zip",
}

const (
	getPipURL        = "https://bootstrap.pypa.io/get-pip.py"
	pipMirror        = "https://pypi.tuna.tsinghua.edu.cn/simple"
	provisionTimeout = 20 * time.Minute
)

// provisionPythonRuntime 装配便携 Python：下载 embeddable 包 → 启用
// site-packages → 装 pip → 从镜像装技能 wheel。幂等：已存在直接复用。
func provisionPythonRuntime(rtDir string, modules, wheels []string, emit func(string)) (*pythonRuntime, error) {
	pyExe := filepath.Join(rtDir, "python.exe")
	if _, err := os.Stat(pyExe); err != nil {
		emit("首次使用本技能：正在下载便携 Python（约 11MB）…")
		if err := os.MkdirAll(rtDir, 0755); err != nil {
			return nil, err
		}
		zipPath := filepath.Join(rtDir, "python-embed.zip")
		if err := downloadFirstAvailable(zipPath, pythonEmbedURLs); err != nil {
			return nil, fmt.Errorf("下载便携 Python 失败（需联网一次）: %w", err)
		}
		if err := unzip(zipPath, rtDir); err != nil {
			return nil, fmt.Errorf("解压便携 Python 失败: %w", err)
		}
		_ = os.Remove(zipPath)
		// embeddable 包默认禁用 site-packages：改 ._pth 启用，否则装好的库不可见
		if err := enableSitePackages(rtDir); err != nil {
			return nil, err
		}
		emit("便携 Python 就绪，正在安装 pip…")
		getPip := filepath.Join(rtDir, "get-pip.py")
		if err := downloadFile(getPipURL, getPip); err != nil {
			return nil, fmt.Errorf("下载 get-pip 失败: %w", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), provisionTimeout)
		defer cancel()
		// -i 镜像：get-pip 要从 PyPI 拉 pip 本体，bootstrap 源在国内不稳
		out, err := runCommandCapture(ctx, pyExe, []string{getPip, "--no-warn-script-location", "-i", pipMirror}, rtDir)
		if err != nil {
			return nil, fmt.Errorf("安装 pip 失败: %v\n%s", err, tailRunes(out, 800))
		}
		_ = os.Remove(getPip)
	}

	py := &pythonRuntime{Exe: pyExe, Version: "便携运行时"}
	// 已装过 wheel 就不重复装（幂等）
	missing := []string{}
	for _, m := range modules {
		if !py.hasModule(m) {
			missing = append(missing, m)
		}
	}
	if len(missing) > 0 {
		emit(fmt.Sprintf("正在安装技能依赖（%s，走清华镜像）…", strings.Join(wheels, " ")))
		ctx, cancel := context.WithTimeout(context.Background(), provisionTimeout)
		defer cancel()
		args := []string{"-m", "pip", "install", "--quiet", "-i", pipMirror}
		args = append(args, wheels...)
		out, err := runCommandCapture(ctx, pyExe, args, rtDir)
		if err != nil {
			return nil, fmt.Errorf("安装技能依赖失败: %v\n%s", err, tailRunes(out, 800))
		}
		// 清除安装前的缓存负结果，否则永远"装了也没用"（缓存毒化）
		py.clearModuleCache()
		for _, m := range modules {
			if !py.hasModule(m) {
				return nil, fmt.Errorf("依赖 %s 安装后仍不可用，请查看日志", m)
			}
		}
	}
	emit("技能运行时就绪（后续离线可用）")
	return py, nil
}

// runCommandCapture 在指定目录运行命令并捕获合并输出（供运行时装配用）。
func runCommandCapture(ctx context.Context, exe string, args []string, dir string) (string, error) {
	// 统一入口（child.go）：压窗 + 捕获 + 解码
	return runToolChild(ctx, exe, args, dir, 0)
}

func tailRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[len(r)-n:])
}

// enableSitePackages 打开 embeddable 包默认关闭的 site-packages 支持。
func enableSitePackages(rtDir string) error {
	entries, err := os.ReadDir(rtDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), "._pth") {
			p := filepath.Join(rtDir, e.Name())
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			fixed := strings.Replace(string(data), "#import site", "import site\nLib/site-packages", 1)
			return os.WriteFile(p, []byte(fixed), 0644)
		}
	}
	return fmt.Errorf("找不到 ._pth 配置文件")
}

// downloadFile 流式下载文件到目标路径。走 companyTransport：内网服务端（技能市场、
// 运行时、模型包）的 https 通常没有公网证书，用默认 client 会 x509 失败。
func downloadFile(url, dest string) error {
	resp, err := newCompanyHTTPClient(5 * time.Minute).Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("下载 %s 返回 %d", url, resp.StatusCode)
	}
	out, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, resp.Body)
	return err
}

// downloadFirstAvailable 依次尝试多个源下载（官方源在国内经常超时，镜像兜底）。
func downloadFirstAvailable(dest string, urls []string) error {
	var err error
	for _, u := range urls {
		if err = downloadFile(u, dest); err == nil {
			return nil
		}
	}
	return err
}

// unzip 解压 zip 到目标目录（防条目路径穿越）。
//
// 条目名必须先规范化：ZIP 规范要求分隔符是 "/"，但 PS 5.1 的 Compress-Archive
// （.NET Framework）写出来的是反斜杠，目录条目还以反斜杠结尾
// （"voicetype\go-webview2\.github\"）、external attrs 也不带目录位。不规范化的话
// Go 的 FileInfo().IsDir() 认不出它是目录，会先落一个同名文件，下一层条目再要
// 它当目录时整包解压失败——2026-11-13 线上 voice-1.3.8.zip 就是这么让每台安装版
// 的组件静默更新全灭的（mkdir ...\.github: The system cannot find the path specified）。
func unzip(zipPath, dest string) error {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer r.Close()
	cleanDest := filepath.Clean(dest)
	for _, f := range r.File {
		name := strings.ReplaceAll(f.Name, "\\", "/")
		name = strings.TrimPrefix(name, "./")
		// 目录条目：标准包以 "/" 结尾，Compress-Archive 的包以 "\" 结尾（已换成 "/"）
		isDir := strings.HasSuffix(name, "/") || f.FileInfo().IsDir()
		name = strings.TrimSuffix(name, "/")
		if name == "" || name == "." {
			continue
		}
		target := filepath.Join(dest, filepath.FromSlash(name))
		if target != cleanDest && !strings.HasPrefix(target, cleanDest+string(os.PathSeparator)) {
			return fmt.Errorf("zip 内含非法路径: %s", f.Name)
		}
		if isDir {
			if err := os.MkdirAll(target, 0755); err != nil {
				return fmt.Errorf("创建目录失败（条目 %q）: %w", f.Name, err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			return fmt.Errorf("创建上级目录失败（条目 %q）: %w", f.Name, err)
		}
		// 符号链接条目（mac/linux 打包的 Chromium .app 里到处都是：framework 的
		// Versions/Current、Resources、二进制别名…）：内容就是链接目标。写成普通
		// 文件会让 .app 结构失效（mac 上 Chrome 直接起不来）。Windows 无权限建
		// 符号链接，退回写普通文件（开发机只是看一眼内容，不影响功能）。
		if f.Mode()&os.ModeSymlink != 0 {
			src, err := f.Open()
			if err != nil {
				return err
			}
			data, err := io.ReadAll(src)
			src.Close()
			if err != nil {
				return fmt.Errorf("读取符号链接条目失败（%q）: %w", f.Name, err)
			}
			linkTarget := filepath.FromSlash(string(data))
			_ = os.RemoveAll(target)
			if runtime.GOOS != "windows" {
				if err := os.Symlink(linkTarget, target); err != nil {
					return fmt.Errorf("创建符号链接失败（条目 %q）: %w", f.Name, err)
				}
				continue
			}
			if err := os.WriteFile(target, data, 0644); err != nil {
				return err
			}
			continue
		}
		src, err := f.Open()
		if err != nil {
			return err
		}
		// 保留 zip 里记录的可执行位（mac/linux 包靠它：Chromium 的 crashpad
		// handler、dylib 旁边的辅助程序，全变 0644 就打不开了）。Windows 忽略权限位。
		perm := f.Mode().Perm()
		if perm == 0 {
			perm = 0o644
		}
		dst, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
		if err != nil {
			src.Close()
			return err
		}
		_, err = io.Copy(dst, src)
		src.Close()
		dst.Close()
		if err != nil {
			return err
		}
	}
	return nil
}
