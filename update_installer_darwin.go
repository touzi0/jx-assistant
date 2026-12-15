//go:build darwin

package main

// darwin 整包更新：.dmg / .pkg 的挑选与安装（Windows 的 exe 安装器路在
// update.go + update_installer_other.go，语义不动）。
//
// dmg 主流程（用户点横幅「确认更新」→ downloadAndRunInstaller 下载完 dmg
// 后进入，下载与 .part 防半截机制是平台共用段）：
//  1. hdiutil 挂载（-nobrowse -readonly，自备 mountpoint，不解析输出），
//     卷内找唯一 .app；
//  2. 签名校验（安全闸，拦「下载链被替换的包」）：codesign --verify --deep
//     --strict 过 + codesign -dv 的 Authority 必须是本地签名身份 Jianxiang
//     Local Signing（自签证书，DR 绑证书不绑 cdhash——更新整包替换后 TCC
//     授权不重弹，见 mac-notes/mac-signing.md）；
//  3. 版本防呆：包内 Info.plist 版本必须比当前新（防旧包被标成新版发布，
//     对齐 Windows verifyEngineCarriesVersion 的口径）；
//  4. ditto 拷出 .app 到 data/update-cache/upd-<pid>/（ditto 保 xattr 与
//     code seal，cp -R 会弄脏签名），detach 卷，拷贝件二次校验；
//  5. 生成接力脚本（helper.sh + replace.sh，路径嵌死、自包含）并以 nohup
//     后台启动；本进程随后请求退出；
//  6. 脚本等本进程 PID 消失 → 备份旧 .app 到 ~/Library/Application Support/
//     坚祥数字助理/backup-app/ → 新 .app 就位 → 清隔离属性 → open 新版本；
//     任一步失败自动从备份还原并启动旧版。全程日志写 data/update.log。
//
// 安装目录（.app 父目录）用户可写（~/Applications 等）→ 静默替换；不可写
// （/Applications 标准用户）→ 替换段经 osascript with administrator
// privileges 提权执行，弹一次系统密码框，取消即中止（原安装不动）。
//
// .pkg 附件（当前发布线只出 dmg，pkg 是预留位）：pkgutil 校验签名身份后
// open 交给系统安装器（图形向导，用户自己走完），不做替换接力。
//
// 平台约束：整包更新只对 .app 安装形态生效（开发目录裸跑直接报错）——
// 更新判定、下载、事件（update_installer）全部复用 update.go 的公共路。

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"jxassistant/macapp"
)

// darwinSigningAuthority mac 更新包必须持有的签名身份。换身份（如日后迁
// Developer ID）＝已发客户端按此常量全部拒装，需随发版另行安排。
const darwinSigningAuthority = "Jianxiang Local Signing"

// pickInstaller darwin 版：优先 .dmg（名字直说是安装盘/带 dmg/installer/
// setup 字样的最优先，且必须匹配本机架构——多架构 dmg 并存时不挑错包），
// 其次任意 .dmg，再其次 .pkg；都没有返回空串（横幅只提示不发版）。Windows
// 的 exe 挑选在 update_installer_other.go。
func pickInstaller(assets []releaseAsset, sourceURL string) string {
	dmg, pkg := "", ""
	arch := pickDarwinAssetArch()
	for _, a := range assets {
		n := strings.ToLower(a.Name)
		switch {
		case strings.HasSuffix(n, ".dmg"):
			if arch != "" && strings.Contains(n, arch) && !strings.Contains(n, otherDarwinAssetArch(arch)) {
				// 名字带本机架构且不带另一架构：直接命中，不再看别的
				return publicizeURL(a.BrowserDownloadURL, sourceURL)
			}
			url := publicizeURL(a.BrowserDownloadURL, sourceURL)
			base := strings.TrimSuffix(n, ".dmg")
			if strings.Contains(a.Name, "安装盘") || strings.Contains(base, "dmg") ||
				strings.Contains(base, "installer") || strings.Contains(base, "setup") {
				return url
			}
			if dmg == "" {
				dmg = url
			}
		case strings.HasSuffix(n, ".pkg") && pkg == "":
			pkg = publicizeURL(a.BrowserDownloadURL, sourceURL)
		}
	}
	if dmg != "" {
		return dmg
	}
	return pkg
}

// pickDarwinAssetArch 本机架构在附件名里的写法（与打包脚本 --arch 命名一致：
// arm64 / amd64）。
func pickDarwinAssetArch() string {
	switch runtime.GOARCH {
	case "arm64":
		return "arm64"
	case "amd64":
		return "amd64"
	}
	return ""
}

// otherDarwinAssetArch 另一架构的名字写法（名字同时含两种架构视为未标注，
// 交给通用规则兜底）。
func otherDarwinAssetArch(arch string) string {
	if arch == "arm64" {
		return "amd64"
	}
	return "arm64"
}

// launchInstallerFinal downloadAndRunInstaller 下载完成后的 darwin 分派。
func (a *App) launchInstallerFinal(final string) error {
	switch {
	case strings.HasSuffix(strings.ToLower(final), ".dmg"):
		return a.installDarwinDmg(final)
	case strings.HasSuffix(strings.ToLower(final), ".pkg"):
		return a.installDarwinPkg(final)
	}
	return fmt.Errorf("mac 整包更新暂只支持 .dmg / .pkg 安装包（收到 %s）", filepath.Base(final))
}

// installDarwinDmg dmg 安装主流程（设计见文件头注释）。
func (a *App) installDarwinDmg(dmg string) error {
	appPath, err := currentAppBundlePath()
	if err != nil {
		return err
	}
	// 挂载：mountpoint 自备（免解析 hdiutil 输出；/tmp 下系统自回收）
	mnt, err := os.MkdirTemp("", "jxupd-mnt-")
	if err != nil {
		return err
	}
	defer func() { detachDarwinImage(mnt) }()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	out, err := exec.CommandContext(ctx, "hdiutil", "attach", "-nobrowse", "-readonly",
		"-mountpoint", mnt, dmg).CombinedOutput()
	cancel()
	if err != nil {
		return fmt.Errorf("挂载安装盘失败: %s", firstLineBytes(out))
	}
	srcApp, err := soleAppBundleIn(mnt)
	if err != nil {
		return err
	}
	// 签名校验（挂载卷上的原件）
	if err := verifyAppBundleSignature(srcApp); err != nil {
		return err
	}
	// 版本防呆
	ver := darwinAppBundleVersion(srcApp)
	if ver == "" {
		return fmt.Errorf("安装包缺少版本信息（Info.plist 无 CFBundleShortVersionString）")
	}
	if versionCompare(ver, appVersion) <= 0 {
		return fmt.Errorf("安装包版本（%s）不高于当前（%s），疑似旧包被当成新版发布，拒装", ver, appVersion)
	}
	// 拷出 .app 到暂存目录（upd-<pid>；cleanupInstallerCache 按「1 小时内
	// 跳过」的规则保护使用中的暂存，见该函数注释）
	sdir := filepath.Join(installerCacheDir(a), "upd-"+strconv.Itoa(os.Getpid()))
	newApp := filepath.Join(sdir, filepath.Base(srcApp))
	if err := os.RemoveAll(sdir); err != nil {
		return err
	}
	if err := os.MkdirAll(sdir, 0755); err != nil {
		return err
	}
	ctx, cancel = context.WithTimeout(context.Background(), 10*time.Minute)
	out, err = exec.CommandContext(ctx, "ditto", srcApp, newApp).CombinedOutput()
	cancel()
	if err != nil {
		_ = os.RemoveAll(sdir)
		return fmt.Errorf("拷贝新版本失败: %s", firstLineBytes(out))
	}
	detachDarwinImage(mnt)
	// 拷贝件二次校验（防拷贝损坏；签名随 seal 走，ditto 保它）
	if err := verifyAppBundleSignature(newApp); err != nil {
		_ = os.RemoveAll(sdir)
		return err
	}
	// 生成接力脚本并启动
	helper, admin, err := a.writeDarwinUpdateScripts(appPath, newApp, sdir)
	if err != nil {
		_ = os.RemoveAll(sdir)
		return err
	}
	if admin == 1 {
		log.Printf("[更新] 安装目录 %s 需管理员权限，替换时将弹一次系统授权", filepath.Dir(appPath))
	}
	cmd := exec.Command("nohup", "sh", helper)
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(sdir)
		return fmt.Errorf("更新助手启动失败: %w", err)
	}
	log.Printf("[更新] darwin 整包更新就绪：接力脚本 %s（新版本 %s → %s）", helper, newApp, appPath)
	// 给 launched 事件留出送达时间再请求退出；接力脚本等本进程 PID 消失
	// 后才动手替换，退出慢一点也不影响正确性
	go func() {
		time.Sleep(800 * time.Millisecond)
		requestDarwinAppExit(a)
	}()
	return nil
}

// installDarwinPkg pkg 路线：签名校验后交给系统安装器（图形向导）。pkg 的
// 安装/回滚由 Apple Installer 全权负责，这里不做替换接力——当前发布线
// 只出 dmg，pkg 是给日后 productsign 签发的正式分发预留的入口。
func (a *App) installDarwinPkg(pkg string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	out, err := exec.CommandContext(ctx, "pkgutil", "--check-signature", pkg).CombinedOutput()
	cancel()
	if err != nil || !strings.Contains(string(out), darwinSigningAuthority) {
		return fmt.Errorf("pkg 签名校验未通过（须由 %s 签发）: %s", darwinSigningAuthority, firstLineBytes(out))
	}
	if err := exec.Command("open", pkg).Start(); err != nil {
		return fmt.Errorf("安装包已下载但启动失败: %w", err)
	}
	return nil
}

// currentAppBundlePath 当前运行的 .app 包路径（引擎二进制按打包布局住在
// .app/Contents/Resources/ 下，向上三级即 .app）。非 .app 形态（开发目录
// 裸跑）返回错误：整包更新只对安装形态生效，开发实例不自我替换。
func currentAppBundlePath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("取不到本程序路径: %w", err)
	}
	if rp, err := filepath.EvalSymlinks(exe); err == nil {
		exe = rp
	}
	app := filepath.Dir(filepath.Dir(filepath.Dir(exe))) // Resources → Contents → .app
	if !strings.HasSuffix(app, ".app") {
		return "", fmt.Errorf("当前不是 .app 安装形态（%s），自动更新仅支持安装版", exe)
	}
	if _, err := os.Stat(filepath.Join(app, "Contents", "Info.plist")); err != nil {
		return "", fmt.Errorf(".app 结构不完整（缺 Info.plist）: %s", app)
	}
	return app, nil
}

// soleAppBundleIn 挂载卷根下找唯一的 .app（安装盘布局：一个 .app +
// Applications 软链 + 安装说明；零个或多个都是坏盘/异形盘）。
func soleAppBundleIn(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", fmt.Errorf("读挂载卷失败: %w", err)
	}
	var apps []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".app") {
			apps = append(apps, filepath.Join(dir, e.Name()))
		}
	}
	switch len(apps) {
	case 1:
		return apps[0], nil
	case 0:
		return "", fmt.Errorf("安装盘里没有 .app")
	default:
		return "", fmt.Errorf("安装盘里有多个 .app（应有且仅有一个）")
	}
}

// verifyAppBundleSignature 签名安全闸：结构校验过（--deep --strict）且签名
// 主体必须是本地签名身份。两条都过才放行——拦「下载链被替换/伪造的包」。
func verifyAppBundleSignature(app string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	out, err := exec.CommandContext(ctx, "codesign", "--verify", "--deep", "--strict", app).CombinedOutput()
	cancel()
	if err != nil {
		return fmt.Errorf("签名校验未通过（包可能损坏或被替换）: %s", firstLineBytes(out))
	}
	ctx, cancel = context.WithTimeout(context.Background(), 30*time.Second)
	// -dvv（不是 -dv）：Authority 链只在 -dvv 输出里出现（-dv 十行版没有它，
	// 用 -dv 会把所有正版包误判成身份不符）
	out, err = exec.CommandContext(ctx, "codesign", "-dvv", app).CombinedOutput() // -dvv 输出在 stderr
	cancel()
	if err != nil || !strings.Contains(string(out), "Authority="+darwinSigningAuthority) {
		return fmt.Errorf("安装包签名身份不是 %s（可能被替换，已拒装）", darwinSigningAuthority)
	}
	return nil
}

// darwinAppBundleVersion 读 .app 的 Info.plist 版本（打包脚本与引擎 -X
// appVersion 同源注入）。
func darwinAppBundleVersion(app string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	out, err := exec.CommandContext(ctx, "plutil", "-extract", "CFBundleShortVersionString", "raw",
		"-o", "-", filepath.Join(app, "Contents", "Info.plist")).Output()
	cancel()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// detachDarwinImage 卸载挂载卷并清掉自备的 mountpoint 目录（幂等；失败
// force 一次，还失败就留给系统——只读挂载不阻塞任何后续动作）。
func detachDarwinImage(mnt string) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	_ = exec.CommandContext(ctx, "hdiutil", "detach", mnt, "-quiet").Run()
	cancel()
	ctx, cancel = context.WithTimeout(context.Background(), 60*time.Second)
	_ = exec.CommandContext(ctx, "hdiutil", "detach", mnt, "-quiet", "-force").Run()
	cancel()
	_ = os.Remove(mnt)
}

// writeDarwinUpdateScripts 生成接力脚本对（helper.sh 调度 + replace.sh 替换），
// 路径全部嵌死（脚本自包含、不依赖环境；osascript 提权行需要完整的字面量
// 转义，变量传不进去）。返回 helper 路径与提权标记。脚本职责：
//   - helper.sh：等旧进程 PID 消失 → 调 replace.sh（必要时经 osascript
//     with administrator privileges 提权，弹一次密码框）→ open 新版本 →
//     清暂存目录；失败路径统一「重启旧版本 + 记日志」；
//   - replace.sh：备份旧 .app → 新 .app 就位 → 清 com.apple.quarantine；
//     任一步失败自动从备份还原（退出码 1 时原位置必是旧版或已还原）。
func (a *App) writeDarwinUpdateScripts(appPath, newApp, sdir string) (helper string, admin int, err error) {
	bkp := filepath.Join(darwinAppDataRoot(), "backup-app", filepath.Base(appPath))
	logPath := filepath.Join(a.Cfg.DataDir, "update.log")
	helper = filepath.Join(sdir, "helper.sh")
	rsh := filepath.Join(sdir, "replace.sh")
	// 单/双引号、反斜杠会破坏脚本字面量与 osascript 的 AppleScript 转义——
	// 出现即拒绝（现实路径都是我们与打包脚本生成的，几乎不可能命中）
	for _, p := range []string{appPath, newApp, bkp, logPath, helper, rsh, sdir} {
		if strings.ContainsAny(p, "'\"\\\n") {
			return "", 0, fmt.Errorf("更新路径含特殊字符，无法安全生成脚本: %s", p)
		}
	}
	if dirWritable(filepath.Dir(appPath)) {
		admin = 0
	} else {
		admin = 1
	}
	r := strings.NewReplacer(
		"{{PID}}", strconv.Itoa(os.Getpid()),
		"{{APP}}", appPath,
		"{{NEW}}", newApp,
		"{{SDIR}}", sdir,
		"{{BKP}}", bkp,
		"{{LOG}}", logPath,
		"{{RSH}}", rsh,
		"{{ADMIN}}", strconv.Itoa(admin),
	)
	if err := os.WriteFile(rsh, []byte(r.Replace(darwinReplaceScript)), 0755); err != nil {
		return "", 0, fmt.Errorf("写替换脚本失败: %w", err)
	}
	if err := os.WriteFile(helper, []byte(r.Replace(darwinHelperScript)), 0755); err != nil {
		return "", 0, fmt.Errorf("写接力脚本失败: %w", err)
	}
	return helper, admin, nil
}

// dirWritable 沿用 skills.go 的同名实现（探针文件判定可写性）。

// requestDarwinAppExit 整包更新就绪后的退出请求：桌面壳走托盘「退出」同款
// 链路（frontendQuitReq + RequestStop → runDesktop 返回 → main 的收口）；
// 浏览器形态直接收口退出。3 秒兜底强退——RequestStop 投递失败/卡住时更新
// 流程也不能停（接力脚本在等本进程退出）。
func requestDarwinAppExit(a *App) {
	if a != nil && a.shellWnd != 0 {
		atomic.StoreInt32(&frontendQuitReq, 1)
		macapp.RequestStop()
		time.AfterFunc(3*time.Second, func() {
			a.shutdownJobs()
			os.Exit(0)
		})
		return
	}
	a.shutdownJobs()
	os.Exit(0)
}

// firstLineBytes 命令输出取首行做错误信息（全量输出常几屏长）。
// （env_update_test.go 已有字符串版的 firstLine 测试 helper，这里字节版
// 起名避开同包重载冲突——Go 无函数重载。）
func firstLineBytes(b []byte) string {
	s := strings.TrimSpace(string(b))
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s
}

// darwinReplaceScript 替换段（见 writeDarwinUpdateScripts 注释）。mv 优先
// （同卷 rename 原子）、跨卷/失败退 ditto 拷贝；目标都先清空防合并。
const darwinReplaceScript = `#!/bin/sh
# 坚祥数字助理 · mac 整包更新 · 替换段（引擎生成，helper.sh 调度；可能被
# osascript 以 root 执行，不依赖任何环境变量，路径全部嵌死）。
# 退出码：0=替换成功；1=失败（原位置已还原为旧版，或原本未动）。
APP='{{APP}}'
NEW='{{NEW}}'
BKP='{{BKP}}'
LOG='{{LOG}}'

log(){ echo "$(date '+%Y-%m-%d %H:%M:%S') $*" >> "$LOG"; }

mkdir -p "$(dirname "$BKP")"
rm -rf "$BKP"
if mv "$APP" "$BKP" 2>/dev/null || ditto "$APP" "$BKP" 2>/dev/null; then
  log "[更新] 旧版本已备份到 $BKP"
else
  log "[更新] 备份旧版本失败（$APP 挪不动），更新中止，原安装未动"
  exit 1
fi

if mv "$NEW" "$APP" 2>/dev/null || ditto "$NEW" "$APP" 2>/dev/null; then
  xattr -dr com.apple.quarantine "$APP" 2>/dev/null
  log "[更新] 新版本已就位 $APP"
  exit 0
fi

log "[更新] 新版本就位失败，从备份还原旧版本"
rm -rf "$APP"
if mv "$BKP" "$APP" 2>/dev/null || ditto "$BKP" "$APP" 2>/dev/null; then
  log "[更新] 已还原旧版本"
else
  log "[更新] ⚠ 备份还原失败：请手动把 $BKP 移回 $APP"
fi
exit 1
`

// darwinHelperScript 接力段（见 writeDarwinUpdateScripts 注释）。等 PID 用
// kill -0 轮询（同 uid 可探测；120 秒超时防死等）。osascript 一行里的
// '\'' 套层是「sh 单引号字符串里嵌单引号」的标准写法，AppleScript 实际
// 收到 do shell script "sh '<路径>'"，路径在生成前已校验无特殊字符。
const darwinHelperScript = `#!/bin/sh
# 坚祥数字助理 · mac 整包更新 · 接力脚本（引擎生成，nohup 后台运行，勿手改）
PID={{PID}}
APP='{{APP}}'
SDIR='{{SDIR}}'
BKP='{{BKP}}'
LOG='{{LOG}}'
RSH='{{RSH}}'
ADMIN={{ADMIN}}

log(){ echo "$(date '+%Y-%m-%d %H:%M:%S') $*" >> "$LOG"; }

log "[更新] 接力脚本启动：等进程 $PID 退出（最长 120 秒）"
i=0
while kill -0 "$PID" 2>/dev/null; do
  i=$((i+1))
  if [ "$i" -gt 120 ]; then
    log "[更新] 等进程 $PID 退出超时，更新中止，原安装未动"
    exit 1
  fi
  sleep 1
done
log "[更新] 旧进程已退出，开始替换 $APP"

if [ "$ADMIN" -eq 1 ]; then
  # 安装目录用户不可写（如 /Applications）：替换段提权执行，弹一次系统
  # 密码框；取消授权＝中止（原安装不动，重启旧版本）
  if ! osascript -e 'do shell script "sh '\''{{RSH}}'\''" with administrator privileges' 2>>"$LOG"; then
    log "[更新] 提权替换未完成（授权被取消或执行失败），重启旧版本"
    open "$APP" 2>>"$LOG"
    rm -rf "$SDIR"
    exit 1
  fi
else
  if ! sh "$RSH"; then
    log "[更新] 替换失败（已自动还原），重启旧版本"
    open "$APP" 2>>"$LOG"
    rm -rf "$SDIR"
    exit 1
  fi
fi

if open "$APP"; then
  log "[更新] 整包更新完成：新版本已启动（$APP）"
else
  log "[更新] 启动新版本失败，从备份还原旧版本"
  rm -rf "$APP"
  if mv "$BKP" "$APP" 2>/dev/null || ditto "$BKP" "$APP"; then
    open "$APP" 2>>"$LOG"
    log "[更新] 已还原旧版本并重启"
  else
    log "[更新] ⚠ 备份还原失败：请手动把 $BKP 移回 $APP"
  fi
fi
rm -rf "$SDIR"
exit 0
`
