#!/usr/bin/env python3
"""macOS 出包体检（doctor）：对打出来的 .app（可选 .dmg）逐项验证签名与包结构，
任何一项硬失败即非零退出并明确报出是哪一项——「包到底签没签对」不再靠人记得手动检查。

用法：
    python3 doctor-mac.py <xxx.app> [--dmg xxx.dmg] [--version 20261213-4] [--json]
                           [--minimal]

    --json   给 CI/自动化用：只在 stdout 输出一份结构化 JSON（人读报告不打印）
    --dmg    同时体检安装盘（hdiutil 完整性 + 签名状态）
    --version  期望版本号：与 Info.plist 的 CFBundleShortVersionString /
             CFBundleVersion 比对（引擎二进制没有 --version 命令行参数，
             Go flag 包未定义该 flag，实测 2026-12-13——版本口径只能用 plist）
    --minimal 最小包口径：技能/内置组件/插件 不随包是**预期**（G 项校验）；组件/
             只带轻量集（voice 等重资产走热更通道，出现即失败）。G 项的反向确认
             它们确实不在——打错参数把重资产塞进了最小包在这里拦住。

退出码：0=全部通过；1=存在硬失败项（附失败清单）；2=用法/参数错误。

────────────────────────────────────────────────────────────────
为什么不信 spctl（只作信息项，绝不作通过判据）：

  1. spctl 的 Gatekeeper 评估可能联网向 Apple 取票（ticket），在线评估通过会
     掩盖本地签名的问题——签在包上的东西到底对不对，spctl 说了不算；
  2. 本包用本地自签证书（Jianxiang Local Signing），不受信证书链本来就会被
     spctl 拒（评估的是「Apple 认不认」，不是「签没签对」）；且本机 Gatekeeper
     被禁用时 spctl 输出 override=security disabled，毫无判断力（实测 2026-12-13）。
  所以签名有效性只认本地校验：codesign --verify（码完整性）+ -dvvv 的嵌入证书
  身份。spctl 结果仅展示，帮人眼判断「Gatekeeper 视角」而已。

为什么必须逐 Mach-O 检查（而不是只跑 codesign --verify --deep）：

  --deep 验的是 bundle 结构一致性：根 seal 记录的是「打包那一刻」的资源状态——
  如果某个 Resources 里的 .so/.dylib 打包时就漏签，seal 记下的就是未签状态，
  --deep 照样通过；MacOS/Frameworks 之外的独立 Mach-O 有没有合格签名，--deep
  根本不看。早期版本就栽在这：打包遍历用错魔数（只命中 FAT），thin Mach-O
  全部漏签——引擎靠链接器 linker-signed ad-hoc 侥幸能跑，.so 实际裸奔（2026-12-12
  装包实测发现）。所以必须自己遍历文件树，对每个 Mach-O 单独验
  「有没有签名结构 + 身份是不是我们的证书 + 码校验过不过」。
────────────────────────────────────────────────────────────────
"""

import argparse
import json
import os
import plistlib
import subprocess
import sys

# 期望的签名身份：本地自签证书（详见 打包/打包Mac版-本机.py 头部注释与
# mac-notes/mac-signing.md）。判定口径：Authority 含证书名，或 TeamIdentifier/
# Authority 含 OU（给将来换发证书留口子——只要 OU 还是 JXKJLOCAL1 就认）。
# 任何回落 ad-hoc（Signature=adhoc）都算失败：ad-hoc 的 designated requirement
# 绑 cdhash，换引擎二进制/重打包就是新身份，TCC 授权全部重弹，自动更新不可用。
EXPECTED_IDENTITY = "Jianxiang Local Signing"
EXPECTED_OU = "JXKJLOCAL1"
BUNDLE_ID = "com.jxkj.assistant"
MIN_SYSTEM_VERSION = "14.0"  # WKWebView 会话隔离等 API 的基线（见打包脚本）

# Mach-O 魔数（与打包脚本的签名遍历同一口径，防两处漂移）：
#   cf fa ed fe / ce fa ed fe  thin 64/32 位小端（引擎、python .so/.dylib 的常态）
#   fe ed fa ce / fe ed fa cf  thin 64/32 位大端
#   ca fe ba be / be ba fe ca  FAT universal（cua-driver、cua-cursor-theme 这类）
THIN_MAGICS = (b"\xcf\xfa\xed\xfe", b"\xce\xfa\xed\xfe",
               b"\xfe\xed\xfa\xce", b"\xfe\xed\xfa\xcf")
FAT_MAGICS = (b"\xca\xfe\xba\xbe", b"\xbe\xba\xfe\xca")

CODESIGN_TIMEOUT = 180  # 单条 codesign 子进程超时（deep verify 整包约 20s，留足余量）


def sh(cmd, timeout=CODESIGN_TIMEOUT):
    """跑一条命令，返回 (returncode, stdout+stderr 合并文本)。超时按 124 汇报。"""
    try:
        r = subprocess.run(cmd, capture_output=True, text=True, timeout=timeout)
        return r.returncode, (r.stdout or "") + (r.stderr or "")
    except subprocess.TimeoutExpired:
        return 124, f"命令超时（>{timeout}s）：{' '.join(cmd)}"
    except OSError as e:
        return 127, f"命令无法执行：{e}"


def brief(text, limit=200):
    """把命令输出压成一行摘要，超长截断。"""
    one = " ".join(text.split())
    return one if len(one) <= limit else one[:limit] + "…"


class Section:
    """一个体检大项（A~F）：收集 (级别, 文本) 行，级别 pass/fail/warn/info/plain。"""

    def __init__(self, sid, name):
        self.id, self.name = sid, name
        self.lines = []
        self.status = "pass"  # pass < info < warn < fail，取最差

    def line(self, level, text):
        self.lines.append((level, text))
        rank = {"plain": -1, "pass": 0, "info": 1, "warn": 2, "fail": 3}
        if rank[level] > rank[self.status]:
            self.status = level

    @property
    def failed(self):
        return self.status == "fail"


# ── Mach-O 发现与签名信息 ─────────────────────────────────────────

def scan_machos(app_dir):
    """遍历 .app 找出全部 Mach-O 文件（含 Resources 里技能运行时的 .so/.dylib）。

    符号链接跳过（python3→python3.12 这类，真身已查）；FAT 魔数与 Java class
    文件同为 CAFEBABE，用 file 命令二次确认，避免把 .jar/.class 误报成「未签
    Mach-O」。
    """
    found = []
    for dp, _, fs in os.walk(app_dir):
        for f in fs:
            p = os.path.join(dp, f)
            if os.path.islink(p):
                continue
            try:
                with open(p, "rb") as fh:
                    head = fh.read(4)
            except OSError:
                continue
            if head in THIN_MAGICS:
                found.append(p)
            elif head in FAT_MAGICS:
                rc, out = sh(["file", "-b", p], timeout=30)
                if rc == 0 and "Mach-O" in out:
                    found.append(p)
    found.sort()
    return found


def codesign_info(path):
    """一次 codesign -dvvv 拿齐「是否签名 / 是否 ad-hoc / 证书身份」。

    无签名文件 exit!=0 且报 "code object is not signed at all"；
    ad-hoc（含 linker-signed）有签名结构但 Signature=adhoc、无 Authority 行；
    证书签名带 Authority= 行（自签证书只有一行=叶子 CN）。
    """
    rc, out = sh(["codesign", "-dvvv", path])
    info = {"signed": rc == 0, "adhoc": False, "authorities": [], "team": "", "raw": out}
    for line in out.splitlines():
        if line.startswith("Signature=adhoc"):
            info["adhoc"] = True
        elif line.startswith("Authority="):
            info["authorities"].append(line.split("=", 1)[1].strip())
        elif line.startswith("TeamIdentifier="):
            info["team"] = line.split("=", 1)[1].strip()
    if "not signed at all" in out:
        info["signed"] = False
    return info


def identity_status(info):
    """按期望身份判定一个签名，返回 (是否合格, 人话描述)。"""
    if not info["signed"]:
        return False, "未签名（code object is not signed at all）"
    if info["adhoc"]:
        return False, "ad-hoc 签名（Signature=adhoc）——任何回落 ad-hoc 都算失败"
    auths = info["authorities"]
    if any(EXPECTED_IDENTITY in a for a in auths):
        return True, " / ".join(auths)
    if any(EXPECTED_OU in a for a in auths) or EXPECTED_OU in info["team"]:
        return True, f"身份含 {EXPECTED_OU}（Authority/Team：{' / '.join(auths) or info['team']}）"
    actual = auths[0] if auths else "（无 Authority 行）"
    return False, f"签名身份不是 {EXPECTED_IDENTITY}（实际：{actual}）"


# ── 各体检项 ───────────────────────────────────────────────────────

def check_a(machos, infos, verifies, app_dir):
    """A 签名覆盖率：每个 Mach-O 都要有签名结构，且 codesign --verify --strict 过。"""
    sec = Section("A", "签名覆盖率（逐 Mach-O：有签名 + 校验通过）")
    sec.line("plain", f"共发现 {len(machos)} 个 Mach-O 文件（含 Resources 里技能运行时的 .so/.dylib/引擎）")
    unsigned = [p for p in machos if not infos[p]["signed"]]
    invalid = [p for p in machos if infos[p]["signed"] and verifies[p][0] != 0]
    if unsigned:
        sec.line("fail", f"{len(unsigned)} 个 Mach-O 完全没有签名：")
        for p in unsigned:
            sec.line("fail", f"    {os.path.relpath(p, app_dir)}")
    if invalid:
        sec.line("fail", f"{len(invalid)} 个 Mach-O 签名存在但校验不通过：")
        for p in invalid:
            sec.line("fail", f"    {os.path.relpath(p, app_dir)}  codesign: {brief(verifies[p][1], 120)}")
    if not unsigned and not invalid:
        sec.line("pass", f"共检查 {len(machos)} 个 Mach-O，全部已签且 --verify --strict 通过")
    return sec


def check_b(app_dir, machos, infos, root_info):
    """B 签名身份：主程序（bundle 根）与每个嵌套 Mach-O 都必须是我们的证书，ad-hoc 即失败。"""
    sec = Section("B", "签名身份（主程序 + 全部嵌套 = 我们的证书，禁止 ad-hoc）")
    targets = [("主程序（.app 根）", app_dir, root_info)]
    targets += [(os.path.relpath(p, app_dir), p, infos[p]) for p in machos]
    bad = []
    adhoc = []
    for name, p, info in targets:
        ok, desc = identity_status(info)
        if not ok:
            bad.append((name, desc))
            if info["adhoc"]:
                adhoc.append(name)
    if bad:
        sec.line("fail", f"{len(bad)}/{len(targets)} 个签名身份不合格：")
        for name, desc in bad[:20]:
            sec.line("fail", f"    {name}：{desc}")
        if len(bad) > 20:
            sec.line("fail", f"    …（其余 {len(bad) - 20} 项略，明细见 --json）")
        if adhoc:
            sec.line("fail", f"其中 ad-hoc {len(adhoc)} 个——ad-hoc 绑 cdhash，整包更新后 TCC 授权重弹，自动更新不可用")
    else:
        sec.line("pass", f"共检查 {len(targets)} 个签名（主程序 + {len(machos)} 个嵌套 Mach-O），"
                         f"全部为 {EXPECTED_IDENTITY}，无 ad-hoc 回落")
    return sec


def check_c(app_dir):
    """C 包级校验：codesign --verify --deep --strict 是硬判据；spctl 仅信息项。"""
    sec = Section("C", "包级校验（--deep --strict）")
    rc, out = sh(["codesign", "--verify", "--deep", "--strict", "--verbose=4", app_dir])
    if rc == 0:
        tail = [l for l in out.splitlines() if l.strip()][-2:]
        sec.line("pass", "codesign --verify --deep --strict --verbose=4 通过"
                         + (f"（{ ' / '.join(brief(t, 80) for t in tail)}）" if tail else ""))
    else:
        sec.line("fail", f"codesign --verify --deep --strict 失败（exit {rc}）：{brief(out)}")
    # spctl 只作信息项（原因见模块 docstring「为什么不信 spctl」）：它可能因
    # 联网取票/本机 Gatekeeper 禁用而给出没有判断力的结果，自签证书也本就会被
    # 它拒——签得对不对，以本地 codesign 校验为准。
    rc, out = sh(["spctl", "-a", "-vv", app_dir], timeout=60)
    sec.line("info", f"spctl -a -vv（仅信息项，不作判据）：{brief(out, 120) or '无输出'}")
    return sec


def _vtup(s):
    try:
        return tuple(int(x) for x in str(s).strip().split("."))
    except ValueError:
        return None


def _ge(a, b):
    n = max(len(a), len(b))
    return a + (0,) * (n - len(a)) >= b + (0,) * (n - len(b))


def check_d(app_dir):
    """D Info.plist 关键项：bundle 标识、可执行、版本、系统基线、TCC 文案。"""
    sec = Section("D", "Info.plist 关键项")
    plist_path = os.path.join(app_dir, "Contents", "Info.plist")
    if not os.path.isfile(plist_path):
        sec.line("fail", f"Info.plist 不存在：{plist_path}")
        return sec
    try:
        with open(plist_path, "rb") as f:
            pl = plistlib.load(f)
    except Exception as e:
        sec.line("fail", f"Info.plist 解析失败：{e}")
        return sec

    bid = pl.get("CFBundleIdentifier", "")
    if bid == BUNDLE_ID:
        sec.line("pass", f"CFBundleIdentifier = {bid}")
    else:
        sec.line("fail", f"CFBundleIdentifier 应为 {BUNDLE_ID}，实际为 {bid!r}")

    for key in ("CFBundleExecutable", "CFBundleVersion", "CFBundleShortVersionString"):
        v = pl.get(key, "")
        if v:
            sec.line("pass", f"{key} = {v}")
        else:
            sec.line("fail", f"{key} 缺失或为空")

    exe = pl.get("CFBundleExecutable", "")
    if exe:
        exe_path = os.path.join(app_dir, "Contents", "MacOS", exe)
        if os.path.isfile(exe_path):
            sec.line("pass", f"CFBundleExecutable 指向的文件存在：Contents/MacOS/{exe}")
        else:
            sec.line("fail", f"CFBundleExecutable 指向的文件不存在：Contents/MacOS/{exe}")

    lsm = str(pl.get("LSMinimumSystemVersion", ""))
    got = _vtup(lsm)
    req = _vtup(MIN_SYSTEM_VERSION)
    if got is not None and req is not None and _ge(got, req):
        sec.line("pass", f"LSMinimumSystemVersion = {lsm}（≥ {MIN_SYSTEM_VERSION}）")
    else:
        sec.line("fail", f"LSMinimumSystemVersion 应 ≥ {MIN_SYSTEM_VERSION}，实际为 {lsm!r}")

    # TCC 用途文案：声明了 NS*UsageDescription 就必须非空——空文案会让系统
    # 授权弹窗没有解释或直接被系统拒发权限。
    tcc_keys = sorted(k for k in pl if k.endswith("UsageDescription"))
    if not tcc_keys:
        sec.line("info", "未声明任何 NS*UsageDescription 键（本包应声明麦克风/文件夹等）")
    else:
        empty = [k for k in tcc_keys if not isinstance(pl[k], str) or not pl[k].strip()]
        if empty:
            sec.line("fail", f"{len(empty)} 个 TCC 用途描述键为空：{', '.join(empty)}")
        else:
            sec.line("pass", f"{len(tcc_keys)} 个 NS*UsageDescription 均非空：{', '.join(tcc_keys)}")
    return sec


def check_e(dmg):
    """E dmg：镜像完整性是硬判据；签名状态——有签则必须有效，未签只警告不失败。

    未签不判失败的原因：当前分发口径是内网 / Gitea Release 直链，用户不走
    Gatekeeper 扫描安装；但公网分发时会踩「app 公证了 dmg 没签 → 安装失败」
    （竞品 ZCode 3.1.2 事故），所以必须 ⚠️ 亮出来提醒。
    """
    sec = Section("E", f"dmg 安装盘（{os.path.basename(dmg)}）")
    if not os.path.isfile(dmg):
        sec.line("fail", f"dmg 文件不存在：{dmg}")
        return sec
    rc, out = sh(["hdiutil", "verify", dmg], timeout=300)
    if rc == 0:
        tail = [l for l in out.splitlines() if l.strip()][-1:]
        sec.line("pass", f"hdiutil verify 镜像完整" + (f"（{brief(tail[0], 80)}）" if tail else ""))
    else:
        sec.line("fail", f"hdiutil verify 失败（exit {rc}）：{brief(out)}")
        return sec
    info = codesign_info(dmg)
    if not info["signed"]:
        sec.line("warn", "dmg 本体未签名：内网/Release 直链分发可用，但用户从公网下载安装"
                         "可能被 Gatekeeper 拦（app 签了 dmg 没签照样翻车，竞品 ZCode 3.1.2 事故）")
        return sec
    ok, desc = identity_status(info)
    if not ok:
        sec.line("fail", f"dmg 签名身份不合格：{desc}")
        return sec
    rc, out = sh(["codesign", "--verify", "--strict", dmg])
    if rc == 0:
        sec.line("pass", f"dmg 已签名且校验通过（{desc}）")
    else:
        sec.line("fail", f"dmg 签名校验失败（exit {rc}）：{brief(out)}")
    return sec


def check_f(pl, expect, app_dir):
    """F 版本一致性：--version 传入值与 Info.plist 版本一致。

    引擎二进制没有 --version 命令行参数（Go flag 包未定义，实测），版本内嵌
    串拿不到，只能对 Info.plist——打包时同一个 --version 值写进 plist，
    跑偏即「包版本与打包参数不一致」。
    """
    sec = Section("F", "版本一致性")
    if not expect:
        sec.line("info", "未传 --version，跳过版本比对")
        return sec
    short = str(pl.get("CFBundleShortVersionString", ""))
    bver = str(pl.get("CFBundleVersion", ""))
    bad = [k for k, v in (("CFBundleShortVersionString", short), ("CFBundleVersion", bver)) if v != expect]
    if bad:
        sec.line("fail", f"版本不一致：--version={expect}，"
                         f"CFBundleShortVersionString={short!r}，CFBundleVersion={bver!r}")
    else:
        sec.line("pass", f"--version={expect} 与 Info.plist 两个版本键一致")
    return sec


# ── 报告与入口 ─────────────────────────────────────────────────────

ICONS = {"pass": "✅", "fail": "❌", "warn": "⚠️ ", "info": "ℹ️ ", "plain": "  "}


def check_g(app_dir, minimal):
    """G 最小包形态（仅 --minimal 时出现）：重资产缺席是预期，反向确认。

    最小包口径（打包脚本 --minimal，2026-12-13 更新）：技能/ 内置组件/ 插件/
    一概不随包；组件/ 只带轻量集（几十 KB ~ MB 级，装完即用），voice（含
    ~153MB 语音模型）不随包、由热更通道后台补齐。所以：
      · 技能/ 内置组件/ 插件/ 出现 = 硬失败（重资产进最小包说明组装错了）；
      · 组件/ 不出现或只含轻量集 = 通过；组件/voice 出现 = 硬失败（最小包
        失去意义）；组件/ 里出现量级异常的重目录（>20MB）也拦下——轻量集
        的边界被人塞了重东西。
    """
    if not minimal:
        return None
    sec = Section("G", "最小包形态（--minimal：重资产缺席是预期，轻组件随包）")
    res = os.path.join(app_dir, "Contents", "Resources")
    heavy = ["技能", "内置组件", "插件"]
    unexpected = [d for d in heavy if os.path.isdir(os.path.join(res, d))]
    for d in unexpected:
        sec.line("fail", f"最小包里不该有 Contents/Resources/{d}/（--minimal 却带了重资产，"
                         f"检查打包参数与组装分支）")
    comp = os.path.join(res, "组件")
    if os.path.isdir(comp):
        for name in os.listdir(comp):
            cdir = os.path.join(comp, name)
            if name == "voice":
                sec.line("fail", "最小包里不该有 组件/voice/（语音模型 ~153MB 走热更通道补齐，"
                                 "随包即失去最小包意义）")
            elif os.path.isdir(cdir):
                size = sum(os.path.getsize(os.path.join(dp, f))
                           for dp, _, fs in os.walk(cdir) for f in fs)
                if size > 20 * 1024 * 1024:
                    sec.line("warn", f"组件/{name} 有 {size / 1048576:.1f} MB——轻量集边界是"
                                     f"几十 KB~MB 级，接近运行时块量级的应走热更（voice 除外名单见打包脚本）")
        if not sec.failed and not any(l[0] == "fail" for l in sec.lines):
            names = sorted(n for n in os.listdir(comp))
            sec.line("pass", f"组件/ 轻量集随包（{', '.join(names) or '空'}）；voice 走热更补齐")
    else:
        sec.line("info", "组件/ 未随包（允许：全热更形态也成立，轻组件下轮热更即到）")
    if not sec.failed:
        sec.line("pass", "技能/（母本内嵌释放）内置组件/插件/ 均未随包（预期）")
        sec.line("info", "最小包语义：Python 运行时/语音组件启动后经热更通道自动补齐"
                         "（传输进度条），引擎版本号与完整包同一发布线")
    return sec


def render(sections, app, dmg, macho_count):
    W = 66
    out = ["=" * W, " 坚祥数字助理 · macOS 出包体检（doctor）", "=" * W,
           f" 目标 .app：{app}",
           f" 目标 dmg：{dmg or '（未传入，跳过 E 项）'}",
           f" Mach-O：{macho_count} 个", "-" * W, ""]
    for sec in sections:
        out.append(f"[{sec.id}] {sec.name}")
        for level, text in sec.lines:
            out.append(f"  {ICONS[level]} {text}")
        out.append("")
    out.append("-" * W)
    failures = [s for s in sections if s.failed]
    warns = [s for s in sections if s.status == "warn"]
    if failures:
        out.append(" 体检结论：❌ 不通过——以下项失败：")
        for s in failures:
            heads = [t for lv, t in s.lines if lv == "fail"]
            out.append(f"   [{s.id}] {s.name}：{brief(heads[0], 60) if heads else '见上文'}")
    else:
        out.append(f" 体检结论：✅ 全部通过（硬失败 0 项" +
                   (f"，警告 {len(warns)} 项：{'、'.join(s.id for s in warns)}" if warns else "") + "）")
    out.append("=" * W)
    return "\n".join(out)


def main():
    ap = argparse.ArgumentParser(description="macOS 出包体检：.app/.dmg 签名与包结构逐项验证")
    ap.add_argument("app", help=".app bundle 路径")
    ap.add_argument("--dmg", help="安装盘 dmg 路径（可选，传入则做 E 项体检）")
    ap.add_argument("--version", help="期望版本号（与 Info.plist 比对）")
    ap.add_argument("--minimal", action="store_true",
                    help="最小包口径：技能/组件等重资产目录不随包是预期（G 项反向确认）")
    ap.add_argument("--json", action="store_true", help="输出 JSON（CI 用），不打印人读报告")
    args = ap.parse_args()

    app = os.path.abspath(args.app)
    if not os.path.isdir(app) or not os.path.isfile(os.path.join(app, "Contents", "Info.plist")):
        print(f"参数错误：不是有效的 .app bundle（缺 Contents/Info.plist）：{app}", file=sys.stderr)
        sys.exit(2)

    # 预扫描：Mach-O 清单 + 每个文件的签名信息/校验结果（A、B 共用一遍子进程）
    machos = scan_machos(app)
    infos = {p: codesign_info(p) for p in machos}
    verifies = {p: sh(["codesign", "--verify", "--strict", p]) for p in machos}
    root_info = codesign_info(app)

    with open(os.path.join(app, "Contents", "Info.plist"), "rb") as f:
        pl = plistlib.load(f)

    sections = [
        check_a(machos, infos, verifies, app),
        check_b(app, machos, infos, root_info),
        check_c(app),
        check_d(app),
    ]
    if args.dmg:
        sections.append(check_e(os.path.abspath(args.dmg)))
    sections.append(check_f(pl, args.version, app))
    sec_g = check_g(app, args.minimal)
    if sec_g:
        sections.append(sec_g)

    failures = [s for s in sections if s.failed]
    exit_code = 1 if failures else 0

    if args.json:
        payload = {
            "ok": exit_code == 0,
            "exit_code": exit_code,
            "app": app,
            "dmg": os.path.abspath(args.dmg) if args.dmg else None,
            "macho_count": len(machos),
            "sections": [{"id": s.id, "name": s.name, "status": s.status,
                          "lines": [{"level": lv, "text": t} for lv, t in s.lines]}
                         for s in sections],
            "failures": [f"[{s.id}] {s.name}" for s in failures],
        }
        print(json.dumps(payload, ensure_ascii=False, indent=2))
    else:
        print(render(sections, app, args.dmg, len(machos)))
    sys.exit(exit_code)


if __name__ == "__main__":
    main()
