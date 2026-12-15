package main

// 分块静默更新：runtime（共享便携 Python 运行时）与 skills（内置技能）两块。
//
// 为什么单独成文件：update_blocks.go 管 engine / components 两块的老逻辑，这里
// 只管「技能区」的两块，且**必须只动两个写死的路径**——
//
//	<技能库>\_runtime        ← runtime 块：整目录替换（旧运行时才会真的消失）
//	<技能库>\<内置技能名>     ← skills 块：白名单内的内置技能整目录替换
//
// 用户技能 <技能库>\user 永远不在这份代码的路径拼接范围内：不是"跳过名单"，
// 而是压根不遍历技能库目录（skills 块只按 zip 里的目录名逐个拼绝对路径，
// 名字必须命中 isBuiltinSkillName 白名单）。这条纪律由 update_runtime_test.go
// 锁死，改代码时别绕过白名单。

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	// runtimeMarkerName 运行时版本标记（放在 <技能库>\_runtime\.version）
	runtimeMarkerName = ".version"
	// skillsMarkerName 内置技能包版本标记（放在 <技能库>\.skills-version）
	skillsMarkerName = ".skills-version"
	// runtimeOldPrefix 换位后旧运行时的目录名前缀（下次启动清）
	runtimeOldPrefix = "_runtime.old-"
)

// normMarkVersion 归一化块版本号：去空格、去 "py" 前缀、小写。
func normMarkVersion(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	return strings.TrimPrefix(v, "py")
}

// readMark 读版本标记文件（读不到返回空串）。
func readMark(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// writeMark 原子写版本标记。
func writeMark(path, version string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	return writeFileAtomic(path, []byte(strings.TrimSpace(version)+"\n"))
}

// pythonTagRE 匹配 embeddable 发行版的特征文件：python314._pth / python314.dll /
// python314.zip（python39._pth 这种两位写法也吃）。
var pythonTagRE = regexp.MustCompile(`^python3(\d+)\.(?:_pth|dll|zip)$`)

// pythonLibDirRE 匹配 python-build-standalone 布局的标准库目录名
// （lib/python3.12）——mac 运行时的版本探测用。
var pythonLibDirRE = regexp.MustCompile(`^python3(\d+)$`)

// localRuntimeTag 由本地运行时目录反推 "3.14" / "3.12" 形式的大版本
// （不启进程、不读 .version，专门用来判断"本机到底装的是哪个 Python"）。
// Windows 布局 _runtime\python 下的特征文件；mac 布局 _runtime/macos/lib
// 下的标准库目录名。目录不存在/认不出返回空串。
func localRuntimeTag(runtimeDir string) string {
	if isDarwinRuntime {
		return macRuntimeTag(runtimeDir)
	}
	entries, err := os.ReadDir(filepath.Join(runtimeDir, "python"))
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if m := pythonTagRE.FindStringSubmatch(strings.ToLower(e.Name())); m != nil {
			return "3." + m[1]
		}
	}
	return ""
}

// macRuntimeTag mac 便携运行时（python-build-standalone 形态）：
// _runtime/macos/lib/python3.12 → "3.12"。
func macRuntimeTag(runtimeDir string) string {
	entries, err := os.ReadDir(filepath.Join(runtimeDir, "macos", "lib"))
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if m := pythonLibDirRE.FindStringSubmatch(e.Name()); m != nil {
			return "3." + m[1]
		}
	}
	return ""
}

// tagMatchesVersion 判断本地大版本（"3.14"）是否与目标版本（"3.14.8"）一致。
func tagMatchesVersion(localTag, wantVersion string) bool {
	localTag = strings.TrimSpace(localTag)
	if localTag == "" {
		return false
	}
	want := normMarkVersion(wantVersion)
	return want == localTag || strings.HasPrefix(want, localTag+".")
}

// runtimeRootDir 共享运行时的可写落点（<技能主目录>/_runtime）。运行时
// 热更（runtime 块）与联网装配都写这里；只读源的 _runtime 是随包分发的
// 基线，永不改动——解释器查找先这里后基线（runtimeExeCandidates）。
func (a *App) runtimeRootDir() (string, error) {
	dir, err := a.SkillsDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "_runtime"), nil
}

// applyRuntimeBlock 应用 runtime 块：版本相同直接跳过（避免每版重下几百兆）；
// 否则下载 → 校验 → 解压 → 备份换位 → 冒烟 → 记账。
//
// 忙则让路：运行时正被 python 子进程占用时 rename 会失败，本轮直接返回错误
// （调用方记日志、等下一轮轮询），绝不强杀用户正在跑的技能。
//
// 返回 error 供调用方喂传输进度条的段状态（nil=成功或按口径跳过；非 nil=
// 说人话的失败原因），日志与 setUpdateError 语义与历史一致，全部仍在本函数内。
func (a *App) applyRuntimeBlock(b *updateBlock, rel releaseInfo, sourceURL string) error {
	if b == nil || strings.TrimSpace(b.Version) == "" || strings.TrimSpace(b.File) == "" {
		return nil
	}
	rt, err := a.runtimeRootDir()
	if err != nil {
		log.Printf("[更新] runtime 块跳过（技能目录不可用）: %v", err)
		return nil
	}
	if reason := a.runtimeBlockSkipReason(b, rt); reason != "" {
		switch reason {
		case "same":
			log.Printf("[更新] 运行时已是最新 %s，跳过", b.Version)
		case "tag":
			// 老客户端没有标记文件：大版本对得上就认为不用换，补写标记免得每轮重判
			log.Printf("[更新] 运行时版本与本机一致（%s），补写标记 %s", localRuntimeTag(rt), b.Version)
			_ = writeMark(filepath.Join(rt, runtimeMarkerName), b.Version)
		case "baseline":
			// mac 安装形态：数据区还没有运行时、.app 内只读基线与块版本一致时
			// 无需下载——应用等于在数据区重铺几百 MB 一模一样的运行时，纯浪费
			// 磁盘。不补写 marker（记账只认真正应用过的热更），下轮重判零成本。
			log.Printf("[更新] 运行时已是最新 %s（.app 内只读基线，无需在数据区重铺一份），跳过", b.Version)
		}
		return nil
	}

	url := findReleaseAssetURL(rel.Assets, b.File, sourceURL)
	if url == "" {
		log.Printf("[更新] runtime 块在附件里找不到 %s，跳过", b.File)
		return fmt.Errorf("附件里找不到 %s", b.File)
	}
	log.Printf("[更新] 运行时开始静默更新 %s → %s（%s）", localTagOrUnknown(rt), b.Version, b.File)
	a.transferSegStart("runtime")
	zipPath, cleanup, err := a.downloadUpdateFile(url, b.SHA256)
	if err != nil {
		log.Printf("[更新] 运行时下载失败（本轮放弃，本地未改动）: %v", err)
		setUpdateError("运行时静默更新失败: " + err.Error())
		return err
	}
	defer cleanup()
	a.transferSegApplying("runtime")

	tmp, err := os.MkdirTemp("", "jxrt-")
	if err != nil {
		log.Printf("[更新] 运行时临时目录创建失败: %v", err)
		return err
	}
	defer os.RemoveAll(tmp)
	if err := unzip(zipPath, tmp); err != nil {
		log.Printf("[更新] 运行时包解压失败（本地未改动）: %v", err)
		setUpdateError("运行时包解压失败: " + err.Error())
		return err
	}
	// runtime 块只认本机平台的纯运行时——服务端通道误发别家平台的块时，
	// 解压后在这里拦下：说人话拒绝、不写盘、不写应用记账；Windows 侧补写
	// 块版本标记让下轮不再重拉几百 MB。检查与拒绝后的记忆动作按平台分派
	// （update_runtime_reject_*.go），mac 沿用既有 darwinRuntimeBlockReject。
	if reason := runtimeBlockReject(tmp); reason != "" {
		log.Printf("[更新] runtime 块跳过（%s，本地未改动）", reason)
		rememberRejectedRuntimeBlock(rt, b.Version)
		return fmt.Errorf("runtime 块被拒绝：%s", reason)
	}
	root, err := findRootWith(tmp, runtimePyInside(""))
	if err != nil {
		log.Printf("[更新] 运行时包结构不对（需含 %s）: %v", runtimePyInside(""), err)
		setUpdateError("运行时包结构不对: " + err.Error())
		return err
	}
	// 这里曾经有一道「包内 Python 大版本 == 块版本前缀」的校验（tagMatchesVersion），
	// 2026-11-01 按用户要求删除：块版本改复合格式（py3.14.8-20261111-1）演进时，这道
	// 校验第一时间把合法包拒之门外——纯防自己人。包的完整性已有 sha256 校验兜底
	// （downloadUpdateFile 对 b.SHA256），包结构由上面的 findRootWith 保证。

	// 语音 worker 也跑在这个运行时上：先请它退场，换完它自己会重启
	if a.Bridge != nil {
		a.Bridge.KillComponent("voice")
	}

	old := filepath.Join(filepath.Dir(rt), fmt.Sprintf("%s%d", runtimeOldPrefix, time.Now().Unix()))
	if err := os.Rename(rt, old); err != nil {
		if os.IsNotExist(err) {
			old = "" // 本地还没有运行时：直接新建
		} else {
			log.Printf("[更新] 运行时目录正被占用（多半有 python 子进程在跑），本轮让路: %v", err)
			setUpdateError("运行时正在使用中，稍后自动重试")
			return fmt.Errorf("运行时正在使用中（%v）", err)
		}
	}
	// 就位：同卷直接改名（零拷贝，解压出的可执行位与符号链接原样保留）；
	// 跨卷退回逐文件复制（copyDirKeepMode：copyDir 会把文件洗成 0644、把
	// 符号链接展开成实体——mac 运行时的 python3 没了执行位，冒烟必死，
	// 2026-12-13 最小包自举实测）。
	if err := renameOrCopyKeepMode(root, rt); err != nil {
		_ = os.RemoveAll(rt)
		if old != "" {
			_ = os.Rename(old, rt)
		}
		log.Printf("[更新] 铺开新运行时失败（已回滚）: %v", err)
		setUpdateError("运行时铺开失败: " + err.Error())
		return err
	}
	if err := smokeTestRuntime(rt); err != nil {
		_ = os.RemoveAll(rt)
		if old != "" {
			_ = os.Rename(old, rt)
		}
		log.Printf("[更新] 新运行时冒烟校验失败（已回滚）: %v", err)
		setUpdateError("新运行时不可用: " + err.Error())
		return err
	}
	_ = writeMark(filepath.Join(rt, runtimeMarkerName), b.Version)
	// 换了解释器：模块可用性缓存与进程级运行时缓存全部失效（下次技能调用
	// 重新解析候选链，自然用上数据区新运行时）；系统提示词的运行时段也按
	// 新解释器重给（agent.go setSkillRTPrompt，线程安全）。
	provisionMu.Lock()
	if provisionedPy != nil {
		provisionedPy.clearModuleCache()
	}
	provisionedPy = nil
	provisionMu.Unlock()
	if isDarwinRuntime {
		a.setSkillRTPrompt(skillRuntimePromptTextDarwin(runtimePyInside(rt)))
	}
	st := a.loadUpdateBlockState()
	st.Runtime = b.Version
	_ = a.saveUpdateBlockState(st)
	log.Printf("[更新] 运行时已静默更新到 %s（旧目录 %s 下次启动清理）", b.Version, filepath.Base(old))
	a.transferSegDone("runtime")
	a.broadcast(Event{Type: "update_ready", Title: "运行时 " + b.Version})
	return nil
}

// runtimeBlockSkipReason runtime 块的跳过判定（applyRuntimeBlock 与分块进度
// 计划 blocksTransferSegs 共用同一口径，预演与执行不会漂移）：
//   ""       = 本机需要下载应用；
//   "same"   = 版本标记与块一致（已应用过）；
//   "tag"    = 本地大版本对得上（老客户端无标记，应用侧顺带补写标记）；
//   "baseline" = mac 只读基线（.app 内运行时）与块一致，无需在数据区重铺。
func (a *App) runtimeBlockSkipReason(b *updateBlock, rt string) string {
	want := normMarkVersion(b.Version)
	marker := filepath.Join(rt, runtimeMarkerName)
	if cur := readMark(marker); cur != "" {
		if normMarkVersion(cur) == want {
			return "same"
		}
		return ""
	}
	if tag := localRuntimeTag(rt); tagMatchesVersion(tag, b.Version) {
		return "tag"
	}
	if isDarwinRuntime {
		if ro := a.readonlySkillsDir(); ro != "" {
			if roTag := localRuntimeTag(filepath.Join(ro, "_runtime")); tagMatchesVersion(roTag, b.Version) {
				return "baseline"
			}
		}
	}
	return ""
}

// runtimeBlockMetaEntry 打包元数据条目，不参与运行时块「唯一业务子目录」
// 判定：点开头的隐藏条目（.DS_Store、.git 等）与 ditto 塞进 zip 的 __MACOSX
// （AppleDouble 资源叉目录）——不忽略它们会把「唯一子目录」判定顶掉，ditto
// 打的包（根 = __MACOSX + 业务目录并列）永远找不到根部（2026-12-13 实测）。
func runtimeBlockMetaEntry(name string) bool {
	return strings.HasPrefix(name, ".") || name == "__MACOSX"
}

// runtimeBlockPurityRoot 求运行时块纯度检查的判定根：根下已能认出平台目录
// 就用根；否则套一层打包目录时下钻其唯一业务子目录（元数据条目除外，见
// runtimeBlockMetaEntry）。darwin/windows 两版防线共用同一口径，禁止各写
// 一份找根逻辑；解压内容读不了返回 ok=false。
func runtimeBlockPurityRoot(unzipped string) (root string, ok bool) {
	root = unzipped
	if runtimeRootHasPlatform(root) {
		return root, true
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", false
	}
	subs := []string{}
	for _, e := range entries {
		if e.IsDir() && !runtimeBlockMetaEntry(e.Name()) {
			subs = append(subs, e.Name())
		}
	}
	if len(subs) == 1 {
		return filepath.Join(root, subs[0]), true
	}
	return root, true
}

// darwinRuntimeBlockReject 检查 runtime 块解压内容是否为**纯 macOS 运行时**
// （运行时根下只有 macos/ 平台目录）：返回说人话的拒绝理由，空串 = 允许应用。
// 纯函数（无平台条件，单测全平台可跑），调用点在 applyRuntimeBlock 的
// isDarwinRuntime 分支内。找根口径见 runtimeBlockPurityRoot。
func darwinRuntimeBlockReject(unzipped string) string {
	root, ok := runtimeBlockPurityRoot(unzipped)
	if !ok {
		return "运行时包解压内容异常"
	}
	has := func(name string) bool { return dirExists(filepath.Join(root, name)) }
	switch {
	case has("python"):
		return "包里是 Windows 运行时（含 python/ 目录），本机是 macOS"
	case has("linux"):
		return "包里是 Linux 运行时（含 linux/ 目录），本机是 macOS"
	case !has("macos"):
		return "包里没有 macOS 运行时（缺 macos/ 目录），包结构不对"
	case has("android"):
		return "包里混了多平台运行时（macos/ 与 android/ 并存），只接受纯 macOS 包"
	}
	return ""
}

// windowsRuntimeBlockReject 检查 runtime 块解压内容是否为**纯 Windows 运行时**
// （运行时根下只有 python/ 平台目录）：返回说人话的拒绝理由，空串 = 允许应用。
// 与 darwinRuntimeBlockReject 同构，调用点经 runtimeBlockReject 平台分派。
// 纯函数（无平台条件，单测全平台可跑）。找根口径见 runtimeBlockPurityRoot。
func windowsRuntimeBlockReject(unzipped string) string {
	root, ok := runtimeBlockPurityRoot(unzipped)
	if !ok {
		return "运行时包解压内容异常"
	}
	has := func(name string) bool { return dirExists(filepath.Join(root, name)) }
	switch {
	case has("macos"):
		return "包里是 macOS 运行时（含 macos/ 目录），本机是 Windows"
	case has("linux"):
		return "包里是 Linux 运行时（含 linux/ 目录），本机是 Windows"
	case !has("python"):
		if hasWindowsRuntimeFiles(root) {
			return "包里是散装的 Windows 运行时（python.exe 直接在根下、缺 python/ 目录层），本机要求 python/ 一层布局，包结构不对"
		}
		return "包里没有 Windows 运行时（缺 python/ 目录），包结构不对"
	case has("android"):
		return "包里混了多平台运行时（python/ 与 android/ 并存），只接受纯 Windows 包"
	}
	return ""
}

// hasWindowsRuntimeFiles 根下是否直接铺着 Windows 运行时特征文件（embeddable
// 的 python.exe / python314._pth 这类，或 Lib/Scripts 目录）。只为让「散装
// Windows 布局」得到更准的拒绝理由——认得出是 Windows 内容但缺 python/ 一层，
// findRootWith 与落盘布局（_runtime/python/）都应用不了它，防线不放大行。
func hasWindowsRuntimeFiles(root string) bool {
	if _, err := os.Stat(filepath.Join(root, "python.exe")); err == nil {
		return true
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return false
	}
	for _, e := range entries {
		name := strings.ToLower(e.Name())
		if pythonTagRE.MatchString(name) || name == "lib" || name == "scripts" {
			return true
		}
	}
	return false
}

// runtimeRootHasPlatform root 下是否出现任一平台目录（python/macos/linux/
// android）——出现即认定 root 是运行时根。
func runtimeRootHasPlatform(root string) bool {
	for _, name := range []string{"python", "macos", "linux", "android"} {
		if dirExists(filepath.Join(root, name)) {
			return true
		}
	}
	return false
}

// localTagOrUnknown 日志用：本地运行时大版本，认不出就写 unknown。
func localTagOrUnknown(rt string) string {
	if tag := localRuntimeTag(rt); tag != "" {
		return tag
	}
	return "unknown"
}

// smokeTestRuntime 新运行时能不能跑起来（起一次 python，超时/非零都算失败）。
func smokeTestRuntime(rt string) error {
	py := runtimePyInside(rt)
	if _, err := os.Stat(py); err != nil {
		return fmt.Errorf("新运行时里没有解释器（%s）: %w", py, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, py, "-c", "import sys; print('%d.%d' % sys.version_info[:2])")
	hideConsoleWindow(cmd)
	out, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return fmt.Errorf("python 启动超时（90s）")
	}
	if err != nil {
		return fmt.Errorf("python 启动失败: %v；输出: %s", err, strings.TrimSpace(string(out)))
	}
	if tag := strings.TrimSpace(string(out)); tag != "" && !strings.Contains(tag, ".") {
		return fmt.Errorf("python 输出异常: %s", tag)
	}
	return nil
}

// renameOrCopyKeepMode 把目录树从 src 就位到 dst：同卷改名（原子、零拷贝，
// 权限位与符号链接原样保留），跨卷（EXDEV）退回复制。
func renameOrCopyKeepMode(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	if dirExists(dst) {
		_ = os.RemoveAll(dst)
	}
	return copyDirKeepMode(src, dst)
}

// copyDirKeepMode 复制目录树，保留可执行位与符号链接。skill_manager 的
// copyDir 把一切文件写成 0644、把符号链接展开成实体文件——对 mac/linux
// 运行时是致命的（bin/python3 失去执行位、bin 里多出实体拷贝）。这里
// 只服务运行时/组件这类「带可执行内容」的块就位，普通技能包继续走 copyDir。
func copyDirKeepMode(src, dest string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		target := filepath.Join(dest, rel)
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		if info.Mode()&os.ModeSymlink != 0 {
			link, lerr := os.Readlink(path)
			if lerr != nil {
				return lerr
			}
			_ = os.RemoveAll(target)
			return os.Symlink(link, target)
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		perm := info.Mode().Perm()
		if perm == 0 {
			perm = 0o644
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
		if err != nil {
			return err
		}
		defer out.Close()
		_, err = io.Copy(out, in)
		return err
	})
}

// applySkillsBlock 应用 skills 块：zip 里每个顶层目录都必须命中内置技能白名单，
// 命中就整目录替换（这样旧版本里被删掉的文件才会真的消失）；user / _runtime /
// 任何别的名字 → 整包拒绝，一个字节都不写。
// 返回 error 供调用方喂传输进度条的段状态（nil=成功或跳过），日志语义不变。
func (a *App) applySkillsBlock(b *updateBlock, rel releaseInfo, sourceURL string) error {
	if b == nil || strings.TrimSpace(b.Version) == "" || strings.TrimSpace(b.File) == "" {
		return nil
	}
	skillsDir, err := a.SkillsDir()
	if err != nil {
		log.Printf("[更新] skills 块跳过（技能目录不可用）: %v", err)
		return nil
	}
	if !a.skillsBlockNeeded(b) {
		log.Printf("[更新] 内置技能已是最新 %s，跳过", b.Version)
		return nil
	}
	url := findReleaseAssetURL(rel.Assets, b.File, sourceURL)
	if url == "" {
		log.Printf("[更新] skills 块在附件里找不到 %s，跳过", b.File)
		return fmt.Errorf("附件里找不到 %s", b.File)
	}
	a.transferSegStart("skills")
	zipPath, cleanup, err := a.downloadUpdateFile(url, b.SHA256)
	if err != nil {
		log.Printf("[更新] 内置技能包下载失败（本地未改动）: %v", err)
		setUpdateError("内置技能更新失败: " + err.Error())
		return err
	}
	defer cleanup()
	a.transferSegApplying("skills")

	tmp, err := os.MkdirTemp("", "jxsk-")
	if err != nil {
		log.Printf("[更新] 内置技能临时目录创建失败: %v", err)
		return err
	}
	defer os.RemoveAll(tmp)
	if err := unzip(zipPath, tmp); err != nil {
		log.Printf("[更新] 内置技能包解压失败（本地未改动）: %v", err)
		setUpdateError("内置技能包解压失败: " + err.Error())
		return err
	}

	// 白名单校验：先全部查完再动手，避免"删了一半发现包里混了 user"
	names, err := planSkillDirs(tmp)
	if err != nil {
		log.Printf("[更新] 内置技能包被拒绝（安全校验未过，本地未改动）: %v", err)
		setUpdateError("内置技能包被拒绝: " + err.Error())
		return err
	}
	applied := make([]string, 0, len(names))
	failed := ""
	for _, name := range names {
		src := filepath.Join(tmp, name)
		if len(names) == 1 {
			// 允许发布端把技能目录再套一层（zip 根 → 单个技能目录）
			if _, statErr := os.Stat(filepath.Join(src, "SKILL.md")); statErr != nil {
				if inner := filepath.Join(src, name); dirExists(inner) {
					src = inner
				}
			}
		}
		dst := filepath.Join(skillsDir, name) // 名字已过白名单，绝不会是 user/_runtime；写可写主目录（只读源基线不动，读路径同名时主目录优先）
		if err := os.RemoveAll(dst); err != nil {
			log.Printf("[更新] 内置技能 %s 旧目录删除失败（跳过该技能）: %v", name, err)
			setUpdateError("内置技能 " + name + " 删除旧目录失败: " + err.Error())
			failed = name + " 删除旧目录失败: " + err.Error()
			continue
		}
		if err := copyDir(src, dst); err != nil {
			log.Printf("[更新] 内置技能 %s 铺开失败: %v", name, err)
			setUpdateError("内置技能 " + name + " 铺开失败: " + err.Error())
			failed = name + " 铺开失败: " + err.Error()
			continue
		}
		applied = append(applied, name)
	}
	if len(applied) == 0 {
		return fmt.Errorf("内置技能包没有应用任何目录（%s）", failed)
	}
	_ = writeMark(filepath.Join(skillsDir, skillsMarkerName), b.Version)
	st := a.loadUpdateBlockState()
	st.Skills = b.Version
	_ = a.saveUpdateBlockState(st)
	log.Printf("[更新] 内置技能已静默更新 %s → %s", strings.Join(applied, "、"), b.Version)
	a.transferSegDone("skills")
	a.broadcast(Event{Type: "skills_updated", Title: strings.Join(applied, "、")})
	if failed != "" {
		return fmt.Errorf("部分技能未应用：%s", failed)
	}
	return nil
}

// skillsBlockNeeded skills 块的跳过判定（applySkillsBlock 与分块进度计划
// 共用）：版本标记与块一致 = 已应用过，不需要。
func (a *App) skillsBlockNeeded(b *updateBlock) bool {
	if b == nil || strings.TrimSpace(b.Version) == "" || strings.TrimSpace(b.File) == "" {
		return false
	}
	skillsDir, err := a.SkillsDir()
	if err != nil {
		return false
	}
	return readMark(filepath.Join(skillsDir, skillsMarkerName)) != strings.TrimSpace(b.Version)
}

// planSkillDirs 校验解压目录：顶层只能是内置技能目录名，且至少一个。
// 返回要替换的技能名列表（升序）。
func planSkillDirs(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, e := range entries {
		if !e.IsDir() {
			if strings.HasPrefix(e.Name(), ".") {
				continue // .DS_Store 之类
			}
			return nil, fmt.Errorf("包内出现顶层文件 %q（应当只有内置技能目录）", e.Name())
		}
		name := e.Name()
		if strings.HasPrefix(name, ".") || name == "__MACOSX" {
			continue // .DS_Store 之类；__MACOSX 是 ditto 的 AppleDouble 目录，非业务内容
		}
		if !isBuiltinSkillName(name) {
			return nil, fmt.Errorf("包内含非内置技能目录 %q（白名单只允许内置技能，用户技能永不热更）", name)
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("包里没有任何技能目录")
	}
	sortStrings(names)
	return names, nil
}

// sortStrings 忽略大小写的原地插入排序（短切片足够，刻意不引 sort 包）。
// 从 sandbox_windows.go 移来：update_runtime 在全平台构建都要用它排序技能
// 目录名，留在 Windows 专属文件里会让 Linux 构建缺符号。
func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && strings.ToLower(s[j]) < strings.ToLower(s[j-1]); j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// FinalizeRuntimeState 启动时结算运行时状态（幂等，任何失败不阻断启动）：
//  1. 清掉上次换位留下的 _runtime.old-*（当前进程已不再占用）；
//  2. 兜底：本机运行的 Python 大版本与本 exe 期望的不一致（典型：从 3.12 时代
//     的旧版升级上来、又没走 runtime 块）→ 整目录删掉，下次用技能按新版本
//     联网装配。用户技能一个字节都不动。
func (a *App) FinalizeRuntimeState() {
	rt, err := a.runtimeRootDir()
	if err != nil {
		return
	}
	parent := filepath.Dir(rt)
	if entries, err := os.ReadDir(parent); err == nil {
		for _, e := range entries {
			name := e.Name()
			if !strings.HasPrefix(name, runtimeOldPrefix) && !strings.HasPrefix(name, "_runtime.stale-") {
				continue
			}
			p := filepath.Join(parent, name)
			if err := os.RemoveAll(p); err != nil {
				log.Printf("[更新] 旧运行时目录清理失败（下次启动再试）: %v", err)
			} else {
				log.Printf("[更新] 已清理换位残留的旧运行时目录 %s", name)
			}
		}
	}
	// 版本兜底只适用 Windows 布局（_runtime/python 与 pythonVersion 常量同一
	// 版本线）；mac 运行时（_runtime/macos）是独立版本线，版本治理交给块
	// 记账（.version 标记 + tagMatchesVersion），启动时没有可依的「本 exe
	// 期望版本」——不做「不符即删」，否则刚热更上的 mac 运行时会被 3.14.8
	// 常量误判删掉。
	if !isWindowsRuntime {
		return
	}
	tag := localRuntimeTag(rt)
	if tag == "" || tagMatchesVersion(tag, pythonVersion) {
		return
	}
	log.Printf("[启动] 本机运行时是 Python %s，当前版本需要 %s —— 清理旧运行时，首次用技能时按新版本装配", tag, pythonVersion)
	if err := os.RemoveAll(rt); err != nil {
		log.Printf("[启动] 旧运行时清理失败（不影响使用，下次再试）: %v", err)
	}
}
