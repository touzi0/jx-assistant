#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""生成 mac 通道分块热更新载荷：runtime / skills / voice 三个 zip + blocks.json 参考件。

mac 发版需要这三个载荷（详见 打包/PAYLOAD-README.md）。用法：

  python3 打包/gen_payloads.py                        # 版本默认取当天日期
  python3 打包/gen_payloads.py --version 20261213-7   # 版本只影响目录名与 blocks.json 里的版本
  python3 打包/gen_payloads.py --out /tmp/payloads --version 20261213-7

产物落在 --out（默认 打包/输出/payloads-<版本>/）：
  runtime-macos-py3.12.zip   技能/_runtime/macos  →  顶层 _runtime/macos/
  skills-builtin.zip         7 个内置技能目录      →  顶层 <技能名>/
  voice-<版本>.zip           组件/voice            →  顶层 voice/
  blocks.json                服务端 rebuildBlocksJSON 的等价清单（参考件，仅供核对）

下面是三处「踩过坑换来的」实现细节，改之前先看原因：
"""
import argparse
import hashlib
import json
import os
import sys
import time
import zipfile

# 与 skill_manager.go 的 builtinSkillOrder 同名同序——客户端按白名单逐个校验目录名
BUILTIN_SKILLS = ["pdf", "ocr", "office", "downloader", "apkinfo", "web-search-local", "image-edit"]

# mac 自带打包工具（ditto/zip）会塞进来的元数据条目
JUNK_NAMES = {"__MACOSX", ".DS_Store", "Thumbs.db"}

COMPRESS_LEVEL = 6
CHUNK = 1024 * 512


def junk(name):
    return name in JUNK_NAMES or name.startswith("._")


def add_tree(z, src_root, arc_root):
    """把 src_root 整棵树写进 zip，arc_root 为 zip 内前缀（不带尾斜杠）。

    逐条手写 ZipInfo 而不是 z.write(path, arc)：因为要自己控制 unix mode 与 mtime。
    """
    count = 0
    dirs = 0
    for dirpath, dirnames, filenames in os.walk(src_root):
        dirnames[:] = sorted(d for d in dirnames if not junk(d))
        filenames = sorted(f for f in filenames if not junk(f))
        rel_dir = os.path.relpath(dirpath, src_root)
        arc_dir = arc_root if rel_dir == "." else f"{arc_root}/{rel_dir.replace(os.sep, '/')}"

        # 目录条目：create_system=3 + 0755，客户端解开才认得这是目录
        zi = zipfile.ZipInfo(arc_dir + "/")
        zi.create_system = 3
        zi.external_attr = (0o40755 << 16) | 0x10
        # 细节 c：mtime 沿用源文件——不要改成当前时间。一来每次重打产物稳定可比对（
        # sha256 能对上上一版），二来客户端增量/去重时不会因为全员「刚改过」而误判。
        zi.date_time = time.localtime(os.path.getmtime(dirpath))[:6]
        z.writestr(zi, b"")
        dirs += 1

        for fn in filenames:
            full = os.path.join(dirpath, fn)
            arc = f"{arc_dir}/{fn}"
            # 细节 a：绝不产生 __MACOSX / .DS_Store / ._xxx 条目。
            # 上一版用 `ditto --sequesterRsrc` 打包，混进一条 ._sitecustomize.py，
            # 客户端平台判定（darwinRuntimeBlockReject 下钻业务子目录）把它当成
            # 业务文件，于是判「找不到根」直接拒收。
            if junk(fn):
                continue
            if os.path.islink(full):
                st = os.lstat(full)
                zi = zipfile.ZipInfo(arc, date_time=time.localtime(st.st_mtime)[:6])
                zi.create_system = 3
                # 细节 b：符号链接必须写成 unix 符号链接条目（0120777），并把链接目标
                # 当作内容写进去。zipfile 默认丢掉权限位 → 链接退化成普通文件，
                # bin/python3 拿不到 python3.12，运行时冒烟直接死。
                zi.external_attr = 0o120777 << 16
                z.writestr(zi, os.readlink(full).encode())
                count += 1
                continue
            st = os.stat(full)
            mode = 0o755 if (st.st_mode & 0o111) else 0o644
            zi = zipfile.ZipInfo(arc, date_time=time.localtime(st.st_mtime)[:6])
            zi.create_system = 3
            # 细节 b：external_attr=(mode<<16) + create_system=3，客户端 unzip()
            # 靠它还原权限位——没有这个，bin/python3 是 0644 不可执行。
            zi.external_attr = (0o100000 | mode) << 16
            zi.compress_type = zipfile.ZIP_DEFLATED
            with open(full, "rb") as src, z.open(zi, "w") as dst:
                while True:
                    chunk = src.read(CHUNK)
                    if not chunk:
                        break
                    dst.write(chunk)
            count += 1
    return count, dirs


def build(out_dir, zip_name, parts):
    path = os.path.join(out_dir, zip_name)
    total = dirs = 0
    with zipfile.ZipFile(path, "w", zipfile.ZIP_DEFLATED, compresslevel=COMPRESS_LEVEL) as z:
        for src_root, arc_root in parts:
            c, d = add_tree(z, src_root, arc_root)
            total += c
            dirs += d
            print(f"  {arc_root}: {c} 文件 / {d} 目录")
    size = os.path.getsize(path)
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1024 * 1024), b""):
            h.update(chunk)
    print(f"{zip_name}: {size} 字节（{size / 1e6:.1f} MB）/ {total} 文件 / {dirs} 目录 / sha256 {h.hexdigest()}")
    return {"file": zip_name, "path": path, "size": size, "files": total, "dirs": dirs,
            "sha256": h.hexdigest()}


def self_check(res):
    """生成后的自检：条目数、__MACOSX 计数、符号链接数、sha256（sha256 在 build 里已算）。"""
    print("\n== 自检 ==")
    rows = []
    ok = True
    for key in ("runtime", "skills", "voice"):
        r = res[key]
        entries = junk_cnt = symlinks = 0
        with zipfile.ZipFile(r["path"]) as z:
            for info in z.infolist():
                entries += 1
                # 任一层目录名或文件名是元数据垃圾都算——客户端判定会下钻子目录
                if any(junk(seg) for seg in info.filename.split("/") if seg):
                    junk_cnt += 1
                if (info.external_attr >> 16) & 0o170000 == 0o120000:
                    symlinks += 1
            broken = z.testzip()
        if junk_cnt or broken:
            ok = False
        rows.append((r["file"], entries, junk_cnt, symlinks, "完好" if not broken else broken,
                     r["sha256"]))
    head = ("载荷", "条目数", "__MACOSX", "符号链接", "完整性", "sha256")
    widths = [max(len(str(x[i])) for x in [head] + rows) for i in range(len(head))]
    line = "  ".join(str(head[i]).ljust(widths[i]) for i in range(len(head)))
    print(line)
    print("-" * len(line))
    for row in rows:
        print("  ".join(str(row[i]).ljust(widths[i]) for i in range(len(head))))
    if not ok:
        raise SystemExit("自检未通过：出现 __MACOSX/._* 条目或 zip 损坏")
    print("自检通过：__MACOSX/.DS_Store/._* 0 条，三个包 hash 见上（可与上一版逐个比对）")


def main():
    here = os.path.dirname(os.path.abspath(__file__))
    ap = argparse.ArgumentParser(description="生成 mac 通道分块热更新载荷")
    ap.add_argument("--repo", default=os.path.dirname(here), help="仓库根目录（默认脚本上一级）")
    ap.add_argument("--version", default=time.strftime("%Y%m%d"),
                    help="版本号，仅用于输出目录名与 blocks.json（如 20261213-7）")
    ap.add_argument("--out", default=None,
                    help="输出目录（默认 <脚本目录>/输出/payloads-<版本>/）")
    ap.add_argument("--runtime-version", default="py3.12",
                    help="blocks.json 里 runtime 的版本号（默认 py3.12）")
    args = ap.parse_args()

    root = os.path.abspath(args.repo)
    out_dir = os.path.abspath(args.out) if args.out else os.path.join(here, "输出", f"payloads-{args.version}")
    runtime_src = os.path.join(root, "技能", "_runtime", "macos")
    skills_src = os.path.join(root, "技能")
    voice_src = os.path.join(root, "组件", "voice")
    for p in (runtime_src, skills_src, voice_src, os.path.join(voice_src, "manifest.json")):
        if not os.path.exists(p):
            ap.error(f"缺路径：{p}")

    with open(os.path.join(voice_src, "manifest.json"), encoding="utf-8") as f:
        voice_ver = json.load(f)["version"]

    os.makedirs(out_dir, exist_ok=True)
    print(f"仓库：{root}\n版本：{args.version}\n输出：{out_dir}\n")

    res = {}
    print("== runtime-macos-%s.zip ==" % args.runtime_version)
    res["runtime"] = build(out_dir, f"runtime-macos-{args.runtime_version}.zip",
                           [(runtime_src, f"_runtime/macos")])
    print("== skills-builtin.zip ==")
    res["skills"] = build(out_dir, "skills-builtin.zip",
                          [(os.path.join(skills_src, s), s) for s in BUILTIN_SKILLS])
    print(f"== voice-{voice_ver}.zip ==")
    res["voice"] = build(out_dir, f"voice-{voice_ver}.zip", [(voice_src, "voice")])
    res["voice"]["version"] = voice_ver
    res["runtime"]["version"] = args.runtime_version

    self_check(res)

    # blocks.json 只是参考件：服务端 publish-update 自己会 rebuildBlocksJSON
    #（skills 版本取 "sk-" + 包 sha256 前 16 位），本文件用于核对。
    blocks = {
        "components": {
            "voice": {"version": res["voice"]["version"], "file": res["voice"]["file"],
                      "sha256": res["voice"]["sha256"]},
        },
        "runtime": {"version": res["runtime"]["version"], "file": res["runtime"]["file"],
                    "sha256": res["runtime"]["sha256"]},
        "skills": {"version": ("sk-" + res["skills"]["sha256"].lower())[:19],
                   "file": res["skills"]["file"], "sha256": res["skills"]["sha256"]},
    }
    with open(os.path.join(out_dir, "blocks.json"), "w", encoding="utf-8") as f:
        json.dump(blocks, f, ensure_ascii=False, indent=2, sort_keys=True)
        f.write("\n")
    print("\n== blocks.json（参考件）==")
    print(json.dumps(blocks, ensure_ascii=False, indent=2, sort_keys=True))
    print(f"\n完成：{out_dir}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
