"""macOS 桌面壳版打包（在 mac 本机组装：CGO 引擎 + .app + 签名 + zip）。

用法（仓库根目录，用随包 mac 便携运行时——它带 PIL，图标生成需要）：
    技能/_runtime/macos/bin/python3 打包/打包Mac版-本机.py [--arch arm64] [--version 20261211-1]
    [--minimal] 出最小包：引擎 + launch + Info.plist + 图标 + 使用说明 + 轻量组件
    （git-panel/user-memory/todo-scheduler 等），不带 Python 运行时与语音模型——
    启动后走常规热更通道自动下载补齐（顶部传输进度条，零交互；运行时→技能→
    语音，大的排后面）。产物名带 -minimal，doctor 以 --minimal 口径体检。
    签名缺省用本地自签证书 Jianxiang Local Signing（自动更新不重弹 TCC 授权；
    证书不可用自动回落 ad-hoc）；--identity - 强制 ad-hoc

产物：打包/输出/坚祥数字助理-桌面-mac-<arch>-<version>.zip（解压即得 .app）
      打包/输出/坚祥数字助理-mac-<arch>-<version>.dmg（标准安装盘：.app +
      Applications 软链接 + 安装说明.txt，hdiutil 出盘，--no-dmg 跳过）
      --minimal 时产物名带 -minimal：坚祥数字助理-桌面-mac-<arch>-<version>-minimal.zip
      与 坚祥数字助理-mac-<arch>-<version>-minimal.dmg（同一份 .app 两种分发
      形态，最小包给一行命令安装脚本用 dmg）

出包体检（doctor）：dmg 打完后自动跑 打包/doctor-mac.py——逐 Mach-O 验签名
覆盖率/身份、--deep 包级校验、Info.plist 关键项、dmg 完整性与签名、版本一致
性，任何硬失败都让本脚本非零退出（历史事故：thin Mach-O 漏签靠 linker ad-hoc
侥幸能跑、app 签了 dmg 没签用户装不上）。--skip-doctor 跳过（不建议）。

与旧 打包Mac版.py 的分工（旧脚本保留不动，Windows 交叉编出「无壳纯引擎 zip」）：
  * 本脚本必须跑在 mac 本机：CGO_ENABLED=1（ObjC 桥链接 Cocoa/WebKit，交叉编
    不出来），签名/公证也只能在 mac 做——构建链整体迁到本机；
  * 引擎注入 -X main.desktopDefault=1：双击 .app 即桌面窗口形态（对齐 Windows
    发行版），-browser 参数仍可强制回浏览器形态；
  * CFBundleExecutable 仍是 launch 启动器：可写状态（config/data/工作区）由它
    预置到 ~/Library/Application Support/坚祥数字助理——.app 本体只读也能跑，
    未来整包替换更新时用户数据不动。引擎与 技能/ 组件/ 内置组件/ 仍按「exe 旁」
    放 Contents/MacOS/（launch 里 cd 到引擎目录，与 main.go 的 cwd 锚定幂等）；
  * LSMinimumSystemVersion 14.0（WKWebsiteDataStore 会话隔离等 API 的基线，
    见 wkwebview-shell-plan.md §8 问题 3）；
  * ad-hoc 签名（codesign -s -）：bundle 有了稳定身份，TCC 授权（文件夹/辅助
    功能/屏幕录制）一次授权不再按裸二进制路径+cdhash 反复重弹。注意：换引擎
    二进制（静默更新）会换 cdhash → TCC 重弹——Developer ID + 公证是治本，
    参数位已留（--identity），公证流程见 TODO；
  * zip 权限位按 mac 真实文件系统记录（本机 checkout 本来就带 x 位与符号链接，
    不需要旧脚本那套 git index 兜底——那套是给 Windows checkout 用的）。
"""

import argparse
import importlib.util
import os
import shutil
import subprocess
import sys
import time
import zipfile

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.abspath(os.path.join(HERE, ".."))
STAGE = os.path.join(HERE, "stage-mac-shell")
OUTDIR = os.path.join(HERE, "输出")
APP_NAME = "坚祥数字助理"
BUNDLE_ID = "com.jxkj.assistant"

# 组装子函数（技能/组件/语音依赖/cua 驱动/图标）复用旧脚本——单份维护，
# 两边口径不漂移。旧脚本模块级只有常量与函数定义，exec 无副作用。
_spec = importlib.util.spec_from_file_location("pack_mac_legacy", os.path.join(HERE, "打包Mac版.py"))
pack = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(pack)

# launch：唯一主可执行（CFBundleExecutable，Contents/MacOS）。引擎本体与全部
# 资源放 Contents/Resources（py2app/Electron 的标准布局：codesign 只把
# MacOS/Frameworks 当代码位置，Resources 按资源 seal——技能运行时里
# python3.12/dist-info 这类带点目录放 MacOS 会被当嵌套 bundle 拒签，实测
# 2026-12-12）。launch exec Resources 里的引擎，引擎按「exe 旁」锚定 cwd 到
# Resources，技能/组件 的相对路径解析不变；-config 指到 Application Support
# （可写状态与 .app 分离，整包替换更新不动用户数据）。desktopDefault 已注入
# 引擎，无需传 -desktop；"$@" 透传调试参数如 -browser。
LAUNCHER = """#!/bin/sh
# 坚祥数字助理 · macOS 启动器（桌面壳版）
set -e
DIR=$(cd "$(dirname "$0")" && pwd)
RES=$(cd "$DIR/../Resources" && pwd)
SUP="$HOME/Library/Application Support/坚祥数字助理"
mkdir -p "$SUP/data" "$SUP/工作区"
CFG="$SUP/config.json"
if [ ! -f "$CFG" ]; then
  cat > "$CFG" <<EOF
{
  "port": 8788,
  "bindHost": "127.0.0.1",
  "dataDir": "$SUP/data",
  "workspace": "$SUP/工作区"
}
EOF
fi
# cd 到引擎目录再 exec：cwd 确定性（与 main.go 的 cwd 锚定幂等），也从根上
# 避免「从含 go.mod 的目录启动 → 引擎按开发目录判定不锚定 → 相对路径
# （data/desktop.log 等）落到启动者 cwd」的边角（2026-12-12 装包实测踩中）。
cd "$RES"
exec "$RES/坚祥数字助理" -config "$CFG" "$@"
"""

INFO_PLIST = """<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleName</key><string>{name}</string>
  <key>CFBundleDisplayName</key><string>{name}</string>
  <key>CFBundleIdentifier</key><string>{bid}</string>
  <key>CFBundleExecutable</key><string>launch</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleVersion</key><string>{ver}</string>
  <key>CFBundleShortVersionString</key><string>{ver}</string>
  <key>CFBundleIconFile</key><string>app.icns</string>
  <key>LSMinimumSystemVersion</key><string>14.0</string>
  <key>NSHighResolutionCapable</key><true/>
  <key>NSHumanReadableCopyright</key><string>深圳坚祥科技</string>
  <!-- TCC 用途文案：首次授权弹窗给用户看的话术（内容按实际用途写清楚） -->
  <key>NSDesktopFolderUsageDescription</key><string>读取桌面上的文件需要访问桌面文件夹。</string>
  <key>NSDocumentsFolderUsageDescription</key><string>读取「文稿」里的文件需要访问文稿文件夹。</string>
  <key>NSDownloadsFolderUsageDescription</key><string>读取「下载」里的文件需要访问下载文件夹。</string>
  <key>NSMicrophoneUsageDescription</key><string>语音听写需要使用麦克风。</string>
</dict>
</plist>
"""

README = """坚祥数字助理 · macOS 桌面版（{ver}，{arch}）

一、怎么用
  双击「坚祥数字助理.app」：打开原生桌面窗口（内容与浏览器版同一套界面）。
  关闭窗口＝驻留托盘（菜单栏右上角的图标），进程与正在运行的任务继续：
    · 点托盘图标弹菜单：打开主界面 / 刷新界面 / 退出；
    · 整体退出只有托盘菜单「退出」一条路（Cmd+Q 与 Dock 退出不会杀掉会话）。
  界面里的链接在系统浏览器打开，主窗口不会被顶掉；窗口意外崩溃会自动恢复。
  调试需要浏览器形态时，终端运行：
    坚祥数字助理.app/Contents/MacOS/launch -browser

二、第一次使用的两项系统授权（同意一次即可，之后不再弹）
  · 语音听写：麦克风（系统按应用询问）；
  · 操作电脑：系统设置 → 隐私与安全性 → 辅助功能 + 屏幕录制，
    给「坚祥数字助理」打勾。没给授权时只能读窗口列表、点不动也截不了屏。
  · 文件夹访问（桌面/文稿/下载）按需弹授权，同意后本 bundle 不再重复询问。

三、数据放在哪
  ~/Library/Application Support/坚祥数字助理/
    config.json   配置（端口、工作区路径）
    data/         数据库、日志、桌面窗口位置记忆
    工作区/        默认工作目录
  想换位置：改 config.json 里的 dataDir / workspace。

四、这一版有什么
  对话、任务、技能（PDF/Office/OCR/下载/搜索等，随包 macOS Python 运行时）、
  组件（记忆/待办/会话标题/Git/站点平台/门户…）、本地语音听写（离线，
  sherpa-onnx + 模型随包）、「操作电脑」（Cua 驱动 mac 版）。
  桌面窗口内嵌系统 WebKit（WKWebView）；对话窗口右侧栏是内嵌浏览器面板
  （AI 与用户共用的同一面板：AI 的打开网页/点击/输入/滚动/读正文/跑 JS/
  截图九件工具直接驱动它）。远程形态（手机/外网接入）下右栏画面镜像暂不可用。
  提醒：引擎按「exe 旁」找资源，别单独把 Contents/Resources 里的文件挪出去。

五、签名
  本包为本地证书签名（Jianxiang Local Signing，自签）：本机/内网直接可用，且
  软件自动更新后系统授权（文件夹/辅助功能等）不需要重新给。分发给外部机器
  第一次打开时 Gatekeeper 可能拦，右键 → 打开 放行一次即可。要免拦正式分发
  需 Developer ID 签名 + 公证（打包参数 --identity 可传 Developer ID 名称，
  公证流程见脚本内 TODO）。

六、Intel Mac
  这个包是 {arch}。Intel 机器用 --arch amd64 另出一个（脚本支持）。
"""

# DMG 安装盘里的「安装说明.txt」（随卷分发给客户的第一眼文档）：
# 只讲安装与首次启动要过的事（放行/授权/数据位置），软件内功能的详细说明在
# .app Resources 里的 使用说明.txt 与仓库 打包/mac使用说明.md。
DMG_INSTALL_README = """坚祥数字助理 · macOS 桌面版安装说明（{ver}，{arch}）

【怎么安装】
  把「坚祥数字助理.app」拖进右边（或窗口里）的 Applications 文件夹。
  拖到其它有写权限的文件夹也可以直接双击使用（数据不依赖安装位置）。

【第一次打开被 Gatekeeper 拦下怎么办（未签名版）】
  本包没有 Apple Developer ID 签名与公证，第一次双击可能弹
  「无法打开…因为无法验证开发者」。两种放行办法任选其一：
    办法一（推荐）：在 Finder 里右键点「坚祥数字助理.app」→「打开」→ 再点「打开」；
    办法二（终端一条命令，路径按实际安装位置改）：
      xattr -dr com.apple.quarantine /Applications/坚祥数字助理.app

【第一次启动会弹的系统权限（同意一次即可）】
  · 麦克风——语音听写需要，弹窗点「好」即可；
  · 文件夹访问（桌面/文稿/下载…）——AI 读写文件需要，弹窗点「允许」；
    也可到 系统设置 → 隐私与安全性 → 文件与文件夹 给「坚祥数字助理」按需勾选；
  · 辅助功能 + 屏幕录制——「操作电脑」能力需要（AI 点按/输入其它软件、截屏）：
    到 系统设置 → 隐私与安全性 → 辅助功能 与 屏幕录制 给「坚祥数字助理」
    打勾（打完勾重启一次软件生效）。没给授权时软件其它功能不受影响，
    只是 AI 的「操作电脑」用不了。

【数据放在哪、怎么卸载】
  数据目录：~/Library/Application Support/坚祥数字助理/
    config.json 配置 / data 数据库与日志 / 工作区 默认工作目录
  卸载＝把 .app 拖进废纸篓，数据目录不会被删；想彻底清掉再手动删该目录。

【换端口 / 回浏览器形态】
  改端口：编辑上面数据目录里的 config.json 的 "port"（默认 8788）；
  浏览器形态（不开桌面窗口）：终端运行
    /Applications/坚祥数字助理.app/Contents/MacOS/launch -browser

【出问题看哪】
  日志：装在可写位置（如 ~/Applications）时在 .app 的
  Contents/Resources/data/desktop.log；装进 /Applications（只读）时日志文件
  不可写、不产生，且语音模型的首次自动拼装也会失败——建议装到
  ~/Applications，或把 .app 拷到用户可写目录后再用。
"""

# 最小包的使用说明（--minimal 随 .app Resources 分发）：口径是「先能用、后自动补重」。
# 轻组件随包（装完即用）；Python 技能运行时与语音组件启动后自动从更新源后台
# 下载安装（顶部传输进度条），全程零交互、装好即渐进可用。
README_MINIMAL = """坚祥数字助理 · macOS 桌面版·最小安装（{ver}，{arch}）

一、这是什么包
  最小安装版：引擎 + 完整界面一步到位（对话、任务、多会话、右栏内嵌浏览器
  面板、文件操作等核心能力，双击即用），并内置轻量组件（用户记忆、待办定时、
  Git 面板、会话标题等）。不带 Python 技能运行时与语音听写模型——下载量小、
  装得快，这两样启动后自动补。

二、启动后自动补齐（无需任何操作）
  软件启动后会自动从公司服务器下载安装缺失的组件，界面顶部一条传输进度条
  显示进度（Python 运行时 → 内置技能 → 语音组件，大的排后面）：
  · Python 运行时装好后，PDF / Office 文档 / OCR 等技能即可用；
  · 语音听写随后就绪。下载期间使用相关功能会提示「正在安装，稍后可用」。
  网络不通时自动重试；彻底失败才在进度条上给出原因。

三、怎么用（与完整版一致）
  双击「坚祥数字助理.app」打开原生桌面窗口；关闭窗口＝驻留托盘（菜单栏
  右上角图标），整体退出走托盘菜单「退出」。
  首次使用的系统授权（同意一次即可）：麦克风（听写用）、文件夹访问（AI
  读写文件用）按需弹窗；辅助功能 + 屏幕录制（操作电脑用）在 系统设置 →
  隐私与安全性 里给「坚祥数字助理」打勾。

四、数据放在哪（卸载不删数据）
  ~/Library/Application Support/坚祥数字助理/
    config.json 配置 / data 数据库与日志 / 工作区 默认工作目录
  自动补齐的运行时与组件落在数据目录里，不写进 .app。

五、升级到完整版
  从发布页下载完整版 dmg（坚祥数字助理-mac-<arch>-<版本>.dmg），同样拖进
  安装位置覆盖旧 .app 即可——数据目录不动，装上即得技能运行时、语音听写
  与操作电脑。
"""

# 最小包 dmg 里的安装说明：与完整版同一结构，但「这个包是什么、缺什么」
# 一眼讲清——最小包的第一要务是不让用户误以为功能坏了。
DMG_INSTALL_README_MINIMAL = """坚祥数字助理 · macOS 桌面版·最小安装（{ver}，{arch}）

【这是什么包】
  最小安装版：对话、任务、多会话、右栏浏览器面板与轻量组件开箱即用；不带
  Python 技能运行时与语音听写模型——启动后自动从公司服务器下载安装（顶部
  传输进度条），零操作。升级＝下载完整版 dmg 覆盖安装，数据不动。

【怎么安装】
  把「坚祥数字助理.app」拖进右边（或窗口里）的 Applications 文件夹，或拖到
  任意有写权限的文件夹（建议 ~/Applications：免密码、更新免提权、日志与
  模型可写）。也可以用发布页的一行命令安装脚本 install-mac.sh（自动下载
  本包并安装启动）。

【第一次打开被 Gatekeeper 拦下怎么办】
  本包没有 Apple Developer ID 签名与公证，第一次双击可能弹「无法打开…因为
  无法验证开发者」：
    办法一（推荐）：在 Finder 里右键点「坚祥数字助理.app」→「打开」→ 再点「打开」；
    办法二（终端一条命令，路径按实际安装位置改）：
      xattr -dr com.apple.quarantine ~/Applications/坚祥数字助理.app

【数据放在哪、怎么卸载】
  数据目录：~/Library/Application Support/坚祥数字助理/
  卸载＝把 .app 拖进废纸篓，数据目录不会被删。

【出问题看哪】
  日志：~/Library/Application Support/坚祥数字助理/data/（desktop.log 与按
  日期的服务日志）；装在可写位置时另有 .app 的
  Contents/Resources/data/desktop.log。
"""


# 签名身份（2026-12-13 定，详见 /Users/chuzu/Developer/mac-notes/mac-signing.md）：
# - 本地自签证书 Jianxiang Local Signing（CN=Jianxiang Local Signing,
#   O=Shenzhen Jianxiang Technology, OU=JXKJLOCAL1，有效期至 2036-12），身份放
#   专用钥匙串 ~/Library/Keychains/jx-signing.keychain-db；钥匙串密码存用户家
#   目录 600 权限文件 ~/.jx-signing/keychain-pass（不进仓库）。
# - 为什么推荐它：ad-hoc 的 designated requirement 绑 cdhash——每次重打包都算
#   新身份，TCC 授权（文件夹/辅助功能/屏幕录制）全部重弹；证书签名的 DR 绑
#   证书本身（OU/叶证书），换引擎二进制、出更新包后 DR 不变，TCC 授权理论
#   保留——这是无人值守自动更新的前提。
# - ⚠ 每张新私钥的首次使用需真人点一次系统弹窗（本人终端跑一次签名、输
#   钥匙串密码、点「始终允许」；2026-12-13 已完成）。点过之后 AI 无头会话
#   也能免弹直签——AI 自己点不了这个窗（Secure Input 拦合成输入，实测
#   2026-12-12），证书不可用/未授权时脚本自动回落 ad-hoc 并警告。
# - 证书丢了怎么办：私钥只在钥匙串里，建议本人导出 p12 备份到安全位置；真
#   丢了按 mac-signing.md 重签一张（OU 保持 JXKJLOCAL1 不变），但 DR 的 root
#   哈希会变 → 已发用户的 TCC 授权重置一次（每人再授权一遍）。
# - DR 稳定性已实测（2026-12-13）：同一 .app 证书签名两次，codesign -d -r-
#   输出逐字一致，DR = identifier + certificate root = H"74ed3bb…"（绑证书
#   不绑 cdhash），--verify --deep --strict 通过。TCC 按此 DR 匹配身份 →
#   整包更新后授权不重弹（端到端待真人装机确认一次）。
# - 首次启用已完成真人授权（2026-12-13，本人在终端点过「始终允许」）：
#   AI 无头会话的 codesign 已免弹直签（实测整包 --deep 20 秒签完）。


def make_dmg(app_dir, out_dmg, version, arch, readme_text):
    """hdiutil 出标准安装盘：.app + Applications 软链接 + 安装说明.txt。

    全用系统自带工具（ditto 保 bundle 的权限/元数据/xattr——拷签名后的 .app
    必须用它，cp -R 不保 xattr 可能弄脏 code seal；hdiutil UDZO 出压缩镜像），
    不引任何第三方打包工具。readme_text：完整版与最小包（--minimal）安装说明
    口径不同，由调用方传（DMG_INSTALL_README / DMG_INSTALL_README_MINIMAL）。
    """
    root = os.path.join(STAGE, "dmgroot")
    shutil.rmtree(root, ignore_errors=True)
    os.makedirs(root)
    run(["ditto", app_dir, os.path.join(root, APP_NAME + ".app")])
    os.symlink("/Applications", os.path.join(root, "Applications"))
    with open(os.path.join(root, "安装说明.txt"), "w", encoding="utf-8", newline="\n") as f:
        f.write(readme_text.format(ver=version, arch=arch))
    vol = f"{APP_NAME} {version}"
    run(["hdiutil", "create", "-volname", vol, "-srcfolder", root,
         "-format", "UDZO", "-ov", "-o", out_dmg])
    print(f"   {out_dmg}  {os.path.getsize(out_dmg) / 1e6:.1f} MB")


def run(cmd, **kw):
    print("+", " ".join(cmd) if isinstance(cmd, list) else cmd)
    r = subprocess.run(cmd, **kw)
    if r.returncode != 0:
        sys.exit(f"命令失败（{r.returncode}）：{cmd}")


def build_engine(arch, version, dst):
    """CGO=1 构建（ObjC 桥链接 Cocoa/WebKit）：只能本机/同架构 mac 跑。"""
    env = dict(os.environ, GOOS="darwin", GOARCH=arch, CGO_ENABLED="1",
               GOPROXY=os.environ.get("GOPROXY", "https://goproxy.cn,direct"))
    run(["go", "build", "-trimpath",
         "-ldflags", f"-s -w -X main.appVersion={version} -X main.desktopDefault=1",
         "-o", dst, "."], cwd=ROOT, env=env)


def _use_cn_pip_mirror():
    """本机直连 PyPI 慢（实测 10 kB/s 量级）：pip 走清华镜像（Windows 打包机
    上跑旧脚本不受影响——这个环境变量只设在本脚本进程内）。"""
    if "PIP_INDEX_URL" not in os.environ:
        os.environ["PIP_INDEX_URL"] = "https://pypi.tuna.tsinghua.edu.cn/simple"


def unlock_signing_keychain():
    """签名前解锁专用钥匙串并确认身份可见，返回 (可用, 原因)。

    钥匙串闲置约 5 分钟自动上锁（set-keychain-settings 需 GUI 授权改不了，实测
    2026-12-12），锁定时 find-identity 看不到身份、codesign 会弹系统确认窗——
    AI 无头会话应不了窗直接挂死，所以这里先解锁、看不到身份就回落 ad-hoc，
    绝不挂着等。密码读 ~/.jx-signing/keychain-pass（600，本人可读）。
    """
    kc = os.path.expanduser("~/Library/Keychains/jx-signing.keychain-db")
    pwfile = os.path.expanduser("~/.jx-signing/keychain-pass")
    if not os.path.exists(kc):
        return False, f"专用钥匙串不存在（{kc}）"
    if not os.path.exists(pwfile):
        return False, f"钥匙串密码文件缺失（{pwfile}，600 权限）"
    with open(pwfile) as f:
        pw = f.read().strip()
    r = subprocess.run(["security", "unlock-keychain", "-p", pw, kc],
                       capture_output=True, timeout=20)
    if r.returncode != 0:
        return False, "钥匙串解锁失败（密码文件与钥匙串不一致？）"
    r = subprocess.run(["security", "find-identity", "-p", "codesigning"],
                       capture_output=True, text=True, timeout=20)
    if "Jianxiang Local Signing" in r.stdout:
        return True, ""
    return False, "解锁后身份仍不可见（钥匙串异常，重跑打包前可 security find-identity 检查）"


def codesign_app(app_dir, identity):
    """逐个签 Mach-O + 根签名（不带 --deep）。

    --deep/根签名都会把 Contents/MacOS 子树下「带点目录」（python3.12、
    *.dist-info 等）误判为嵌套 bundle 拒签；资源放 Resources（见 LAUNCHER
    注释）+ 手动遍历 Mach-O 逐签是 py2app/Electron 一系的标准做法。
    identity 为证书身份时先解锁专用钥匙串（见 unlock_signing_keychain），
    不可用则回落 ad-hoc 并警告——宁可 ad-hoc 出包，不挂死等人工点窗。
    ad-hoc（-）下 TCC 按 cdhash 记账——换引擎二进制会重弹授权（engine
    静默更新在 mac 上不出，更新走整 .app 替换）。
    """
    sign = identity if identity else "-"
    if identity and identity != "-":
        ok, why = unlock_signing_keychain()
        if not ok:
            print(f"  ⚠ 证书身份不可用（{why}）——本次回落 ad-hoc 签名，"
                  f"TCC 授权会按新身份重弹；修复方法见脚本头部注释与 mac-notes/mac-signing.md")
            sign = "-"
    # 魔数按「文件头 4 字节」直接比对：小端 64/32 位（cf fa ed fe / ce fa ed fe，
    # thin arm64/x86_64 的常态——引擎与 python .so/.dylib 都是这形态）与大端
    # FAT（ca fe ba be，universal 二进制，cua-driver 这类）。
    # 旧写法 struct.pack(">I", 0xfeedfacf)＝fe ed fa cf，恰好只命中 FAT：thin
    # Mach-O 全部漏签，引擎靠链接器自动加的 linker-signed ad-hoc 侥幸能跑
    # （2026-12-12 真机装包实测发现，签名数 13＝cua(4)+lxml(9) 可对账）。
    magics = {b"\xcf\xfa\xed\xfe", b"\xce\xfa\xed\xfe",
              b"\xfe\xed\xfa\xce", b"\xfe\xed\xfa\xcf",
              b"\xca\xfe\xba\xbe"}

    def is_macho(p):
        try:
            with open(p, "rb") as f:
                return f.read(4) in magics
        except OSError:
            return False

    targets = []
    for dp, _, fs in os.walk(app_dir):
        for f in fs:
            p = os.path.join(dp, f)
            if not os.path.islink(p) and is_macho(p):
                targets.append(p)
    print(f"  逐个签名 {len(targets)} 个 Mach-O")
    for t in targets:
        run(["codesign", "--force", "--sign", sign, t])
    run(["codesign", "--force", "--sign", sign, app_dir])
    if sign != "-":
        # TODO（公证，配置 Apple Developer 凭据后接入）：
        #   xcrun notarytool submit <zip> --apple-id <id> --team-id <team> --password <app-specific-password>
        #   xcrun stapler staple <app_dir>
        # 公证后 Gatekeeper 免拦正式分发；TCC 授权绑 Team ID，整包更新也不重弹。
        print(f"  证书身份签名完成：{sign}（公证见 TODO，尚未执行）")
    else:
        print("  ad-hoc 签名完成")
    return sign  # 实际使用的身份（含回落后的 ad-hoc "-"），dmg 签名与 doctor 传参用


def zip_app_mac(app_dir, out_zip):
    """打 zip（mac 上打）：权限位与符号链接按本机真实文件系统记录。

    与旧脚本 zip_app 的差别：不需要 git index 兜底（那是给 Windows checkout
    丢 x 位/退化 symlink 用的）；mac 的 symlink 是真链接，用 readlink 取目标。
    """
    root_name = os.path.basename(app_dir)
    files = 0
    with zipfile.ZipFile(out_zip, "w", zipfile.ZIP_DEFLATED, compresslevel=6) as z:
        for dirpath, dirnames, filenames in os.walk(app_dir):
            rel_dir = os.path.relpath(dirpath, app_dir)
            arc_dir = root_name if rel_dir == "." else f"{root_name}/{rel_dir.replace(os.sep, '/')}"
            zi = zipfile.ZipInfo(arc_dir + "/")
            zi.external_attr = (0o40755 << 16) | 0x10
            zi.create_system = 3
            z.writestr(zi, b"")
            for fn in filenames:
                full = os.path.join(dirpath, fn)
                arc = f"{arc_dir}/{fn}"
                if os.path.islink(full):
                    zi = zipfile.ZipInfo(arc, date_time=time.localtime(os.path.getmtime(full))[:6])
                    zi.external_attr = 0o120777 << 16  # symlink 条目，内容=目标路径
                    zi.create_system = 3
                    z.writestr(zi, os.readlink(full))
                    files += 1
                    continue
                mode = 0o755 if os.access(full, os.X_OK) else 0o644
                zi = zipfile.ZipInfo(arc, date_time=time.localtime(os.path.getmtime(full))[:6])
                zi.external_attr = (0o100000 | mode) << 16
                zi.create_system = 3
                zi.compress_type = zipfile.ZIP_DEFLATED
                with open(full, "rb") as src, z.open(zi, "w") as dst:
                    shutil.copyfileobj(src, dst, 1024 * 256)
                files += 1
    return files


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--arch", default="arm64", choices=["arm64", "amd64"])
    ap.add_argument("--version", default=time.strftime("%Y%m%d") + "-1")
    ap.add_argument("--identity", default="Jianxiang Local Signing",
                    help="签名身份：缺省用本地自签证书 Jianxiang Local Signing"
                         "（不可用自动回落 ad-hoc）；传 - 强制 ad-hoc；"
                         "传 Developer ID 名称走正式签名")
    ap.add_argument("--no-sign", action="store_true",
                    help="跳过签名（调试用；注意默认开启的 doctor 会判未签包失败，需配合 --skip-doctor）")
    ap.add_argument("--no-dmg", action="store_true", help="不出 .dmg（只要 zip）")
    ap.add_argument("--skip-doctor", action="store_true",
                    help="跳过出包体检（不建议——漏签 Mach-O / 回落 ad-hoc / dmg 未签"
                         "不会被自动发现，见 doctor-mac.py 头部的事故记录）")
    ap.add_argument("--minimal", action="store_true",
                    help="出最小包：引擎 + 轻量组件（几十 KB~MB 级直接随包），"
                         "不带 Python 运行时与语音模型——启动后经热更通道自动下载补齐"
                         "（传输进度条，零交互）；产物名带 -minimal，doctor 按 --minimal 口径体检")
    args = ap.parse_args()

    app_dir = os.path.join(STAGE, f"{APP_NAME}.app")
    contents = os.path.join(app_dir, "Contents")
    macos = os.path.join(contents, "MacOS")   # 只放 launch（主可执行）
    res = os.path.join(contents, "Resources")  # 引擎 + 全部资源（codesign 资源区）
    print(f"== 清理 {STAGE}")
    shutil.rmtree(STAGE, ignore_errors=True)
    os.makedirs(macos)
    os.makedirs(res)

    print(f"== 编译引擎（darwin/{args.arch}，CGO 桌面壳，版本 {args.version}）")
    engine = os.path.join(res, APP_NAME)
    build_engine(args.arch, args.version, engine)
    os.chmod(engine, 0o755)
    print(f"   engine {os.path.getsize(engine) / 1e6:.1f} MB")

    print("== 组装资源")
    with open(os.path.join(contents, "Info.plist"), "w", encoding="utf-8", newline="\n") as f:
        f.write(INFO_PLIST.format(name=APP_NAME, bid=BUNDLE_ID, ver=args.version))
    launcher = os.path.join(macos, "launch")
    with open(launcher, "w", encoding="utf-8", newline="\n") as f:
        f.write(LAUNCHER)
    os.chmod(launcher, 0o755)
    with open(os.path.join(res, "使用说明.txt"), "w", encoding="utf-8", newline="\n") as f:
        f.write((README_MINIMAL if args.minimal else README).format(ver=args.version, arch=args.arch))
    pack.make_icns(os.path.join(res, "app.icns"))

    if args.minimal:
        # 最小包（「先能用、后补重」）：技能母本内嵌（SkillsDir 首次解析时释放到
        # DataDir）；轻组件（git-panel / user-memory / todo-scheduler 等几十 KB~
        # MB 级）直接随包装、装完即用；Python 运行时与语音组件走热更通道——
        # 启动后引擎按常规更新检查自动拉 runtime/组件块（顶部传输进度条），
        # 全程零交互。这里不摆 技能/ 内置组件/ 插件/：doctor 的 G 项按
        # --minimal 口径反向校验（组件/ 只认轻量集，voice 出现即失败）。
        print("== 最小包：技能母本内嵌；轻组件随包；运行时/语音走热更自举")
        pack.copy_components_minimal(os.path.join(res, "组件"))
        print("   组件/（轻量集）完成")
    else:
        pack.copy_skills(os.path.join(res, "技能"))
        print("   技能/ 完成")
        pack.copy_components(os.path.join(res, "组件"))
        print("   组件/ 完成")

        print("== 语音依赖（sherpa-onnx + numpy，mac wheel）")
        _use_cn_pip_mirror()
        pack.install_mac_pydeps(res, args.arch)
        print("== 操作电脑（Cua 驱动 mac 版）")
        try:
            pack.fetch_cua_driver_mac(os.path.join(res, "内置组件"))
        except (SystemExit, OSError, Exception) as e:
            # 本机直连 GitHub 常超时（release 下载 20KB/s 量级）：缺失只影响
            # 「操作电脑」能力，桌面壳与其余功能不受影响——警告后继续出包；
            # 驱动可用 curl 挂后台预下载到 打包/cache/（缓存命中后重跑即随包）。
            print(f"  ⚠ Cua 驱动下载失败（{e}）：本包不带「操作电脑」，"
                  "重跑打包前可用 curl 预下载到 打包/cache/ 后重试")
        plug = os.path.join(ROOT, "插件")
        if os.path.isdir(plug) and any(not e.startswith(".") for e in os.listdir(plug)):
            # .回收站 是插件运行时目录（本机 clone 的 插件/ 可能只剩它）：
            # 隐藏目录不进包。
            shutil.copytree(plug, os.path.join(res, "插件"), ignore=shutil.ignore_patterns(".*"))
            print("   插件/ 完成")
        else:
            print("   插件/ 无原件（跳过：只剩运行时隐藏目录时不进包）")

    total_mb = sum(os.path.getsize(os.path.join(dp, f)) for dp, _, fs in os.walk(app_dir) for f in fs) / 1e6
    print(f"== 未压缩 {total_mb:.1f} MB")

    used_sign = None
    if not args.no_sign:
        print("== 签名")
        used_sign = codesign_app(app_dir, args.identity)

    os.makedirs(OUTDIR, exist_ok=True)
    suffix = "-minimal" if args.minimal else ""
    out_zip = os.path.join(OUTDIR, f"{APP_NAME}-桌面-mac-{args.arch}-{args.version}{suffix}.zip")
    print(f"== 打 zip → {out_zip}")
    n = zip_app_mac(app_dir, out_zip)
    print(f"   {n} 个文件，{os.path.getsize(out_zip) / 1e6:.1f} MB")

    out_dmg = None
    if not args.no_dmg:
        out_dmg = os.path.join(OUTDIR, f"{APP_NAME}-mac-{args.arch}-{args.version}{suffix}.dmg")
        print(f"== 打 dmg → {out_dmg}")
        make_dmg(app_dir, out_dmg, args.version, args.arch,
                 DMG_INSTALL_README_MINIMAL if args.minimal else DMG_INSTALL_README)
        if used_sign:
            # dmg 本体也要签：app 签了 dmg 没签，用户从公网/陌生机器安装照样
            # 被拦（竞品 ZCode 3.1.2 事故）；实测签名后 hdiutil verify 仍通过
            # （签名嵌在 UDIF 保留区，不动 checksum，2026-12-13）。
            print("   dmg 签名")
            run(["codesign", "--force", "--sign", used_sign, out_dmg])

    if not args.skip_doctor:
        print("== 出包体检（doctor）")
        sys.stdout.flush()  # doctor 子进程直写 fd：先冲掉本进程缓冲，日志才不串行
        cmd = [sys.executable, os.path.join(HERE, "doctor-mac.py"), app_dir,
               "--version", args.version]
        if args.minimal:
            cmd += ["--minimal"]
        if out_dmg:
            cmd += ["--dmg", out_dmg]
        r = subprocess.run(cmd)
        if r.returncode != 0:
            sys.exit(f"出包体检未通过（doctor exit {r.returncode}）——失败项见上文输出；"
                     "修复后重跑打包；确要跳过用 --skip-doctor（不建议）")
    print("完成。")


if __name__ == "__main__":
    main()
