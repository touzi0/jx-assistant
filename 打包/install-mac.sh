#!/bin/bash
# 坚祥数字助理 · macOS 一行命令安装器（最小包）
# ─────────────────────────────────────────────────────────────────
# 用法（终端粘贴一条命令，几十秒装好并启动）：
#   curl -fsSL <本脚本在 Gitea Release 的直链> | bash /dev/stdin
# 或下载后带参数运行：
#   bash install-mac.sh --url <最小包 dmg/zip 直链> [--version <版本>]
#                        [--dir <安装目录>] [--no-launch] [--sha256 <校验和>]
#
# 参数：
#   --url       最小包直链（dmg 或 zip；缺省用下方 DEFAULT_URL，随发布更新）
#   --version   包版本号（仅用于安装过程显示与日志，不校验）
#   --dir       安装目录（默认 ~/Applications；/Applications 需要管理员密码，
#               脚本不提权，权限不足会给出可读提示）
#   --no-launch 装完不启动
#   --sha256    可选：下载完成后的 sha256 校验（shasum -a 256）
#
# 为什么默认装 ~/Applications（用户目录）：
#   · 不需要管理员密码——一行命令无人值守装完；
#   · 整包替换式更新不需要提权；
#   · .app 可写——引擎的桌面日志、语音模型拼回等「写 .app 内部」的功能
#     在只读的 /Applications 下会缺（见发行说明的已知限制）。
#
# 兼容性：macOS 自带 bash 3.2、curl、ditto、hdiutil、shasum——零外部依赖
# （不用 jq/wget/brew）。幂等：重复执行＝覆盖安装，不报错；安装前温和退出
# 正在运行的旧实例（只匹配本安装路径，不动别的安装位置）。
#
# 下载策略：先探测服务端 Range 支持（curl 请求 1 字节看是否回 206），
# 支持则 4 段并发下载（对 60MB 包明显提速）、失败任一段立即报错清理；
# 不支持则自动退回单线程（curl 自带进度条）。

# 默认下载地址：由发布流程随每个最小包更新（--url 可覆盖）
# 当前指向：mac-20261216-1（20261216-1 最小包，18.0 MB，含轻量组件；本版含
# mac 操作录制器与浏览器三缺口修复：远程画面镜像 / 只读运行时兜底 / ClickAt 越界校验）
DEFAULT_URL="https://jxaizz.com:3000/admin/jx-assistant/releases/download/mac-20261216-1/%E5%9D%9A%E7%A5%A5%E6%95%B0%E5%AD%97%E5%8A%A9%E7%90%86-mac-arm64-20261216-1-minimal.dmg"

# ── 基础设施 ─────────────────────────────────────────────────────
PKG_NAME="坚祥数字助理"
URL=""; VERSION=""; DIR="$HOME/Applications"; SHA256=""; LAUNCH=1

say()  { printf '%s\n' "$*"; }
die()  { printf '❌ %s\n' "$*" >&2; exit 1; }
step() { printf '\n==> %s\n' "$*"; }

while [ $# -gt 0 ]; do
  case "$1" in
    --url)     [ $# -ge 2 ] || die "--url 缺参数"; URL="$2"; shift 2 ;;
    --version) [ $# -ge 2 ] || die "--version 缺参数"; VERSION="$2"; shift 2 ;;
    --dir)     [ $# -ge 2 ] || die "--dir 缺参数"; DIR="$2"; shift 2 ;;
    --sha256)  [ $# -ge 2 ] || die "--sha256 缺参数"; SHA256="$2"; shift 2 ;;
    --no-launch) LAUNCH=0; shift ;;
    -h|--help) sed -n '2,30p' "$0" 2>/dev/null || true; exit 0 ;;
    *) die "未知参数：$1（--help 看用法）" ;;
  esac
done

# 管道执行（bash /dev/stdin）时 $0 不可读，--help 分支已兜底；继续主流程

# ── 1. 系统检查 ──────────────────────────────────────────────────
step "检查系统"
[ "$(uname -s)" = "Darwin" ] || die "只能在 macOS 上运行（当前：$(uname -s)）"
OS_VER=$(sw_vers -productVersion)
OS_MAJOR=$(printf '%s' "$OS_VER" | cut -d. -f1)
[ "$OS_MAJOR" -ge 14 ] || die "需要 macOS 14 (Sonoma) 或更高版本；当前系统 $OS_VER"
ARCH=$(uname -m)
[ "$ARCH" = "arm64" ] || die "这个包是 Apple 芯片（arm64）版；本机架构 $ARCH，请到发布页找 Intel (amd64) 版"
[ -n "$URL" ] || URL="$DEFAULT_URL"
[ -n "$URL" ] || die "未指定包地址：--url <dmg/zip 直链>（或发布时更新脚本内 DEFAULT_URL）"
[ -n "$DIR" ] || DIR="$HOME/Applications"
say "系统：macOS $OS_VER · $ARCH ✔"

# ── 2. 下载（分段并发，支持 Range 才并发） ─────────────────────
step "下载安装包"
[ -n "$VERSION" ] && say "版本：$VERSION"
TMP=$(mktemp -d "${TMPDIR:-/tmp}/jx-install.XXXXXX") || die "建临时目录失败"
MNT=""
cleanup() {
  [ -n "$MNT" ] && hdiutil detach "$MNT" -quiet 2>/dev/null
  [ -n "$TMP" ] && rm -rf "$TMP"
}
trap cleanup EXIT

DL_START=$(date +%s)

# 探测：真实发一个 1 字节的 Range GET（0-0 + --max-filesize 防不支持的服务器
# 回 200 全量把整个包拉下来）——回 206 即支持分段。不能用 HEAD 看
# Accept-Ranges 头：实测 Gitea 的 HEAD 不宣告该头、GET Range 却真实支持
# （2026-12-13，靠 HEAD 判定会误退单线程）。总大小另用 HEAD 的
# Content-Length（可靠且零流量）。
PROBE_CODE=$(curl -sL -r 0-0 --max-filesize 4096 --connect-timeout 15 --max-time 30 \
  -o /dev/null -w '%{http_code}' "$URL" 2>/dev/null)
case "$PROBE_CODE" in
  206) RANGE_OK=1 ;;
  *)   RANGE_OK=0 ;;
esac
HEADERS=$(curl -sIL --connect-timeout 15 --max-time 30 "$URL")
TOTAL=$(printf '%s' "$HEADERS" | tr -d '\r' | awk 'tolower($1)=="content-length:"{print $2}' | tail -n 1)
case "$TOTAL" in ''|*[!0-9]*) TOTAL='' ;; esac

# 文件名从 URL 取（剥 query；后缀决定 dmg 挂载还是 zip 解压）
FNAME=${URL%%\?*}; FNAME=${FNAME##*/}
[ -n "$FNAME" ] || FNAME="pkg.bin"
PKG="$TMP/$FNAME"

if [ "$RANGE_OK" = "1" ] && [ -n "$TOTAL" ] && [ "$TOTAL" -gt 65536 ]; then
  # 4 段并发：每段独立 curl（--max-filesize 防服务端头说支持、实际回 200 全量
  # 把 4 倍流量拉下来），成功打 .ok、失败打 .fail；主循环轮询进度
  N=4
  SEG=$(( (TOTAL + N - 1) / N ))
  say "服务端支持断点续传（HTTP 206）：$N 段并发下载（共 $(( TOTAL / 1048576 )) MB）"
  i=0
  while [ $i -lt $N ]; do
    S=$(( i * SEG )); E=$(( S + SEG - 1 ))
    [ $E -ge $TOTAL ] && E=$(( TOTAL - 1 ))
    ( curl -sfL -r "$S-$E" --connect-timeout 15 --max-filesize $SEG \
        --speed-limit 2048 --speed-time 90 \
        -o "$TMP/part$i" "$URL" && touch "$TMP/part$i.ok" || touch "$TMP/part$i.fail" ) &
    i=$(( i + 1 ))
  done
  # 轮询进度（百分比 = 各段已落盘字节 / 总量；任一段失败立即中止）
  while :; do
    FAIL=0; OKN=0; DONE_B=0
    i=0
    while [ $i -lt $N ]; do
      [ -f "$TMP/part$i.fail" ] && FAIL=1
      [ -f "$TMP/part$i.ok" ] && OKN=$(( OKN + 1 ))
      SZ=0
      [ -f "$TMP/part$i" ] && SZ=$(stat -f %z "$TMP/part$i" 2>/dev/null || echo 0)
      DONE_B=$(( DONE_B + SZ ))
      i=$(( i + 1 ))
    done
    [ $FAIL -eq 1 ] && break
    [ $OKN -eq $N ] && break
    PCT=$(( DONE_B * 100 / TOTAL ))
    printf '\r  ⬇  %3d%%  %d.%02d / %d.%02d MB（%d/4 段完成）' \
      "$PCT" $(( DONE_B / 1048576 )) $(( (DONE_B % 1048576) * 100 / 1048576 )) \
      $(( TOTAL / 1048576 )) $(( (TOTAL % 1048576) * 100 / 1048576 )) "$OKN"
    sleep 0.5
  done
  printf '\n'
  # 收尸：某段失败时其余段可能还在下载，终止孤儿任务再 wait（防 exit 后
  # 残留 curl 继续耗流量）
  for P in $(jobs -p); do kill "$P" 2>/dev/null; done
  wait
  i=0
  while [ $i -lt $N ]; do
    [ -f "$TMP/part$i.fail" ] && die "下载失败：第 $(( i + 1 ))/$N 段未完成（网络中断或服务端不支持分段）。临时文件已清理，可直接重跑本命令"
    i=$(( i + 1 ))
  done
  cat "$TMP"/part0 "$TMP"/part1 "$TMP"/part2 "$TMP"/part3 > "$PKG" || die "拼接下载分片失败"
  GOT=$(stat -f %z "$PKG")
  [ "$GOT" = "$TOTAL" ] || die "下载大小不符（收到 $GOT，应为 $TOTAL）——请重跑"
else
  say "服务端不支持断点续传（探测码 ${PROBE_CODE:-无}）：单线程下载"
  curl -fL --progress-bar --connect-timeout 15 --speed-limit 2048 --speed-time 90 \
    -o "$PKG" "$URL" || die "下载失败（网络中断？）。临时文件已清理，可直接重跑本命令"
fi
DL_END=$(date +%s)
if [ -n "$TOTAL" ]; then
  say "下载完成：$(( TOTAL / 1048576 )) MB，耗时 $(( DL_END - DL_START )) 秒"
else
  say "下载完成，耗时 $(( DL_END - DL_START )) 秒"
fi

if [ -n "$SHA256" ]; then
  step "校验 sha256"
  GOT_SHA=$(shasum -a 256 "$PKG" | awk '{print $1}')
  [ "$GOT_SHA" = "$SHA256" ] || die "sha256 校验不符（期望 $SHA256，实际 $GOT_SHA）——请勿使用，重跑或联系发布方"
  say "sha256 校验通过 ✔"
fi

# ── 3. 挂载 / 解压，取出 .app ────────────────────────────────────
step "解包安装包"
case "$FNAME" in
  *.zip)
    ditto -x -k "$PKG" "$TMP/unz" || die "解压 zip 失败（文件损坏？请重跑）"
    SRC="$TMP/unz/$PKG_NAME.app" ;;
  *)
    MNT=$(hdiutil attach -nobrowse -readonly "$PKG" | tail -n 1 | awk -F '\t' '{print $NF}')
    [ -n "$MNT" ] && [ -d "$MNT/$PKG_NAME.app" ] || die "挂载后找不到 $PKG_NAME.app（包结构异常或 dmg 损坏，请重跑）"
    SRC="$MNT/$PKG_NAME.app" ;;
esac
[ -n "$SRC" ] && [ -d "$SRC" ] || die "包里没有 $PKG_NAME.app（$SRC）"

# ── 4. 安装（幂等：覆盖旧版） ───────────────────────────────────
step "安装到 $DIR"
TARGET="$DIR/$PKG_NAME.app"
mkdir -p "$DIR" 2>/dev/null || die "安装目录建不了：$DIR（/Applications 需要管理员权限——推荐默认的 ~/Applications，免密码）"

# 旧实例在跑：只匹配本安装路径的进程（绝不动其它安装位置），温和退出后等收口
if pgrep -f "$TARGET" >/dev/null 2>&1; then
  say "检测到正在运行的旧实例，先请它退出…"
  pkill -f "$TARGET" 2>/dev/null
  W=0
  while pgrep -f "$TARGET" >/dev/null 2>&1 && [ $W -lt 50 ]; do
    sleep 0.2; W=$(( W + 1 ))
  done
  pgrep -f "$TARGET" >/dev/null 2>&1 && die "旧实例 10 秒内未退出（可能有任务在收口）——请手动退出后重跑"
fi

rm -rf "$TARGET" 2>/dev/null || die "旧版删除失败：$TARGET（目录权限不足？推荐 ~/Applications）"
ditto "$SRC" "$TARGET" || die "拷贝 .app 失败（磁盘空间不足？）"
say "已安装：$TARGET"

# Gatekeeper：本包为本地证书签名、未经 Apple 公证，清掉隔离属性免右键放行
xattr -dr com.apple.quarantine "$TARGET" 2>/dev/null
say "已清除 quarantine 隔离属性（Gatekeeper 免右键放行）"

# ── 5. 启动 ─────────────────────────────────────────────────────
if [ $LAUNCH -eq 1 ]; then
  step "启动 $PKG_NAME"
  open "$TARGET" || die "启动失败：open $TARGET（可手动双击打开）"
  say "已启动 🎉 首次启动会生成配置与数据目录："
  say "    ~/Library/Application Support/坚祥数字助理/"
else
  say "已按 --no-launch 跳过启动；手动打开：open \"$TARGET\""
fi
say "完成（总耗时 $(( $(date +%s) - DL_START )) 秒）。最小包含核心功能与轻量组件；"
say "    Python 技能运行时与语音听写启动后会自动从服务器下载安装（零操作），"
say "    界面顶部传输进度条可见进度。完整能力也可随时用完整版 dmg 覆盖安装。"
