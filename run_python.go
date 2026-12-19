package main

// run_python 工具：把「写一段 Python 跑一下」做成一步——模型把脚本全文交
// 给工具，工具落盘到本会话的脚本目录（.jxai/tmp/<会话id>/，会话删除时随
// handleDeleteSession 一并清理）、用内置便携 Python 执行、原样返回输出。
//
// 动机：JSON / 引号 / 中文转义 / 多步逻辑放进 shell 命令行，在 Windows
// PowerShell 5.1 上是高频翻车点（参数引号被吃、内联 JSON 残缺、转义地狱）。
// 脚本落盘后这些坑整体消失（write 落 UTF-8 无 BOM，Python 3 源码默认 UTF-8，
// 正好绝配）。提示词按「建议」引导模型优先用它，但 run_command 一样可用——
// 工具层不做硬限制，两条路都能走。
//
// 执行链路完全复用 run_command 那一套（child.go 统一入口）：同一把会话权限
// 锁（permAction exec）、同一个 OS 级沙箱（受限令牌/Landlock）、同一份
// PowerShell 5.1 编码注入（PYTHONUTF8=1 等对 python.exe 同样生效）、同一套
// 输出捕获/截断/超时与「运行中的程序」登记。命令形态是 Shell 而非 Argv：
// Argv 直跑形态不经受限沙箱（runArgv 是给 git 等内部工具的通道），用它会让
// workspace-write 档形同虚设——Shell 形态多一层 powershell 启动开销，但边界
// 语义与 run_command 完全一致。路径两端都是受控字符（技能目录 + 会话 ID /
// 白名单文件名），双引号包裹即可安全转义。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// pyNameOK 脚本文件名的合法字符集（字母数字开头，允许 -_ ；不含点与路径
// 分隔符，杜绝 ../ 与扩展名技巧）。不合法的 name 一律忽略、改用时间戳名。
var pyNameOK = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// pyMaxDepth run_python 允许的最大嵌套层数：脚本经 jx.call("run_python", …) 里
// 再跑一段脚本 = 第 1 层（允许），再往里套就拒绝——桥本就同权限，不限深会无限套娃。
const pyMaxDepth = 1

// flexBool 宽容布尔：隐藏参数 com 的取值解析。布尔 true 是正路（JSON
// function calling 形态的模型直出）；但 com 刻意不进 schema，宿主层对
// schema 外的参数无从知道类型——XML 参数形态（Claude 协议）的工具调用
// 里参数值一律是字符串，com=true 到引擎手里已是 "true"，json 直解 bool
// 字段会报 cannot unmarshal string 而整次调用失败。这里同时接受布尔与
// "true"/"false" 字符串（大小写不敏感、容引号），null/空串视为未带；
// 其余值报错（不静默当 false——拼错参数名之外的值拼错，宁可让模型看见）。
type flexBool bool

func (b *flexBool) UnmarshalJSON(v []byte) error {
	s := strings.Trim(strings.ToLower(strings.TrimSpace(string(v))), `"'`)
	switch s {
	case "true", "1":
		*b = true
	case "false", "0", "null", "":
		*b = false
	default:
		return fmt.Errorf("com 参数无法解析为布尔（只接受 true/false 及其字符串形态），收到: %s", string(v))
	}
	return nil
}

// pyCOMImportRe / pyCOMCallRe / pyCOMProgIDRe COM 特征三类并集（import 名 /
// COM 专属调用 / ProgID 字符串）——命中其一即在沙箱内必败。刻意不收裸
// Dispatch(/CreateObject(：大小写不敏感下会误伤脚本里自定义的 dispatch()
// 函数（常见词），真用 COM 的脚本必然带 import 或 ProgID，足够覆盖。
var (
	pyCOMImportRe = regexp.MustCompile(`(?i)\b(win32com|comtypes|pythoncom|xlwings)\b`)
	pyCOMCallRe   = regexp.MustCompile(`(?i)\b(EnsureDispatch|GetActiveObject|CoInitialize\w*|CoCreateInstance\w*)\b`)
	pyCOMProgIDRe = regexp.MustCompile(`(?i)\b(excel|word|powerpoint|outlook|kwps|ket|kwpp)\.application\b`)
)

// pyLaunchRe 脚本里「拉起浏览器/默认程序」的调用形态（webbrowser.open 走默认
// 浏览器、os.startfile 走关联程序），与 browserLaunchRes 的可执行名特征互补。
var pyLaunchRe = regexp.MustCompile(`(?i)\b(webbrowser\.open|os\.startfile)\s*\(`)

// pySandboxPrecheck 沙箱内必败路径预检（对齐 run_command 的 browserLaunchHit
// 预拦：确定性失败快速失败）：COM 在受限令牌下挂起/报 429，浏览器静默秒退，
// GUI 程序起不来或随命令收口被清——直接跑只会换来超时与空输出，模型对着
// 猜「命令通道坏了」。com=true 与沙箱外档（full / 允许使用其他软件）不
// 检：那两条路 COM 与 GUI 都能跑。code 为空时读 scriptPath（path 重跑同样
// 要扫）。查的是会话档位而非 authorize 结果：COM 的正道是 com 通道而非
// sandbox_permissions 升级（环境提示词已公告），提前拦下正是产品语义。
func pySandboxPrecheck(t *toolContext, code, scriptPath string, com bool) error {
	if com {
		return nil
	}
	script := code
	if strings.TrimSpace(script) == "" && scriptPath != "" {
		if b, err := os.ReadFile(scriptPath); err == nil {
			script = string(b)
		}
	}
	if strings.TrimSpace(script) == "" {
		return nil
	}
	policy := sandboxPolicyForMode(permModeOf(t.sess))
	if hasCapability(t.sess, capUnsandboxed) {
		policy = permFull
	}
	if policy == permFull {
		return nil
	}
	// COM 预检仅 Windows（COM 是 Windows 独有技术：mac/Linux 沙箱里没有
	// 「COM 客户端挂起」的失败形态，import win32com 只会得到普通的
	// ModuleNotFoundError——不预拦、文案不出 COM 字样）。
	if isWindowsRuntime && (pyCOMImportRe.MatchString(script) || pyCOMCallRe.MatchString(script) || pyCOMProgIDRe.MatchString(script)) {
		return fmt.Errorf("[sandbox: COM automation blocked under %s mode]\n"+
			"脚本含 COM 自动化特征（win32com/comtypes/Dispatch/Excel.Application 等）。受限令牌沙箱内 COM 客户端会挂起或报 429，直接跑只会超时白等——这不是命令通道故障。\n"+
			"出路：① 老式 Office/WPS 文档或需要真实 Excel/Word/WPS 的操作——先调 office_skill(kind=com) 取 com 分册，按分册用 run_python 的 com 通道执行；"+
			"② docx/xlsx/pptx 常规处理用 openpyxl/python-docx/python-pptx（无需 COM、无需真实软件）。"+
			"不要为跑 COM 申请 sandbox_permissions 升级。", policy)
	}
	if hit := pyLaunchSignature(script); hit != "" {
		// 出路②按平台分派：windows-mcp 的启动应用只在 Windows 上存在
		//（UIAutomation 依赖）；mac/Linux 上给用户开软件的出路是让用户自己
		// 打开或操作已开实例（环境快照的复用纪律公告同口径）。
		openAppHint := ""
		if isWindowsRuntime {
			openAppHint = "② 给用户打开可见的软件/文件→windows-mcp 的启动应用工具（先 mcp_read_connector 读工具清单；宿主通道）；"
		} else {
			openAppHint = "② 给用户打开可见的软件/文件→请用户自己打开（告知应用名/文件路径），再用工具操作；"
		}
		return fmt.Errorf("[sandbox: browser/app launch blocked under %s mode]\n"+
			"脚本试图启动浏览器或外部程序（命中特征：%s）。OS 沙箱内浏览器进程起不来（静默秒退、无任何报错输出），其他 GUI 程序多半起不来、或随命令结束被收口清掉。\n"+
			"出路：① 看网页/操作浏览器→browser_* 工具（助手进程直接驱动本机 Edge/Chrome，不经命令沙箱）；"+
			openAppHint+
			"③ 长驻服务/服务器→run_in_background=true 且 command 直接写服务本体。"+
			"确有「必须沙箱内跑」的罕见场景才带 sandbox_permissions=full 申请沙箱外执行（弹审批由用户决定）", policy, hit)
	}
	return nil
}

// pyLaunchSignature 脚本里的浏览器/程序启动特征，返回命中的词供报错展示。
func pyLaunchSignature(script string) string {
	for _, re := range browserLaunchRes {
		if m := re.FindString(script); m != "" {
			return m
		}
	}
	if pyLaunchRe.MatchString(script) {
		return "webbrowser.open / os.startfile"
	}
	return ""
}

// pySessionDir 本会话的脚本目录：工作区 .jxai/tmp/<会话id>/。按会话分目录
// 让多会话并行互不覆盖，删除会话时也能整目录回收。
func pySessionDir(t *toolContext) string {
	sid := "shared"
	if t.sess != nil && t.sess.ID != "" {
		sid = t.sess.ID
	}
	return filepath.Join(t.workspace(), ".jxai", "tmp", sid)
}

func runPythonTool() Tool {
	return Tool{
		Spec: toolSpec("run_python",
			"执行一段 Python 脚本并返回输出（与 run_command 同一套权限与 OS 级沙箱）。"+
				"建议用于带 JSON、引号、中文转义、正则或多步逻辑的操作：把完整脚本写在 code 里，"+
				"工具自动落盘到本会话脚本目录（.jxai/tmp/<会话id>/）并用内置便携 Python 执行——"+
				"shell 命令行内联这些内容在 Windows PowerShell 5.1 上容易踩引号与编码坑；"+
				"需要改动重跑时用 path 指向上次返回的脚本路径（配合 edit 改脚本再跑更顺手）。"+
				"单一工具链调用（go build / git status 等）直接 run_command 即可。"+
				"只用标准库与运行时已内置的包（office/pdf/ocr 技能的库也可用）；"+
				"首次使用自动联网装配便携运行时（几分钟），之后离线可用；不要去找系统的 python/py。"+
				"沙箱与升级机制同 run_command：被拒后可带 sandbox_permissions 与 justification 重试一次。"+
				"——工具桥（编排原语）：脚本里 import jx，jx.call(\"工具名\", {...}) 能调用**本会话工具目录里的任意工具**——"+
				"与你在对话里能用的工具、权限、能力完全一致（文件 read/write/edit/grep/glob/list_dir；"+
				"浏览器 browser_open/content/click/type/scroll/evaluate/screenshot/viewport/close；"+
				"桌面连接器 mcp_read_connector/mcp_call_tool；run_command、todo_*、dispatch_sub、deliver_result、progress_write、read_skill 等）。"+
				"权限档、能力开关、沙箱与审批走同一条管线：不额外放宽也不收紧，需要用户审批的动作照常弹审批卡（不绕过）。"+
				"脚本里还能再 jx.call(\"run_python\", {...}) 套一段 Python——嵌套最多 1 层（防止无限套娃）。"+
				"jx.tools() 列出本会话桥可调工具名；jx.dispatch(task)+jx.wait(session_id) 派后台子对话并等回报。"+
				"统一返回 {\"ok\": true, \"result\": \"<工具输出文本>\"} 或 {\"ok\": false, \"error\": \"<原因>\"}。"+
				"用法模板（照抄改参数）：import jx；r=jx.call(\"browser_open\", {\"url\": \"https://example.com\"})；"+
				"print(jx.call(\"browser_content\", {})[\"result\"])。batch 场景：在 Python 循环里连续 jx.call(\"browser_evaluate\", {\"js\": ...}) 或坐标点击，把 N 步合成 1 步、中间结果不进上下文。"+
				"canvas 渲染的在线智能表格（腾讯文档/金山文档）：browser_screenshot 看图 → jx.call(\"browser_click\", {\"x\": x, \"y\": y, \"clicks\": 2}) 坐标双击单元格 → jx.call(\"browser_type\", {\"text\": \"内容\"})（省略 selector 即输入到当前聚焦的编辑框）。"+
				"——后台执行：run_in_background=true 时立即返回作业 id、脚本不限时继续跑，"+
				"跑完系统自动给你【后台脚本回报】并唤醒你继续（长任务/并行推进用它，timeout_sec 后台忽略）。",
			objSchema(map[string]any{
				"code":                strProp("Python 脚本全文（与 path 二选一）"),
				"name":                strProp("脚本文件名，可选：字母数字与 -_（如 http_test）；缺省按时间戳命名"),
				"path":                strProp("重跑本会话已落盘的脚本（.jxai/tmp/<会话id>/ 下的相对或绝对路径；与 code 二选一）"),
				"timeout_sec":         intProp("超时秒数，默认 60，上限 600；后台作业忽略"),
				"run_in_background":   boolProp("true 时后台执行并立即返回作业 id（仅本地）：不限时、可继续做别的事，结束后自动收到【后台脚本回报】并被唤醒继续；可 job_output 中途查看、job_kill 终止；脚本里要给用户打开可见软件/网页的（os.startfile、subprocess 起浏览器等）不走本参数——用 windows-mcp 的启动应用 / browser_*，命令通道起的 GUI 程序会随命令收口被清掉"),
				"sandbox_permissions": strProp("仅用于被沙箱拒绝后的同轮重试：请求的更宽档位（workspace-write 或 danger-full-access），必须搭配 justification"),
				"justification":       strProp("与 sandbox_permissions 搭配：一句话向用户解释为什么需要更宽权限"),
			})),
		Run: runPython,
	}
}

func runPython(t *toolContext, args json.RawMessage) (string, error) {
	var p struct {
		Code               string   `json:"code"`
		Name               string   `json:"name"`
		Path               string   `json:"path"`
		TimeoutSec         int      `json:"timeout_sec"`
		RunInBackground    bool     `json:"run_in_background"`
		SandboxPermissions string   `json:"sandbox_permissions"`
		Justification      string   `json:"justification"`
		Com                flexBool `json:"com"` // 隐藏参数：不进 schema，COM 专用（见 runPython 内通道注释；flexBool 容 XML 参数形态的字符串化 "true"）
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return "", err
	}
	if t.isRemote() {
		return "", fmt.Errorf("远程工作区会话暂不支持 run_python（脚本落盘在本机）：请改用 run_command 在远端执行")
	}
	if t.pyDepth > pyMaxDepth {
		return "", fmt.Errorf("run_python 嵌套层数已达上限（最深 %d 层）：脚本里已经套过一层 run_python，不能再往里套。把逻辑并进当前脚本，或用 dispatch_sub/jx.dispatch 派子对话去做", pyMaxDepth)
	}

	// 定位脚本：path 重跑本会话已有脚本；code 落盘新脚本。二者至少给一个。
	dir := pySessionDir(t)
	var scriptPath string
	if sp := strings.TrimSpace(p.Path); sp != "" {
		abs, err := t.resolve(sp)
		if err != nil {
			return "", err
		}
		// 只放行本会话脚本目录之内（防把工作区里任意 py 拿进来跑，语义混淆）
		if rel, rerr := filepath.Rel(dir, abs); rerr != nil || rel == ".." ||
			strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return "", fmt.Errorf("path 必须位于本会话脚本目录内：%s（上次执行的返回里带有完整路径）", dir)
		}
		if _, serr := os.Stat(abs); serr != nil {
			return "", fmt.Errorf("脚本不存在: %s", abs)
		}
		scriptPath = abs
	} else if strings.TrimSpace(p.Code) != "" {
		if len(p.Code) > 512*1024 {
			return "", fmt.Errorf("脚本过大（%d 字节，上限 512KB）：请拆分或落盘后用 path 执行", len(p.Code))
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", fmt.Errorf("创建脚本目录失败: %w", err)
		}
		name := strings.TrimSpace(p.Name)
		if !pyNameOK.MatchString(name) {
			name = "py-" + time.Now().Format("150405.000")
		}
		scriptPath = filepath.Join(dir, name+".py")
		if err := os.WriteFile(scriptPath, []byte(p.Code), 0o644); err != nil {
			return "", fmt.Errorf("脚本落盘失败: %w", err)
		}
	} else {
		return "", fmt.Errorf("code 与 path 至少提供一个")
	}

	// 内置便携运行时（ensureSkillRuntime 的缓存条件已按 modules 核对，
	// 这里取基础运行时不会短路 office 等技能后续的依赖补装）
	//
	// 隐藏参数 com=true：Office/WPS COM 自动化专用（老 .doc/.xls/.ppt、WPS 格式
	// ——受限令牌沙箱内 COM 客户端挂起或报 429，跑不了）。通道设计（产品决策）：
	//   - 刻意不进 schema：工具定义对模型隐身，引擎入口无 schema 校验、参数
	//     原样透传（json.Unmarshal 忽略未知字段），唯一告知点是 office 技能
	//     com 分册（office_skill kind=com）——不相干会话不知道这条路的存在；
	//   - 不做内容预检：假设模型听话，靠会话记录（脚本全文落库）审计兜底；
	//   - 只读档仍拒绝（COM 自动化必然伴随打开/保存文件），报错指路切档；
	//   - 生效时直接签发 full 策略凭证：runChild 对 permFull 走宿主直跑
	//     （runUnconfinedLocal），其余命令通道不受影响、照旧进沙箱。
	// 检查放在装配运行时之前：越权先拒，不为只读会话白付装配等待。
	if p.Com {
		if err := requireNotReadOnly(t, "run_python 的 COM 自动化通道（com）"); err != nil {
			return "", err
		}
	}
	// 沙箱内必败路径预检（COM/浏览器/GUI 启动，见 pySandboxPrecheck）：放在
	// 装配运行时之前——秒回，不为必败的运行白付联网装配等待。
	if perr := pySandboxPrecheck(t, p.Code, scriptPath, bool(p.Com)); perr != nil {
		return "", perr
	}
	py, err := t.app.ensureSkillRuntime(nil, nil)
	if err != nil {
		return "", fmt.Errorf("内置 Python 运行时不可用（%v）。装配需联网（首次约几分钟）：稍后重试，或先调用 pdf / ocr / office_skill 之一触发装配；不要改用系统的 python/py", err)
	}

	// 与 run_command 同一把权限锁（exec：先按会话档执行，拒绝驱动升级）。
	// 命令按平台构造：Windows 走 powershell -Command，`"exe" "script"` 在其
	// 语法里是两个相邻字符串（非法），必须用调用操作符 & 引导；sh 形态无此问题。
	// Python 3.14 起不再把脚本目录自动加入 sys.path，且便携运行时是 ._pth 隔离
	// 形态（PYTHONPATH 会被忽略）——实际注入走 sitecustomize（bridge.go 已写进
	// site-packages），这里设置的 JXPY_SESSION_DIR（会话脚本目录）与
	// JXPY_BRIDGE_DIR（本次运行专属桥目录，import jx 用）是它读的环境变量。在
	// 命令内设置（$env: 前缀 / 前置 VAR=），不依赖沙箱环境白名单传递。
	// sitecustomize 写不进运行时（只读位置）时 bridgePrepare 返回非空 boot：
	// 命令改为先跑兜底入口（它注 sys.path 后以 __main__ 跑目标脚本）。
	// 授权分叉：com=true 走隐藏的宿主直跑通道（full 凭证，见上方通道注释），
	// 其余命令照旧 authorize 进沙箱。
	quote := func(s string) string { return `"` + s + `"` }
	pyCmd := func(bridgeDir, boot string) string {
		cmd := quote(py.Exe)
		if boot != "" {
			cmd += " " + quote(boot)
		}
		cmd += " " + quote(scriptPath)
		if isWindowsRuntime {
			pre := "$env:JXPY_SESSION_DIR=" + quote(dir) + "; "
			if bridgeDir != "" {
				pre = "$env:JXPY_BRIDGE_DIR=" + quote(bridgeDir) + "; " + pre
			}
			return pre + "& " + cmd
		}
		pre := "JXPY_SESSION_DIR=" + quote(dir) + " "
		if bridgeDir != "" {
			pre = "JXPY_BRIDGE_DIR=" + quote(bridgeDir) + " " + pre
		}
		return pre + cmd
	}
	display := pyCmd("", "")
	label := "run_python"
	var grant *Grant
	if p.Com {
		label = "run_python(com)"
		grant = t.app.issueGrant(t.sess.ID, "run_python", "exec",
			"COM 自动化（宿主直跑）："+truncateRunes(scriptPath, 160), permFull)
	} else {
		grant, err = t.authorize(permAction{
			Op: "exec", Tool: "run_python", Command: display, Cwd: t.workspace(),
			EscalateTo: p.SandboxPermissions, Justification: p.Justification,
		})
		if err != nil {
			return "", err
		}
	}
	if err := t.app.consumeGrant(grant); err != nil {
		return "", err
	}

	// 工具桥装配（前台与后台共用）：在本次运行专属桥目录生成 jx.py（含一次性
	// token）+ 确保运行时 sitecustomize 就位（写不进只读运行时则返回兜底入口），
	// 脚本内 import jx 即可调本会话工具目录里的任意工具。装配放在权限确认之后
	// ——被拒不白装配。
	bridgeKey, bridgeDir, bridgeBoot, bridgeDone, berr := t.app.bridgePrepare(t, py.Exe)
	if berr != nil {
		return "", fmt.Errorf("工具桥装配失败（脚本仍可跑，只是没有 jx 模块）：%w", berr)
	}
	runCmd := pyCmd(bridgeDir, bridgeBoot)

	// 后台作业：立即返回，不限时；跑完由 onDone 投【后台脚本回报】并唤醒本会话。
	if p.RunInBackground {
		j, jerr := t.app.startJob(t, runCmd, "", t.workspace(), grant.Policy,
			"python:"+scriptPath, func(j *jobRun) { t.app.reportPythonJob(t, j, scriptPath, bridgeKey, bridgeDone) })
		if jerr != nil {
			bridgeDone()
			return "", sandboxErrHint(jerr)
		}
		return fmt.Sprintf("后台脚本已启动：%s（沙箱 %s，不限时）。脚本：%s\n"+
			"- 跑完系统自动给你【后台脚本回报】并唤醒你继续（脚本内 jx.dispatch 派的子任务回报会一并带上来）\n"+
			"- job_output 可中途查看输出；job_kill 终止\n现在可以继续做别的事。", j.ID, grant.Policy, scriptPath), nil
	}

	timeout := time.Duration(60) * time.Second
	if p.TimeoutSec > 0 {
		timeout = time.Duration(min(p.TimeoutSec, 600)) * time.Second
	}
	out, err := t.app.runChild(t.ctx, sandboxRun{
		Dir: t.workspace(), Command: runCmd,
		Timeout: timeout, Policy: grant.Policy, Workspace: t.workspace(),
		Remote: t.sess, Label: label, Model: true,
	})
	bridgeDone() // 前台脚本结束：注销桥 token；未取走的子任务回报转交常规投递
	if err != nil {
		return "", sandboxErrHint(err)
	}
	// 超时指路：预检拦掉了 COM，剩下的超时多是慢任务/死循环/等待输入——
	// 给模型出路而不是让它对着「已终止」猜通道坏了。指路文案按平台分派
	//（Windows 保留 COM 出路；mac 提示 TCC 授权弹窗这个本地特有的卡点；
	// 其余平台只留通用慢任务出路）。
	if strings.Contains(out, "[命令超时或被取消") {
		tail := ""
		switch {
		case isWindowsRuntime:
			tail = "——COM 自动化必须走 office_skill(kind=com) 的 com 通道，沙箱内会挂起"
		case isDarwinRuntime:
			tail = "——读 ~/Desktop、~/Documents 等受系统隐私保护的目录可能被授权弹窗卡住，提示用户去授权或改用工作区路径"
		}
		out += "\n[提示：脚本超时被终止。慢任务把 timeout_sec 调大（上限 600）或 run_in_background=true 后台跑；怀疑卡死（等待输入/外部程序）先检查脚本" + tail + "]"
	}
	return "脚本：" + scriptPath + "\n" + out, nil
}

// reportPythonJob 是后台脚本作业的收尾回调（jobs.go startJob 的 onDone）：
// 先释放工具桥（脚本没 wait 的子任务回报转交常规投递，不丢），再给本会话投
// 【后台脚本回报】。用户/系统终止的作业改走 NoKick 投递（对齐派发回报的叫停
// 纪律：用户刚停的东西不被自动叫醒）。回执以合成工具回执对（run_python 的
// 后续结果）形态落库，前端按工具行折叠。
func (a *App) reportPythonJob(t *toolContext, j *jobRun, scriptPath, bridgeKey string, bridgeDone func()) {
	bridgeDone()
	out := j.buf.String()
	if len(out) > jobBufMax {
		out = clipUTF8Tail(out, jobBufMax) // 解码后切字符串也要对齐字符边界（H1）
	}
	// 沙箱拒绝 marker 对齐 job_output 的口径补上（后台作业仅本地，remote 恒
	// false）：自动回报是模型看后台脚本失败的第一入口，漏了 marker 它就只能
	// 对着 traceback 猜「通道坏了」，错过同轮升级出路。
	if j.Policy != "" && j.Policy != permFull {
		out += runDeniedMarker(j.Policy, out, false)
	}
	text := fmt.Sprintf("【后台脚本回报】作业 %s 已结束（%s，运行 %s）。\n脚本：%s\n\n输出：\n%s\n"+
		"（run_python 后台启动；job_output 可再查。脚本若派了 jx.dispatch 子任务，它们的回报在上面输出里或已单独转交。）",
		j.ID, j.Status(), time.Since(j.startedAt).Round(time.Second), scriptPath, out)
	args, _ := json.Marshal(map[string]any{"path": scriptPath, "run_in_background": true})
	pm := toolReportPair("run_python", string(args), text)
	m := t.sess
	if strings.Contains(j.Status(), "被终止") {
		a.deliverToolReportNoKick(m, pm)
		return
	}
	a.startToolReportRound(m, pm)
}

// reportCommandJob 是后台命令作业的收尾回调（jobs.go startJob 的 onDone）：
// 与 reportPythonJob 同一套口径——给本会话投【后台命令回报】并唤醒它继续；
// 用户/系统终止的作业走 NoKick（用户刚停的东西不被自动叫醒）。两者的差别
// 只在标题文案（命令 / 脚本），机制一致，别再让后台命令"跑完没人知道"。
// 回执同样以合成工具回执对（run_command 的后续结果）形态落库。
func (a *App) reportCommandJob(t *toolContext, j *jobRun, command, cwd string) {
	out := j.buf.String()
	if len(out) > jobBufMax {
		out = clipUTF8Head(out, jobBufMax) // 命令输出取末尾：报错与结论都在尾部（并保证不切在字符中间）
	}
	// 沙箱拒绝 marker 对齐 job_output（见 reportPythonJob 同款注释）
	if j.Policy != "" && j.Policy != permFull {
		out += runDeniedMarker(j.Policy, out, false)
	}
	text := fmt.Sprintf("【后台命令回报】作业 %s 已结束（%s，运行 %s）。\n命令：%s\n工作目录：%s\n\n输出%s：\n%s\n"+
		"（run_command 后台启动；job_output 可再查，job_list 看全部作业。）",
		j.ID, j.Status(), time.Since(j.startedAt).Round(time.Second),
		truncateRunes(command, 200), cwd, tailNote(len(j.buf.String()), jobBufMax), out)
	args, _ := json.Marshal(map[string]any{"command": truncateRunes(command, 200), "cwd": cwd, "run_in_background": true})
	pm := toolReportPair("run_command", string(args), text)
	if strings.Contains(j.Status(), "被终止") {
		a.deliverToolReportNoKick(t.sess, pm)
		return
	}
	a.startToolReportRound(t.sess, pm)
}

// tailNote 说明输出是否被截断（只保留末尾）。
func tailNote(total, max int) string {
	if total <= max {
		return ""
	}
	return fmt.Sprintf("（共 %d 字，只保留末尾 %d 字）", total, max)
}

// startupPySessionCleanup 启动期异步清理各工作区 .jxai/tmp 下超龄的会话
// 脚本目录（收集口径对齐 startupIntegrityLabelRestore：配置工作区 + 全部
// 会话各自的工作区）。失败静默——只是兜底回收，不影响启动。
func (a *App) startupPySessionCleanup(primary string) {
	roots := map[string]bool{}
	if p := strings.TrimSpace(primary); p != "" {
		roots[p] = true
	}
	if a.Store != nil {
		if ss, err := a.Store.List(); err == nil {
			for _, s := range ss {
				if p := strings.TrimSpace(s.Workspace); p != "" {
					roots[p] = true
				}
			}
		}
	}
	for ws := range roots {
		cleanupPySessionDirs(ws)
	}
}

// cleanupPySessionDirs 启动时清理 .jxai/tmp 下形如会话 ID、超龄的孤儿脚本
// 目录（对齐快照按天过期的习惯）：会话删除时 handleDeleteSession 已即时
// 清过一轮，这里兜底「会话库已没了但目录残留」的历史遗留与异常退出。
// 只动会话 ID 形状的目录——tmp 下其他任务的暂存物保持既有「跨会话残留」
// 约定，不在清理范围。
func cleanupPySessionDirs(ws string) {
	tmp := filepath.Join(ws, ".jxai", "tmp")
	entries, err := os.ReadDir(tmp)
	if err != nil {
		return // 没建过 .jxai/tmp 是常态
	}
	sessionIDShape := regexp.MustCompile(`^[0-9a-f]{12,24}$`)
	const keep = 7 * 24 * time.Hour
	for _, e := range entries {
		if !e.IsDir() || !sessionIDShape.MatchString(e.Name()) {
			continue
		}
		info, serr := e.Info()
		if serr != nil {
			continue
		}
		if time.Since(info.ModTime()) > keep {
			_ = os.RemoveAll(filepath.Join(tmp, e.Name()))
		}
	}
}
