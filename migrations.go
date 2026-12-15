package main

// migrations.go —— 客户端迁移机制（Flyway 式）：版本化一次性任务 + 执行账本。
//
// 每个迁移任务有唯一 id，编译进 exe 随客户端版本分发；执行成功记入账本，
// 已记账的永不再跑。要加新的一次性动作（清理误发文件、目录搬家、格式转换……），
// 往下面 migrations 清单**尾部追加**条目即可——不再写「每次启动全量扫描、
// 靠自身幂等」的散装自愈（历史上的 migrateBuiltinFromUser /
// purgeLeakedUserSkills 就是那种形态：没有账本，说不出哪些执行过、执行到哪了）。
//
// 账本作用域（2026-11-09 事故后定死，2026-12-13 随技能双目录演进再校准）：
// <技能主目录>/.migrations.json，**与迁移改动的对象同域**。技能主目录如今
// 是可写数据域（<DataDir>/技能/，见 skills.go 的 SkillsDir——安装目录只读
// 的形态）：开发版、隔离验证实例各有自己的 dataDir → 各有各的技能主目录
// → 账本与迁移对象（用户技能、技能热更落点）始终同实例同域，错位不可能
// 再发生。事故年代的错位是「账本在数据目录、迁移对象在程序目录的技能目录」
// ——隔离实例首跑重跑 purge，把市场正式安装的 4 个技能当泄漏技能删掉了；
// 同域后账本跟对象走，天然一致。历史包袱仍只读兼容：数据目录的旧账本
// （migrations.json）与「包内技能目录可写时代」的 .migrations.json（目录
// 变只读后写不进）升级后一并只读合并进本域视图，已跑过的任务不重跑。
//
// 与 Flyway 的差异（有意为之）：
//   - 失败不拒绝启动——助手是给人用的，迁移失败最多退化某项功能，不能起不来；
//   - 任务是 Go 代码不是外部脚本文件——单文件交付形态，且不让可执行文件落地；
//   - 没有 undo——迁移只做向前修复，不提供回滚。
//
// 写任务的三条纪律：id 用「日期.短名」（如 20261030.purge-leaked-skills），
// 只追加不改名不插队；任务体尽力而为（内部消化小失败，返回 nil 即视为完成
// 记账）；SkillsDir 等基础设施错误才返回 error（不记账，下次启动重试）。

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"time"
)

// migration 一次性迁移任务。
type appMigration struct {
	id   string // 唯一 id：「日期.短名」，按日期自然有序
	desc string // 人读描述（进日志，账本只存 id 与时间）
	run  func(a *App) error
}

// migrations 迁移任务清单（按序执行；新任务一律追加到尾部）。
var appMigrations = []appMigration{
	{
		id:   "20261030.builtin-skill-from-user",
		desc: "内置技能的 user/ 旧副本挪到技能根（web-search-local 用户技能时代的分发形态）",
		run: func(a *App) error {
			dir, err := a.SkillsDir()
			if err != nil {
				return err
			}
			a.migrateBuiltinFromUser(dir)
			return nil
		},
	},
	{
		id:   "20261030.purge-leaked-skills",
		desc: "删掉旧安装包误分发的内部技能（含密钥；市场正式安装的跳过，名单见 leakedInternalSkills）",
		run: func(a *App) error {
			dir, err := a.SkillsDir()
			if err != nil {
				return err
			}
			a.purgeLeakedUserSkills(dir)
			return nil
		},
	},
	{
		id:   "20261103.builtin-mcp",
		desc: "释放内置 MCP 连接器（cua / windows-mcp）：随包分发、默认可用，受「操作电脑」能力门控",
		run: func(a *App) error {
			return a.materializeBuiltinMCP()
		},
	},
	{
		id:   "20261119.exe-rename-ai-assistant",
		desc: "exe 换名迁移：坚祥数字助理GO.exe → AI数字助理.exe（补齐走静默更新的老用户：改 exe 名+快捷方式+卸载项显示名；安装包路径由 Inno 迁移段完成，互斥体保留旧串过渡期互认）",
		run: func(a *App) error {
			return migrateExeName(a)
		},
	},
	{
		id:   "20261213.skills-from-readonly",
		desc: "只读包内技能目录里的用户技能搬到可写主目录（.app 曾在可写位置跑、技能装进了包内，挪进 /Applications 后仍可见可更新）",
		run: func(a *App) error {
			return a.migrateSkillsFromReadonly()
		},
	},
}

// 账本文件名：本域账本放技能主目录（点前缀，与同目录的 .skills-version
// 同款，不会被当成技能目录扫出来）；旧账本两个位置——当年写在数据目录
// 的 migrations.json，以及「安装目录可写时代」写在包内技能目录的
// .migrations.json（目录变只读后读得到写不进，升级迁移后只作只读合并，
// 防止已跑过的一次性任务在新主目录重跑）。
const (
	migrationsFileName       = ".migrations.json"
	legacyMigrationsFileName = "migrations.json"
)

// migrationsPath 本域账本：<技能主目录>/.migrations.json（可写主目录与迁移
// 改动的对象同域：用户/市场技能、技能热更的落点都在这里）。技能目录解析
// 不出来（极端：目录不可写且释放失败）才退回数据目录，宁可账本域收窄也
// 不能没有账本。
func (a *App) migrationsPath() string {
	if dir, err := a.SkillsDir(); err == nil {
		return filepath.Join(dir, migrationsFileName)
	}
	return a.legacyMigrationsPath()
}

// legacyMigrationsPath 旧位置（数据目录级）账本：仅供升级机器读取。
func (a *App) legacyMigrationsPath() string {
	return filepath.Join(a.Cfg.DataDir, legacyMigrationsFileName)
}

func (a *App) loadMigrationRecsAt(path string) map[string]time.Time {
	recs := map[string]time.Time{}
	data, err := os.ReadFile(path)
	if err != nil {
		return recs
	}
	_ = json.Unmarshal(data, &recs)
	return recs
}

// loadMigrationRecs 账本合并视图：数据目录旧账本先铺底 → 只读源账本
//（包内可写时代的记账，见 migrationsFileName 注释）→ 本域（主目录）账本
// 覆盖（同 id 以本域为准）。
func (a *App) loadMigrationRecs() map[string]time.Time {
	recs := a.loadMigrationRecsAt(a.legacyMigrationsPath())
	if ro := a.readonlySkillsDir(); ro != "" {
		for id, at := range a.loadMigrationRecsAt(filepath.Join(ro, migrationsFileName)) {
			recs[id] = at
		}
	}
	own := a.migrationsPath()
	if own == a.legacyMigrationsPath() {
		return recs
	}
	for id, at := range a.loadMigrationRecsAt(own) {
		recs[id] = at
	}
	return recs
}

// runMigrations 启动入口（NewApp 调用）：跑正式清单。
// JX_SKIP_MIGRATIONS 兜底闸（2026-11-14 止血）：环境变量非空即整体跳过迁移，
// 不读不写任何账本、不碰技能目录。开发启动脚本（开发桌面版-并行 / 录屏演示 /
// rebuild-engine）默认注入 =1——开发/隔离实例由此获得
// 「永不改技能目录」的硬保证；正式版不设此变量，行为分毫不差。背景：
// 账本同域修复（2026-11-09 事故）之后，2026-11-12 又实证一次——旧逻辑二进制
// 被配临时 dataDir 拉起，三条迁移在技能目录全部重跑。开关是修复之外的第二道闸。
func (a *App) runMigrations() {
	if v := os.Getenv("JX_SKIP_MIGRATIONS"); v != "" {
		log.Printf("[迁移] JX_SKIP_MIGRATIONS=%s：跳过全部迁移（开发实例不碰技能目录与账本）", v)
		return
	}
	a.runMigrationList(appMigrations)
}

// runMigrationList 执行器：已记账的跳过；成功的落账，失败的记日志不落账
// （下次启动重试）；单个失败不阻断后续任务。落盘条件：跑了新任务，或旧账本
// 里的记账还没搬进本域账本（升级首跑把老记账搬过来，避免一次性任务重跑）。
func (a *App) runMigrationList(list []appMigration) {
	path := a.migrationsPath()
	recs := a.loadMigrationRecs()
	persisted := a.loadMigrationRecsAt(path)
	changed := false
	for id := range recs {
		if _, ok := persisted[id]; !ok {
			changed = true
			break
		}
	}
	for _, m := range list {
		if _, done := recs[m.id]; done {
			continue
		}
		at := time.Now()
		if err := m.run(a); err != nil {
			log.Printf("[迁移] %s（%s）执行失败，下次启动重试: %v", m.id, m.desc, err)
			continue
		}
		recs[m.id] = at
		changed = true
		log.Printf("[迁移] %s（%s）完成", m.id, m.desc)
	}
	if !changed {
		return
	}
	out, err := json.MarshalIndent(recs, "", "  ")
	if err != nil {
		return
	}
	if err := writeFileAtomic(path, out); err != nil {
		log.Printf("[迁移] 账本落盘失败（%s；未记账的任务下次启动会重跑）: %v", path, err)
	}
}
