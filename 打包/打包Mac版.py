"""macOS 版打包（在 Windows 上交叉编译 + 组装 .app + 打 zip）。

用法（仓库根目录，用随包便携 Python）：
    技能/_runtime/python/python.exe 打包/打包Mac版.py [--arch arm64] [--version 20261208-1]

产物：打包/输出/坚祥数字助理-mac-<arch>-<version>.zip（解压即得 .app）

main 分支引擎形态（与 chrome-shell 分支的 Chrome 壳版区别，2026-12-08 对齐 main）：
  main 上没有 chrome_shell.go / browser_bundle.go（那套带 Chrome 内核的桌面壳
  留在 chrome-shell 分支），mac 引擎启动即起 HTTP 服务并用系统 `open` 拉默认
  浏览器显示界面（main.go darwin 分支）。所以本包是「引擎 + 系统浏览器」形态：
  启动器不传 -chrome（main 引擎不认识该参数，传了会直接报错退出），浏览器类
  工具在 mac 上用系统已装的 Chrome（browser_host 的 darwin 可执行体发现）。

设计要点（为什么是这么个结构）：
  * .app 里 Contents/MacOS/ 放引擎 + 资源（技能/ 组件/ 插件/）——引擎按「exe 旁」
    解析这些目录，放 Resources/ 下反而找不到（改了锚点会影响 Windows 形态）。
  * 可写状态（配置/数据库/工作区）一律由启动器指到
    ~/Library/Application Support/坚祥数字助理，.app 本体只读也能跑。
  * zip 用 zipfile 写，显式带 unix 权限位（0755/0644）——macOS 的「归档实用工具」
    认这个位；用 Compress-Archive 打出来的包丢了执行位，解压后双击没反应。
"""

import argparse
import os
import shutil
import subprocess
import sys
import tarfile
import time
import urllib.request
import zipfile

try:
    from PIL import Image, ImageDraw
except ImportError:  # 图标生成失败不阻塞出包
    Image = None

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.abspath(os.path.join(HERE, ".."))
STAGE = os.path.join(HERE, "stage-mac")
OUTDIR = os.path.join(HERE, "输出")
APP_NAME = "坚祥数字助理"
BUNDLE_ID = "com.jxkj.assistant"

# 技能目录里不进 mac 包的东西：Windows 便携运行时、用户技能、其余平台运行时。
# （_runtime 的平台裁剪在 copy_skills 里：只拷 macos/，python/（Windows 运行时）
# 天然不进 mac 包——反向裁剪早已有，不是缺口。）
SKILLS_SKIP_DIRS = {"user", "linux", "windows", "android", "android-arm64"}
# 组件里不进 mac 包的东西：Windows 侧 Chrome for Testing 内核（mac 上浏览器
# 工具走系统已装的 Chrome）、im-bridge（连接其他聊天软件：Go 编译的 Windows
# exe worker，mac/Linux 无对应产物，发版通道也不发它的组件块）、语音模型要带
# （离线听写）
COMPONENT_SKIP = {"browser", "im-bridge"}
# 最小包不随包的重资产组件（2026-12-13 用户口径：轻组件随包装、重资产走
# 热更通道后台补）：voice 含 ~153MB 语音模型，体积接近运行时块量级，走热更。
MINIMAL_COMPONENT_SKIP = {"browser", "voice", "im-bridge"}
# 组件里按平台剔掉的部分：voice/voicetype 是 Windows 的独立语音输入法（exe +
# WebView2 窗口，spawnVoiceType 只在 Windows 起），mac 上装进去只是死重量。
COMPONENT_SUB_SKIP = {os.path.join("voice", "voicetype")}

LAUNCHER = """#!/bin/sh
# 坚祥数字助理 · macOS 启动器
#
# 引擎与资源都在 Contents/MacOS（引擎按「exe 旁」找 技能/ 组件/ 内置组件/），
# 可写状态全部放 ~/Library/Application Support，所以 .app 放哪都能跑（包括
# /Applications 这种普通用户不可写的位置）。
# 引擎启动后在本机起服务并自动用系统默认浏览器打开界面（main 形态，无 -chrome）。
set -e
DIR=$(cd "$(dirname "$0")" && pwd)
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
cd "$DIR"
exec "$DIR/坚祥数字助理" -config "$CFG" "$@"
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
  <key>LSMinimumSystemVersion</key><string>11.0</string>
  <key>NSHighResolutionCapable</key><true/>
  <key>NSHumanReadableCopyright</key><string>深圳坚祥科技</string>
</dict>
</plist>
"""

README = """坚祥数字助理 · macOS 版（{ver}，{arch}）

一、先读这段（未签名）
  这个包**没有** Apple 开发者签名与公证（签名必须在 Mac 上做，需要开发者证书）。
  所以第一次打开会被 Gatekeeper 拦下，两种放行办法任选：
    1) 右键点「坚祥数字助理.app」→ 打开 → 再点「打开」；
    2) 终端执行（把路径换成实际位置）：
         xattr -dr com.apple.quarantine "/Applications/坚祥数字助理.app"
  内网/自用没问题的；要给客户发，先在一台 Mac 上签名公证（codesign + notarytool）。

二、界面在哪
  双击启动后，程序在本机起服务（127.0.0.1:8788）并自动用系统默认浏览器打开
  界面。窗口关了程序还在（服务驻留），再开一次 .app 或浏览器访问
  http://127.0.0.1:8788 即可回到界面。退出程序用界面左下角的退出入口。

三、数据放在哪
  ~/Library/Application Support/坚祥数字助理/
    config.json   配置（端口 8788、工作区路径）
    data/         数据库、日志
    工作区/        默认工作目录
  想换位置：改 config.json 里的 dataDir / workspace。

四、这一版有什么、没有什么
  有：对话、任务、技能（PDF/Office/OCR/下载/搜索等，随包 macOS Python 3.12 运行时）、
      组件（记忆/待办/会话标题/Git/站点平台/门户…）、本地语音听写（离线，
      sherpa-onnx + 模型随包）、「操作电脑」（Cua 驱动 mac 版）、
      浏览器类工具（用系统已装的 Chrome，没装 Chrome 时该类功能不可用）。
  没有：原生桌面窗口形态（Windows 版有 WebView2 桌面窗口；mac 这版界面走系统
      浏览器）；MD 查看器（Windows 专用 exe，没有 mac 版）；windows-mcp
      （Windows 专有，操作电脑只走 Cua）；托盘驻留。
  提醒：引擎是按「exe 旁」找资源的，别单独把 Contents/MacOS 里的文件挪出去。

四·补：两项系统授权（第一次用到时系统会弹，同意即可）
  · 语音听写：麦克风（浏览器录音用，系统会按应用询问）；
  · 操作电脑：系统设置 → 隐私与安全性 → 辅助功能 + 屏幕录制，给「坚祥数字助理」打勾。
    没给授权时只能读到窗口列表、点不动也截不了屏。

五、Intel Mac
  这个包是 {arch}。Intel 机器需要用 --arch amd64 重新出一个（脚本支持）。
"""


def run(cmd, **kw):
    print("+", " ".join(cmd) if isinstance(cmd, list) else cmd)
    r = subprocess.run(cmd, **kw)
    if r.returncode != 0:
        sys.exit(f"命令失败（{r.returncode}）：{cmd}")


def build_engine(arch, version, dst):
    env = dict(os.environ, GOOS="darwin", GOARCH=arch, CGO_ENABLED="0")
    run(["go", "build", "-trimpath",
         "-ldflags", f"-s -w -X main.appVersion={version}",
         "-o", dst, "."], cwd=ROOT, env=env)


def copy_skills(dst):
    """技能/：只要内置技能 + macOS 便携运行时。"""
    src = os.path.join(ROOT, "技能")
    os.makedirs(dst, exist_ok=True)
    for name in os.listdir(src):
        if name in SKILLS_SKIP_DIRS:
            continue
        s = os.path.join(src, name)
        d = os.path.join(dst, name)
        if name == "_runtime":
            os.makedirs(d, exist_ok=True)
            rt = os.path.join(s, "macos")
            if not os.path.isdir(rt):
                sys.exit("技能/_runtime/macos 缺失：mac 版的便携运行时必须随包")
            shutil.copytree(rt, os.path.join(d, "macos"))
            continue
        if os.path.isdir(s):
            shutil.copytree(s, d)
        else:
            shutil.copy2(s, d)


def copy_components(dst):
    """组件/：整套复制，剔除 mac 上没用的（Windows 内核、Windows 语音输入法）。"""
    src = os.path.join(ROOT, "组件")
    os.makedirs(dst, exist_ok=True)
    for name in os.listdir(src):
        if name in COMPONENT_SKIP:
            print(f"  跳过 组件/{name}")
            continue
        s = os.path.join(src, name)
        d = os.path.join(dst, name)
        if os.path.isdir(s):
            skip = [os.path.basename(x) for x in COMPONENT_SUB_SKIP if os.path.dirname(x) == name]
            if skip:
                print(f"  跳过 组件/{name}/{{{','.join(skip)}}}")
            shutil.copytree(s, d, ignore=shutil.ignore_patterns(*skip) if skip else None)
        else:
            shutil.copy2(s, d)


def copy_components_minimal(dst):
    """最小包的 组件/：轻组件（几十 KB ~ MB 级）随包装、装完即用；只有 voice
    （含 ~153MB 语音模型，体积接近运行时块量级）不随包，由热更通道后台补齐
    （引擎 applyComponentBlocks 补装 + 传输进度条上报）。"""
    src = os.path.join(ROOT, "组件")
    os.makedirs(dst, exist_ok=True)
    copied = []
    for name in os.listdir(src):
        if name in MINIMAL_COMPONENT_SKIP:
            continue
        s = os.path.join(src, name)
        d = os.path.join(dst, name)
        if os.path.isdir(s):
            shutil.copytree(s, d)
            copied.append(name)
        else:
            shutil.copy2(s, d)
    print(f"  轻组件随包 {len(copied)} 个：{', '.join(copied)}；voice 走热更补齐")


def mac_site_packages(macos):
    """mac 便携运行时的 site-packages 目录（python.org 布局）。"""
    return os.path.join(macos, "技能", "_runtime", "macos", "lib", "python3.12", "site-packages")


def install_mac_pydeps(macos, arch):
    """把语音听写缺的两个第三方包装进 mac 便携运行时：sherpa-onnx + numpy。

    为什么必须随包：asr_worker.py 在缺包时会「自愈」用 pip 联网装（清华镜像），
    但企业内网/离线机器装不上，听写就废了。这里在**打包机上**用 pip 的
    --platform/--python-version 取 mac 的 wheel（纯二进制包，解包即用，不需要
    在 Windows 上跑 mac 的 Python）。

    版本跟 Windows 侧基线对齐：sherpa-onnx 1.13.8 + numpy 2.5.4（与
    技能/_runtime/python 里装的是同一条版本线；asr_worker.py 自愈装的同版本——
    2.x 的 onnxruntime API 与识别链路不配套，2026-11-14 实测新版预热即崩
    "API version [28] not available"）。
    仓库基线（技能/_runtime/macos，随 git 分发，2026-12-12 起已带这两个包）拷进
    stage 后这里检测到即跳过——打包不依赖网络；基线被裁剪时才回退 pip 现装。
    """
    sp = mac_site_packages(macos)
    os.makedirs(sp, exist_ok=True)
    want = {"sherpa_onnx": "1.13.8", "sherpa_onnx_core": "1.13.8", "numpy": "2.5.4"}
    found = {}
    for name in os.listdir(sp) if os.path.isdir(sp) else []:
        for pkg, ver in want.items():
            if name == f"{pkg}-{ver}.dist-info":
                found[pkg] = ver
    if found == want:
        print("   运行时基线已带 sherpa-onnx 1.13.8 + numpy 2.5.4，跳过 pip")
        return
    py = os.path.join(ROOT, "技能", "_runtime", "python", "python.exe")
    if not os.path.exists(py) or not os.access(py, os.X_OK):
        py = sys.executable  # 在 mac/linux 上跑本脚本时（Windows checkout 的 python.exe 不可执行）
    plat = "macosx_11_0_arm64" if arch == "arm64" else "macosx_10_15_x86_64"
    run([py, "-m", "pip", "install", "--target", sp,
         "--platform", plat, "--python-version", "3.12",
         "--only-binary=:all:", "--upgrade", "--no-warn-script-location",
         "sherpa-onnx==1.13.8", "numpy==2.5.4"])


# Cua 驱动（操作电脑）的 mac 版：同一份 Rust 工程的多平台构建（crates/platform-macos），
# 上游按 darwin-universal 出二进制。Windows 包里放的是 cua-driver.exe（随仓库），
# mac 包在这里从上游 release 取（不进仓库：仓库不该背一份 44MB 的二进制）。
CUA_DRIVER_VER = "0.59.5"
CUA_DRIVER_URL = ("https://github.com/trycua/cua/releases/download/cua-driver-rs-v{v}/"
                  "cua-driver-rs-{v}-darwin-universal-binary.tar.gz")


def fetch_cua_driver_mac(dst):
    """下载 Cua 驱动的 darwin 通用二进制，放进 stage 的内置组件/cua-driver/。

    产物名不带 .exe（resolveCuaDriver 按 GOOS 取名）。第一次点「操作电脑」时
    macOS 会要「辅助功能 + 屏幕录制」两项授权，用户在系统设置里给一次即可。
    下载缓存留 打包/cache（.gitignore 里已忽略此目录）。
    """
    cache = os.path.join(HERE, "cache")
    os.makedirs(cache, exist_ok=True)
    url = CUA_DRIVER_URL.format(v=CUA_DRIVER_VER)
    tgz = os.path.join(cache, os.path.basename(url))
    if not os.path.exists(tgz):
        print(f"   下载 {url}")
        with urllib.request.urlopen(url, timeout=180) as r, open(tgz, "wb") as f:
            shutil.copyfileobj(r, f)
    out = os.path.join(dst, "cua-driver")
    os.makedirs(out, exist_ok=True)
    # 整包解开：CLI 不是静态链接，同目录要带 libcua_driver_sdk.dylib（还有
    # cua_driver_node_runtime.node 与光标主题）——只拷一个可执行文件会在 mac 上
    # 报 dyld: Library not loaded。权限位按压缩包里的记（0755/0644）。
    with tarfile.open(tgz) as tf:
        for m in tf.getmembers():
            if not m.isfile():
                continue
            base = os.path.basename(m.name)
            if not base or base.startswith("."):
                continue
            dest = os.path.join(out, base)
            with open(dest, "wb") as f:
                f.write(tf.extractfile(m).read())
            os.chmod(dest, 0o755 if m.mode & 0x111 else 0o644)
    want = os.path.join(out, "cua-driver")
    if not os.path.exists(want):
        sys.exit(f"从 {tgz} 里没找到 cua-driver 可执行文件")
    # 许可与第三方声明跟 Windows 包同一份（仓库里那份），合规口径一致
    src = os.path.join(ROOT, "内置组件", "cua-driver")
    for f in ("LICENSE", "THIRD_PARTY_NOTICES.md"):
        p = os.path.join(src, f)
        if os.path.exists(p):
            shutil.copy2(p, os.path.join(out, f))
    total = sum(os.path.getsize(os.path.join(out, f)) for f in os.listdir(out)) / 1e6
    print(f"   cua-driver {CUA_DRIVER_VER} (darwin universal) {os.path.getsize(want) / 1e6:.1f} MB，"
          f"整目录 {total:.1f} MB（含 dylib）")


def make_icns(dst):
    """由 web/logo.png 生成 .icns（白瓷片 + 圆角，跟 Windows 壳的 favicon 同一张）。"""
    if Image is None:
        print("  PIL 不可用，跳过图标")
        return
    logo_path = os.path.join(ROOT, "web", "logo.png")
    if not os.path.exists(logo_path):
        print("  web/logo.png 不存在，跳过图标")
        return
    size = 1024
    logo = Image.open(logo_path).convert("RGBA")
    side = max(logo.size)
    canvas = Image.new("RGBA", (side, side), (0, 0, 0, 0))
    canvas.paste(logo, ((side - logo.width) // 2, (side - logo.height) // 2))
    tile = Image.new("RGBA", (size, size), (255, 255, 255, 255))
    mask = Image.new("L", (size, size), 0)
    ImageDraw.Draw(mask).rounded_rectangle([0, 0, size - 1, size - 1], radius=size // 6, fill=255)
    tile.putalpha(mask)
    ImageDraw.Draw(tile).rounded_rectangle([0, 0, size - 1, size - 1], radius=size // 6,
                                          outline=(222, 226, 233, 255), width=size // 40)
    inner = canvas.resize((int(size * 0.62), int(size * 0.62)), Image.LANCZOS)
    tile.alpha_composite(inner, ((size - inner.width) // 2, (size - inner.height) // 2))

    import io
    import struct
    # icns 容器：每种尺寸一个 PNG 条目（macOS 10.7+ 认 PNG 条目）
    entries = [("ic11", 32), ("ic12", 64), ("ic07", 128), ("ic13", 256),
               ("ic08", 256), ("ic14", 512), ("ic09", 512)]
    blobs = []
    for typ, px in entries:
        buf = io.BytesIO()
        tile.resize((px, px), Image.LANCZOS).save(buf, format="PNG")
        data = buf.getvalue()
        blobs.append((typ, data))
    total = 8 + sum(8 + len(d) for _, d in blobs)
    with open(dst, "wb") as f:
        f.write(b"icns" + struct.pack(">I", total))
        for typ, data in blobs:
            f.write(typ.encode("ascii") + struct.pack(">I", 8 + len(data)) + data)
    print(f"  图标 {os.path.basename(dst)} {os.path.getsize(dst)} B")


def git_file_modes():
    """git index 里的 (path → mode)：100644 / 100755 / 120000（symlink）。

    为什么需要：Windows checkout 把符号链接退化成「内容为目标路径」的普通小
    文件、丢掉全部执行位——mac 包必须靠 git 记录在 zip 里还原真实形态（引擎
    unzip() 与 macOS「归档实用工具」都认 zip 记录的权限位与符号链接条目：
    技能/_runtime/macos/bin/python3 本是 → python3.12 的链接，退化文件直接
    让 darwinPythonExe 命中一个执行不了的 10 字节文本，技能运行时装配即败）。
    core.quotepath=off 拿未转义的原路径。
    """
    try:
        out = subprocess.run(
            ["git", "-C", ROOT, "-c", "core.quotepath=off", "ls-files", "-s"],
            capture_output=True, check=True).stdout.decode("utf-8")
    except Exception as e:
        print(f"  git ls-files 失败（{e}），zip 权限位退回显式名单判断")
        return {}
    modes = {}
    for line in out.splitlines():
        meta, tab, path = line.partition("\t")
        if not tab or not path:
            continue
        modes[path] = meta.split()[0]
    return modes


def zip_app(app_dir, out_zip):
    """打 zip：带 unix 权限位（0755 可执行 / 0644 普通 / 040755 目录 / symlink 条目）。

    权限位与符号链接以 git index 为准（Windows checkout 丢 x 位、symlink 退化）；
    stage 里 git 之外的东西（pip 解包的 wheel、cua-driver、图标）退回显式名单 +
    文件系统 x 位判断。
    """
    git_modes = git_file_modes()
    root_name = os.path.basename(app_dir)
    macos_root = os.path.join(app_dir, "Contents", "MacOS")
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
                # git 路径映射：stage 的 技能/ 组件/ 插件/ 都拷在 Contents/MacOS/
                # 之下，相对它的路径即仓库里的源路径（引擎本体不在 git，走名单兜底）
                try:
                    rel_git = os.path.relpath(full, macos_root).replace(os.sep, "/")
                    gm = git_modes.get(rel_git)
                except ValueError:
                    gm = None
                if gm == "120000":
                    # git 符号链接：条目类型 S_IFLNK、内容=目标路径（Windows
                    # checkout 的退化文件内容恰好就是目标路径）。
                    with open(full, "rb") as f:
                        target = f.read()
                    zi = zipfile.ZipInfo(arc, date_time=time.localtime(os.path.getmtime(full))[:6])
                    zi.external_attr = 0o120777 << 16
                    zi.create_system = 3
                    zi.compress_type = zipfile.ZIP_DEFLATED
                    z.writestr(zi, target)
                    files += 1
                    continue
                if gm == "100755":
                    mode = 0o755
                elif gm == "100644":
                    mode = 0o644
                else:
                    # 可执行位按「文件系统上真的带 x 位」判：launch、引擎、cua-driver
                    # 这些必须是 0755，否则解压后双击/拉起直接 Permission denied。
                    # Windows 上没有 x 位（os.access 对 .exe 之类恒真、对无扩展名恒假），
                    # 所以显式名单 + x 位判断两条都留着。
                    mode = 0o755 if (fn in ("launch", APP_NAME, "cua-driver")
                                     or fn.endswith(".sh")
                                     or (os.name != "nt" and os.access(full, os.X_OK))) else 0o644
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
    args = ap.parse_args()

    app_dir = os.path.join(STAGE, f"{APP_NAME}.app")
    contents = os.path.join(app_dir, "Contents")
    macos = os.path.join(contents, "MacOS")
    res = os.path.join(contents, "Resources")
    print(f"== 清理 {STAGE}")
    shutil.rmtree(STAGE, ignore_errors=True)
    os.makedirs(macos)
    os.makedirs(res)

    print(f"== 编译引擎（darwin/{args.arch}，版本 {args.version}）")
    engine = os.path.join(macos, APP_NAME)
    build_engine(args.arch, args.version, engine)
    print(f"   engine {os.path.getsize(engine) / 1e6:.1f} MB")

    print("== 组装资源")
    with open(os.path.join(contents, "Info.plist"), "w", encoding="utf-8", newline="\n") as f:
        f.write(INFO_PLIST.format(name=APP_NAME, bid=BUNDLE_ID, ver=args.version))
    launcher = os.path.join(macos, "launch")
    with open(launcher, "w", encoding="utf-8", newline="\n") as f:
        f.write(LAUNCHER)
    os.chmod(launcher, 0o755)  # Windows 上没意义，Linux/mac 上跑本脚本时有用
    with open(os.path.join(res, "使用说明.txt"), "w", encoding="utf-8", newline="\n") as f:
        f.write(README.format(ver=args.version, arch=args.arch))
    make_icns(os.path.join(res, "app.icns"))

    copy_skills(os.path.join(macos, "技能"))
    print("   技能/ 完成")
    copy_components(os.path.join(macos, "组件"))
    print("   组件/ 完成")

    print("== 语音依赖（sherpa-onnx + numpy，mac wheel）")
    install_mac_pydeps(macos, args.arch)
    print("== 操作电脑（Cua 驱动 mac 版）")
    fetch_cua_driver_mac(os.path.join(macos, "内置组件"))
    plug = os.path.join(ROOT, "插件")
    if os.path.isdir(plug):
        shutil.copytree(plug, os.path.join(macos, "插件"))
        print("   插件/ 完成")

    total_mb = sum(os.path.getsize(os.path.join(dp, f)) for dp, _, fs in os.walk(app_dir) for f in fs) / 1e6
    print(f"== 未压缩 {total_mb:.1f} MB")

    os.makedirs(OUTDIR, exist_ok=True)
    out_zip = os.path.join(OUTDIR, f"{APP_NAME}-mac-{args.arch}-{args.version}.zip")
    print(f"== 打 zip → {out_zip}")
    n = zip_app(app_dir, out_zip)
    print(f"   {n} 个文件，{os.path.getsize(out_zip) / 1e6:.1f} MB")
    print("完成。")


if __name__ == "__main__":
    main()
