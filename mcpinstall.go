package main

// MCP 连接器市场包的本地落位安装器（market.go case "mcp" 的配套）。
//
// 市场里的 MCP 包分两种：
//   · 纯配置包——只有 mcp.json：注册即完成。command/args 是绝对路径或 http
//     地址，服务本机已有（典型：设置 · MCP 里装好、测通后「先装后传」发上去的）。
//   · 带文件包——mcp.json + install-manifest.json + payload + requirements.txt：
//     mcp.json 里的 command/args 是相对 <dataDir>/mcp-servers/ 的路径（如
//     solidworks\.venv\Scripts\python.exe），所指的文件得由本安装器落位：
//       1. 把 manifest.payload 列出的文件/目录从包里复制到 mcp-servers/<id>/
//       2. 在那里建独立 venv，按 requirements.txt 装依赖（清华镜像 → 官方源）
//       3. 冒烟：venv 解释器能 import manifest.verify_import 列出的模块
//     然后才注册——注册进去的配置所指的文件此刻已经存在。
//
// 这套「落文件 + venv + pip」原本是设置页内置「设计软件桥目录」的一键安装器：
// 硬编码 5 个桥、源码从 GitHub codeload 拉（国内经常下载不过来）。2026-12-20
// 用户拍板删掉内置目录、桥一律走市场——安装动作随之挪进市场安装链路，源码随
// 市场包从公司服务器下载，只剩依赖仍走 PyPI。包形态与 install.py（包内附的
// 手动兜底脚本）同一口径，两边装出来的目录结构一致。

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// mcpInstallManifest 是带文件包根目录的 install-manifest.json。
type mcpInstallManifest struct {
	ID           string   `json:"id"` // 连接器目录名（= mcp.json 相对路径的第一段）
	Name         string   `json:"name"`
	Version      string   `json:"version"`
	Payload      []string `json:"payload"`       // 要落位的文件/目录（相对包根）
	VerifyImport []string `json:"verify_import"` // 冒烟要 import 的模块
	Next         []string `json:"next"`          // 装完给用户的后续步骤（如 Blender 端装插件）
}

// mcpPipMirror 国内 pip 镜像：先走清华，失败再试官方源。
const mcpPipMirror = "https://pypi.tuna.tsinghua.edu.cn/simple"

// mcpPyModuleRe 冒烟 import 的模块名只许是标识符（防把包里的字符串当代码跑）。
var mcpPyModuleRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.]*$`)

// InstallFromPackage 把一个带文件的 MCP 市场包落位到 mcp-servers/<id>/：复制
// payload → venv + pip → import 冒烟；返回给用户的后续步骤提示。包根没有
// install-manifest.json = 纯配置包，什么都不做（返回空提示）。串行化（同一
// 时间只落位一个包：venv/pip 互相踩没意义）。
func (r *MCPServersRegistry) InstallFromPackage(root string) ([]string, error) {
	data, err := os.ReadFile(filepath.Join(root, "install-manifest.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil // 纯配置包：注册即可
		}
		return nil, err
	}
	var man mcpInstallManifest
	if err := json.Unmarshal(data, &man); err != nil {
		return nil, fmt.Errorf("install-manifest.json 解析失败: %w", err)
	}
	if !mcpServerNameRe.MatchString(man.ID) {
		return nil, fmt.Errorf("install-manifest.json 的 id %q 不合法（字母开头、仅字母数字连字符）", man.ID)
	}
	r.installMu.Lock()
	defer r.installMu.Unlock()
	dest := filepath.Join(r.root, man.ID)
	if err := os.MkdirAll(dest, 0755); err != nil {
		return nil, err
	}
	// 1. 落位 payload（目录整棵替换——更新时旧版多余文件不残留）
	for _, item := range man.Payload {
		if err := mcpPlacePayload(root, dest, item); err != nil {
			return nil, fmt.Errorf("落位 %s 失败: %w", item, err)
		}
	}
	// requirements.txt 即便不在 payload 里也带上：重装/核对依赖时看得到
	if src := filepath.Join(root, "requirements.txt"); fileExists(src) {
		if err := copyFileAtomic(filepath.Join(dest, "requirements.txt"), src); err != nil {
			return nil, err
		}
	}
	// 2. venv + 依赖（没有 requirements.txt 的包只有文件，不建 venv）
	req := filepath.Join(dest, "requirements.txt")
	if !fileExists(req) {
		return man.Next, nil
	}
	py, err := mcpPipInVenv(dest, "install", "-r", req, "-i", mcpPipMirror)
	if err != nil {
		if _, err2 := mcpPipInVenv(dest, "install", "-r", req); err2 != nil {
			return nil, fmt.Errorf("pip 装依赖失败（清华镜像与官方源都没装上）。镜像: %v；官方源: %v", err, err2)
		}
	}
	// 3. 冒烟：装完的依赖真能 import（装不上就别注册一个连不上的连接器）
	for _, mod := range man.VerifyImport {
		if !mcpPyModuleRe.MatchString(mod) {
			return nil, fmt.Errorf("install-manifest.json 的 verify_import %q 不是合法模块名", mod)
		}
		if err := mcpRunCmd(time.Minute, dest, py, "-c", "import "+mod); err != nil {
			return nil, fmt.Errorf("依赖冒烟失败（import %s）: %w", mod, err)
		}
	}
	return man.Next, nil
}

// mcpPlacePayload 把包根下的一个 payload 条目复制到 dest：目录整棵替换、文件
// 原子覆盖。拒绝越出包根的路径与 "."（包根本身就是 dest，整棵替换会把刚建
// 好的 .venv 删掉）。
func mcpPlacePayload(root, dest, item string) error {
	item = strings.Trim(strings.TrimSpace(item), "/\\")
	item = filepath.Clean(filepath.FromSlash(item))
	if item == "" || item == "." {
		return fmt.Errorf("payload 条目 %q 为空或指向包根", item)
	}
	if filepath.IsAbs(item) || filepath.VolumeName(item) != "" ||
		item == ".." || strings.HasPrefix(item, ".."+string(filepath.Separator)) {
		return fmt.Errorf("payload 条目 %q 越出包根", item)
	}
	src, dst := filepath.Join(root, item), filepath.Join(dest, item)
	st, err := os.Stat(src)
	if err != nil {
		return fmt.Errorf("包里没有 %s: %w", item, err)
	}
	if st.IsDir() {
		if err := os.RemoveAll(dst); err != nil {
			return err
		}
		return copyDirKeepMode(src, dst)
	}
	return copyFileAtomic(dst, src)
}

// ---------- 安装期子进程 ----------

// mcpVenvPython 返回 dir/.venv 里的解释器绝对路径。
func mcpVenvPython(dir string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(dir, ".venv", "Scripts", "python.exe")
	}
	return filepath.Join(dir, ".venv", "bin", "python")
}

// mcpPipInVenv 确保 dir 下有可用的 venv，然后用 venv 的 pip 执行给定子命令，
// 返回 venv 解释器路径。输出不进日志，失败时带尾部（见 mcpRunCmd）。
func mcpPipInVenv(dir string, pipArgs ...string) (string, error) {
	py := mcpVenvPython(dir)
	venv := filepath.Join(dir, ".venv")
	// 残缺的 .venv（曾被清理软件/杀软删剩几个文件、缺 pyvenv.cfg）pip 跑不起来，
	// 留着只会让每次安装都失败、怎么重装都好不了——整个删掉重建。只动 .venv，
	// 源码由 payload 落位自己管。
	if st, err := os.Stat(venv); err == nil && st.IsDir() {
		if _, err := os.Stat(filepath.Join(venv, "pyvenv.cfg")); err != nil {
			if err := os.RemoveAll(venv); err != nil {
				return "", fmt.Errorf("清理残缺的 .venv 失败: %w", err)
			}
		}
	}
	if _, err := os.Stat(py); err != nil {
		if err := mcpRunCmd(2*time.Minute, "", "python", "-m", "venv", filepath.Join(dir, ".venv")); err != nil {
			return "", fmt.Errorf("创建 venv 失败（需要本机 PATH 里有 python 3.10+）: %w", err)
		}
	}
	args := append([]string{"-m", "pip", "--disable-pip-version-check"}, pipArgs...)
	if err := mcpRunCmd(10*time.Minute, dir, py, args...); err != nil {
		return py, fmt.Errorf("pip %s 失败: %w", strings.Join(pipArgs, " "), err)
	}
	return py, nil
}

// mcpRunCmd 跑一条安装期命令（建 venv / pip / 冒烟），失败时带上输出尾部
// （截断）。走 runToolChild：压窗 + 超时 + 捕获 + 解码，桌面形态不弹黑窗。
func mcpRunCmd(timeout time.Duration, dir, name string, args ...string) error {
	out, err := runToolChild(context.Background(), name, args, dir, timeout)
	if err != nil {
		tail := out
		if len(tail) > 1500 {
			tail = tail[len(tail)-1500:]
		}
		return fmt.Errorf("%s %s: %w；输出尾部:\n%s", name, strings.Join(args, " "), err, tail)
	}
	return nil
}
