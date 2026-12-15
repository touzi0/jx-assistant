//go:build darwin

package main

// macOS 技能 Python 运行时：解释器候选 + 依赖补装。
//
// 与 Windows 便携运行时（自包含、绝不碰系统 python）同一目标、不同路径：
//   · 首选「内置 mac 运行时」（技能/_runtime/macos，随仓库/安装包分发，
//     离线可用——对齐 Windows 侧「克隆即用」的意图）；
//   · 缺失时退到系统 python3（/usr/bin/python3 或 PATH 里的）——macOS 没有
//     Windows「新装机只有商店占位符」的坑，CLT 装好即有真解释器；
//   · 依赖缺什么经 pip（清华镜像）补装到运行时目录（内置）或 --user（系统）。
//
// 探测与装配都走 runToolChildEnv（不受限直跑，python_env.go 同款）：
// 装配是引擎自身的可信操作（模型无法触达），且 pip 要写运行时目录/
// 用户 site——那在沙箱的写白名单之外。模型触发的脚本执行仍走沙箱，
// 沙箱内 import 对 __pycache__ 写失败是静默跳过（CPython 语义），不受影响。

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// darwinPythonExe 技能解释器候选（按优先级），找不到返回空。
// 可写主目录的 _runtime（运行时热更/装配落点）→ 只读源基线（随包分发，
// mac 安装形态在 .app 里，只读共享）→ 系统 python3。
//
// 系统 python3 是**最后的桥**而不是替代品：最小包自举（运行时块还没下完）
// 或运行时热更失败时它让技能先能用（行为不回归），但必须打日志说清「功能
// 可能不完整」——绝不静默当成本内置运行时（2026-12-13 用户口径：同包在
// 有/无 python3 的两种机器上表现必须一致，缺运行时就该补运行时）。
func (a *App) darwinPythonExe() string {
	for _, p := range a.runtimeExeCandidates() {
		if fileExists(p) {
			return p
		}
	}
	if p := darwinSystemPython(); p != "" {
		logSystemPythonFallback(p)
		return p
	}
	return ""
}

// darwinSystemPython 系统解释器探测。JX_NO_SYSTEM_PY=1 是测试钩子：模拟
// 「没装 Xcode CLT 的干净 mac」（/usr/bin/python3 不存在）——本机开发 mac
// 装了 CLT 无法真实移除，验收「无 python3 环境」全靠它。
func darwinSystemPython() string {
	if os.Getenv("JX_NO_SYSTEM_PY") == "1" {
		return ""
	}
	if fileExists("/usr/bin/python3") {
		return "/usr/bin/python3"
	}
	if p, err := exec.LookPath("python3"); err == nil {
		return p
	}
	return ""
}

// logSystemPythonFallback 回退系统 python3 的说明日志：进程内只打一次
// （候选链每次技能装配都会走，重复打就成了刷屏噪声）。
var systemPyFallbackOnce sync.Once

func logSystemPythonFallback(p string) {
	systemPyFallbackOnce.Do(func() {
		log.Printf("[技能] 内置运行时（技能/_runtime/macos）未就绪，暂用系统 python3（%s）——"+
			"功能可能不完整；内置运行时会经更新通道自动补齐、装好后自动切换（无需操作）", p)
	})
}

// logOnceDarwinPyExe 装配成功时把「本次进程实际用的解释器」打一行（进程内
// 一次）：验收口径「日志能看出来用的是哪个」——内置运行时还是系统 python3
// 一眼可辨。
var darwinPyExeOnce sync.Once

func logOnceDarwinPyExe(exe string) {
	darwinPyExeOnce.Do(func() {
		log.Printf("[技能] macOS 解释器就位：%s", exe)
	})
}

// ensureDarwinSkillRuntime 保证 macOS 技能解释器 + 依赖可用（幂等，结果进程级缓存）。
// 解释器位于只读源（包内基线）时 pip 依赖补装走 --user（用户 site 在解释器
// sys.path 里；基线本体一个字节不动）——写基线 site-packages 必然失败于
// 只读文件系统，绝不尝试。
//
// 解释器一个都没有（最小包在没装 Xcode CLT 的干净 mac 上的常态）：不再让
// 用户去装 Xcode——点一次自举（找更新源拉 runtime 块，nudge 节流防抖），
// 给「正在自动安装」的口径。分块下载正跑着时这句话就是事实；没跑起来时
// nudge 把它拉起来。
func (a *App) ensureDarwinSkillRuntime(modules, wheels []string, emit func(string)) (*pythonRuntime, error) {
	exe := a.darwinPythonExe()
	if exe == "" {
		a.darwinBootstrapNudge()
		return nil, fmt.Errorf("技能运行时正在自动安装（从更新源下载，进度见界面顶部传输进度条，无需操作）；" +
			"完成后 PDF / OCR / Office 技能即可用。若长时间未完成，检查网络后重启软件重试")
	}
	py := &pythonRuntime{Exe: exe, Version: "macOS 运行时"}
	logOnceDarwinPyExe(exe)
	missing := []string{}
	for _, m := range modules {
		if !py.hasModule(m) {
			missing = append(missing, m)
		}
	}
	if len(missing) == 0 {
		return py, nil
	}
	emit(fmt.Sprintf("正在为 macOS 运行时补装技能依赖（%s，走清华镜像）…", strings.Join(wheels, " ")))
	ctx, cancel := context.WithTimeout(context.Background(), provisionTimeout)
	defer cancel()
	args := []string{"-m", "pip", "install", "--quiet", "--no-warn-script-location", "-i", pipMirror}
	// 系统解释器（系统 site 受 SIP 保护）与只读基线：装到用户 site
	if exe == "/usr/bin/python3" || a.exeInReadonlyRuntime(exe) {
		args = append(args, "--user")
	}
	args = append(args, wheels...)
	out, err := runCommandCapture(ctx, exe, args, "")
	if err != nil {
		tail := out
		if len(tail) > 800 {
			tail = tail[len(tail)-800:]
		}
		return nil, fmt.Errorf("pip 补装失败（%v）: %s", err, tail)
	}
	py.clearModuleCache()
	if !pyModulesReady(py, modules) {
		return nil, fmt.Errorf("依赖补装后仍不可用（%s）", strings.Join(missing, ","))
	}
	return py, nil
}

// fixupDarwinGUIPath 补全 GUI 形态下的 PATH（main 早期调用一次）。
//
// 从访达/Dock 启动的 App 只继承系统最小 PATH（/usr/bin:/bin:…），用户 shell
// 里配的开发工具（go/git/brew python 等）全都看不到——命令执行会成片报
// 「command not found」。把 mac 常规工具目录补到最前（幂等；终端启动时它们
// 本来就在，重复无害）。
func fixupDarwinGUIPath() {
	home, _ := os.UserHomeDir()
	extra := []string{"/opt/homebrew/bin", "/opt/homebrew/sbin", "/usr/local/bin"}
	if home != "" {
		extra = append(extra,
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, "go", "bin"),
		)
	}
	cur := os.Getenv("PATH")
	parts := strings.Split(cur, ":")
	seen := map[string]bool{}
	for _, p := range parts {
		seen[p] = true
	}
	add := []string{}
	for _, e := range extra {
		if !seen[e] {
			add = append(add, e)
			seen[e] = true
		}
	}
	if len(add) > 0 {
		_ = os.Setenv("PATH", strings.Join(add, ":")+":"+cur)
	}
}
