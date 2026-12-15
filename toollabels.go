package main

import "net/http"

// 工具显示名（唯一出处）：界面上给人看的工具名字只写在这张表里，**内部标识
// 一个字不动**——工具调用名、API 字段、存储值、发给模型的 tools 定义与消息
// 历史里一律还是 read / run_command 这种原文（改了会破坏会话历史、模型协议与
// 调用匹配）。
//
// 两处消费者共用这一份，没有第二套抄写：
//  1. 前端：启动时经 GET /api/tool-labels 拉一次，web/app-core.js 的 toolLabel()
//     按内部名查表；查不到就显示原名（插件工具、MCP 动态工具 mcp__*、以后新加
//     还没起中文名的工具，都不会显示成空白，也不报错）。
//  2. 后端：用户可见的提醒文案（久等提醒浮窗等）经 toolLabelText() 把句子里的
//     工具名换成中文。**发给模型的文字绝不经过这里**——审批摘要进经理通知
//     （mgrnotify.go 的 mgrApprovalNotice）、工具报错进模型，都必须保留原名。
//
// 命名口径（老板 2026-12-14 定的风格）：简短、动词开头、口语；浏览器类一律带
// 「浏览器」前缀、手机类带「手机」前缀，一眼看出是哪类工具在干活。
var toolLabels = map[string]string{
	// 文件与目录
	"read":           "查看文件",
	"write":          "写入文件",
	"edit":           "修改文件",
	"list_dir":       "列目录",
	"glob":           "查找文件",
	"grep":           "搜索内容",
	"snapshot_file":  "给文件打快照",
	"read_image":     "读取图片",
	"deliver_result": "交付文件",

	// 执行与联网
	"run_command": "运行命令行",
	"run_python":  "运行脚本",
	"web_fetch":   "读取网页",
	"web_search":  "联网搜索",

	// 文档技能
	"pdf":          "读PDF文档",
	"ocr":          "识别图片文字",
	"office_skill": "查Office用法",

	// 技能
	"read_skill":     "读取技能说明",
	"register_skill": "登记新技能",

	// 历史会话
	"search_sessions":       "搜索历史会话",
	"read_session_messages": "查看会话原文",
	"read_session_summary":  "查看会话摘要",
	"list_sessions":         "列会话",

	// 编排与派发
	"dispatch_task":   "派发工作任务",
	"dispatch_sub":    "派发子对话",
	"send_to_session": "给会话发消息",
	"stop_session":    "停止会话",
	"list_experts":    "列子对话专家",
	"request_manager": "找经理协调",

	// 与用户交互 / 会话状态
	"ask_user_question":  "向用户提问",
	"request_permission": "申请权限",
	"enter_plan_mode":    "进入计划模式",
	"exit_plan_mode":     "提交计划",
	"update_goal":        "汇报目标结果",
	"progress_write":     "更新进度清单",

	// 后台作业
	"job_output": "查看后台输出",
	"job_list":   "列后台作业",
	"job_kill":   "终止后台作业",
	// 子进程登记标签（进度面板「运行中的程序」那几行显示的是登记标签，不是工具名；
	// jobs.go 给后台命令作业贴的就是这个前缀形式，一并收在这里，前端零散中文）
	"job:run_in_background": "后台命令作业",

	// Git / 接口 / 组件 / MCP
	"git_sync":           "同步Git仓库",
	"call_api":           "调接口",
	"component_call":     "用组件能力",
	"mcp_read_connector": "查看MCP连接器",
	"mcp_call_tool":      "调用MCP工具",
	"panel_screenshot":   "截取右栏画面",

	// 待办与定时任务
	"todo_task_list":      "列待办任务",
	"todo_task_get":       "查看待办详情",
	"todo_task_create":    "新建待办任务",
	"todo_task_update":    "修改待办任务",
	"todo_task_delete":    "删除待办任务",
	"todo_task_run":       "立即执行待办",
	"todo_workspace_list": "列可选工作目录",

	// 浏览器（一律带「浏览器」前缀）
	"browser_open":       "浏览器打开",
	"browser_close":      "浏览器关闭",
	"browser_content":    "浏览器查看",
	"browser_click":      "浏览器点击",
	"browser_type":       "浏览器输入",
	"browser_scroll":     "浏览器滚动",
	"browser_viewport":   "浏览器调视口",
	"browser_evaluate":   "浏览器执行脚本",
	"browser_screenshot": "浏览器截图",

	// 手机（一律带「手机」前缀）
	"device_tap":        "手机点击",
	"device_type":       "手机输入",
	"device_swipe":      "手机滑动",
	"device_key":        "手机按键",
	"device_ui":         "手机看界面",
	"device_screenshot": "手机截图",
	"device_app":        "手机打开应用",
	"adb_connect":       "连接安卓设备",
	"adb_shell":         "安卓执行命令",
	"adb_screencap":     "安卓截屏",
}

// toolLabel 取工具的中文显示名；没收录的原样返回（前端同款兜底：显示原名，
// 不报错、不留空白）。
func toolLabel(name string) string {
	if zh, ok := toolLabels[name]; ok && zh != "" {
		return zh
	}
	return name
}

// toolLabelText 把一段用户可见文案里的工具名换成中文显示名（长名优先，避免
// read 先吃掉 read_image 的前缀）。只用于给人看的句子（久等提醒浮窗等），
// 绝不用于发给模型的任何文字。
func toolLabelText(text string) string {
	if text == "" || len(toolLabels) == 0 {
		return text
	}
	names := make([]string, 0, len(toolLabels))
	for n := range toolLabels {
		names = append(names, n)
	}
	// 长名优先：read_image 先于 read 处理
	for i := 1; i < len(names); i++ {
		for j := i; j > 0 && len(names[j]) > len(names[j-1]); j-- {
			names[j], names[j-1] = names[j-1], names[j]
		}
	}
	out := text
	for _, n := range names {
		out = replaceToolWord(out, n, toolLabels[n])
	}
	return out
}

// replaceToolWord 按「整词」替换：前后不能紧挨着工具名允许的字符（字母/数字/
// 下划线），否则 read 会把 already 里的片段也换掉。手工扫描而不是正则，省得
// 每次调用都编译一遍。
func replaceToolWord(s, name, zh string) string {
	if name == "" || s == "" {
		return s
	}
	isWord := func(b byte) bool {
		return b == '_' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
	}
	var b []byte
	for i := 0; i < len(s); {
		if i+len(name) <= len(s) && s[i:i+len(name)] == name {
			prevOK := i == 0 || !isWord(s[i-1])
			end := i + len(name)
			nextOK := end >= len(s) || !isWord(s[end])
			if prevOK && nextOK {
				b = append(b, zh...)
				i = end
				continue
			}
		}
		b = append(b, s[i])
		i++
	}
	return string(b)
}

// handleToolLabels 下发「内部名 → 中文显示名」映射（前端启动时拉一次）。
// 不进 apiRoute：它是纯界面取词表，不给模型当接口调。
func (a *App) handleToolLabels(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"labels": toolLabels})
}
