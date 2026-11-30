package main

// SQLite 存储层：单库单文件（data/jx.db），分表不分库。
// sessions 存会话元信息；messages 是全层级共用的消息表（层级只是
// parent_id 关系，这样跨层级搜索才做得到）；meta 存 schema 版本与迁移标记。
// 驱动用纯 Go 的 modernc.org/sqlite，无 CGo，保持单文件免工具链交付。

import (
	"bufio"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	_ "modernc.org/sqlite"
)

// StoredMessage 是带存储元数据的消息：seq 是会话内单调序号；
// kind 区分 chat（正常对话）/ summary（压缩摘要）/ report（系统注入的回报）；
// compact 存规则压缩后的表示（特殊值 omit 表示组装上下文时整行跳过）。
type StoredMessage struct {
	Message
	ID         int64  `json:"id"`
	SessionID  string `json:"sessionId"`
	Seq        int64  `json:"seq"`
	Kind       string `json:"kind"`
	Origin     string `json:"origin,omitempty"`  // summary 来源：auto | manual
	Compact    string `json:"compact,omitempty"` // 规则压缩标记：非空=已折叠（"omit"=整行丢弃）；前端据此显示「已折叠」行，原文照常完整展示
	CoversUpTo int64  `json:"coversUpTo,omitempty"`
	CoversFrom int64  `json:"coversFrom,omitempty"` // 摘要覆盖起点 seq（与 coversUpTo 成对；auto 合并存累计起点，manual 存本次区间起点）
	Superseded bool   `json:"superseded,omitempty"`
	CreatedAt  string `json:"createdAt,omitempty"`
	Thinking   string `json:"thinking,omitempty"` // assistant 该步的思考过程原文
	// env 行下发/推送时附带的「模型实际收到的消息」（renderEnvRows 算出，见
	// context.go）：不落库，只随会话详情接口与实时 message 事件带给前端显示
	Render *envRender `json:"render,omitempty"`
}

// 消息搜索命中：会话 + 片段。
type SearchHit struct {
	SessionID string `json:"sessionId"`
	Title     string `json:"title"`
	Mode      string `json:"mode"`
	Seq       int64  `json:"seq"`
	Role      string `json:"role"`
	Snippet   string `json:"snippet"`
}

type Store struct {
	db   *sql.DB
	path string
	mu   sync.Mutex // 串行化写；配合单连接与 WAL，个人负载下无争用问题
	ro   *sql.DB    // 只读连接池，长读专用（见 reader）
}

// 页缓存与文件映射（2026-11-30 在隔离实例上实测定稿：cache_size 256 MB/连接
// + 整库 mmap）。两件事各管一段，实测它们不重叠占内存、反而比单给缓存更省：
//
//  1. cache_size：SQLite 自己的页缓存，主动 LRU 留住"最新最常用"的页。默认
//     只有 2 MB，对 2 GB 级的库等于没有（页全靠 OS 文件缓存兜着，一遇编译/跑
//     测试那种小文件风暴就被挤光，读库真的回盘）。给到 256 MB/连接后，负载
//     下重复打开会话 102–135 ms（不给则 258–273 ms）。
//  2. mmap_size：整库映射进内存，页的进出交给 OS。它不是"又占一份内存"——
//     mmap 下 SQLite 的页缓存只存指向映射区的指针、不再复制页内容，所以
//     "缓存 256 MB + mmap" 的私有提交反而只有 134 MB，而"只有缓存"要 337 MB。
//     冷读（负载把页挤掉后第一次打开会话）也是 mmap 更稳：1.4–1.9 s vs
//     1.7–3.6 s。2 GB 是 SQLite 的编译上限（0x7fff0000 = 2147418112）。
//
// mmap 的边界（2026-11-30 实测，别把它想成"热页会进映射"）：SQLite 只是把
// **文件前 N 字节**（这里是前 2 GB）这一段区间建立映射，超出部分一律走普通
// read()——官方文档写死"all current implementations map the first N bytes ...
// and use legacy xRead() calls for any content beyond N bytes"，映射窗口按**文件
// 位置**固定，与页面热不热无关。实测（进程映射清单）：实例刚启动时 jx.db 有一个
// 2047.9 MB 的只读映射区、-wal 不在其中，而工作集只有 32 MB —— 映射只是登记一段
// 虚拟地址窗口，页是访问到才缺页读入、之后由 OS 按 LRU 保留/回收。
// 落到本库（2.105 GB、mmap 上限 2 GB）上：messages 表页号 4–547298、索引
// idx_messages_session 页号 21–549435，而**最新的消息物理偏移 2.088 GB、
// 最大会话的末条 2.085 GB**（sqlite_offset 实测）——最后约 100 MB 在窗口外，
// 那部分 mmap 帮不上。同尺寸两段对比（冷态、读 4 KB 页数据）：
//   窗口内段 0.03 s（走映射）vs 1.9–2.0 s（不走）——快 60 倍；
//   窗口外段 1.25 s（走映射）vs 1.25–1.41 s（不走）——完全没差别。
// 但 mmap 仍要留：打开会话不只有"最新数据页"，还要读遍布全文件的索引与元数据
// （大部分在窗口内）。实测 8 GB 内存压力下的冷读：mmap 版 904 ms / 私有 128 MB，
// 无 mmap 版 1955 ms / 私有 336 MB。库继续长大时窗口外比例会上升，届时顶热的
// 那部分靠 cache_size（真正的 LRU）兜。
// 为什么不 cache=shared（老板首选，实测弃用）：4 条连接确实能共用一份缓存
// （探针里 cacheUsed 同值、命中计数同步累加），但它把并发粒度降到表级锁——
// 只读连接一次 3.8 s 的全库扫描，把主连接的写阻塞 3462 ms（现状写 9 次、平均
// 7 ms、零失败）。本项目长读动辄数秒到数十秒，等于把「消息落库」挂在长读后面。
// 为什么不给 512 MB：实测与 256 MB 无差别（首次冷读 2.3–3.6 s vs 1.4–1.9 s，
// 热读 96–267 ms vs 102–129 ms），内存账却翻倍。
const dbPragmas = "_pragma=cache_size(-262144)&_pragma=mmap_size(2147483648)"

// dataPath 返回库文件路径（界面「数据位置」展示用）。
func (s *Store) dataPath() string { return s.path }

func NewStore(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		return nil, err
	}
	dbPath := filepath.Join(dataDir, "jx.db")
	dsn := "file:" + filepath.ToSlash(dbPath) +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&" + dbPragmas
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// 主连接单条：SQLite 是单写者模型，写与短读走一个连接最稳，彻底避开 BUSY。
	// 但秒级长读（全文搜索）不能也走它——库到 2 GB 后一次扫描 1.7 s，期间上下文
	// 拼装、消息写入全在排队（「消息发出去过了一会儿才到模型」的一个来源）。
	// WAL 本就支持多读并行、读写互不阻塞，长读单独走只读池（见 reader）。
	db.SetMaxOpenConns(1)
	s := &Store{db: db, path: dbPath}
	if err := s.createSchema(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.migrateLegacy(filepath.Join(dataDir, "sessions")); err != nil {
		db.Close()
		return nil, err
	}
	s.openReader(dbPath)
	return s, nil
}

// openReader 打开只读连接池（同一库文件，mode=ro）：只读连接在 WAL 下不与写者
// 抢锁，不引入新的 BUSY 路径；三条给两路侧栏搜索与模型工具 search_sessions 各一。
// 为什么不是一条（2026-11-30 实测）：只读池降到 1 条后，两路并发全库扫描会**串行
// 排队**——热态第二路要等第一路跑完（各 3.7 s，合计 7.4 s vs 池 3 的并行 4.0 s），
// 冷态更明显（第二路等 32 s，合计 64 s vs 池 3 的并行 51 s）。详情接口只占一条，
// 池子留 3 条不影响它，只是给并发的长读留出并行度。
// 打开不致命——失败则 reader() 退回主连接，只是长读又会堵住主连接。
func (s *Store) openReader(dbPath string) {
	ro, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath)+"?mode=ro&_pragma=busy_timeout(5000)&"+dbPragmas)
	if err != nil {
		return
	}
	ro.SetMaxOpenConns(3)
	if err := ro.Ping(); err != nil { // sql.Open 不真正连接，Ping 一次才算数
		ro.Close()
		return
	}
	s.ro = ro
}

// reader 返回长读（秒级扫描类查询）应使用的只读池；只读池不可用时退回主连接。
// 新增的长读一律走它，别再占主连接。
func (s *Store) reader() *sql.DB {
	if s.ro != nil {
		return s.ro
	}
	return s.db
}

// migration 是一条数据库结构迁移。sql 按序执行；tolerant 用于
// 兼容账本引入之前手工升级过的旧库（列已存在视为已应用）。
type migration struct {
	id       string
	sql      []string
	tolerant bool // 忽略 duplicate column 错误（幂等升级）
}

func (m migration) checksum() string {
	h := sha256.New()
	fmt.Fprint(h, m.id, "\x00", strings.Join(m.sql, "\x00"))
	return hex.EncodeToString(h.Sum(nil))
}

// storeMigrations 是库结构的全部演进史，只允许在末尾追加。
// 历史条目一经应用即被 checksum 冻结（改动会拒绝启动），
// 新的结构变化一律新增条目，保持旧库可平滑升级。
var storeMigrations = []migration{
	{
		id: "0001_baseline",
		sql: []string{
			`CREATE TABLE IF NOT EXISTS sessions (
				id TEXT PRIMARY KEY,
				title TEXT NOT NULL DEFAULT '',
				mode TEXT NOT NULL DEFAULT 'task',
				workspace TEXT NOT NULL DEFAULT '',
				parent_id TEXT NOT NULL DEFAULT '',
				provider TEXT NOT NULL DEFAULT '',
				model TEXT NOT NULL DEFAULT '',
				status TEXT NOT NULL DEFAULT 'idle',
				created_at TEXT NOT NULL DEFAULT '',
				updated_at TEXT NOT NULL DEFAULT ''
			)`,
			`CREATE INDEX IF NOT EXISTS idx_sessions_updated ON sessions(updated_at DESC)`,
			`CREATE INDEX IF NOT EXISTS idx_sessions_parent ON sessions(parent_id)`,
			`CREATE TABLE IF NOT EXISTS messages (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
				seq INTEGER NOT NULL,
				role TEXT NOT NULL,
				content TEXT,
				tool_calls TEXT,
				tool_call_id TEXT NOT NULL DEFAULT '',
				kind TEXT NOT NULL DEFAULT 'chat',
				origin TEXT NOT NULL DEFAULT '',
				compact TEXT,
				covers_up_to INTEGER NOT NULL DEFAULT 0,
				superseded INTEGER NOT NULL DEFAULT 0,
				created_at TEXT NOT NULL DEFAULT '',
				UNIQUE(session_id, seq)
			)`,
			`CREATE INDEX IF NOT EXISTS idx_messages_session ON messages(session_id, seq)`,
			`CREATE TABLE IF NOT EXISTS meta (k TEXT PRIMARY KEY, v TEXT NOT NULL)`,
		},
	},
	{
		id:       "0002_session_columns",
		tolerant: true,
		sql: []string{
			`ALTER TABLE sessions ADD COLUMN permission TEXT NOT NULL DEFAULT 'workspace-write'`,
			`ALTER TABLE sessions ADD COLUMN plan_mode INTEGER NOT NULL DEFAULT 0`,
			`ALTER TABLE sessions ADD COLUMN goal_mode INTEGER NOT NULL DEFAULT 0`,
			`ALTER TABLE sessions ADD COLUMN tools TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE sessions ADD COLUMN archived INTEGER NOT NULL DEFAULT 0`,
			`ALTER TABLE sessions ADD COLUMN unread INTEGER NOT NULL DEFAULT 0`,
			`ALTER TABLE sessions ADD COLUMN remote TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE sessions ADD COLUMN allowed TEXT NOT NULL DEFAULT ''`,
		},
	},
	{
		id:       "0003_thinking",
		tolerant: true,
		sql: []string{
			`ALTER TABLE messages ADD COLUMN thinking TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE sessions ADD COLUMN thinking TEXT NOT NULL DEFAULT ''`,
		},
	},
	{
		id:       "0004_goal",
		tolerant: true,
		sql: []string{
			`ALTER TABLE sessions ADD COLUMN goal_text TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE sessions ADD COLUMN goal_status TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE sessions ADD COLUMN goal_rounds INTEGER NOT NULL DEFAULT 0`,
		},
	},
	{
		id:       "0005_usage",
		tolerant: true,
		sql: []string{
			`ALTER TABLE sessions ADD COLUMN usage_prompt INTEGER NOT NULL DEFAULT 0`,
			`ALTER TABLE sessions ADD COLUMN usage_cache_hit INTEGER NOT NULL DEFAULT 0`,
			`ALTER TABLE sessions ADD COLUMN usage_calls INTEGER NOT NULL DEFAULT 0`,
		},
	},
	{
		id:       "0006_usage_output",
		tolerant: true,
		sql: []string{
			`ALTER TABLE sessions ADD COLUMN usage_output INTEGER NOT NULL DEFAULT 0`,
		},
	},
	{
		// 会话来源：human=人工建的子对话（克隆父上下文的分支）。
		// 历史 aux 会话全是人工建的（当时 AI 派发一律建 task），一并回填，
		// 保证右栏「人工/AI」来源标记不打乱。
		id:       "0007_session_origin",
		tolerant: true,
		sql: []string{
			`ALTER TABLE sessions ADD COLUMN origin TEXT NOT NULL DEFAULT ''`,
			`UPDATE sessions SET origin='human' WHERE mode='aux' AND origin=''`,
		},
	},
	{
		// 文件快照（checkpoint）与交付成果（delivery）：对齐 ZCode 的 workspace
		// checkpoint 机制。checkpoint 记录一次文件改动前的内容（write /
		// edit 自动记录，snapshot_file 由模型在不可追踪修改前手动记录），
		// 编辑历史消息回退或按轮撤销时据此恢复；delivery 是模型调用
		// deliver_result 登记的最终交付文件清单，前端展示并提供下载。
		id: "0008_snapshots",
		sql: []string{
			`CREATE TABLE IF NOT EXISTS checkpoints (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
				seq INTEGER NOT NULL,
				tool_call_id TEXT NOT NULL DEFAULT '',
				tool_name TEXT NOT NULL DEFAULT '',
				path TEXT NOT NULL,
				existed_before INTEGER NOT NULL DEFAULT 1,
				before_content BLOB,
				after_hash TEXT NOT NULL DEFAULT '',
				after_size INTEGER NOT NULL DEFAULT 0,
				created_at TEXT NOT NULL DEFAULT ''
			)`,
			`CREATE INDEX IF NOT EXISTS idx_checkpoints_session ON checkpoints(session_id, seq)`,
			`CREATE TABLE IF NOT EXISTS deliveries (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
				seq INTEGER NOT NULL,
				path TEXT NOT NULL,
				note TEXT NOT NULL DEFAULT '',
				created_at TEXT NOT NULL DEFAULT ''
			)`,
			`CREATE INDEX IF NOT EXISTS idx_deliveries_session ON deliveries(session_id, seq)`,
		},
	},
	{
		// 快照正文改为落盘到工作区 .jxai/snapshots/（用户可见、可随工作区整体
		// 迁移，也避免大快照撑大 SQLite）；库里只留元数据与大小（before_size）。
		// 旧库里已存在的 before_content BLOB 继续兼容读取。
		id:       "0009_snapshot_before_size",
		tolerant: true,
		sql: []string{
			`ALTER TABLE checkpoints ADD COLUMN before_size INTEGER NOT NULL DEFAULT 0`,
		},
	},
	{
		// 派发关系语义修正：数字助理派发的是顶层工作任务，不是挂在主对话下的
		// 子对话。派发来源记到 dispatched_by（回报链：中断回报 / list_sessions
		// 的「我派生的」标记），parent_id 只留给人工建的子对话。
		// 历史数据里被错挂的派生任务（parent_id 指向助理主对话、origin 非 human）
		// 一并搬到正确语义下。
		id:       "0010_dispatch_toplevel",
		tolerant: true,
		sql: []string{
			`ALTER TABLE sessions ADD COLUMN dispatched_by TEXT NOT NULL DEFAULT ''`,
			`UPDATE sessions SET dispatched_by = parent_id, parent_id = '' ` +
				`WHERE parent_id != '' AND origin != 'human' ` +
				`AND parent_id IN (SELECT id FROM sessions WHERE mode = 'assistant')`,
		},
	},
	{
		// 子对话专家名：dispatch_sub 按专家预设派发时记下名字，系统提示词
		// 构建时按名解析追加（见 experts.go / agent.go 的 systemPrompt）。
		id:       "0011_session_expert",
		tolerant: true,
		sql: []string{
			`ALTER TABLE sessions ADD COLUMN expert TEXT NOT NULL DEFAULT ''`,
		},
	},
	{
		// 问题反馈（feedback.go）：客户端一键上报的问题/建议，只进不出——
		// 没有查看接口，排查时直接查库。diagnostics 存客户端附带的上下文 JSON 原文。
		id:       "0012_feedback",
		tolerant: true,
		sql: []string{
			`CREATE TABLE IF NOT EXISTS feedback (
				id          TEXT PRIMARY KEY,
				kind        TEXT NOT NULL DEFAULT 'other',
				content     TEXT NOT NULL,
				session_id  TEXT NOT NULL DEFAULT '',
				diagnostics TEXT NOT NULL DEFAULT '',
				version     TEXT NOT NULL DEFAULT '',
				created_at  TEXT NOT NULL
			)`,
		},
	},
	{
		// 反馈补标题列（对齐工单结构：标题+正文+图片；图片存文件系统，
		// 文件名约定 <反馈id>-<序号>.<ext>，见 feedback.go）。
		id:       "0013_feedback_title",
		tolerant: true,
		sql: []string{
			`ALTER TABLE feedback ADD COLUMN title TEXT NOT NULL DEFAULT ''`,
		},
	},
	{
		// 桌面端上传登记 + 会话后交付（deliver.go）：uploads 只登记带原件
		// 真实路径的桌面上传（uid 供模型在 deliver_file 里引用，原件路径即
		// 交付目标）；delivery_jobs 是模型登记、本轮结束后由系统执行的搬运
		// 队列（快照备份→原子替换→移动语义）。
		id:       "0014_upload_delivery",
		tolerant: true,
		sql: []string{
			`CREATE TABLE IF NOT EXISTS uploads (
				id          INTEGER PRIMARY KEY AUTOINCREMENT,
				session_id  TEXT NOT NULL,
				uid         TEXT NOT NULL,
				orig_path   TEXT NOT NULL DEFAULT '',
				copy_path   TEXT NOT NULL DEFAULT '',
				name        TEXT NOT NULL DEFAULT '',
				size        INTEGER NOT NULL DEFAULT 0,
				created_at  TEXT NOT NULL
			)`,
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_uploads_session_uid ON uploads(session_id, uid)`,
			`CREATE TABLE IF NOT EXISTS delivery_jobs (
				id          INTEGER PRIMARY KEY AUTOINCREMENT,
				session_id  TEXT NOT NULL,
				source_path TEXT NOT NULL,
				target_dir  TEXT NOT NULL,
				target_name TEXT NOT NULL,
				backup_path TEXT NOT NULL DEFAULT '',
				status      TEXT NOT NULL DEFAULT 'pending',
				error       TEXT NOT NULL DEFAULT '',
				created_at  TEXT NOT NULL,
				executed_at TEXT NOT NULL DEFAULT ''
			)`,
			`CREATE INDEX IF NOT EXISTS idx_delivery_jobs_session ON delivery_jobs(session_id, status)`,
		},
	},
	{
		// 会话内用过语音听写（粘性标记）：前端随 chat 请求上报 voiceUsed
		//（组件听写落框时打标记），置位后永久保持——环境快照据此稳定注入
		// 同音错字提示（agent.go），不因后续轮次改打字而撤下。
		id:       "0015_session_voice_used",
		tolerant: true,
		sql: []string{
			`ALTER TABLE sessions ADD COLUMN voice_used INTEGER NOT NULL DEFAULT 0`,
		},
	},
	{
		// 摘要行的覆盖起点（与 covers_up_to 成对）：本次/累计压缩区间的下界
		// seq。auto 合并存累计起点（合并链头部），manual 叠加存本次区间起点
		//——增量式压缩的可检索标注（2026-11-11 用户要求），摘要文本头同写。
		id:       "0016_message_covers_from",
		tolerant: true,
		sql: []string{
			`ALTER TABLE messages ADD COLUMN covers_from INTEGER NOT NULL DEFAULT 0`,
		},
	},
}

// createSchema 用迁移账本驱动建库：账本表自举，逐条执行未应用的迁移，
// 已应用的校验 checksum 防止历史被篡改（借鉴 ZCode 的 schema_migration 设计）。
func (s *Store) createSchema() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS schema_migration (
			id TEXT PRIMARY KEY,
			checksum TEXT NOT NULL,
			applied_at TEXT NOT NULL
		)`); err != nil {
		return fmt.Errorf("建迁移账本失败: %w", err)
	}
	for _, m := range storeMigrations {
		var sum string
		err := s.db.QueryRow(`SELECT checksum FROM schema_migration WHERE id=?`, m.id).Scan(&sum)
		switch {
		case err == nil:
			if sum != m.checksum() {
				return fmt.Errorf("迁移 %s 与账本 checksum 不一致：历史迁移被改动，拒绝启动", m.id)
			}
			continue
		case err != sql.ErrNoRows:
			return err
		}
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		ok := true
		for _, q := range m.sql {
			if _, err := tx.Exec(q); err != nil {
				if m.tolerant && strings.Contains(err.Error(), "duplicate column") {
					continue // 旧库早已手工加过该列
				}
				ok = false
				_ = tx.Rollback()
				return fmt.Errorf("迁移 %s 失败: %w", m.id, err)
			}
		}
		if !ok {
			return nil
		}
		if _, err := tx.Exec(`INSERT INTO schema_migration (id, checksum, applied_at) VALUES (?,?,?)`,
			m.id, m.checksum(), now()); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// migrateLegacy 把旧的 JSONL 存储（data/sessions/*.meta.json + *.jsonl）
// 一次性导入 SQLite，原文件原地保留为备份。
func (s *Store) migrateLegacy(legacyDir string) error {
	var done string
	err := s.db.QueryRow(`SELECT v FROM meta WHERE k='legacy_migrated'`).Scan(&done)
	if err == nil && done == "1" {
		return nil
	}
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	entries, err := os.ReadDir(legacyDir)
	if err == nil {
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".meta.json") {
				continue
			}
			id := strings.TrimSuffix(e.Name(), ".meta.json")
			meta := &SessionMeta{}
			if data, rerr := os.ReadFile(filepath.Join(legacyDir, e.Name())); rerr == nil {
				_ = json.Unmarshal(data, meta)
			}
			if meta.ID == "" {
				meta.ID = id
			}
			if meta.Mode == "" {
				meta.Mode = "task"
			}
			if uerr := s.Create(meta); uerr != nil {
				continue
			}
			if f, oerr := os.Open(filepath.Join(legacyDir, id+".jsonl")); oerr == nil {
				sc := bufio.NewScanner(f)
				sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
				seq := int64(0)
				for sc.Scan() {
					line := strings.TrimSpace(sc.Text())
					if line == "" {
						continue
					}
					m := Message{}
					if json.Unmarshal([]byte(line), &m) != nil {
						continue
					}
					seq++
					_ = s.AppendRow(id, &StoredMessage{Message: m, Seq: seq, Kind: kindChat, CreatedAt: meta.CreatedAt})
				}
				f.Close()
			}
		}
	}
	return s.setMeta("legacy_migrated", "1")
}

func (s *Store) setMeta(k, v string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO meta(k,v) VALUES(?,?)
		ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, v)
	return err
}

// ---------- 全局附属数据（待办与定时任务清单，存 meta 表） ----------

// SetGlobalData 写入一条全局附属数据（key 自动加 globaldata: 前缀）。
func (s *Store) SetGlobalData(key, value string) error {
	return s.setMeta("globaldata:"+key, value)
}

// GetGlobalData 读取全局附属数据；不存在返回空串。
func (s *Store) GetGlobalData(key string) string {
	var v string
	err := s.db.QueryRow(`SELECT v FROM meta WHERE k=?`, "globaldata:"+key).Scan(&v)
	if err != nil {
		return ""
	}
	return v
}

// ---------- 会话附属数据（todo 清单等，存 meta 表） ----------

// SetSessionData 写入一条会话附属数据（key 自动加 sessdata: 前缀）。
func (s *Store) SetSessionData(sessionID, key, value string) error {
	return s.setMeta("sessdata:"+key+":"+sessionID, value)
}

// GetSessionData 读取会话附属数据；不存在返回空串。
func (s *Store) GetSessionData(sessionID, key string) string {
	var v string
	err := s.db.QueryRow(`SELECT v FROM meta WHERE k=?`,
		"sessdata:"+key+":"+sessionID).Scan(&v)
	if err != nil {
		return ""
	}
	return v
}

// ---------- 待审批计划（计划审批不设时限：关软件重开也还挂着等审批） ----------

// PendingPlan 是一份已提交、还没被用户批准/修改的计划。存 meta 表
// （键 sessdata:pendingplan:<会话id>，一个会话只留最新一份：新计划覆盖旧的）。
//
// 为什么必须落库：计划审批与普通审批（perm.go 的 approvalTTL）/提问
// （interact.go 的 questionTTL）不一样——它**不设时限**。用户可能过一会儿才
// 回来，甚至关掉软件第二天再打开。内存里的等待者（App.questions）一重启就没了，
// 但计划本身要一直在，所以提交那一刻就落库；重启后由 pendingQuestions 读回来
// 重新挂成待审批卡，用户批准/修改走「恢复执行」那条分支（见 interact.go 的
// resolveQuestion / resolvePersistedPlan）。
type PendingPlan struct {
	ID        string `json:"id"`        // 提问 id：与内存等待者同一个 id，前后端靠它配对
	SessionID string `json:"sessionId"` // 提交计划的会话
	Plan      string `json:"plan"`      // 计划全文（Markdown）
	CreatedAt string `json:"createdAt"` // 提交时间
}

// SetPendingPlan 落一份待审批计划（同会话只留最新一份）。
func (s *Store) SetPendingPlan(p PendingPlan) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return s.SetSessionData(p.SessionID, "pendingplan", string(b))
}

// PendingPlanOf 取某会话的待审批计划；没有则 ok=false。
func (s *Store) PendingPlanOf(sessionID string) (PendingPlan, bool) {
	var p PendingPlan
	raw := s.GetSessionData(sessionID, "pendingplan")
	if raw == "" || json.Unmarshal([]byte(raw), &p) != nil || p.ID == "" {
		return PendingPlan{}, false
	}
	return p, true
}

// ClearPendingPlan 撤掉某会话的待审批计划（批准/修改、或判定过期时调用；幂等）。
func (s *Store) ClearPendingPlan(sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM meta WHERE k=?`, "sessdata:pendingplan:"+sessionID)
	return err
}

// PendingPlans 一次取齐所有待审批计划（/api/questions 的「重启后遗留」分支用）。
// 出错就当没有：少一张待审批卡，不该把提问接口带崩。
func (s *Store) PendingPlans() []PendingPlan {
	rows, err := s.db.Query(`SELECT v FROM meta WHERE k LIKE 'sessdata:pendingplan:%' AND v<>''`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := []PendingPlan{}
	for rows.Next() {
		var raw string
		if rows.Scan(&raw) != nil {
			continue
		}
		var p PendingPlan
		if json.Unmarshal([]byte(raw), &p) == nil && p.ID != "" && p.SessionID != "" {
			out = append(out, p)
		}
	}
	return out
}

// ---------- 会话异常中断标记（左侧栏时间位的「⚠ 已中断」） ----------

// 异常中断的类型码（存 meta 表，前端按码给悬停文案）。
const (
	stopError   = "error"   // 执行失败：模型/网关/网络/费用等
	stopMaxStep = "step"    // 达到步数上限自动停止
	stopRestart = "restart" // 服务在执行期间重启，本轮被中断
)

// SetLastStop 记下会话最近一轮的异常中断类型；kind 为空串即清掉标记（正常收口、
// 用户主动停止都算「没异常」）。服务重启导致的中断由 recoverInterrupted 在启动时
// 标记，所以这个标记必须落库——内存里的 runError 一重启就没了。
//
// 刻意存 meta 表而不是 sessions 的列：它是纯展示的提醒，不进 sessionCols，也就
// 不可能被 SaveMeta 拿着陈旧内存对象回写（status 列踩过的那个坑），顺带免一次
// 结构迁移。
func (s *Store) SetLastStop(id, kind string) error {
	if kind == "" {
		s.mu.Lock()
		defer s.mu.Unlock()
		_, err := s.db.Exec(`DELETE FROM meta WHERE k=?`, "laststop:"+id)
		return err
	}
	return s.setMeta("laststop:"+id, kind)
}

// LastStops 一次取齐所有带异常中断标记的会话（会话列表接口用，无标记的不在结果里）。
// 出错就当没有标记：少一个提醒，不该把整个列表带崩。
func (s *Store) LastStops() map[string]string {
	out := map[string]string{}
	rows, err := s.db.Query(`SELECT k, v FROM meta WHERE k LIKE 'laststop:%' AND v<>''`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if rows.Scan(&k, &v) == nil {
			out[strings.TrimPrefix(k, "laststop:")] = v
		}
	}
	return out
}

// PinnedTitles 一次取齐所有「标题被手动命名（钉住）」的会话（会话列表接口用：
// AI 自动标题组件的会话右键「恢复自动命名」按它显隐）。出错当没有：少一个
// 菜单项不该把整个列表带崩。
func (s *Store) PinnedTitles() map[string]bool {
	const prefix = "sessdata:" + titlePinKey + ":"
	out := map[string]bool{}
	rows, err := s.db.Query(`SELECT k FROM meta WHERE k LIKE ? AND v<>''`, prefix+"%")
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		if rows.Scan(&k) == nil {
			out[strings.TrimPrefix(k, prefix)] = true
		}
	}
	return out
}

// ---------- 停止原因记录（谁停的 / 什么时候停的，重启后仍查得出来） ----------

// 停止原因的两类触发者。
const (
	stopByUser   = "user"   // 用户点击停止按钮（POST /api/sessions/{id}/stop → App.stopRun）
	stopBySystem = "system" // 服务在执行期间重启 / 进程崩溃等异常中断
)

// StopRecord 是「最近一次停止这件事」的落库记录，存 meta 表（键
// sessdata:stoprec:<会话id>，见 SetStopRecord）。为什么要落库：用户点停止
// 这件事原先只记在内存的 sessionRun.stopped 里，服务一重启就没了，启动恢复
// 只能看到 sessions.status='running'，于是把「用户主动叫停」误报成「服务重启
// 中断」，数字助理据此还会自作主张重新派发。落库后重启仍能查出是谁停的、
// 什么时候停的，回报口径也就分得开。
//
// 兼容性：旧会话没有这条记录时 GetStopRecord 返回零值（Kind 为空串），
// 一律按「未记录」处理——不参与任何判定，也不会让谁因为缺字段起不来。
type StopRecord struct {
	Kind   string `json:"kind,omitempty"`   // user=用户手动停止 / system=系统异常中断 / 空=未记录
	Actor  string `json:"actor,omitempty"`  // 触发者：user=用户 / system=系统
	At     string `json:"at,omitempty"`     // 停止时间（本地时间 YYYY-MM-DD HH:MM:SS）
	AtMs   int64  `json:"atMs,omitempty"`   // 停止时间的毫秒值（精度要求高的场景用）
	Manual bool   `json:"manual,omitempty"` // 用户已请求停止、但这一轮尚未收口：重启恢复按「用户停止」优先认它
	Note   string `json:"note,omitempty"`   // 补充说明（「用户点击停止按钮」/「服务在执行期间重启」）
	// 累计计数（跨重启保留，别被后来的记录覆盖）：用户此前手动停过这个会话几次、
	// 最近一次是什么时候——「用户停过」这件事重启后仍要查得出来。
	UserStops  int    `json:"userStops,omitempty"`
	LastUserAt string `json:"lastUserAt,omitempty"`
}

const stopRecordKey = "stoprec"

// SetStopRecord 落库一条停止记录（覆盖旧值，但累计计数与「最近一次用户停止
// 时间」沿用旧记录，不会被后来的系统中断记录抹掉）。
func (s *Store) SetStopRecord(id string, rec StopRecord) error {
	old := s.GetStopRecord(id)
	if rec.Kind == stopByUser {
		rec.UserStops = old.UserStops + 1
		rec.LastUserAt = rec.At
	} else {
		rec.UserStops = old.UserStops
		rec.LastUserAt = old.LastUserAt
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return s.SetSessionData(id, stopRecordKey, string(b))
}

// GetStopRecord 读回停止记录；没有记录（旧数据）或解析失败时返回零值
// （Kind 为空串 = 未记录），调用方据此走原有默认口径。
func (s *Store) GetStopRecord(id string) StopRecord {
	var rec StopRecord
	raw := strings.TrimSpace(s.GetSessionData(id, stopRecordKey))
	if raw == "" {
		return rec
	}
	if json.Unmarshal([]byte(raw), &rec) != nil {
		return StopRecord{}
	}
	return rec
}

// ClearStopPending 清掉「用户已请求停止、但这一轮尚未收口」的标志：这一轮已经
// 收口了（正常完成 / 停止 / 报错都算），停止记录本身保留（历史仍可查），只是
// 下一次中断不再按「用户停止」认——那已经是新的一轮了。
func (s *Store) ClearStopPending(id string) error {
	rec := s.GetStopRecord(id)
	if !rec.Manual {
		return nil
	}
	rec.Manual = false
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return s.SetSessionData(id, stopRecordKey, string(b))
}

// ---------- 会话 ----------

const sessionCols = `id, title, mode, workspace, parent_id, provider, model, permission, plan_mode, goal_mode, tools, remote, archived, unread, status, created_at, updated_at, thinking, goal_text, goal_status, goal_rounds, usage_prompt, usage_cache_hit, usage_output, usage_calls, origin, dispatched_by, expert, voice_used`

func (s *Store) Create(m *SessionMeta) error { return s.SaveMeta(m) }

// dbExecer 是 *sql.DB 与 *sql.Tx 的共同执行面：会话行的写入 SQL 只此一份
// （SaveMeta 单条写、CreateWithRows 事务内写，都走 upsertSession）。
type dbExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// CreateWithRows 在一个事务里建会话并整批写入它的历史行（以及随分支继承过来的
// 上传登记）：要么全有、要么全无。
//
// 为什么必须原子（2026-11-16 事故的两个根因都在这）：
//  1. 列表里不会再出现「正文为空的半成品」——此前 sessions 行 0.04s 就落库可见，
//     消息要十几秒才写完；用户在这个窗口里归档/删除它，就得到一条「能对话、但
//     列表里找不到」的会话。
//  2. 整批是一个提交——此前逐行 AppendRow 每行一次 fsync（实测 3.13ms/行，
//     4400 行 = 13.9s），现在同一个父会话只要 0.2s 量级。
//
// uploads 由调用方先在事务外读好传进来（Store 的读方法自己取锁，事务内再读会死锁）；
// 放进同一事务是因为「建好会话 → 复制上传登记」中间若被删除插队，那批登记就成了
// 没有主人的死数据（实测：并发删除留下 3 条孤儿 uploads）。
func (s *Store) CreateWithRows(m *SessionMeta, rows []*StoredMessage, uploads []*Upload) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // 已提交时是空操作
	if err := upsertSession(tx, m); err != nil {
		return err
	}
	if err := insertMessagesTx(tx, m.ID, rows); err != nil {
		return err
	}
	for _, u := range uploads {
		if _, err := tx.Exec(`INSERT INTO uploads (session_id, uid, orig_path, copy_path, name, size, created_at)
			VALUES(?,?,?,?,?,?,?)`, m.ID, u.UID, u.OrigPath, u.CopyPath, u.Name, u.Size, u.CreatedAt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// insertMessagesTx 在事务内整批插入消息行（调用方负责提交）；口径与 appendRowLocked
// 一致：只有用户输入与模型最终输出会刷新 sessions.updated_at（见 touchesActivity）。
func insertMessagesTx(tx *sql.Tx, id string, rows []*StoredMessage) error {
	if len(rows) == 0 {
		return nil
	}
	stmt, err := tx.Prepare(insertMessageSQL)
	if err != nil {
		return err
	}
	defer stmt.Close()
	touch := false
	for _, sm := range rows {
		args, err := messageInsertArgs(id, sm)
		if err != nil {
			return err
		}
		if _, err := stmt.Exec(args...); err != nil {
			return err
		}
		if sm.touchesActivity() {
			touch = true
		}
	}
	if touch {
		_, _ = tx.Exec(`UPDATE sessions SET updated_at=? WHERE id=?`, now(), id)
	}
	return nil
}

func (s *Store) SaveMeta(m *SessionMeta) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return upsertSession(s.db, m)
}

// upsertSession 写会话行（列清单与 ON CONFLICT 的唯一来源）。
// 注意：下面的 UPDATE 刻意不写 status——它只由 UpdateStatus 维护（执行中/空闲）；
// 同理不写 voice_used——它只由 MarkVoiceUsed 单调置位（chat 上报路径），陈旧
// 内存对象全列回写不得把它冲回去。
// 否则 appendMessage 之类拿着陈旧内存对象回写，会把 running 冲成 idle，
// 导致「正在执行」在侧栏与重启恢复里都不生效。
func upsertSession(ex dbExecer, m *SessionMeta) error {
	tools := ""
	if len(m.Tools) > 0 {
		if b, err := json.Marshal(m.Tools); err == nil {
			tools = string(b)
		}
	}
	remote := ""
	if m.Remote != nil {
		// SSH 密码落盘前 DPAPI 加密（副本上做，内存对象保持明文供连接使用）
		rr := *m.Remote
		if rr.Password != "" {
			if enc, err := protectSecret(rr.Password); err == nil {
				rr.Password = enc
			}
		}
		if b, err := json.Marshal(&rr); err == nil {
			remote = string(b)
		}
	}
	_, err := ex.Exec(`INSERT INTO sessions(`+sessionCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET title=excluded.title, mode=excluded.mode,
		workspace=excluded.workspace, parent_id=excluded.parent_id, provider=excluded.provider,
		model=excluded.model, permission=excluded.permission, plan_mode=excluded.plan_mode,
		goal_mode=excluded.goal_mode, tools=excluded.tools, remote=excluded.remote,
		archived=excluded.archived, unread=excluded.unread,
		updated_at=excluded.updated_at, thinking=excluded.thinking,
		goal_text=excluded.goal_text, goal_status=excluded.goal_status, goal_rounds=excluded.goal_rounds,
		usage_prompt=excluded.usage_prompt, usage_cache_hit=excluded.usage_cache_hit,
		usage_output=excluded.usage_output, usage_calls=excluded.usage_calls, origin=excluded.origin,
		dispatched_by=excluded.dispatched_by, expert=excluded.expert`,
		m.ID, m.Title, m.Mode, m.Workspace, m.ParentID, m.Provider, m.Model,
		permOf(m), boolInt(m.PlanMode), boolInt(m.GoalMode), tools, remote,
		boolInt(m.Archived), boolInt(m.Unread), m.Status, m.CreatedAt, m.UpdatedAt, m.Thinking,
		m.GoalText, m.GoalStatus, m.GoalRounds, m.UsagePrompt, m.UsageCacheHit, m.UsageOutput, m.UsageCalls,
		m.Origin, m.DispatchedBy, m.Expert, boolInt(m.VoiceUsed))
	return err
}

func permOf(m *SessionMeta) string {
	if m.Permission == "" {
		return "workspace-write"
	}
	return m.Permission
}

// TouchRunMeta 只回写运行期会变化的列（用量计数与 updated_at）。列所有权约定
// （同 SaveMeta 之于 status 的先例）：配置列（权限/能力/模型/思考档位等）只归
// 配置写入口（PATCH / 权限升级函数）全量写；运行体热路径（appendMessage 系列、
// 流尾用量回调）只碰运行列——否则拿着陈旧内存对象的全列回写会把用户刚在面板上
// 改好的权限静默覆盖回旧值（运行中改权限丢失的根因）。
func (s *Store) TouchRunMeta(m *SessionMeta) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE sessions SET usage_prompt=?, usage_cache_hit=?, usage_output=?, usage_calls=?, updated_at=? WHERE id=?`,
		m.UsagePrompt, m.UsageCacheHit, m.UsageOutput, m.UsageCalls, m.UpdatedAt, m.ID)
	return err
}

// MarkVoiceUsed 置位会话的语音听写粘性标记（用过一次即永久保持）。列所有权
// 归本函数独占：SaveMeta 的 UPDATE 不回写该列（同 status 之于 UpdateStatus 的
// 先例），陈旧内存对象的全列回写不会把已置位的标记冲掉。
func (s *Store) MarkVoiceUsed(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE sessions SET voice_used=1 WHERE id=?`, id)
	return err
}

func scanSession(sc interface{ Scan(dest ...any) error }) (*SessionMeta, error) {
	m := &SessionMeta{}
	var perm, tools, remote string
	var plan, goal, arch, unread, vu int
	err := sc.Scan(&m.ID, &m.Title, &m.Mode, &m.Workspace, &m.ParentID,
		&m.Provider, &m.Model, &perm, &plan, &goal, &tools, &remote,
		&arch, &unread, &m.Status, &m.CreatedAt, &m.UpdatedAt, &m.Thinking,
		&m.GoalText, &m.GoalStatus, &m.GoalRounds, &m.UsagePrompt, &m.UsageCacheHit, &m.UsageOutput, &m.UsageCalls,
		&m.Origin, &m.DispatchedBy, &m.Expert, &vu)
	if err != nil {
		return nil, err
	}
	m.Permission = perm
	m.PlanMode = plan == 1
	m.GoalMode = goal == 1
	m.Archived = arch == 1
	m.Unread = unread == 1
	m.VoiceUsed = vu == 1
	if tools != "" {
		_ = json.Unmarshal([]byte(tools), &m.Tools)
	}
	if remote != "" {
		r := &RemoteWorkspace{}
		if json.Unmarshal([]byte(remote), r) == nil && r.Host != "" {
			r.Password = unprotectSecret(r.Password) // 透明解密 DPAPI 密文
			m.Remote = r
		}
	}
	return m, nil
}

func (s *Store) Get(id string) (*SessionMeta, error) {
	row := s.db.QueryRow(`SELECT `+sessionCols+` FROM sessions WHERE id=?`, id)
	m, err := scanSession(row)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("会话 %s 不存在", id)
	}
	return m, err
}

// List 返回全部会话，按更新时间倒序。
func (s *Store) List() ([]*SessionMeta, error) {
	rows, err := s.db.Query(`SELECT ` + sessionCols + ` FROM sessions ORDER BY updated_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*SessionMeta{}
	for rows.Next() {
		m, err := scanSession(rows)
		if err != nil {
			continue
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Children 返回挂在某会话下的子会话（派发子任务 / 辅助对话）。
func (s *Store) Children(parentID string) ([]*SessionMeta, error) {
	rows, err := s.db.Query(`SELECT `+sessionCols+` FROM sessions WHERE parent_id=? ORDER BY updated_at DESC`, parentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*SessionMeta{}
	for rows.Next() {
		m, err := scanSession(rows)
		if err != nil {
			continue
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.Exec(`DELETE FROM messages WHERE session_id=?`, id); err != nil {
		return err
	}
	_, _ = s.db.Exec(`DELETE FROM meta WHERE k=?`, "laststop:"+id) // 顺带清掉异常中断标记
	// 会话附属数据（sessdata:<键>:<会话id>：待审批计划/标题钉住/组件插件覆盖…）
	// 一并清掉——会话没了这些就是死数据（此前只清 laststop，sessdata 一直漏）。
	_, _ = s.db.Exec(`DELETE FROM meta WHERE k LIKE 'sessdata:%:' || ?`, id)
	_, err := s.db.Exec(`DELETE FROM sessions WHERE id=?`, id)
	return err
}

// ClearSession 清空一个会话的全部历史：消息表整表清掉（含摘要、环境快照、
// 请求环形缓存、审计行），随消息产生的工件（文件快照、交付登记、上传登记、
// 待执行交付作业）一并清掉，会话附属 meta（laststop / sessdata:*）也删掉；
// 会话自身运行态计数归零（status=idle、未读=0、用量=0）。
// 会话本体保留（id、标题、工作目录、权限、模型、thinking、工具开关都不动），
// 因此清完就是一个「全新的同一个对话」——子会话（parent_id 指向它）与
// 待办/定时任务记录不在此列，清空只作用于这个会话自己的历史。
// 返回删掉的消息条数（供前端显示「已清空 N 条」）。供设置页
// 「对话历史与压缩 · 清空数字助理主对话」使用；会话正在执行时由调用方拒绝。
func (s *Store) ClearSession(id string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	var msgs int64
	// 带 session_id 的表：消息与本会话的全部工件登记
	for _, q := range []string{
		`DELETE FROM messages WHERE session_id=?`,
		`DELETE FROM checkpoints WHERE session_id=?`,
		`DELETE FROM deliveries WHERE session_id=?`,
		`DELETE FROM uploads WHERE session_id=?`,
		`DELETE FROM delivery_jobs WHERE session_id=?`,
	} {
		res, err := tx.Exec(q, id)
		if err != nil {
			_ = tx.Rollback()
			return 0, err
		}
		if strings.HasSuffix(q, "FROM messages WHERE session_id=?") {
			msgs, _ = res.RowsAffected()
		}
	}
	// 会话附属 meta：异常中断标记、待审批计划、运行属主、停止记录
	keys := []string{"laststop:" + id, "sessdata:pendingplan:" + id,
		"sessdata:" + runOwnerKey + ":" + id, "sessdata:" + stopRecordKey + ":" + id}
	for _, k := range keys {
		if _, err := tx.Exec(`DELETE FROM meta WHERE k=?`, k); err != nil {
			_ = tx.Rollback()
			return 0, err
		}
	}
	if _, err := tx.Exec(`UPDATE sessions SET status='idle', unread=0,
			usage_prompt=0, usage_cache_hit=0, usage_calls=0, usage_output=0, updated_at=?
		WHERE id=?`, now(), id); err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return msgs, nil
}

func (s *Store) UpdateStatus(id, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE sessions SET status=? WHERE id=?`, status, id)
	return err
}

// RepointWorkspace 把显式挂在 old 目录下的会话改指 new（默认工作区改名迁移用：
// 旧版的默认工作区是「安装目录\工作区」，改名成「默认工作区」后，挂过旧路径的
// 会话要跟着走，否则会指向一个已不存在的文件夹）。未单独设过工作目录的会话存
// 的是空串、本来就跟随默认工作区，无需处理。返回改动的会话数。
// 比较忽略大小写（Windows 盘符/目录名不敏感）。
func (s *Store) RepointWorkspace(old, new string) (int, error) {
	old, new = strings.TrimSpace(old), strings.TrimSpace(new)
	if old == "" || new == "" {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE sessions SET workspace=? WHERE workspace=? COLLATE NOCASE`, new, old)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// RunningSessions 返回状态为 running 的会话（服务启动时做中断恢复用）。
func (s *Store) RunningSessions() ([]*SessionMeta, error) {
	rows, err := s.db.Query(`SELECT ` + sessionCols + ` FROM sessions WHERE status='running'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*SessionMeta{}
	for rows.Next() {
		if m, err := scanSession(rows); err == nil {
			out = append(out, m)
		}
	}
	return out, rows.Err()
}

// ---------- 消息 ----------

// Append 追加一条普通对话消息（kind=chat），seq 自动递增，并刷新会话更新时间。
func (s *Store) Append(id string, m Message) error {
	return s.AppendRow(id, &StoredMessage{Message: m, Kind: kindChat, CreatedAt: now()})
}

// AppendRow 追加一条完整消息记录；Seq 为 0 时自动分配。
func (s *Store) AppendRow(id string, sm *StoredMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appendRowLocked(id, sm)
}

// keepRequests 是每会话保留的模型请求快照行（kind=request）条数：最近
// 三轮足够观察相邻请求间的变化与缓存影响；全量上下文体积大，逐条留档会
// 让库无界增长。
const keepRequests = 3

// AppendRequestRow 追加一条模型输入快照行（kind=request），写入后裁掉
// 更早的行，每会话只保留最近 keepRequests 条（环形）。
func (s *Store) AppendRequestRow(id string, sm *StoredMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.appendRowLocked(id, sm); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM messages WHERE session_id=? AND kind='request' AND seq NOT IN
		(SELECT seq FROM messages WHERE session_id=? AND kind='request' ORDER BY seq DESC LIMIT ?)`,
		id, id, keepRequests)
	return err
}

// RecentRequestRows 取最近 n 条模型输入快照行（旧→新返回）；不足 n 条给实际数量。
func (s *Store) RecentRequestRows(id string, n int) ([]*StoredMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT `+messageCols+` FROM messages WHERE session_id=? AND kind='request' ORDER BY seq DESC LIMIT ?`, id, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*StoredMessage
	for rows.Next() {
		sm, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sm)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// touchesActivity 判断一条刚落库的消息算不算「会话活动」，即是否刷新
// sessions.updated_at。这一列只服务侧栏/会话列表的「最近更新」排序，
// 语义只认两个时刻：**用户最后一次输入**、**模型最后一次最终输出**
// （无工具调用的 assistant 行——与逐字搜索的口径一致，见 handleSearchContent）。
// 工具结果、带 tool_calls 的中间步、env/prompt/summary/report 等注入行一律
// 不算：一轮长任务里它们成串出现，会把会话反复顶到列表最前，几个工作任务
// 同时跑时侧栏来回跳、点谁错谁。
// 系统通知类（上传/回退/交付/网页查看）若确实要刷新，由调用方显式写
// UpdatedAt 并 SaveMeta，不走这里。
func (sm *StoredMessage) touchesActivity() bool {
	if sm.Kind != kindChat {
		return false
	}
	switch sm.Role {
	case "user":
		return true
	case "assistant":
		return len(sm.ToolCalls) == 0
	}
	return false
}

// insertMessageSQL 与 messageInsertArgs 是消息行写入的唯一来源：单行追加
// （appendRowLocked）与建会话时整批灌入（insertMessagesTx）共用同一份列顺序。
const insertMessageSQL = `INSERT INTO messages
		(session_id, seq, role, content, tool_calls, tool_call_id, kind, origin, compact, covers_up_to, covers_from, superseded, created_at, thinking)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`

func messageInsertArgs(id string, sm *StoredMessage) ([]any, error) {
	var content any
	if sm.Content != nil {
		content = sm.Text()
	}
	var toolCalls any
	if len(sm.ToolCalls) > 0 {
		b, err := json.Marshal(sm.ToolCalls)
		if err != nil {
			return nil, err
		}
		toolCalls = string(b)
	}
	var compact any
	if sm.Compact != "" {
		compact = sm.Compact
	}
	return []any{id, sm.Seq, sm.Role, content, toolCalls, sm.ToolCallID, sm.Kind, sm.Origin,
		compact, sm.CoversUpTo, sm.CoversFrom, boolInt(sm.Superseded), sm.CreatedAt, sm.Thinking}, nil
}

func (s *Store) appendRowLocked(id string, sm *StoredMessage) error {
	if sm.Seq == 0 {
		if err := s.db.QueryRow(`SELECT COALESCE(MAX(seq),0)+1 FROM messages WHERE session_id=?`, id).Scan(&sm.Seq); err != nil {
			return err
		}
	}
	args, err := messageInsertArgs(id, sm)
	if err != nil {
		return err
	}
	if _, err := s.db.Exec(insertMessageSQL, args...); err != nil {
		return err
	}
	// 只有用户输入与模型最终输出刷新「最近更新」时间（口径见 touchesActivity）
	if sm.touchesActivity() {
		_, _ = s.db.Exec(`UPDATE sessions SET updated_at=? WHERE id=?`, now(), id)
	}
	return nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

const messageCols = `id, session_id, seq, role, content, tool_calls, tool_call_id, kind, origin, compact, covers_up_to, covers_from, superseded, created_at, thinking`

func scanMessage(sc interface{ Scan(dest ...any) error }) (*StoredMessage, error) {
	sm := &StoredMessage{}
	var content, toolCalls, compact, thinking sql.NullString
	var sup int
	err := sc.Scan(&sm.ID, &sm.SessionID, &sm.Seq, &sm.Role, &content, &toolCalls,
		&sm.ToolCallID, &sm.Kind, &sm.Origin, &compact, &sm.CoversUpTo, &sm.CoversFrom, &sup, &sm.CreatedAt, &thinking)
	if err != nil {
		return nil, err
	}
	if content.Valid {
		sm.Content = content.String
	}
	if toolCalls.Valid && toolCalls.String != "" {
		_ = json.Unmarshal([]byte(toolCalls.String), &sm.ToolCalls)
	}
	sm.Compact = compact.String
	sm.Superseded = sup == 1
	if thinking.Valid {
		sm.Thinking = thinking.String
	}
	return sm, nil
}

// Messages 返回会话全部消息（按 seq 升序），展开为模型/前端通用的 Message 形态。
func (s *Store) Messages(id string) ([]Message, error) {
	rows, err := s.db.Query(`SELECT `+messageCols+` FROM messages WHERE session_id=? ORDER BY seq`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Message{}
	for rows.Next() {
		sm, err := scanMessage(rows)
		if err != nil {
			continue
		}
		if sm.Kind == "summary" {
			continue // 摘要只在组装上下文时按管线注入，不进入普通消息流
		}
		out = append(out, sm.Message)
	}
	return out, rows.Err()
}

// MessagesWithSeq 同 Messages 的过滤规则，但保留 seq 等存储元信息，
// 供前端定位（搜索命中跳转滚动）使用。
func (s *Store) MessagesWithSeq(id string) ([]*StoredMessage, error) {
	rows, err := s.db.Query(`SELECT `+messageCols+` FROM messages WHERE session_id=? ORDER BY seq`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*StoredMessage{}
	for rows.Next() {
		sm, err := scanMessage(rows)
		if err != nil {
			continue
		}
		if sm.Kind == "summary" {
			continue // 摘要只在组装上下文时按管线注入，不进入普通消息流
		}
		out = append(out, sm)
	}
	return out, rows.Err()
}

// ---------- 会话详情的窗口读（不再全量读整段历史） ----------
//
// 详情接口是「打开会话」的必经路径，此前每次都把该会话整段历史读出来再切窗口
// 下发。库到 2 GB 后，页冷时那一次全量读要几十秒（实测最大会话 9177 条、冷读
// 43 s；全库扫描 25 s），而界面一次只看最近一批。下面几个方法让窗口按 seq
// 边界直接定位、只读命中的那一段：定切点、算剩余条数、对齐回合起点、按范围取行。

// SessionSeqAt 取会话里倒数第 n 条（n 从 1 起）的 seq；before>0 时只在 seq<before
// 的行里数（上翻接力用）。found=false 表示该范围内的行数不足 n（此时窗口起点
// 用 0＝从头取）。
func (s *Store) SessionSeqAt(id string, before int64, n int) (int64, bool, error) {
	if n < 1 {
		return 0, false, nil
	}
	q := `SELECT seq FROM messages WHERE session_id=?`
	args := []any{id}
	if before > 0 {
		q += ` AND seq<?`
		args = append(args, before)
	}
	q += ` ORDER BY seq DESC LIMIT 1 OFFSET ?`
	args = append(args, n-1)
	var seq int64
	err := s.db.QueryRow(q, args...).Scan(&seq)
	if err == sql.ErrNoRows {
		return 0, false, nil
	}
	return seq, err == nil, err
}

// SessionCountBefore 返回 seq<cut 的行数（含摘要行）——分批加载的「上面还有多少条」。
func (s *Store) SessionCountBefore(id string, cut int64) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE session_id=? AND seq<?`, id, cut).Scan(&n)
	return n, err
}

// SessionTurnStartBefore 从 seq<=at（at<=0 不限）往前找最近的「回合起点」行，
// 返回它的 seq；找不到返回 0。回合起点口径与前端一致（isTurnStartMsg，见
// server.go）：user 行、kind 为 chat/aiuser（老库空 kind 也算），正文不是注入通知。
// 逐条向前查，典型一两次命中——分批窗口的起点要扩到含完整回合（见 alignTurnStart）。
func (s *Store) SessionTurnStartBefore(id string, at int64) (int64, error) {
	cur := at
	for i := 0; i < 64; i++ {
		q := `SELECT seq, role, kind, COALESCE(content,'') FROM messages WHERE session_id=? AND role='user' AND kind IN ('','chat','aiuser')`
		args := []any{id}
		if cur > 0 {
			q += ` AND seq<=?`
			args = append(args, cur)
		}
		q += ` ORDER BY seq DESC LIMIT 1`
		var seq int64
		var role, kind, content string
		err := s.db.QueryRow(q, args...).Scan(&seq, &role, &kind, &content)
		if err == sql.ErrNoRows {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		if isTurnStartMsg(&StoredMessage{Message: Message{Role: role, Content: content}, Seq: seq, Kind: kind}) {
			return seq, nil
		}
		cur = seq - 1
	}
	return 0, nil
}

// SessionFirstKind 取会话最小 seq 行的 kind（空串＝没有行）。inherit 标记行不与
// 后续首批拆开时要用（见 alignTurnStart）。
func (s *Store) SessionFirstKind(id string) (string, error) {
	var kind string
	err := s.db.QueryRow(`SELECT kind FROM messages WHERE session_id=? ORDER BY seq LIMIT 1`, id).Scan(&kind)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return kind, err
}

// SessionWindow 取会话的一段行：cut 是起点 seq（含，0＝从头），hi 是终点 seq
// （不含，0＝到末尾）。结果含摘要行，按 seq 升序。
func (s *Store) SessionWindow(id string, cut, hi int64) ([]*StoredMessage, error) {
	q := `SELECT ` + messageCols + ` FROM messages WHERE session_id=? AND seq>=?`
	args := []any{id, cut}
	if hi > 0 {
		q += ` AND seq<?`
		args = append(args, hi)
	}
	q += ` ORDER BY seq`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*StoredMessage{}
	for rows.Next() {
		if sm, err := scanMessage(rows); err == nil {
			out = append(out, sm)
		}
	}
	return out, rows.Err()
}

// MessagesOfKinds 取会话里指定 kind 的行（按 seq 升序）。会话详情接口用它把
// 摘要行并入 UI 下发副本（前端要在压缩真实发生的位置显示常显的压缩卡片：
// 覆盖到哪一条 + 展开看完整摘要；MessagesWithSeq 的过滤口径不动，历史读取
// 工具等仍拿不到摘要行），并只取 env 快照行来渲染「模型实收消息」——这两类
// 之外不必把整段聊天正文也读出来。
func (s *Store) MessagesOfKinds(id string, kinds ...string) ([]*StoredMessage, error) {
	if len(kinds) == 0 {
		return nil, nil
	}
	args := []any{id}
	ph := make([]string, 0, len(kinds))
	for _, k := range kinds {
		ph = append(ph, "?")
		args = append(args, k)
	}
	rows, err := s.db.Query(`SELECT `+messageCols+` FROM messages WHERE session_id=? AND kind IN (`+strings.Join(ph, ",")+`) ORDER BY seq`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*StoredMessage{}
	for rows.Next() {
		if sm, err := scanMessage(rows); err == nil {
			out = append(out, sm)
		}
	}
	return out, rows.Err()
}

// LastPromptBefore 取 seq<cut 的最后一条 prompt 行（窗口瘦身要的比较基线：窗口内
// 第一条快照是全文还是空壳，取决于它与窗口前那条快照有没有变化），没有则返回 nil。
func (s *Store) LastPromptBefore(id string, cut int64) (*StoredMessage, error) {
	q := `SELECT ` + messageCols + ` FROM messages WHERE session_id=? AND kind='prompt'`
	args := []any{id}
	if cut > 0 {
		q += ` AND seq<?`
		args = append(args, cut)
	}
	q += ` ORDER BY seq DESC LIMIT 1`
	sm, err := scanMessage(s.db.QueryRow(q, args...))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return sm, nil
}

// RawMessages 分页读取原生历史（含摘要行，未做任何折叠），供历史查询工具与压缩使用。
func (s *Store) RawMessages(id string, offset, limit int) ([]*StoredMessage, int, error) {
	var total int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE session_id=?`, id).Scan(&total); err != nil {
		return nil, 0, err
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := s.db.Query(`SELECT `+messageCols+` FROM messages WHERE session_id=? ORDER BY seq LIMIT ? OFFSET ?`, id, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []*StoredMessage{}
	for rows.Next() {
		if sm, err := scanMessage(rows); err == nil {
			out = append(out, sm)
		}
	}
	return out, total, rows.Err()
}

// MessageCount 返回会话的消息条数。长期助理主对话的版本清单只要条数、
// 不读正文（那边一版几万条，读完只为数字数不值得）。
func (s *Store) MessageCount(id string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE session_id=?`, id).Scan(&n)
	return n, err
}

// LastSeq 返回会话当前的最后一个 seq（无消息返回 0）。
// 上下文继承要一次性算好新 seq 再落库，需要这个基线。
func (s *Store) LastSeq(id string) (int64, error) {
	var n int64
	err := s.db.QueryRow(`SELECT COALESCE(MAX(seq),0) FROM messages WHERE session_id=?`, id).Scan(&n)
	return n, err
}

// LastUserChat 取会话最后一条用户发言（role=user 且 kind 为 chat/空——AI 注入的
// aiuser/report 行不算，与前端 userChatLanded 同口径）。运行态接口 /run 用它回答
// 「刚才那条消息服务端收下了没」：发送断连兜底只需要这一条，不必为此拉整段历史
//（超长对话整包几 MB，远程手机上正是它把下载通道占满）。
func (s *Store) LastUserChat(id string) (*StoredMessage, error) {
	row := s.db.QueryRow(`SELECT `+messageCols+` FROM messages WHERE session_id=? AND role='user' AND (kind='' OR kind='chat') ORDER BY seq DESC LIMIT 1`, id)
	sm, err := scanMessage(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return sm, err
}

// RawMessagesAll 读取会话全部消息（含摘要行），供上下文组装与压缩使用。
func (s *Store) RawMessagesAll(id string) ([]*StoredMessage, error) {
	rows, err := s.db.Query(`SELECT `+messageCols+` FROM messages WHERE session_id=? ORDER BY seq`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*StoredMessage{}
	for rows.Next() {
		if sm, err := scanMessage(rows); err == nil {
			out = append(out, sm)
		}
	}
	return out, rows.Err()
}

// EditUserMessage 编辑重发的原子落地（语义对齐 ZCode 的 editUserQuery：同会话
// 截断后重发）：事务内删除 seq 之后的全部记录并改写该条用户消息正文。
// 返回被移除的条数，供前端确认提示用。
func (s *Store) EditUserMessage(sessionID string, seq int64, content string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var removed int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE session_id=? AND seq>?`, sessionID, seq).Scan(&removed); err != nil {
		return 0, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	if err := deleteFrom(tx, sessionID, ">", seq); err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	res, err := tx.Exec(`UPDATE messages SET content=? WHERE session_id=? AND seq=?`, content, sessionID, seq)
	if err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		_ = tx.Rollback()
		return 0, fmt.Errorf("会话 %s 里不存在 seq=%d 的消息", sessionID, seq)
	}
	return removed, tx.Commit()
}

// TruncateFrom 整条撤回的原子落地：删除 seq **起（含）** 的全部记录。用户想收回
// 一条已发出的消息、让这次打扰没发生过——消息本身、它之后模型的话与工具过程、
// 随它落库的 env 快照 / prompt 快照 / 审计行一并消失；时间提示词不是存储行
// （组装期从用户消息派生，见 context.go timeAfter），消息没了它自然没了。
// 返回被移除的条数。
func (s *Store) TruncateFrom(sessionID string, seq int64) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var removed int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE session_id=? AND seq>=?`, sessionID, seq).Scan(&removed); err != nil {
		return 0, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	if err := deleteFrom(tx, sessionID, ">=", seq); err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	return removed, tx.Commit()
}

// deleteFrom 在调用方的事务里删除会话里 seq 落在边界之外的行，连同锚定在这些
// 行上的文件快照与交付登记（它们引用的消息行已不存在，留着会让下次回退拿到
// 错误的状态基线），并刷新会话更新时间。编辑重发（边界「之后」）与整条撤回
// （边界「起含」）共用这一段。cmp 是 SQL 比较符字面量，只由本包两个调用点传入。
func deleteFrom(tx *sql.Tx, sessionID, cmp string, seq int64) error {
	for _, table := range []string{"messages", "checkpoints", "deliveries"} {
		if _, err := tx.Exec(`DELETE FROM `+table+` WHERE session_id=? AND seq `+cmp+` ?`, sessionID, seq); err != nil {
			return err
		}
	}
	_, err := tx.Exec(`UPDATE sessions SET updated_at=? WHERE id=?`, now(), sessionID)
	return err
}

// MessageAt 取会话里指定 seq 的一行；不存在返回 nil。
func (s *Store) MessageAt(sessionID string, seq int64) (*StoredMessage, error) {
	sm, err := scanMessage(s.db.QueryRow(`SELECT `+messageCols+` FROM messages WHERE session_id=? AND seq=?`, sessionID, seq))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return sm, err
}

// FirstUserSeqAfter 取 seq 之后第一条用户侧行（chat/aiuser/report 的 user 行）的
// seq；没有返回 false。整条撤回用它判断「被撤的插话是不是紧跟在那次被打断的
// 半截输出之后」——是就连半截一起删，模型才不会看到自己「被打断过」却没插话。
func (s *Store) FirstUserSeqAfter(sessionID string, seq int64) (int64, bool) {
	var v sql.NullInt64
	if err := s.db.QueryRow(`SELECT MIN(seq) FROM messages WHERE session_id=? AND seq>? AND role='user'`, sessionID, seq).Scan(&v); err != nil || !v.Valid {
		return 0, false
	}
	return v.Int64, true
}

// LastChatRoleBefore 取 seq 之前最后一条对话行（chat / aiuser / report，不看 env /
// prompt / 审计行）的 role；没有返回空串。整条撤回用它判断删完之后要不要接着调
// 模型：尾巴是助手行＝上一轮已经答完（插话是上一轮收口后才落地的），撤掉它只是
// 把这一问去掉；尾巴是用户行 / 工具结果 / 系统通知＝上一轮停在半路，模型该从
// 那里接着做。
func (s *Store) LastChatRoleBefore(sessionID string, seq int64) string {
	var role string
	if err := s.db.QueryRow(`SELECT role FROM messages WHERE session_id=? AND seq<? AND kind IN ('chat','aiuser','report') ORDER BY seq DESC LIMIT 1`, sessionID, seq).Scan(&role); err != nil {
		return ""
	}
	return role
}

// SupersedeAutoSummaries 把会话内所有未过期的自动摘要标记为已过期（新自动摘要合并旧摘要时用）。
func (s *Store) SupersedeAutoSummaries(sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE messages SET superseded=1 WHERE session_id=? AND kind='summary' AND origin='auto' AND superseded=0`, sessionID)
	return err
}
func (s *Store) SetCompact(sessionID string, seq int64, compact string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE messages SET compact=? WHERE session_id=? AND seq=?`, compact, sessionID, seq)
	return err
}

/* ---------- 文件快照与交付成果 ---------- */

// Checkpoint 是一条文件改动快照：改动发生前该文件的内容。path 为
// 工作区相对路径（脱离工作区的绝对写入存原样绝对路径）；after_hash 供回退前
// 校验"文件自这次改动后没被外部改过"。before 正文落盘在工作区
// .jxai/snapshots/<会话id>/<checkpoint id>.bin（BeforeSize 记字节数）；
// 旧库内联的 before_content BLOB 继续兼容。
type Checkpoint struct {
	ID            int64  `json:"id"`
	SessionID     string `json:"sessionId"`
	Seq           int64  `json:"seq"`
	ToolCallID    string `json:"-"`
	ToolName      string `json:"toolName"`
	Path          string `json:"path"`
	ExistedBefore bool   `json:"existedBefore"`
	Before        []byte `json:"-"`
	BeforeSize    int64  `json:"beforeSize"`
	AfterHash     string `json:"-"`
	AfterSize     int64  `json:"afterSize"`
	CreatedAt     string `json:"createdAt"`
}

// Delivery 是一条交付登记：模型调用 deliver_result 记下的最终成果文件。
type Delivery struct {
	ID        int64  `json:"id"`
	SessionID string `json:"sessionId"`
	Seq       int64  `json:"seq"`
	Path      string `json:"path"`
	Note      string `json:"note"`
	CreatedAt string `json:"createdAt"`
}

const checkpointCols = `id, session_id, seq, tool_call_id, tool_name, path, existed_before, before_content, after_hash, after_size, created_at, before_size`

// checkpointSizeExpr 是一条快照的体积口径：新库用 before_size（正文已落盘），
// 旧库内联 BLOB 用 LENGTH(before_content) 兜底。
const checkpointSizeExpr = `COALESCE(NULLIF(before_size,0), LENGTH(before_content))`

func scanCheckpoint(sc interface{ Scan(dest ...any) error }) (*Checkpoint, error) {
	cp := &Checkpoint{}
	var existed int
	err := sc.Scan(&cp.ID, &cp.SessionID, &cp.Seq, &cp.ToolCallID, &cp.ToolName, &cp.Path,
		&existed, &cp.Before, &cp.AfterHash, &cp.AfterSize, &cp.CreatedAt, &cp.BeforeSize)
	if err != nil {
		return nil, err
	}
	cp.ExistedBefore = existed == 1
	return cp, nil
}

// AppendCheckpoint 落一条快照（写失败只影响回退能力，调用方按 best-effort 处理）。
// 返回新行 id——正文文件按 id 命名（.jxai/snapshots/<会话>/<id>.bin）。
func (s *Store) AppendCheckpoint(cp *Checkpoint) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`INSERT INTO checkpoints
		(session_id, seq, tool_call_id, tool_name, path, existed_before, before_content, after_hash, after_size, created_at, before_size)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		cp.SessionID, cp.Seq, cp.ToolCallID, cp.ToolName, cp.Path, boolInt(cp.ExistedBefore),
		cp.Before, cp.AfterHash, cp.AfterSize, cp.CreatedAt, cp.BeforeSize)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// CheckpointsAfter 取 seq 之后（不含）的全部快照，按落库顺序（即改动发生顺序）。
// 这是「编辑历史消息回退」的取数范围。
func (s *Store) CheckpointsAfter(sessionID string, seq int64) ([]*Checkpoint, error) {
	rows, err := s.db.Query(`SELECT `+checkpointCols+` FROM checkpoints
		WHERE session_id=? AND seq>? ORDER BY id`, sessionID, seq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Checkpoint{}
	for rows.Next() {
		if cp, err := scanCheckpoint(rows); err == nil {
			out = append(out, cp)
		}
	}
	return out, rows.Err()
}

// CheckpointsIn 取指定 seq 集合内的快照（「按轮撤销」的取数范围）。
func (s *Store) CheckpointsIn(sessionID string, seqs []int64) ([]*Checkpoint, error) {
	if len(seqs) == 0 {
		return []*Checkpoint{}, nil
	}
	args := []any{sessionID}
	marks := []string{}
	for _, q := range seqs {
		marks = append(marks, "?")
		args = append(args, q)
	}
	rows, err := s.db.Query(`SELECT `+checkpointCols+` FROM checkpoints
		WHERE session_id=? AND seq IN (`+strings.Join(marks, ",")+`) ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Checkpoint{}
	for rows.Next() {
		if cp, err := scanCheckpoint(rows); err == nil {
			out = append(out, cp)
		}
	}
	return out, rows.Err()
}

// DeleteCheckpoints 删除指定 id 的快照（回退成功后调用，锚定消息未变但状态已还原）。
func (s *Store) DeleteCheckpoints(sessionID string, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deleteCheckpointsLocked(sessionID, ids)
}

// deleteCheckpointsLocked 是 DeleteCheckpoints 的持锁版本（已在 s.mu 内的调用方用）。
func (s *Store) deleteCheckpointsLocked(sessionID string, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	args := []any{sessionID}
	marks := []string{}
	for _, id := range ids {
		marks = append(marks, "?")
		args = append(args, id)
	}
	_, err := s.db.Exec(`DELETE FROM checkpoints WHERE session_id=? AND id IN (`+strings.Join(marks, ",")+`)`, args...)
	return err
}

// PruneCheckpointsOlderThan 清理会话内超龄快照（保留策略：按天），返回被删的
// 行 id（正文文件按 id 落盘，调用方据此同步删文件）。按文件原子清理：一个
// 文件的全部快照都早于截止时间才整体删除——只删一半会让回退拿到"中间状态"
// 的错误基线（该删新建却恢复成中间内容）。
func (s *Store) PruneCheckpointsOlderThan(sessionID, cutoff string) ([]int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT id FROM checkpoints WHERE session_id=? AND NOT EXISTS (
		SELECT 1 FROM checkpoints c2
		WHERE c2.session_id = checkpoints.session_id AND c2.path = checkpoints.path
		  AND c2.created_at >= ?)`, sessionID, cutoff)
	if err != nil {
		return nil, err
	}
	ids := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	if err := s.deleteCheckpointsLocked(sessionID, ids); err != nil {
		return nil, err
	}
	return ids, nil
}

// snapshotBytesOf 统计会话内指定池（手动 / 自动）的快照字节数。
func (s *Store) snapshotBytesOf(sessionID string, manual bool) (int64, error) {
	q := `SELECT COALESCE(SUM(` + checkpointSizeExpr + `),0) FROM checkpoints WHERE session_id=? AND tool_name`
	if manual {
		q += `=?`
	} else {
		q += `<>?`
	}
	var n int64
	err := s.db.QueryRow(q, sessionID, manualSnapshotTool).Scan(&n)
	if err != nil {
		return 0, err
	}
	return n, nil
}

// EvictCheckpointsOver 把两个池（自动快照 / 手动快照）的总量分别压到预算内，
// 返回被删的行 id（供正文文件同步删除）。按文件原子驱逐：从最久未动的文件
// 开始，一旦驱逐就把该文件的全部快照删掉（不能删一半）；某文件在某池没有
// 足迹就不会因该池超限被驱逐。预算传负数表示该池不限量。
func (s *Store) EvictCheckpointsOver(sessionID string, maxAuto, maxManual int64) ([]int64, error) {
	type row struct {
		id     int64
		path   string
		sz     int64
		manual bool
	}
	rows, err := s.db.Query(`SELECT id, path, `+checkpointSizeExpr+`, tool_name
		FROM checkpoints WHERE session_id=? ORDER BY id`, sessionID)
	if err != nil {
		return nil, err
	}
	type group struct {
		ids            []int64
		autoB, manualB int64
		last           int64 // 最新一条的 id：驱逐从最久未动的文件开始
	}
	order := []string{}
	byPath := map[string]*group{}
	for rows.Next() {
		var r row
		var tool string
		if err := rows.Scan(&r.id, &r.path, &r.sz, &tool); err != nil {
			continue
		}
		r.manual = tool == manualSnapshotTool
		g, ok := byPath[r.path]
		if !ok {
			g = &group{}
			byPath[r.path] = g
			order = append(order, r.path)
		}
		g.ids = append(g.ids, r.id)
		g.last = r.id
		if r.manual {
			g.manualB += r.sz
		} else {
			g.autoB += r.sz
		}
	}
	rows.Close()
	ids := []int64{}
	evict := func(manualPool bool, budget int64) {
		if budget < 0 {
			return // 该池不限量
		}
		total := int64(0)
		for _, g := range byPath {
			if manualPool {
				total += g.manualB
			} else {
				total += g.autoB
			}
		}
		if total <= budget {
			return
		}
		paths := append([]string{}, order...)
		sort.Slice(paths, func(i, j int) bool { return byPath[paths[i]].last < byPath[paths[j]].last })
		for _, p := range paths {
			g := byPath[p]
			footprint := g.autoB
			if manualPool {
				footprint = g.manualB
			}
			if footprint <= 0 {
				continue
			}
			total -= footprint
			ids = append(ids, g.ids...)
			if total <= budget {
				break
			}
		}
	}
	evict(false, maxAuto)
	evict(true, maxManual)
	if err := s.DeleteCheckpoints(sessionID, ids); err != nil {
		return nil, err
	}
	return ids, nil
}

// CheckpointsByIDs 按行 id 取快照（全字段，含 AfterHash / BeforeSize），
// 供「单文件撤回」在成功后精确清理这几条快照。找不到的行直接略过。
func (s *Store) CheckpointsByIDs(sessionID string, ids []int64) ([]*Checkpoint, error) {
	if len(ids) == 0 {
		return []*Checkpoint{}, nil
	}
	args := []any{sessionID}
	marks := []string{}
	for _, id := range ids {
		marks = append(marks, "?")
		args = append(args, id)
	}
	rows, err := s.db.Query(`SELECT `+checkpointCols+` FROM checkpoints
		WHERE session_id=? AND id IN (`+strings.Join(marks, ",")+`) ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Checkpoint{}
	for rows.Next() {
		if cp, err := scanCheckpoint(rows); err == nil {
			out = append(out, cp)
		}
	}
	return out, rows.Err()
}

// CheckpointsForPath 取某文件在本会话的全部快照（按落库顺序 = 改动发生顺序）。
// 这是文件改动面板行内「历史版本」的数据源：path 用工作区相对路径（与
// Checkpoint.Path 同一口径）。含手动快照（snapshot_file）与自动快照。
func (s *Store) CheckpointsForPath(sessionID, path string) ([]*Checkpoint, error) {
	rows, err := s.db.Query(`SELECT `+checkpointCols+` FROM checkpoints
		WHERE session_id=? AND path=? ORDER BY id`, sessionID, path)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Checkpoint{}
	for rows.Next() {
		if cp, err := scanCheckpoint(rows); err == nil {
			out = append(out, cp)
		}
	}
	return out, rows.Err()
}

// AddDelivery 落一条交付登记。
func (s *Store) AddDelivery(d *Delivery) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO deliveries (session_id, seq, path, note, created_at)
		VALUES(?,?,?,?,?)`, d.SessionID, d.Seq, d.Path, d.Note, d.CreatedAt)
	return err
}

// DeliveriesFor 返回会话全部交付登记（按落库顺序），供前端分组到对应回合。
func (s *Store) DeliveriesFor(sessionID string) ([]*Delivery, error) {
	rows, err := s.db.Query(`SELECT id, session_id, seq, path, note, created_at
		FROM deliveries WHERE session_id=? ORDER BY id`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Delivery{}
	for rows.Next() {
		var d Delivery
		if err := rows.Scan(&d.ID, &d.SessionID, &d.Seq, &d.Path, &d.Note, &d.CreatedAt); err == nil {
			out = append(out, &d)
		}
	}
	return out, rows.Err()
}

// UpdateDeliveryPath 按登记行 id 改写交付路径：交付搬运成功后成品已在新
// 位置，交付卡片（打开/下载/定位都以登记路径为准）要跟着指过去。
func (s *Store) UpdateDeliveryPath(id int64, newPath string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE deliveries SET path=? WHERE id=?`, newPath, id)
	return err
}

// CopySnapshots 把源会话的快照与交付登记按 seq 映射复制到新会话（分支对话用）。
// 快照正文文件由调用方按返回的配对（源 id → 新 id）另行复制（两个会话可能
// 挂不同工作区，落盘位置不同；同工作区时也在不同的 <会话id>/ 子目录下）。
func (s *Store) CopySnapshots(fromID, toID string, seqMap map[int64]int64) ([][2]int64, error) {
	cps, err := s.CheckpointsAfter(fromID, 0) // seq 从 1 起，>0 即全部
	if err != nil {
		return nil, err
	}
	pairs := [][2]int64{}
	for _, cp := range cps {
		nq, ok := seqMap[cp.Seq]
		if !ok {
			continue
		}
		nc := *cp
		nc.ID, nc.SessionID, nc.Seq = 0, toID, nq
		// 新行的正文文件尚未写入：先把元数据里带的内联 BLOB（旧数据）清掉，
		// 走统一的落盘复制路径；BeforeSize 保留给预算口径
		nc.Before = nil
		id, err := s.AppendCheckpoint(&nc)
		if err != nil {
			return pairs, err
		}
		pairs = append(pairs, [2]int64{cp.ID, id})
	}
	dvs, err := s.DeliveriesFor(fromID)
	if err != nil {
		return pairs, err
	}
	for _, d := range dvs {
		nq, ok := seqMap[d.Seq]
		if !ok {
			continue
		}
		nd := *d
		nd.ID, nd.SessionID, nd.Seq = 0, toID, nq
		if err := s.AddDelivery(&nd); err != nil {
			return pairs, err
		}
	}
	return pairs, nil
}

// Upload 是一条桌面上传登记：原件真实路径只在桌面端原生文件选择框里采集到
// （浏览器给不出本机路径），orig_path 既是模型的只读参考，也是 deliver_file
// 的交付目标来源。uid（"u1"/"u2"...）会话内唯一，分支继承时原样保留，
// 历史注记里的编号在新会话里继续有效。
type Upload struct {
	ID        int64  `json:"id"`
	SessionID string `json:"sessionId"`
	UID       string `json:"uid"`
	OrigPath  string `json:"origPath"`
	CopyPath  string `json:"copyPath"`
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	CreatedAt string `json:"createdAt"`
}

const uploadCols = `id, session_id, uid, orig_path, copy_path, name, size, created_at`

func scanUpload(sc interface{ Scan(dest ...any) error }) (*Upload, error) {
	u := &Upload{}
	if err := sc.Scan(&u.ID, &u.SessionID, &u.UID, &u.OrigPath, &u.CopyPath, &u.Name, &u.Size, &u.CreatedAt); err != nil {
		return nil, err
	}
	return u, nil
}

// AddUpload 登记一条上传；uid 留空时按会话内自增分配（u1、u2…）。
func (s *Store) AddUpload(u *Upload) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if u.UID == "" {
		var n int64
		if err := s.db.QueryRow(`SELECT COALESCE(MAX(CAST(SUBSTR(uid, 2) AS INTEGER)), 0)
			FROM uploads WHERE session_id=?`, u.SessionID).Scan(&n); err != nil {
			return err
		}
		u.UID = fmt.Sprintf("u%d", n+1)
	}
	res, err := s.db.Exec(`INSERT INTO uploads (session_id, uid, orig_path, copy_path, name, size, created_at)
		VALUES(?,?,?,?,?,?,?)`, u.SessionID, u.UID, u.OrigPath, u.CopyPath, u.Name, u.Size, u.CreatedAt)
	if err != nil {
		return err
	}
	u.ID, _ = res.LastInsertId()
	return nil
}

// UploadsFor 返回会话全部上传登记（按登记顺序）。
func (s *Store) UploadsFor(sessionID string) ([]*Upload, error) {
	rows, err := s.db.Query(`SELECT `+uploadCols+` FROM uploads WHERE session_id=? ORDER BY id`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Upload{}
	for rows.Next() {
		if u, err := scanUpload(rows); err == nil {
			out = append(out, u)
		}
	}
	return out, rows.Err()
}

// CopyUploadsOnBranch 分支对话用：把源会话的上传登记原样（uid 不变）复制到
// 新会话，历史注记里的 u 编号在新会话里继续可解析。
func (s *Store) CopyUploadsOnBranch(fromID, toID string) error {
	ups, err := s.UploadsFor(fromID)
	if err != nil {
		return err
	}
	for _, u := range ups {
		nu := *u
		nu.ID, nu.SessionID = 0, toID
		if err := s.AddUpload(&nu); err != nil {
			return err
		}
	}
	return nil
}

// InheritMark 读会话的承接锚点（首行 kind=inherit 的正文）；没有则返回空串。
func (s *Store) InheritMark(id string) (string, error) {
	var content sql.NullString
	err := s.db.QueryRow(`SELECT content FROM messages WHERE session_id=? AND kind='inherit' ORDER BY seq LIMIT 1`, id).Scan(&content)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return content.String, nil
}

// InheritRowsBefore 取父会话里 seq < beforeSeq 的可继承行（口径与派生完全一致：
// 排除诊断工件 request/audit 与纯展示的 prompt 快照），按 seq 升序返回最后 limit
// 条，并返回「这条之前还剩多少条」。数据源是子对话「承接自 … · 更早 N 条」的懒加载。
func (s *Store) InheritRowsBefore(id string, beforeSeq int64, limit int) ([]*StoredMessage, int, error) {
	if limit <= 0 {
		limit = 200
	}
	const notArtifact = `kind NOT IN ('prompt','request','audit')`
	rows, err := s.db.Query(`SELECT `+messageCols+` FROM messages
		WHERE session_id=? AND seq<? AND `+notArtifact+` ORDER BY seq DESC LIMIT ?`, id, beforeSeq, limit)
	if err != nil {
		return nil, 0, err
	}
	out := []*StoredMessage{}
	for rows.Next() {
		sm, err := scanMessage(rows)
		if err != nil {
			rows.Close()
			return nil, 0, err
		}
		out = append(out, sm)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	var left int
	if len(out) > 0 {
		if err := s.db.QueryRow(`SELECT count(*) FROM messages WHERE session_id=? AND seq<? AND `+notArtifact,
			id, out[0].Seq).Scan(&left); err != nil {
			return nil, 0, err
		}
	}
	return out, left, nil
}

// DeleteUploadsForSession 删除会话时清掉它的上传登记。
func (s *Store) DeleteUploadsForSession(sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM uploads WHERE session_id=?`, sessionID)
	return err
}

// DeliveryJob 是一条登记在册、等待本轮结束后执行的交付搬运：
// 把 source_path 移动到 target_dir/target_name，目标处若有将被替代的
// 同名文件先快照备份（backup_path 记录备份去处）。
type DeliveryJob struct {
	ID         int64  `json:"id"`
	SessionID  string `json:"sessionId"`
	SourcePath string `json:"sourcePath"`
	TargetDir  string `json:"targetDir"`
	TargetName string `json:"targetName"`
	BackupPath string `json:"backupPath"`
	Status     string `json:"status"` // pending | running | done | failed
	Error      string `json:"error"`
	CreatedAt  string `json:"createdAt"`
	ExecutedAt string `json:"executedAt"`
}

const deliveryJobCols = `id, session_id, source_path, target_dir, target_name, backup_path, status, error, created_at, executed_at`

func scanDeliveryJob(sc interface{ Scan(dest ...any) error }) (*DeliveryJob, error) {
	j := &DeliveryJob{}
	if err := sc.Scan(&j.ID, &j.SessionID, &j.SourcePath, &j.TargetDir, &j.TargetName,
		&j.BackupPath, &j.Status, &j.Error, &j.CreatedAt, &j.ExecutedAt); err != nil {
		return nil, err
	}
	return j, nil
}

// AddDeliveryJob 登记一条待执行交付。同一会话里目标位置（target_dir +
// target_name）相同的 pending 作业只保留一条：后登记的覆盖先登记的源文件，
// 避免模型反复调整后同一目标被搬两次。
func (s *Store) AddDeliveryJob(j *DeliveryJob) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var id int64
	err := s.db.QueryRow(`SELECT id FROM delivery_jobs
		WHERE session_id=? AND status='pending' AND target_dir=? AND target_name=?`,
		j.SessionID, j.TargetDir, j.TargetName).Scan(&id)
	switch {
	case err == nil:
		_, err = s.db.Exec(`UPDATE delivery_jobs SET source_path=?, created_at=? WHERE id=?`,
			j.SourcePath, j.CreatedAt, id)
		j.ID = id
		return err
	case err != sql.ErrNoRows:
		return err
	}
	res, err := s.db.Exec(`INSERT INTO delivery_jobs
		(session_id, source_path, target_dir, target_name, status, created_at)
		VALUES(?,?,?,?, 'pending', ?)`, j.SessionID, j.SourcePath, j.TargetDir, j.TargetName, j.CreatedAt)
	if err != nil {
		return err
	}
	j.ID, _ = res.LastInsertId()
	j.Status = "pending"
	return nil
}

// ClaimPendingJobs 原子认领待执行交付（pending→running）并返回认领到的作业。
// sessionID 为空串时认领全部会话的（启动恢复兜底用）。
func (s *Store) ClaimPendingJobs(sessionID string) ([]*DeliveryJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := `SELECT ` + deliveryJobCols + ` FROM delivery_jobs WHERE status='pending'`
	var args []any
	if sessionID != "" {
		q += ` AND session_id=?`
		args = append(args, sessionID)
	}
	q += ` ORDER BY id`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	out := []*DeliveryJob{}
	for rows.Next() {
		if j, err := scanDeliveryJob(rows); err == nil {
			out = append(out, j)
		}
	}
	rows.Close()
	for _, j := range out {
		if _, err := s.db.Exec(`UPDATE delivery_jobs SET status='running' WHERE id=? AND status='pending'`, j.ID); err != nil {
			return out, err
		}
		j.Status = "running"
	}
	return out, nil
}

// UpdateDeliveryJob 回写执行结果（状态/备份去处/错误/完成时间）。
func (s *Store) UpdateDeliveryJob(j *DeliveryJob) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE delivery_jobs SET backup_path=?, status=?, error=?, executed_at=? WHERE id=?`,
		j.BackupPath, j.Status, j.Error, j.ExecutedAt, j.ID)
	return err
}

// ResetStuckJobs 启动恢复：上一进程崩溃时可能停在 running，复位回 pending
// 等待统一重放。返回复位条数。
func (s *Store) ResetStuckJobs() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE delivery_jobs SET status='pending' WHERE status='running'`)
	if err != nil {
		return 0
	}
	n, _ := res.RowsAffected()
	return n
}

// PendingDeliveryCount 返回会话待执行交付条数（工具回执里给模型一个队列概览）。
func (s *Store) PendingDeliveryCount(sessionID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM delivery_jobs WHERE session_id=? AND status='pending'`, sessionID).Scan(&n)
	return n
}

// DeletePendingJobsForSession 删除会话时清掉它的待执行交付（用户删会话即放弃）。
func (s *Store) DeletePendingJobsForSession(sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM delivery_jobs WHERE session_id=? AND status IN ('pending','running')`, sessionID)
	return err
}

// SearchMessages 跨会话全文搜索（当前 LIKE 实现；个人规模数据足够，量大后可升 FTS）。
// 秒级全表扫描，走只读池（reader）——不堵主连接上的上下文拼装与消息写入。
// 搜索范围覆盖三列：消息正文（含工具结果行）、工具调用参数（tool_calls JSON）、
// 思考过程（thinking）。ctxRadius 是命中片段的半径（<=0 时取默认短片段 90 字）。
// 命中代表行的取舍（2026-11-19 修）：**会话内取最早命中**（原始记录），会话间
// 按最近活动排序——此前取「最新命中」，而模型发起 search_sessions 时查询词本身
// 就写在那条调用的参数里（自引用），永远是最新的，会把真正含原文的旧行挤出
// 结果：搜「之前哪次说过 X」命中的却是「这次搜索」自己，顺着 seq 去读自然
// 读不到原文。前端能显示的原文，搜索就必须能定位到（同一条 messages 行）。
func (s *Store) SearchMessages(query string, limit, ctxRadius int) ([]SearchHit, error) {
	if strings.TrimSpace(query) == "" {
		return nil, fmt.Errorf("query 不能为空")
	}
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	if ctxRadius <= 0 {
		ctxRadius = 90
	}
	like := "%" + query + "%"
	// 第一步：每个命中会话的最早命中行 id，会话按更新时间倒序取 limit 个
	idRows, err := s.reader().Query(`
		SELECT h.first_id FROM (
			SELECT m.session_id AS session_id, MIN(m.id) AS first_id
			FROM messages m
			WHERE m.kind IN ('chat','report')
			  AND (m.content LIKE ? OR m.tool_calls LIKE ? OR m.thinking LIKE ?)
			GROUP BY m.session_id
		) h JOIN sessions s ON s.id = h.session_id
		ORDER BY s.updated_at DESC LIMIT ?`, like, like, like, limit)
	if err != nil {
		return nil, err
	}
	ids := []int64{}
	for idRows.Next() {
		var id int64
		if err := idRows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	idRows.Close()
	if len(ids) == 0 {
		return []SearchHit{}, nil
	}
	// 第二步：按行取详情（片段取自第一个命中的列：正文 > 调用参数 > 思考）
	ph := make([]string, len(ids))
	argsQ := make([]any, len(ids))
	for i, id := range ids {
		ph[i] = "?"
		argsQ[i] = id
	}
	rows, err := s.reader().Query(`
		SELECT m.id, m.session_id, s.title, s.mode, m.seq, m.role, m.content, m.tool_calls, m.thinking
		FROM messages m JOIN sessions s ON s.id = m.session_id
		WHERE m.id IN (`+strings.Join(ph, ",")+`)`, argsQ...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byID := map[int64]*SearchHit{}
	for rows.Next() {
		var id int64
		var h SearchHit
		var content, toolCalls, thinking sql.NullString
		if err := rows.Scan(&id, &h.SessionID, &h.Title, &h.Mode, &h.Seq, &h.Role, &content, &toolCalls, &thinking); err != nil {
			continue
		}
		for _, src := range []string{content.String, toolCalls.String, thinking.String} {
			if strings.Contains(src, query) {
				h.Snippet = snippetAround(src, query, ctxRadius)
				break
			}
		}
		byID[id] = &h
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 保持第一步的会话顺序（IN 查询不保序）
	out := []SearchHit{}
	for _, id := range ids {
		if h := byID[id]; h != nil {
			out = append(out, *h)
		}
	}
	return out, nil
}

// snippetAround 截取命中位置附近的片段。
func snippetAround(s, query string, radius int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	idx := strings.Index(s, query)
	if idx < 0 {
		if len([]rune(s)) <= radius*2 {
			return s
		}
		r := []rune(s)
		return string(r[:radius]) + "…"
	}
	// idx / len(query) 是【字节】下标，而 r 是【字符】下标：先把命中位置换算成
	// 字符下标再切。以前两者混用——中文内容下 start（字节）会越过被 len(r) 夹住
	// 的 end（字符），切片直接 panic（slice bounds out of range [14690:12686]），
	// 把正在执行的一轮打成「执行体异常」、工具调用断在半截。
	r := []rune(s)
	hit := len([]rune(s[:idx]))
	hitLen := len([]rune(query))
	start := hit - radius
	if start < 0 {
		start = 0
	}
	end := hit + hitLen + radius
	if end > len(r) {
		end = len(r)
	}
	if start > end {
		start = end
	}
	out := ""
	if start > 0 {
		out += "…"
	}
	out += string(r[start:end])
	if end < len(r) {
		out += "…"
	}
	return out
}

func (s *Store) Close() error {
	if s.ro != nil {
		s.ro.Close()
	}
	return s.db.Close()
}
