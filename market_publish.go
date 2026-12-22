/* 市场发布（把已装的东西发到市场服务器）：POST /api/market/publish

   设计口径（2026-10-10 重构）：**先装后传**——只能发布已安装到本机的东西
   （技能=user/<id>/、组件=组件/user/<id>/、插件=claude-plugins 缓存里的
   插件根），包由后端从安装目录现场打包。这保证上市场的内容至少「在本机
   装得进来」，也顺便把前端从 zip 解析/词表兜底里解放出来（元信息推导全
   在 Go 一处）。2026-11-19 起三类同一条链路：
     · skill     元信息回退链见下表，id/版本可由表单改写；
     · component id 与版本锁定为组件 manifest.json 的值（市场条目 id 必须
       与 manifest.id 一致，客户端按它判定「已安装」；版本是「内容有变化
       必须升号」的落点）；打包剔除运行时产物/用户数据（见 publishSkip*）；
     · plugin    id=ccSanitizeName(plugin.json 的 name)（与安装键 name@市场
       两端对齐）、版本取 plugin.json，同样锁定。

   市场服务器（jxai-server，另一仓库）的用户发布端点 POST /api/market/publish：
   multipart（type / file=zip / id / name / version / desc / tags），**身份取
   X-Jxai-User 请求头**（值=本机发布者姓名），服务端记 owner、判归属；同 id
   重发布只允许原发布者。服务端开了发布审核（marketReview，缺省开）时上传
   先落待审区，响应 200 带 pending:true 与提示文案——文案服务器说了算，
   客户端有 message 就原样弹（2026-11-15 口径），三类共用。下架端点 POST
   /api/market/unpublish {type,id} 同样带头，归属校验在服务端做（客户端只
   发消息）。服务端另有「用户名+设备名+IP」三要素审计：这两个用户端点在
   X-Jxai-User 之外还必须带 X-Jxai-Device 头（值=本机稳定设备标识，见
   marketDevice），缺设备头服务端 403——错误信息已写明原因，客户端经下面
   的拒绝分支原样转达给用户。

   本端点（客户端本地服务）做四件事：
     1. 定位已装技能 技能/user/<id>/，现场打 zip（包根=SKILL.md 所在目录）；
     2. 走「市场安装」的规矩校验（inspectSkillZip：恰好一处 SKILL.md、SKILL.md
        有正文——空文件/只有 frontmatter/读不出的一律拒收）；
     3. 元信息按回退链补全（见下表），name/description 做长度上限校验
       （name ≤64、description ≤1024，Agent Skills 行业规范）；
     4. 流式转发给市场服务器（zip 落临时文件 + 管道组装 multipart，大包不占
        双份内存），成功后清本机清单缓存。

   ---------- 五个字段的来源（从哪一级取的，按先后顺序） ----------

   | 字段 | 第一来源（显式） | 包体推导（依次回退） |
   |---|---|---|
   | id（必填） | meta.id（前端输入框） | 包内 manifest.json 的 id → 技能目录名 → SKILL.md 的 name → 中文→英文词表（skillIDFromChinese，只在这一步兜底）；都不行就 400 要求手填 |
   | name（显示名） | meta.name | SKILL.md 的 displayName（中文优先）→ manifest.json 的 name → SKILL.md 的 name → id |
   | version | meta.version | 包名里 v 后那串（v1.3.1_20261009 → 1.3.1）→ manifest.json 的 version → SKILL.md 的 version → "0.0.0" |
   | tags | meta.tags | SKILL.md 的 tags（frontmatter，逗号或 [] 分隔；manifest.json 无此字段） |
   | description | meta.description | SKILL.md 的 description → manifest.json 的 description |

   注：name（显示名）优先 SKILL.md 的 displayName——装好后的技能列表/环境
   快照显示的就是它（displayName → name → id 回退），市场卡片与之一致；
   id 始终是英文短名（^[a-z0-9-]+$），与 Agent Skills 规范的 name 字段兼容。 */

package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
)

// marketPublishMaxZip 单个技能包上限（防误传大文件：包体在内存里组装/转发）。
const marketPublishMaxZip = 200 << 20

// marketPublishClient 转发发布请求用（大包 + 服务端打 zip，给足时间）。
var marketPublishClient = newCompanyHTTPClient(10 * time.Minute)

// marketOrigin 取市场清单地址的 origin（发布端点与清单同源）。
func marketOrigin(rawURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("市场地址不合法: %s", rawURL)
	}
	return u.Scheme + "://" + u.Host, nil
}

/* ---------- 名字 → 版本号 / 技能 id ---------- */

var (
	// versionAfterV：v/V 后面那串一定是版本号（v1.3.1_20261009 → 1.3.1）
	reVersionAfterV = regexp.MustCompile(`[vV](\d+(?:\.\d+){0,3})`)
	// versionBare：没有 v 前缀时的裸版本；后面的 +时间戳 / _时间戳 / -时间戳 不算版本本体
	// （RE2 没有否定前瞻，用「后一个字符不能是数字或点」来收尾）
	reVersionBare = regexp.MustCompile(`(?:^|[^0-9.])(\d+\.\d+(?:\.\d+){0,2})(?:[^0-9.]|$)`)
	// versionTail：id 里要去掉的版本尾巴（v1.3.1 / 1.3.1 及随后的 _20261009、+20261009）
	reVersionTail = regexp.MustCompile(`[._\-]?[vV]?\d+(?:\.\d+){1,3}(?:[+_\-]?\d{6,8})?$`)
	reTimestamp   = regexp.MustCompile(`[._\-]?\d{8}$`)
)

// skillVersionFromName 从文件名/目录名里取版本号：文件名里出现 v 时，v 后面一定是版本号；
// 版本后跟时间戳（1.3.1_20261009、v1.3.1+20261009）也只取版本本体。
func skillVersionFromName(name string) string {
	s := strings.TrimRight(strings.TrimSpace(name), `/\`)
	if i := strings.LastIndexAny(s, `\/`); i >= 0 {
		s = s[i+1:]
	}
	s = strings.TrimSuffix(strings.TrimSuffix(s, ".zip"), ".ZIP")
	if m := reVersionAfterV.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	if m := reVersionBare.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return ""
}

// skillIDForMarket 把名字收拾成市场接受的技能 ID：只留小写字母/数字/中划线。
// 市场端对中文名会拒收（「推导不出可用 id（中文名会被清洗掉）」），所以推不出时返回空串，
// 交给候选链的下一个或让用户手填。
func skillIDForMarket(s string) string {
	t := reNonMarketID.ReplaceAllString(strings.ToLower(strings.TrimSpace(s)), "-")
	t = strings.Trim(t, "-")
	return t
}

var reNonMarketID = regexp.MustCompile(`[^a-z0-9]+`)

// skillIDFromName 把包名/目录名收拾成能用的技能 id：去掉版本与时间戳尾巴、
// 去掉压缩包扩展名，再按 sanitizeSkillID 去非法字符。
func skillIDFromName(name string) string {
	return sanitizeSkillID(skillNameStem(name))
}

// skillNameStem 把包名/目录名收拾成「纯名字」：取最后一段、去 .zip、去掉版本与
// 时间戳尾巴（v1.3.1_20261009 / 1.3.1+20261009 / _20261009 都不算名字）。
func skillNameStem(name string) string {
	s := strings.TrimRight(strings.TrimSpace(name), `/\`)
	if i := strings.LastIndexAny(s, `\/`); i >= 0 {
		s = s[i+1:]
	}
	s = strings.TrimSuffix(strings.TrimSuffix(s, ".zip"), ".ZIP")
	s = strings.TrimSpace(reVersionTail.ReplaceAllString(s, ""))
	s = strings.TrimSpace(reTimestamp.ReplaceAllString(s, ""))
	return strings.Trim(s, " _-·")
}

/* ---------- 中文名 → 英文 id（词表兜底） ---------- */

// 市场端只收纯小写字母/数字/中划线的 id，中文名会被清洗成空串、直接拒收；
// 而中文技能名（微信操作、设备点检…）在国内团队里是常态。这里给一份对照词表：
// 把中文名逐词换成英文词根再接起来（微信操作_技能包 → wechat-ops），让「必填的 id」
// 不用每次手填，也不至于每次现编一个不一致的名字。
//
// 规则（宁缺勿猜）：
//   - 词表键最长 4 字，匹配时从 4 字往 1 字回退（「企业微信」先于「微信」命中）；
//   - 值是 "" 的键是噪音词（技能/技能包/工具…），丢掉不影响语义；
//   - 只要有一个汉字没被词表覆盖就整体放弃（返回空串），继续走「请用户手填」——
//     猜错一半的 id 比让用户自己敲一个更糟（市场 id 是唯一键，改起来要重发）；
//   - 词表是「建议」不是事实：前端填进可编辑的 ID 框并标注来源，用户随时可改。
var skillIDWordList = map[string]string{
	// 噪音词（丢掉不影响语义）
	"技能包": "", "技能": "", "工具包": "", "工具": "", "插件": "", "组件": "",
	"的": "", "与": "", "和": "", "及": "", "之": "", "小": "",

	// 常见修饰词
	"自动": "auto", "自动化": "automation", "批量": "batch", "智能": "ai", "定时": "schedule",
	"快速": "fast", "简易": "easy", "通用": "common", "助手": "assistant", "工具集": "tools",

	// 沟通协作
	"微信": "wechat", "企业微信": "wecom", "钉钉": "dingtalk", "飞书": "feishu", "公众号": "mp",
	"小程序": "miniapp", "聊天": "chat", "群聊": "group", "群": "group", "会话": "session",
	"联系人": "contact", "消息": "message", "通知": "notify", "发送": "send", "接收": "recv",
	"回复": "reply", "记录": "record", "转发": "forward", "邮件": "mail", "邮箱": "mailbox",
	"短信": "sms", "电话": "phone", "会议": "meeting", "日程": "calendar", "提醒": "remind",

	// 文件与文档
	"文件": "file", "文件夹": "folder", "目录": "dir", "文档": "docs", "表格": "sheet",
	"幻灯片": "slides", "图片": "image", "照片": "photo", "图像": "image", "视频": "video",
	"音频": "audio", "语音": "voice", "文字": "text", "识别": "ocr", "导出": "export",
	"导入": "import", "备份": "backup", "恢复": "restore", "上传": "upload", "下载": "download",
	"压缩": "zip", "解压": "unzip", "合并": "merge", "拆分": "split", "转换": "convert",
	"重命名": "rename", "清理": "clean", "打印": "print", "扫描": "scan", "扫码": "scan",

	// 数据与图表
	"数据": "data", "分析": "analysis", "统计": "stat", "报表": "report", "报告": "report",
	"图表": "charts", "看板": "board", "大屏": "dashboard", "查询": "query", "汇总": "summary",
	"对比": "diff", "计算": "calc", "生成": "gen", "采集": "collect", "抓取": "crawl",
	"爬虫": "spider", "监控": "monitor", "日志": "log", "审计": "audit",

	// 业务（本厂常见）
	"设备": "device", "点检": "checkup", "巡检": "inspection", "保养": "maintenance",
	"操作": "ops", "运维": "ops", "处理": "process", "登记": "register", "入库": "import",
	"维修": "repair", "台账": "ledger", "库存": "stock", "订单": "order", "客户": "customer",
	"销售": "sales", "财务": "finance", "发票": "invoice", "合同": "contract", "考勤": "attendance",
	"日报": "daily", "周报": "weekly", "月报": "monthly", "项目": "project", "进度": "progress",
	"质量": "quality", "检验": "inspect", "审批": "approval", "工单": "ticket", "流程": "flow",
	"任务": "task", "签到": "checkin", "标签": "label", "模板": "template", "示例": "demo",

	// 技术
	"接口": "api", "数据库": "db", "服务器": "server", "网络": "network", "网页": "web",
	"网站": "site", "浏览器": "browser", "脚本": "script", "安装": "install", "卸载": "uninstall",
	"更新": "update", "升级": "upgrade", "版本": "version", "配置": "config", "设置": "config",
	"权限": "perm", "账号": "account", "登录": "login", "加密": "encrypt", "解密": "decrypt",
	"校验": "validate", "检查": "check", "同步": "sync", "迁移": "migrate", "排队": "queue",

	// 专有名词（本厂/产品）
	"精制": "jingzhi", "坚祥": "jx", "数字助理": "assistant", "管家": "keeper", "大师": "master",
}

// isHanRune 判断是不是汉字（词表未覆盖的汉字会让 skillIDFromChinese 整体放弃）。
func isHanRune(r rune) bool { return unicode.Is(unicode.Han, r) }

// skillIDFromChinese 用词表把中文名换成英文 id（微信操作_技能包_v1.3.1_20261009
// → wechat-ops）。词表没覆盖全就返回空串，交给「请用户手填」那一档。
func skillIDFromChinese(name string) string {
	s := skillNameStem(name)
	r := []rune(s)
	var b strings.Builder
	for i := 0; i < len(r); {
		hit := false
		for n := 4; n >= 1; n-- { // 从长到短匹配，企业微信优先于微信
			if i+n > len(r) {
				continue
			}
			en, ok := skillIDWordList[string(r[i:i+n])]
			if !ok {
				continue
			}
			b.WriteByte(' ') // 词与词之间用空格隔开，最后统一过 skillIDForMarket
			b.WriteString(en)
			b.WriteByte(' ')
			i += n
			hit = true
			break
		}
		if hit {
			continue
		}
		if isHanRune(r[i]) {
			return "" // 有汉字没被词表覆盖：不猜，让用户手填
		}
		b.WriteRune(r[i]) // 英文/数字/分隔符原样保留，交给 skillIDForMarket 收拾
		i++
	}
	return skillIDForMarket(b.String())
}

/* ---------- 包体检查 ---------- */

type skillPackInfo struct {
	Size        int64
	SHA256      string
	SkillMDPath string            // 包内 SKILL.md 的路径（以包根为基准）
	BaseDir     string            // SKILL.md 所在目录（根 = ""）
	SkillMDSize int64             // SKILL.md 的字节数（0 = 空文件）
	SkillMDBody string            // SKILL.md 去掉 frontmatter 后的正文（不能为空）
	Name        string            // SKILL.md frontmatter 的 name
	DisplayName string            // SKILL.md frontmatter 的 displayName（中文为主的显示名）
	Description string            // SKILL.md frontmatter 的 description
	Version     string            // SKILL.md frontmatter 的 version
	Tags        []string          // SKILL.md frontmatter 的 tags
	TopDirs     []string          // 包根下的顶层项名字（目录或文件）
	AllNames    []string          // 全部条目路径（重打包时判断是否已规整）
	Manifest    skillPackManifest // 包内 manifest.json（可能为空）
}

type skillPackManifest struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	Description string `json:"description"`
}

// skillFrontmatter 取 SKILL.md 开头 YAML frontmatter 里的 name / displayName /
// description / version / tags（与 skillMeta 的读法一致：只认这几个键，不引
// YAML 库）。tags 支持 `a, b`、`a，b`（中文逗号）与 `[a, b]` 三种写法。
func skillFrontmatter(text string) skillFM {
	var fm skillFM
	s := strings.TrimSpace(text)
	if !strings.HasPrefix(s, "---") {
		return fm
	}
	i := strings.Index(s[3:], "\n---")
	if i < 0 {
		return fm
	}
	for _, line := range strings.Split(s[3:3+i], "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "name:"):
			fm.Name = strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "name:")), `"'`)
		case strings.HasPrefix(line, "displayName:"):
			fm.DisplayName = strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "displayName:")), `"'`)
		case strings.HasPrefix(line, "description:"):
			fm.Description = strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "description:")), `"'`)
		case strings.HasPrefix(line, "version:"):
			fm.Version = strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "version:")), `"'`)
		case strings.HasPrefix(line, "tags:"):
			v := strings.TrimSpace(strings.TrimPrefix(line, "tags:"))
			v = strings.Trim(strings.Trim(v, "[]"), " ")
			for _, t := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == '，' }) {
				if t = strings.Trim(strings.TrimSpace(t), `"'`); t != "" {
					fm.Tags = append(fm.Tags, t)
				}
			}
		}
	}
	return fm
}

// checkSkillMDBody SKILL.md 内容体检：空文件、只有 frontmatter 没有正文的都拦下来。
// 这两种包发到市场上「装得上、用不了」——技能列表里没描述，模型调 read_skill 时
// 拿到的是「没有可用的说明正文」（runReadUserSkill 对空正文报错），等于给用户埋雷；
// 与其让它在市场里躺着，不如在发布这一步就说清楚。口径与 read_skill 对齐：
// 判定的是「去掉 frontmatter 之后的正文」（stripFrontmatter 与 skill_manager.go 同一份）。
func checkSkillMDBody(path string, raw []byte) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return fmt.Errorf("包内 %s 是空文件（0 字节或只有空白）：技能必须有说明正文，"+
			"否则市场里装得上、read_skill 却读不出内容", path)
	}
	if strings.TrimSpace(stripFrontmatter(string(raw))) == "" {
		return fmt.Errorf("包内 %s 只有 frontmatter 没有正文：frontmatter 只放 name/description，"+
			"技能说明（怎么用、有哪些脚本）要写在 --- 之后", path)
	}
	return nil
}

// cleanZipPath 规范包内路径：统一正斜杠、去掉盘符/绝对路径与前导 ./。
func cleanZipPath(p string) string {
	s := strings.ReplaceAll(strings.TrimSpace(p), `\`, "/")
	if i := strings.Index(s, ":"); i == 1 { // C:/...
		s = s[i+1:]
	}
	s = strings.TrimPrefix(s, "/")
	for strings.HasPrefix(s, "./") {
		s = s[2:]
	}
	return s
}

// inspectSkillZip 检查技能包并抽出元信息：递归找 SKILL.md（包里常见「外层包目录 +
// 安装说明.md + 内层技能目录」这种两层结构），只读中央目录 + SKILL.md / manifest.json
// 两个条目，不解压整包。
func inspectSkillZip(data []byte) (*skillPackInfo, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("不是合法的 zip 包: %w", err)
	}
	info := &skillPackInfo{Size: int64(len(data))}
	sum := sha256.Sum256(data)
	info.SHA256 = hex.EncodeToString(sum[:])
	topDirs := map[string]bool{}
	names := make([]string, 0, len(zr.File))
	skillPaths := make([]string, 0, 1)
	noteTop := func(n string) { // 顶层项 = 路径第一段（目录或文件）
		n = strings.TrimSuffix(cleanZipPath(n), "/")
		if n == "" {
			return
		}
		if i := strings.Index(n, "/"); i > 0 {
			n = n[:i]
		}
		topDirs[n] = true
	}
	for _, f := range zr.File {
		n := cleanZipPath(f.Name)
		if n == "" {
			continue
		}
		noteTop(n)
		if strings.HasSuffix(n, "/") { // 目录条目
			continue
		}
		names = append(names, n)
		// 递归找 SKILL.md：不管它在外层包目录里还是技能目录里
		if strings.EqualFold(path.Base(n), "SKILL.md") {
			skillPaths = append(skillPaths, n)
		}
	}
	if len(skillPaths) == 0 {
		return nil, fmt.Errorf("包内递归找过了，没有 SKILL.md（技能必须自带说明文件）")
	}
	if len(skillPaths) > 1 {
		shown := skillPaths
		if len(shown) > 4 {
			shown = shown[:4]
		}
		return nil, fmt.Errorf("包里有 %d 处 SKILL.md（%s）：一个包只能装一个技能，请分开打包",
			len(skillPaths), strings.Join(shown, "、"))
	}
	info.SkillMDPath = skillPaths[0]
	if i := strings.LastIndex(info.SkillMDPath, "/"); i > 0 {
		info.BaseDir = info.SkillMDPath[:i]
	}
	info.AllNames = names
	info.TopDirs = sortedKeys(topDirs)
	// SKILL.md 文本 → frontmatter（读不出来 = 压缩数据坏了，直接拒收，
	// 不能静默降级成「没有 frontmatter」——那样 id/名称只能靠猜）
	raw, err := readZipEntry(zr, info.SkillMDPath)
	if err != nil {
		return nil, fmt.Errorf("包内 %s 读不出来（压缩数据损坏，或条目超过 4MB 上限）：%w", info.SkillMDPath, err)
	}
	info.SkillMDSize = int64(len(raw))
	if err := checkSkillMDBody(info.SkillMDPath, raw); err != nil {
		return nil, err
	}
	fm := skillFrontmatter(string(raw))
	info.Name, info.DisplayName, info.Description, info.Version, info.Tags = fm.Name, fm.DisplayName, fm.Description, fm.Version, fm.Tags
	info.SkillMDBody = stripFrontmatter(string(raw))
	// manifest.json（技能运行清单，可选）：技能目录里的那一份
	if raw, err := readZipEntry(zr, path.Join(info.BaseDir, "manifest.json")); err == nil {
		var m skillPackManifest
		if json.Unmarshal(raw, &m) == nil {
			info.Manifest = m
		}
	}
	return info, nil
} // rewriteSkillZip 把包规整成市场服务器接受的结构：包根只有那个技能目录
// （SKILL.md 所在目录）。技能目录藏在深层（外层包目录 + 内层技能目录）时提升到包根，
// 技能目录之外的散文件（如外层的「安装说明.md」）并进技能目录里——一个字节都不丢。
//
// jxai-server 的发布校验要求「SKILL.md 在包根，或包根下的唯一子目录里有 SKILL.md」，
// 而本机安装端（extractSkillZip）也只认一层，所以上传前统一收拾成这样。
// 已经规范的原样返回，保留原始字节（sha256 与用户手里那份包一致）。
func rewriteSkillZip(data []byte, pack *skillPackInfo) ([]byte, bool, error) {
	if pack.SkillMDPath == "SKILL.md" {
		return data, false, nil // 根上就有 SKILL.md：本来就合规
	}
	pkgDir := pack.BaseDir // 技能目录名（取最后一段，当包根下的唯一目录）
	if i := strings.LastIndex(pkgDir, "/"); i >= 0 {
		pkgDir = pkgDir[i+1:]
	}
	if pkgDir == "" {
		return data, false, nil
	}
	prefix := strings.ToLower(pack.BaseDir) + "/"
	clean := !strings.Contains(pack.BaseDir, "/")
	if clean {
		for _, n := range pack.AllNames {
			if !strings.HasPrefix(strings.ToLower(n), prefix) {
				clean = false // 技能目录外面还有东西（散文件或外层目录）
				break
			}
		}
	}
	if clean {
		return data, false, nil
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, false, err
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	used := map[string]bool{}
	for _, f := range zr.File {
		n := cleanZipPath(f.Name)
		if n == "" || strings.HasSuffix(n, "/") {
			continue // 目录条目不用留：解压时自建
		}
		var target string
		if strings.HasPrefix(strings.ToLower(n), prefix) {
			target = pkgDir + "/" + n[len(pack.BaseDir)+1:] // 技能目录内的：相对路径照旧
		} else {
			target = pkgDir + "/" + path.Base(n) // 技能目录外的散文件：并进技能目录
			if used[strings.ToLower(target)] {
				target = pkgDir + "/" + n // 重名：保留原相对路径，别丢文件
			}
		}
		used[strings.ToLower(target)] = true
		hdr := &zip.FileHeader{Name: target, Method: f.Method}
		hdr.Modified = f.Modified
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			return nil, false, err
		}
		rc, err := f.Open()
		if err != nil {
			return nil, false, err
		}
		_, err = io.Copy(w, rc)
		rc.Close()
		if err != nil {
			return nil, false, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, false, err
	}
	return buf.Bytes(), true, nil
}

func hasZipEntry(names []string, want string) bool {
	for _, n := range names {
		if strings.EqualFold(n, want) {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ { // 小数组，插入排序够用（避免 import sort）
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

func readZipEntry(zr *zip.Reader, name string) ([]byte, error) {
	for _, f := range zr.File {
		if strings.EqualFold(cleanZipPath(f.Name), name) {
			if f.UncompressedSize64 > 4<<20 { // SKILL.md / manifest.json 不该这么大
				return nil, fmt.Errorf("条目过大: %s", name)
			}
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			defer rc.Close()
			return io.ReadAll(io.LimitReader(rc, 4<<20))
		}
	}
	return nil, fmt.Errorf("包里没有 %s", name)
}

/* ---------- 端点 ---------- */

// 行业规范（Agent Skills）的元信息长度上限：发布侧硬校验，超长拒收。
const (
	skillNameMax = 64   // name / displayName
	skillDescMax = 1024 // description
)

// marketUserHeader 客户端身份头：与服务端 jxai-server 的 userHeader 同名，
// 值取本机发布者姓名（设置 · 网络访问）。发布/下架/下载都带上——服务端记
// owner 与下载明细、判「只能动自己发的」；没设发布者姓名时不带。
const marketUserHeader = "X-Jxai-User"

// marketDeviceHeader 设备标识头：与服务端 jxai-server 的 deviceHeader 同名。
// 用户面发布/下架两个端点必带（三要素审计「用户名+设备名+IP」），缺头服务端
// 直接 403；清单/下载等只读接口不受影响。值见 marketDevice。
const marketDeviceHeader = "X-Jxai-Device"

func (a *App) marketUser() string { return strings.TrimSpace(a.Cfg.PublisherName) }

// marketDevice 本机稳定设备标识：复用远程接入设备号 RemoteAccess.MyID
// （config.go 的 ensureRemoteIdentity 启动时生成并落盘，同一台机器恒定不变），
// 让市场审计的「设备名」与手机远程入口 /a/<设备号> 同源。防御 MyID 被清空的
// 极端情况：现场生成一个并立即回写，保证发布/下架永远带得上设备头。
func (a *App) marketDevice() string {
	if id := strings.TrimSpace(a.Cfg.RemoteAccess.MyID); id != "" {
		return id
	}
	a.Cfg.RemoteAccess.MyID = genDeviceID()
	if err := a.Cfg.Save(a.CfgPath); err != nil {
		log.Printf("市场设备号生成后回写配置失败: %v", err)
	}
	return a.Cfg.RemoteAccess.MyID
}

// marketRequest 给市场请求补身份头（有发布者姓名才带）。
func (a *App) marketRequest(ctx context.Context, method, url string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	if u := a.marketUser(); u != "" {
		req.Header.Set(marketUserHeader, u)
	}
	return req, nil
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// publishMeta 是按回退链推导出的五个元信息（前端预填输入框，用户可改后随
// POST 一并提交）。ID 建议不出来时为空——发布时若用户也没填就 400。
type publishMeta struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Version     string   `json:"version"`
	Description string   `json:"description"`
	Tags        []string `json:"tags"`
	IDSuggested bool     `json:"idSuggested"` // id 是中文词表建议的（前端标注「可改」）
	// Excluded 打包时剔除的运行时产物（组件/插件发布时前端提示「包里少了
	// 什么」；技能为空）。
	Excluded []string `json:"excluded,omitempty"`
}

// zipSkillDir 把技能目录打成 zip（包根=目录本身，SKILL.md 在根部）。
func zipSkillDir(dir string) ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		hdr, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		hdr.Method = zip.Deflate
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			return err
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		_, err = io.Copy(w, in)
		return err
	})
	if err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

/* ---------- 组件 / 插件：打包与元信息（三类同一条先装后传链路） ---------- */

// 打包组件/插件目录时剔除的运行时产物。组件目录是「边跑边写」的（worker
// 进程的 cwd 锚在组件目录里）：WebView2 用户数据（几十 MB 缓存）、输入历史、
// 本机凭据（im-bridge 的 config.json 明文存着各平台 token——它的口径是
// 「本机私有数据」）都不能进市场包。目录名按任意层级匹配；剔除清单随
// publish-meta 回给前端展示，用户看得见少了什么。
var (
	publishSkipDirNames = map[string]bool{
		"webview2-profile": true, // WebView2 用户数据目录（缓存）
		"__pycache__":      true, // Python 字节码缓存
		"node_modules":     true, // 依赖目录（层级深、体积大）
		".git":             true,
		"history":          true, // 运行输入历史等用户数据
	}
	publishSkipFileNames = map[string]bool{
		"config.json":   true, // 组件本机配置（含凭据）
		"runtime.json":  true, // 运行时状态（游标等）
		"mappings.json": true, // 运行时映射表
		"history.json":  true, // 输入历史
		"Thumbs.db":     true,
		".DS_Store":     true,
	}
)

// publishSkipFile 判断一个文件是否运行时产物（按文件名与扩展名）。
func publishSkipFile(rel string) bool {
	name := filepath.Base(rel)
	if publishSkipFileNames[name] {
		return true
	}
	return strings.HasSuffix(name, ".log") || strings.HasSuffix(name, ".tmp") ||
		strings.HasSuffix(name, "~") // 编辑器备份（xxx.exe~）
}

// zipDirForPublish 把组件/插件目录打成 zip（包根=目录本身，manifest 在根部），
// 剔除运行时产物，返回 zip 字节与被剔除的相对路径（前端提示用）。
func zipDirForPublish(dir string) ([]byte, []string, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	var skipped []string
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if info.IsDir() {
			if publishSkipDirNames[info.Name()] {
				skipped = append(skipped, filepath.ToSlash(rel)+"/")
				return filepath.SkipDir
			}
			return nil
		}
		if publishSkipFile(rel) {
			skipped = append(skipped, filepath.ToSlash(rel))
			return nil
		}
		hdr, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		hdr.Method = zip.Deflate
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			return err
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		_, err = io.Copy(w, in)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, nil, err
	}
	return buf.Bytes(), skipped, nil
}

// reMarketRefID 组件/插件的市场 id 字符集（与服务端 marketID 同口径：字母/
// 数字/中划线/下划线/点；技能另用更严的纯小写规则）。
var reMarketRefID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// prepareSkillPublish 定位已装用户技能（技能/user/<id>/），现场打包并走发布
// 校验链（inspectSkillZip + rewriteSkillZip），返回 zip 数据、包信息与推导出
// 的元信息。先装后传的「装」在这里兑现：目录不存在直接报错。
func (a *App) prepareSkillPublish(skillID string) (data []byte, pack *skillPackInfo, meta publishMeta, err error) {
	id := sanitizeSkillID(strings.TrimSpace(skillID))
	userDir, uerr := a.userSkillsDir()
	if uerr != nil {
		return nil, nil, meta, uerr
	}
	dir := filepath.Join(userDir, id)
	if id == "" || !dirExists(dir) {
		return nil, nil, meta, fmt.Errorf("本机没有安装用户技能 %s：先在 设置 · 技能 里安装并试跑，再发布到市场", skillID)
	}
	if data, err = zipSkillDir(dir); err != nil {
		return nil, nil, meta, fmt.Errorf("打包技能目录失败: %w", err)
	}
	if pack, err = inspectSkillZip(data); err != nil {
		return nil, nil, meta, err
	}
	if fixed, changed, ferr := rewriteSkillZip(data, pack); ferr != nil {
		return nil, nil, meta, fmt.Errorf("技能包规整失败: %w", ferr)
	} else if changed {
		data = fixed
		if pack, err = inspectSkillZip(data); err != nil {
			return nil, nil, meta, err
		}
	}
	// 元信息回退链：id（manifest → 目录名 → SKILL.md name → 中文词表兜底）
	for _, cand := range []string{pack.Manifest.ID, id, pack.Name} {
		if meta.ID = skillIDForMarket(cand); meta.ID != "" {
			break
		}
	}
	if meta.ID == "" {
		for _, cand := range []string{id, pack.Name, pack.DisplayName, pack.Manifest.Name} {
			if meta.ID = skillIDFromChinese(cand); meta.ID != "" {
				meta.IDSuggested = true
				break
			}
		}
	}
	// 显示名：displayName（中文为主）→ manifest.json 友好名 → SKILL.md name
	meta.Name = firstNonEmptyStr(pack.DisplayName, pack.Manifest.Name, pack.Name)
	// 版本兜底 1.0.0（与服务端 CLI publish 的缺省一致）
	meta.Version = firstNonEmptyStr(skillVersionFromName(id), pack.Manifest.Version, pack.Version, "1.0.0")
	meta.Description = firstNonEmptyStr(pack.Description, pack.Manifest.Description)
	meta.Tags = pack.Tags
	return data, pack, meta, nil
}

// prepareComponentPublish 定位已装组件（仅用户组件）并现场打包、推导元信息。
// 内置组件随程序发版、被静默更新持有，市场不得覆盖（装不回去）——直接拒绝。
// id/版本取自 manifest.json 且不接受表单改写：市场条目 id 必须与 manifest.id
// 一致（decorateEntries 按它判定已安装），版本是「内容有变化必须升号」的落点。
func (a *App) prepareComponentPublish(componentID string) (data []byte, meta publishMeta, excluded []string, err error) {
	id := strings.TrimSpace(componentID)
	if id == "" {
		return nil, meta, nil, fmt.Errorf("需要 componentId（已装用户组件的 id）")
	}
	if a.Components == nil {
		return nil, meta, nil, fmt.Errorf("组件体系未初始化")
	}
	if a.Components.IsBuiltin(id) {
		return nil, meta, nil, fmt.Errorf("「%s」是内置组件（随程序分发、随静默更新升级），不走市场上传；市场只收用户组件（组件/user/ 下，市场装的手动放的都算）", id)
	}
	dir, ok := a.Components.CompDir(id)
	if !ok {
		return nil, meta, nil, fmt.Errorf("本机没有安装组件 %s：先装好（市场安装或放进 组件/user/）再上传", componentID)
	}
	rawMD, rerr := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if rerr != nil {
		return nil, meta, nil, fmt.Errorf("组件缺少 manifest.json（不是有效的组件目录）: %w", rerr)
	}
	var m ComponentManifest
	if jerr := json.Unmarshal(rawMD, &m); jerr != nil {
		return nil, meta, nil, fmt.Errorf("manifest.json 不是合法 JSON: %w", jerr)
	}
	// 体检走服务端 validateAndDerive 的同款规则，让问题在本机就报出来
	if m.Client.JS == "" && m.Client.CSS == "" {
		return nil, meta, nil, fmt.Errorf("manifest.json 的 client.js / client.css 至少要有一个（服务端同款校验）")
	}
	for _, f := range []string{m.Client.JS, m.Client.CSS} {
		if f != "" {
			if _, serr := os.Stat(filepath.Join(dir, filepath.FromSlash(f))); serr != nil {
				return nil, meta, nil, fmt.Errorf("清单里声明的 %s 在组件目录里不存在（服务端同款校验）", f)
			}
		}
	}
	if data, excluded, err = zipDirForPublish(dir); err != nil {
		return nil, meta, nil, fmt.Errorf("打包组件目录失败: %w", err)
	}
	if m.ID == "" {
		m.ID = filepath.Base(dir)
	}
	if !reMarketRefID.MatchString(m.ID) {
		return nil, meta, nil, fmt.Errorf("组件 id %q 不是市场能接受的形态（字母/数字开头，只用字母/数字/中划线/下划线/点）", m.ID)
	}
	meta.ID = m.ID
	meta.Name = firstNonEmptyStr(m.Name, m.ID)
	meta.Version = firstNonEmptyStr(m.Version, "1.0.0")
	meta.Description = m.Description
	return data, meta, excluded, nil
}

// preparePluginPublish 定位已装 Claude Code 插件（claude-plugins 缓存里的插件根）
// 并现场打包、推导元信息。id=ccSanitizeName(plugin.json 的 name)——与市场端
// 推导、客户端安装键 name@jx-market 同一套清洗，两端自然对齐；版本取
// plugin.json 的 version，同样不接受表单改写。
func (a *App) preparePluginPublish(pluginKey string) (data []byte, meta publishMeta, excluded []string, err error) {
	key := strings.TrimSpace(pluginKey)
	if key == "" || !strings.Contains(key, "@") {
		return nil, meta, nil, fmt.Errorf("需要 pluginKey（已装插件的 key，形如 名@市场，从插件清单接口取）")
	}
	if a.CCPlugins == nil {
		return nil, meta, nil, fmt.Errorf("插件体系未初始化")
	}
	root, ok := a.CCPlugins.rootOf(key)
	if !ok {
		return nil, meta, nil, fmt.Errorf("本机没有安装插件 %s（上传只支持 Claude Code 形态的插件：市场装的、本地装的都行，从 设置 · 插件 安装）", key)
	}
	man, merr := ccReadManifest(root)
	if merr != nil {
		return nil, meta, nil, fmt.Errorf("插件清单读不出来: %w", merr)
	}
	if data, excluded, err = zipDirForPublish(root); err != nil {
		return nil, meta, nil, fmt.Errorf("打包插件目录失败: %w", err)
	}
	meta.ID = ccSanitizeName(man.Name)
	meta.Name = firstNonEmptyStr(man.DisplayName, man.Name, meta.ID)
	meta.Version = firstNonEmptyStr(man.Version, "1.0.0")
	meta.Description = man.Description
	return data, meta, excluded, nil
}

/* ---------- MCP 连接器：打包与元信息（四类同一条「先装后传」链路） ----------
   MCP 条目没有「安装目录」，本机的对应物是 MCP 连接器注册表
   （data/mcp-servers.json）。所以「先装后传」在 MCP 上落成：从**已在设置 ·
   MCP 里装好、能连上**的连接器里选一包，把它们的定义（type/command/args/
   env/url/headers）现场打成 mcp.json 装进 zip——市场端 readMCPPackage 认这
   个形态，另一台装下来就能直接注册成同样的连接器（安装走
   UpsertFromDefs，卸载按来源整组撤销）。

   包的粒度按**来源**分组（与安装记账对齐）：
     · source=market:<id> 的连接器整体算一包（引用 = 条目 id）：更新发布时
       把这一包全部连接器重打一遍，不会漏掉多服务器条目里的任何一个；
     · 其余来源（manual / 旧版内置目录装的 catalog:<id>）每个连接器单独一包
       （引用 = 连接器名）。
   内置连接器（source=builtin:<id>，随程序分发的 cua / windows-mcp 等）不走
   市场——与内置组件同一口径：它由程序携带、随静默更新升级，市场不该覆盖。
   注意这里打的是**纯配置包**（只有 mcp.json）：另一台装下来只注册不落文件，
   命令是绝对路径或 http 地址的连接器才能用；设计软件桥这类带本地文件的
   连接器要在市场直接发带 install-manifest.json 的整包（安装时落位，见
   mcpinstall.go）。

   id 与版本：MCP 包内没有清单文件可读，两个值都由弹层表单给（与技能同形态，
   不锁死）；id 走 reMarketRefID 字符集（服务端 marketID 同口径）。 */

// zipSingleFile 打一个只有单文件的 zip（MCP 包就是 mcp.json 一份）。
func zipSingleFile(name string, data []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	hdr := &zip.FileHeader{Name: name, Method: zip.Deflate}
	hdr.SetMode(0644)
	w, err := zw.CreateHeader(hdr)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(data); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// mcpPackEntry 是本机可发布的一包 MCP 内容（见上面来源分组的口径）。
type mcpPackEntry struct {
	Ref      string   // 包引用：市场条目 id（market 来源）或连接器名
	Names    []string // 包里包含的连接器名
	Name     string   // 展示名（多服务器时是「a + b」）
	Source   string   // market:<id> / manual / catalog:<id>（前端标「市场安装」用）
	Note     string   // 前端小字提示（如「含 2 个连接器」）
	Disabled bool     // 连接器本身是关着的（照样能发布，提示一下）
}

// mcpPackList 列出本机可发布的 MCP 包（设置 · MCP 里装好的连接器，按来源分组）。
func (a *App) mcpPackList() []mcpPackEntry {
	if a.MCPServers == nil {
		return nil
	}
	groups := map[string]*mcpPackEntry{} // 键：包引用（market 条目 id / 连接器名）
	var order []string
	for _, st := range a.MCPServers.List() {
		src := strings.TrimSpace(st.Source)
		if strings.HasPrefix(src, "builtin:") {
			continue // 内置连接器随程序分发，不走市场
		}
		ref := st.Name
		if id := strings.TrimPrefix(src, "market:"); id != src && id != "" {
			ref = id // 市场装的一包整体算一条（多服务器条目不拆开）
		}
		g, ok := groups[ref]
		if !ok {
			g = &mcpPackEntry{Ref: ref, Source: src}
			groups[ref] = g
			order = append(order, ref)
		}
		g.Names = append(g.Names, st.Name)
		if !st.Enabled {
			g.Disabled = true
		}
	}
	out := make([]mcpPackEntry, 0, len(order))
	for _, ref := range order {
		g := groups[ref]
		sort.Strings(g.Names)
		g.Name = strings.Join(g.Names, " + ")
		if len(g.Names) > 1 {
			g.Note = fmt.Sprintf("（含 %d 个连接器）", len(g.Names))
		}
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// mcpPackOf 把引用解析成一包可发布的 MCP 内容：先按包引用（market 条目 id 或
// 连接器名）找，找不到再看这个引用是不是**市场包里的某个连接器名**——是就整包
// 一起发（包是发布的单位：把多服务器条目里的单个连接器拆出来发，另一台装下来
// 会缺伙伴）。一个都对不上 = 本机没装（提示先装再传）。
func (a *App) mcpPackOf(ref string) (mcpPackEntry, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return mcpPackEntry{}, fmt.Errorf("需要指定要发布的本机 MCP 连接器")
	}
	list := a.mcpPackList()
	for _, p := range list {
		if p.Ref == ref {
			return p, nil
		}
	}
	for _, p := range list {
		if strings.EqualFold(p.Ref, ref) { // 连接器名大小写不敏感地兜一次
			return p, nil
		}
		if strings.HasPrefix(p.Source, "market:") {
			for _, n := range p.Names {
				if strings.EqualFold(n, ref) {
					return p, nil // 市场包里的成员 → 按整包发
				}
			}
		}
	}
	if a.MCPServers != nil {
		if e, ok := a.MCPServers.entryOf(ref); ok && strings.HasPrefix(e.Source, "builtin:") {
			return mcpPackEntry{}, fmt.Errorf("「%s」是内置连接器（随程序分发、随静默更新升级），不走市场上传", ref)
		}
	}
	return mcpPackEntry{}, fmt.Errorf("本机没有已安装的 MCP 连接器 %q：先在 设置 · MCP 里装好、测通，再发布到市场", ref)
}

// prepareMCPPublish 把本机一包 MCP 连接器打成 mcp.json（zip）并推导元信息。
func (a *App) prepareMCPPublish(ref string) (data []byte, meta publishMeta, err error) {
	if a.MCPServers == nil {
		return nil, meta, fmt.Errorf("MCP 连接器体系未初始化")
	}
	pack, err := a.mcpPackOf(ref)
	if err != nil {
		return nil, meta, err
	}
	names := pack.Names
	defs := map[string]mcpServerDef{}
	for _, name := range names {
		e, ok := a.MCPServers.entryOf(name)
		if !ok {
			return nil, meta, fmt.Errorf("连接器 %q 不在注册表里（可能刚被删）", name)
		}
		if strings.HasPrefix(e.Source, "builtin:") {
			return nil, meta, fmt.Errorf("「%s」是内置连接器（随程序分发），不走市场上传", name)
		}
		defs[name] = e.def()
	}
	doc, merr := json.MarshalIndent(map[string]any{"mcpServers": defs}, "", "  ")
	if merr != nil {
		return nil, meta, merr
	}
	if data, err = zipSingleFile("mcp.json", doc); err != nil {
		return nil, meta, fmt.Errorf("打包 MCP 连接器失败: %w", err)
	}
	if reMarketRefID.MatchString(pack.Ref) {
		meta.ID = pack.Ref // 包引用本身就是合法 id（market 条目 id / 连接器名）；拼出来的展示名不合法，留空让弹层填
	}
	if len(names) == 1 {
		meta.Name = names[0]
		meta.Description = "MCP 连接器：" + names[0]
	} else {
		meta.Name = strings.Join(names, " + ")
		meta.Description = fmt.Sprintf("MCP 连接器包（%d 个服务器：%s）", len(names), strings.Join(names, "、"))
	}
	return data, meta, nil
}

// marketEntryVersion 查市场清单里某条目的当前版本（发布前的同版本拦截用）。
// 清单拉不到时按「没找到」处理——这是本机的礼貌校验，真正的规则在服务端。
func (a *App) marketEntryVersion(marketRawURL, typ, id string) (string, bool) {
	man, err := a.fetchMarketManifest(marketRawURL, true)
	if err != nil {
		return "", false
	}
	for _, e := range marketEntriesOf(man, typ) {
		if e.ID == id {
			return e.Version, true
		}
	}
	return "", false
}

// handleMarketPublishMeta 选中一个已装技能/组件/插件/MCP 后取推导元信息（前端
// 预填表单；词表建议只在这半边发生，Go 单一来源）。type 缺省 skill（老前端只传
// skill 参数）；组件传 id、插件传 key（name@市场）、MCP 传 ref（市场条目 id 或
// 连接器名，见 mcpPackList）。
func (a *App) handleMarketPublishMeta(w http.ResponseWriter, r *http.Request) {
	typ := strings.TrimSpace(r.URL.Query().Get("type"))
	switch typ {
	case "":
		typ = "skill"
	case "skill", "component", "plugin", "mcp":
	default:
		writeErr(w, 400, "type 只能是 skill / component / plugin / mcp")
		return
	}
	var meta publishMeta
	var excluded []string
	var err error
	switch typ {
	case "skill":
		skillID := strings.TrimSpace(r.URL.Query().Get("skill"))
		if skillID == "" {
			writeErr(w, 400, "需要 skill 参数（已装用户技能的 id）")
			return
		}
		_, _, meta, err = a.prepareSkillPublish(skillID)
	case "component":
		if id := strings.TrimSpace(r.URL.Query().Get("id")); id == "" {
			writeErr(w, 400, "需要 id 参数（已装用户组件的 id）")
			return
		} else {
			_, meta, excluded, err = a.prepareComponentPublish(id)
		}
	case "plugin":
		if key := strings.TrimSpace(r.URL.Query().Get("key")); key == "" {
			writeErr(w, 400, "需要 key 参数（已装插件的 key，形如 名@市场）")
			return
		} else {
			_, meta, excluded, err = a.preparePluginPublish(key)
		}
	case "mcp":
		if ref := strings.TrimSpace(r.URL.Query().Get("ref")); ref == "" {
			writeErr(w, 400, "需要 ref 参数（已装 MCP 连接器的市场条目 id 或连接器名）")
			return
		} else {
			_, meta, err = a.prepareMCPPublish(ref)
		}
	}
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	meta.Excluded = excluded
	writeJSON(w, 200, meta)
}

// handleMarketPublish 把一个**已安装的**技能/组件/插件/MCP 发布到市场服务器。
// POST /api/market/publish {type, skillId|componentId|pluginKey|mcpRef, id, name,
// version, description, tags, base?, message?}。type 缺省 skill（老前端不带 type 只传 skillId）。
// 组件/插件的 id 与版本锁定为包内清单值（body 里的 id/version 不生效——
// 前端也是只读展示），且与市场在架版本相同时拒收：内容有变化必须先在
// manifest.json / plugin.json 里升版本号。MCP 包内没有清单文件，id 与版本由
// 表单给（与技能同形态），同版本同样拒收——内容有变就得升号。
//
// 创建者直发与他人「提交更新」走的是同一个端点：客户端只多传 base（本机内容基于的
// 市场版本）与 message（更新说明），是直发还是转成更新申请由服务端按真实身份分流
// （2026-12「人人可发布更新」），响应里的 request / pending / message / code 原样透传
// 给前端——文案与结果都服务器说了算。
func (a *App) handleMarketPublish(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Type string `json:"type"` // skill（缺省）/ component / plugin / mcp
		// 四类各自的「已装来源」引用（先装后传）
		SkillID     string   `json:"skillId"`
		ComponentID string   `json:"componentId"`
		PluginKey   string   `json:"pluginKey"`
		MCPRef      string   `json:"mcpRef"` // 市场条目 id 或连接器名（见 mcpPackList）
		ID          string   `json:"id"`
		Name        string   `json:"name"`
		Version     string   `json:"version"`
		Description string   `json:"description"`
		Tags        []string `json:"tags"`
		// Base 本机这份内容基于的市场版本（清单里该条目的 version；条目不在市场里就不传）；
		// Message 更新说明（走「更新申请」时服务端要求必填）。两个字段原样转给服务端，
		// 分流（创建者直发 / 其他人转更新申请）与基线校验都在服务端做。
		Base    string `json:"base"`
		Message string `json:"message"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		writeErr(w, 400, "请求体不是合法 JSON")
		return
	}
	typ := strings.TrimSpace(body.Type)
	ref := ""
	switch typ {
	case "", "skill":
		typ = "skill"
		ref = strings.TrimSpace(body.SkillID)
	case "component":
		ref = strings.TrimSpace(body.ComponentID)
	case "plugin":
		ref = strings.TrimSpace(body.PluginKey)
	case "mcp":
		ref = strings.TrimSpace(body.MCPRef)
	default:
		writeErr(w, 400, "type 只能是 skill / component / plugin / mcp")
		return
	}
	user := a.marketUser()
	if user == "" {
		writeErr(w, 400, "还没设置发布者姓名（设置 · 网络访问 · 发布者姓名）：市场服务器靠它记条目归属，没名字发布出去就没人能更新/下架")
		return
	}
	raw := strings.TrimSpace(a.Cfg.MarketURL)
	if raw == "" {
		writeErr(w, 400, "未配置市场服务器（设置 · 网络访问 · 市场服务器）")
		return
	}
	origin, err := marketOrigin(raw)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	var data []byte
	var meta publishMeta
	var excluded []string
	switch typ {
	case "skill":
		data, _, meta, err = a.prepareSkillPublish(ref)
	case "component":
		data, meta, excluded, err = a.prepareComponentPublish(ref)
	case "plugin":
		data, meta, excluded, err = a.preparePluginPublish(ref)
	case "mcp":
		data, meta, err = a.prepareMCPPublish(ref)
	}
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	sum := sha256.Sum256(data)
	// id 与版本：技能与 MCP 沿用「表单优先 + 推导回退」（市场端规则：字母/
	// 数字与 - _ .；技能更严，纯小写字母/数字/中划线）；组件/插件锁定为包内
	// 清单值——市场条目 id 与安装键、「已装/可更新」判定全锚在它们上，表单
	// 改写只会造出装不上/判不准的条目。
	var id, version string
	switch typ {
	case "skill":
		id = strings.TrimSpace(body.ID)
		if id != "" {
			if id = skillIDForMarket(id); id == "" {
				writeErr(w, 400, "技能 ID 只能用纯小写字母/数字/中划线（市场端规则，如 wechat-chat-ops），不能带中文或空格")
				return
			}
		} else {
			id = meta.ID
		}
		if id == "" {
			writeErr(w, 400, "技能 ID 推不出来：市场只收纯小写字母/数字/中划线的 ID（如 wechat-chat-ops），中文名（如「微信操作」）请在弹层里填一个英文 ID")
			return
		}
		if builtinSkillIDs[id] {
			writeErr(w, 400, fmt.Sprintf("%s 是自带技能的 id，会装不上，请改名", id))
			return
		}
		version = firstNonEmptyStr(body.Version, meta.Version, "1.0.0")
	case "mcp":
		id = firstNonEmptyStr(strings.TrimSpace(body.ID), meta.ID)
		if id == "" || !reMarketRefID.MatchString(id) {
			writeErr(w, 400, "MCP 条目 ID 只能用字母/数字开头，只用字母数字与 - _ .（如 sw-drawing-mcp）；中文名或含空格的包请在弹层里填一个英文 ID")
			return
		}
		version = firstNonEmptyStr(body.Version, meta.Version, "1.0.0")
		if v, found := a.marketEntryVersion(raw, typ, id); found && v == version {
			writeErr(w, 400, fmt.Sprintf("市场里 MCP 连接器 %s 已是 v%s：内容有变化请在弹层里把版本号升一号再上传（同版本重传会被拒）", id, version))
			return
		}
	default:
		id, version = meta.ID, meta.Version
		if v, found := a.marketEntryVersion(raw, typ, id); found && v == version {
			src := map[string]string{"component": "组件 manifest.json", "plugin": "插件 plugin.json"}[typ]
			writeErr(w, 400, fmt.Sprintf("市场里 %s %s 已是 v%s：内容有变化请先把 %s 的 version 升一号再上传（同版本重传会被拒）", map[string]string{"component": "组件", "plugin": "插件"}[typ], id, version, src))
			return
		}
	}
	name := firstNonEmptyStr(body.Name, meta.Name, id)
	if n := len([]rune(name)); n > skillNameMax {
		writeErr(w, 400, fmt.Sprintf("显示名称 %d 字符，超出了上限 %d（行业规范）：请缩短", n, skillNameMax))
		return
	}
	desc := firstNonEmptyStr(body.Description, meta.Description)
	if n := len([]rune(desc)); n > skillDescMax {
		writeErr(w, 400, fmt.Sprintf("描述 %d 字符，超出了上限 %d（行业规范）：描述会进每个会话的技能清单，请精简，详细内容写进 SKILL.md 正文", n, skillDescMax))
		return
	}
	tags := make([]string, 0, len(body.Tags))
	for _, t := range body.Tags {
		if t = strings.TrimSpace(t); t != "" {
			tags = append(tags, t)
		}
	}
	if len(tags) == 0 {
		tags = meta.Tags
	}

	// 转发（用户端点，身份在头里）：zip 先落临时文件，multipart 经管道流式组装
	// ——大包不再双份内存（原始目录字节 + zip 字节 + 请求体三份同时驻留）。
	zipTmp, err := os.CreateTemp("", "jxmkpub-*.zip")
	if err != nil {
		writeErr(w, 500, "临时文件创建失败: "+err.Error())
		return
	}
	zipPath := zipTmp.Name()
	defer os.Remove(zipPath)
	if _, err := zipTmp.Write(data); err != nil {
		zipTmp.Close()
		writeErr(w, 500, "临时文件写入失败: "+err.Error())
		return
	}
	zipTmp.Close()

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		defer pw.Close()
		_ = mw.WriteField("type", typ)
		_ = mw.WriteField("id", id)
		_ = mw.WriteField("name", name)
		_ = mw.WriteField("version", version)
		if desc != "" {
			_ = mw.WriteField("desc", desc)
		}
		if len(tags) > 0 {
			_ = mw.WriteField("tags", strings.Join(tags, ","))
		}
		// 更新申请相关（服务端 2026-12 起；老服务端忽略未知字段）
		if base := strings.TrimSpace(body.Base); base != "" {
			_ = mw.WriteField("base", base)
		}
		if msg := strings.TrimSpace(body.Message); msg != "" {
			_ = mw.WriteField("message", msg)
		}
		if fw, err := mw.CreateFormFile("file", id+"-"+version+".zip"); err == nil {
			if f, err := os.Open(zipPath); err == nil {
				_, _ = io.Copy(fw, f)
				f.Close()
			}
		}
		_ = mw.Close()
	}()
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, origin+"/api/market/publish", pr)
	if err != nil {
		pw.Close()
		writeErr(w, 500, err.Error())
		return
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set(marketUserHeader, user)
	req.Header.Set(marketDeviceHeader, a.marketDevice())
	resp, err := marketPublishClient.Do(req)
	if err != nil {
		writeErr(w, 502, "连接市场服务器失败: "+err.Error())
		return
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var srv struct {
		Entry   map[string]any  `json:"entry"`
		Error   string          `json:"error"`
		Code    string          `json:"code"`    // 版本冲突的具体原因（same_version / version_lower / base_mismatch / version_format），前端按需分辨
		Pending bool            `json:"pending"` // 服务端开了发布审核：进待审区，管理员批准后才上架
		Message string          `json:"message"` // 成功/待审文案服务器说了算（2026-11-15 口径），客户端原样转达
		Request json.RawMessage `json:"request"` // 非本人条目：服务端转成了更新申请（对象 {id,status,baseVersion,proposedVersion}）
	}
	_ = json.Unmarshal(respBody, &srv)
	if resp.StatusCode >= 400 {
		msg := srv.Error
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		out := map[string]string{"error": "市场服务器拒绝发布: " + msg}
		if srv.Code != "" {
			out["code"] = srv.Code
		}
		writeJSON(w, resp.StatusCode, out)
		return
	}
	if resp.StatusCode != 200 && resp.StatusCode != 201 {
		logf := strings.TrimSpace(string(respBody))
		if len(logf) > 200 {
			logf = logf[:200]
		}
		writeErr(w, 502, fmt.Sprintf("市场服务器返回了意外状态 %d: %s", resp.StatusCode, logf))
		return
	}

	// 发布成功后清单就变了：清本机缓存，前端刷新即可看到新条目
	a.marketMu.Lock()
	a.marketCache = marketCacheEntry{}
	a.marketMu.Unlock()

	out := map[string]any{
		"ok": 1, "type": typ, "id": id, "name": name, "version": version,
		"description": desc, "tags": tags, "sha256": hex.EncodeToString(sum[:]), "size": int64(len(data)),
	}
	if len(excluded) > 0 {
		out["excluded"] = excluded
	}
	if srv.Pending {
		out["pending"] = true
	}
	if len(srv.Request) > 0 && string(srv.Request) != "null" && string(srv.Request) != "false" {
		out["request"] = srv.Request // 原样透传：true 或 {id,status,baseVersion,proposedVersion}
	}
	if srv.Message != "" {
		out["message"] = srv.Message
	}
	if srv.Entry != nil {
		out["entry"] = srv.Entry
	}
	writeJSON(w, 200, out)
}

/* ---------- 下架（进回收站）自己发布的条目 ---------- */

// handleMarketUnpublish 下架一条自己发布的条目：客户端只发消息——归属校验
// 与「挪进服务端回收站」都在服务端做（POST <origin>/api/market/unpublish，
// 身份走 X-Jxai-User + X-Jxai-Device 头，同发布的审计口径），客户端不再自判
// 归属（那只是给按钮显隐用的 UX）。
func (a *App) handleMarketUnpublish(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !marketTypeOK(body.Type) || strings.TrimSpace(body.ID) == "" {
		writeErr(w, 400, "需要 type（skill/component/plugin/mcp）与 id")
		return
	}
	user := a.marketUser()
	if user == "" {
		writeErr(w, 400, "还没设置发布者姓名（设置 · 网络访问 · 发布者姓名），无法向市场证明这条是你发布的")
		return
	}
	raw := strings.TrimSpace(a.Cfg.MarketURL)
	if raw == "" {
		writeErr(w, 400, "未配置市场服务器（设置 · 网络访问 · 市场服务器）")
		return
	}
	origin, err := marketOrigin(raw)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	payload, _ := json.Marshal(map[string]string{"type": body.Type, "id": body.ID})
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, origin+"/api/market/unpublish", bytes.NewReader(payload))
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(marketUserHeader, user)
	req.Header.Set(marketDeviceHeader, a.marketDevice())
	resp, err := marketPublishClient.Do(req)
	if err != nil {
		writeErr(w, 502, "连接市场服务器失败: "+err.Error())
		return
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var srv struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(respBody, &srv)
	if resp.StatusCode >= 400 {
		msg := srv.Error
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		writeErr(w, resp.StatusCode, "市场服务器拒绝下架: "+msg)
		return
	}
	// 条目进回收站了：清本机清单缓存，前端刷新即看不到
	a.marketMu.Lock()
	a.marketCache = marketCacheEntry{}
	a.marketMu.Unlock()
	writeJSON(w, 200, map[string]any{"ok": 1, "type": body.Type, "id": body.ID})
}
