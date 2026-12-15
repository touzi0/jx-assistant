#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""把发版产物上传到 Gitea Release（匿名可下载），供另一台机器取件上生产服务器。

mac 发版典型用法（tag 跟版本走，附件就是 打包/gen_payloads.py 的产物 + 最小包 dmg）：

  python3 打包/upload_payloads.py --version 20261213-7 \\
      --dir 打包/输出/payloads-20261213-7 \\
      --extra 打包/输出/坚祥数字助理-mac-arm64-20261213-7-minimal.dmg

凭据：**本文件不含任何密码**。优先读环境变量
  JX_GITEA_USER / JX_GITEA_PASSWORD
没设就退回 `git credential fill`（macOS 钥匙串里存的 Gitea 凭据），密码只在进程内存里。
可用 --host/--repo 指定别的 Gitea 实例（自签证书一律不校验，内网自建）。

大文件流式上传（不整包读内存），每 10MB 打一次进度；幂等：release 已在就复用，
同名附件已在就跳过（--replace 则先删后传）。
"""
import argparse
import base64
import http.client
import json
import os
import ssl
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

DEFAULT_FILES = ["blocks.json", "skills-builtin.zip"]


def log(msg):
    print(msg, flush=True)


def creds(host, user=None, password=None):
    """密码来源：参数 > 环境变量 > 钥匙串（git credential fill）。"""
    user = user or os.environ.get("JX_GITEA_USER")
    password = password or os.environ.get("JX_GITEA_PASSWORD")
    if not (user and password):
        try:
            out = subprocess.run(
                ["git", "credential", "fill"],
                input=f"protocol=https\nhost={host}\n\n",
                capture_output=True, text=True, timeout=60).stdout
        except (OSError, subprocess.SubprocessError) as e:
            sys.exit(f"拿不到 Gitea 凭据（git credential fill 失败：{e}）")
        for line in out.splitlines():
            if line.startswith("username="):
                user = user or line[len("username="):]
            elif line.startswith("password="):
                password = password or line[len("password="):]
    if not user or not password:
        sys.exit("拿不到 Gitea 凭据：请设 JX_GITEA_USER / JX_GITEA_PASSWORD，"
                 "或先用 git 存好登录（钥匙串）")
    return "Basic " + base64.b64encode(f"{user}:{password}".encode()).decode()


class Gitea:
    def __init__(self, api, host, port, auth):
        self.api = api
        self.host = host
        self.port = port
        self.auth = auth
        self.ctx = ssl.create_default_context()
        self.ctx.check_hostname = False   # 内网自签证书
        self.ctx.verify_mode = ssl.CERT_NONE

    def api_call(self, method, path, data=None):
        req = urllib.request.Request(self.api + path, method=method,
                                     data=json.dumps(data).encode() if data else None)
        req.add_header("Authorization", self.auth)
        if data is not None:
            req.add_header("Content-Type", "application/json")
        with urllib.request.urlopen(req, context=self.ctx, timeout=120) as r:
            return json.loads(r.read() or b"{}")

    def upload(self, repo, rid, path):
        name = os.path.basename(path)
        size = os.path.getsize(path)
        boundary = "----jxpayload" + str(int(time.time() * 1000))
        pre = (f"--{boundary}\r\n"
               f'Content-Disposition: form-data; name="attachment"; filename="{name}"\r\n'
               f"Content-Type: application/octet-stream\r\n\r\n").encode()
        post = f"\r\n--{boundary}--\r\n".encode()
        conn = http.client.HTTPSConnection(self.host, self.port, context=self.ctx, timeout=1800)
        conn.putrequest("POST",
                        f"/api/v1/repos/{repo}/releases/{rid}/assets?name=" + urllib.parse.quote(name),
                        skip_accept_encoding=True)
        conn.putheader("Authorization", self.auth)
        conn.putheader("Content-Type", f"multipart/form-data; boundary={boundary}")
        conn.putheader("Content-Length", str(len(pre) + size + len(post)))
        conn.endheaders()
        conn.send(pre)
        sent = 0
        mark = 0
        t0 = time.time()
        with open(path, "rb") as f:
            while True:
                chunk = f.read(1024 * 1024)
                if not chunk:
                    break
                conn.send(chunk)
                sent += len(chunk)
                if sent - mark >= 10 * 1024 * 1024 or sent == size:
                    mark = sent
                    dt = time.time() - t0
                    log(f"  {name}: {sent / 1e6:.1f}/{size / 1e6:.1f} MB  "
                        f"({sent / 1e6 / max(dt, 0.001):.1f} MB/s)")
        conn.send(post)
        resp = conn.getresponse()
        body = resp.read()
        conn.close()
        if resp.status not in (200, 201):
            raise SystemExit(f"上传 {name} 失败 HTTP {resp.status}: {body[:300]!r}")
        a = json.loads(body)
        log(f"  ✅ {name} → {a.get('browser_download_url')}")
        return a


def main():
    ap = argparse.ArgumentParser(description="上传发版产物到 Gitea Release")
    ap.add_argument("--version", required=True, help="版本号，tag 默认 mac-<版本>-payloads")
    ap.add_argument("--tag", default=None, help="Release tag（默认 mac-<版本>-payloads）")
    ap.add_argument("--title", default=None, help="Release 标题")
    ap.add_argument("--body", default=None, help="Release 说明（支持 \\n）")
    ap.add_argument("--dir", default=None,
                    help="产物目录（默认 打包/输出/payloads-<版本>/）")
    ap.add_argument("--files", nargs="*", default=None,
                    help="要上传的文件（目录内文件名；默认 blocks.json + 三个 zip）")
    ap.add_argument("--extra", nargs="*", default=None,
                    help="额外附加的文件路径（如最小包 dmg，按原文件名上传）")
    ap.add_argument("--repo", default="admin/jx-assistant", help="仓库 full name")
    ap.add_argument("--host", default="jxaizz.com", help="Gitea 主机")
    ap.add_argument("--port", type=int, default=3000, help="Gitea 端口")
    ap.add_argument("--user", default=None, help="Gitea 用户名（默认读 JX_GITEA_USER）")
    ap.add_argument("--password", default=None,
                    help="Gitea 密码/token（默认读 JX_GITEA_PASSWORD；别写进命令行历史）")
    ap.add_argument("--replace", action="store_true", help="同名附件已存在时先删后传")
    args = ap.parse_args()

    here = os.path.dirname(os.path.abspath(__file__))
    out_dir = os.path.abspath(args.dir) if args.dir else os.path.join(here, "输出", f"payloads-{args.version}")
    files = args.files if args.files else DEFAULT_FILES
    paths = []
    for fn in files:
        p = fn if os.path.isabs(fn) else os.path.join(out_dir, fn)
        if not os.path.exists(p):
            # 三个 zip 里 voice/runtime 的版本号在文件名里，允许用通配（bash 展开后传入）
            sys.exit(f"缺文件 {p}")
        paths.append(p)
    for p in args.extra or []:
        if not os.path.exists(p):
            sys.exit(f"缺文件 {p}")
        paths.append(os.path.abspath(p))

    tag = args.tag or f"mac-{args.version}-payloads"
    title = args.title or f"mac {args.version} 发版产物"
    body = args.body or (
        f"mac 通道发版产物（版本 {args.version}）：热更新载荷（runtime / skills / voice / blocks.json）"
        f"+ 最小包 dmg。服务端发版见 打包/PAYLOAD-README.md；**必须带 -installer、绝不能带 -engine**。")

    api = f"https://{args.host}:{args.port}/api/v1"
    g = Gitea(api, args.host, args.port, creds(args.host, args.user, args.password))

    try:
        rel = g.api_call("GET", f"/repos/{args.repo}/releases/tags/{tag}")
        log(f"复用已有 release tag={tag} id={rel['id']}")
    except urllib.error.HTTPError as e:
        if e.code != 404:
            raise
        rel = g.api_call("POST", f"/repos/{args.repo}/releases", {
            "tag_name": tag, "name": title, "body": body,
            "draft": False, "prerelease": False,
        })
        log(f"新建 release tag={tag} id={rel['id']}")

    rid = rel["id"]
    existing = {a["name"]: a for a in rel.get("assets", [])}
    for p in paths:
        name = os.path.basename(p)
        if name in existing:
            if not args.replace:
                log(f"跳过（已在）: {name}")
                continue
            g.api_call("DELETE", f"/repos/{args.repo}/releases/{rid}/assets/{existing[name]['id']}")
            log(f"删旧附件: {name}")
        log(f"上传 {name}（{os.path.getsize(p) / 1e6:.1f} MB）…")
        g.upload(args.repo, rid, p)

    rel = g.api_call("GET", f"/repos/{args.repo}/releases/{rid}")
    log(f"\nRelease: {rel.get('html_url')}")
    for a in rel.get("assets", []):
        log(f"  {a['name']}  {a['size']}  {a.get('browser_download_url')}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
