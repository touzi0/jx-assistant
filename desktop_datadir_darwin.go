//go:build darwin

package main

// mac 桌面安装形态的 DataDir 重锚（唯一口径，桌面日志预解析同走这里）：
//
// 背景：DataDir 出厂默认是相对路径 "data"，桌面形态下 main.go 会把 cwd 锚到
// exe 旁（Windows 便携式设计——安装目录可写，config/data 落在 exe 旁没问题）。
// mac 的 .app 装进 /Applications 后 Resources 只读：desktop.log、SQLite 会话库、
// 语音模型分片拼回、浏览器 profile、更新缓存、MCP venv 全部无处落。安装形态
// 的 mac 桌面版因此把相对 DataDir 重锚到 ~/Library/Application Support——与
// launch 启动器预置 config.json 的 dataDir（$SUP/data 绝对路径）同一落位。
//
// 规则（三条，别处不得另立）：
//   1. 配置里 dataDir 是绝对路径（launch 预置 / 用户手配）→ 原样尊重，不动；
//   2. 相对路径（含默认值 "data"）→ 解析到 ~/Library/Application Support/
//      坚祥数字助理/<相对值>；
//   3. 用户目录探测失败（HOME 异常）→ 维持相对语义跟 cwd，不硬造路径。
//
// 开发形态（仓库目录有 go.mod）不重锚——cwd 锚定本来就不发生，相对路径落
// 仓库 data/ 的调试行为保持原样。重锚是启动时的一次性解析，不回写配置文件
// （Save 凭 Config.dataDirRaw 还原，见 config.go）。

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
)

// darwinAppDataRoot mac 桌面安装形态的数据根：~/Library/Application Support/
// 坚祥数字助理。os.UserConfigDir 在 darwin 恒返回 ~/Library/Application Support
// （标准库语义，不硬编码用户名）；异常时用 os.UserHomeDir 手拼同一布局；都
// 失败返回空串，调用方退回相对路径语义（跟 cwd）。
func darwinAppDataRoot() string {
	if base, err := os.UserConfigDir(); err == nil && base != "" {
		return filepath.Join(base, "坚祥数字助理")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, "Library", "Application Support", "坚祥数字助理")
	}
	return ""
}

// darwinAnchorDataDir LoadConfig 之后调用（main.go 的 anchored 块）：把相对
// DataDir 重锚到 Application Support。只在「mac && 桌面安装形态」（无 go.mod
// 的桌面形态，desktopInstalled）生效；绝对路径尊重不动。
func darwinAnchorDataDir(cfg *Config) {
	if cfg == nil || !desktopInstalled {
		return
	}
	if filepath.IsAbs(cfg.DataDir) {
		return
	}
	root := darwinAppDataRoot()
	if root == "" {
		return
	}
	raw := cfg.DataDir
	if raw == "" {
		raw = "data" // LoadConfig 已补默认，防御性兜住
	}
	cfg.dataDirRaw = raw
	cfg.DataDir = filepath.Join(root, raw)
}

// darwinEarlyDataDir guiLogRedirect 用（它在 LoadConfig 之前执行，拿不到
// cfg）：按与 darwinAnchorDataDir 完全相同的规则预读 -config 指向文件里的
// dataDir 字段做一次解析，保证桌面日志与引擎最终认定的 DataDir 同目录。
// 配置文件读不到（尚未生成）按默认 "data" 走重锚；用户目录探测失败退回
// 相对 "data"（跟 cwd，旧行为兜底）。只在桌面安装形态被调用。
func darwinEarlyDataDir() string {
	dd := ""
	if f := flag.Lookup("config"); f != nil {
		if p := f.Value.String(); p != "" {
			if b, err := os.ReadFile(p); err == nil {
				var probe struct {
					DataDir string `json:"dataDir"`
				}
				if json.Unmarshal(b, &probe) == nil {
					dd = strings.TrimSpace(probe.DataDir)
				}
			}
		}
	}
	if dd == "" {
		dd = "data"
	}
	if filepath.IsAbs(dd) {
		return dd
	}
	root := darwinAppDataRoot()
	if root == "" {
		return dd
	}
	return filepath.Join(root, dd)
}
