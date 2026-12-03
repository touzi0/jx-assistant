# -*- coding: utf-8 -*-
"""建两条「自动化钩子」示例任务（普通的待办任务，走 POST /api/todos，不碰任何数据库文件）。

用法：python create_samples.py [http://127.0.0.1:8788] [--run]
  缺省地址是正式实例；--run 建完各立即执行一次（首次检查只建立基线，不唤起 AI）。

两条都是用户数据：命令文本里的脚本路径、Python 路径、邮箱数据目录按本机环境写死，
换机器用时改下面「按环境改」那几行即可。
"""
import json
import os
import sys
import urllib.request

BASE = sys.argv[1] if len(sys.argv) > 1 and sys.argv[1].startswith("http") else "http://127.0.0.1:8788"
RUN = "--run" in sys.argv

# ---- 按环境改：本机路径 -------------------------------------------------------------
ROOT = r"D:\智能体工作区\坚祥数字助理go"                       # 安装目录
PY = os.path.join(ROOT, r"技能\_runtime\python\python.exe")  # 便携 Python
MAIL_FETCH = os.path.join(ROOT, r"技能\user\mail-hub\scripts\fetch.py")  # 「邮件收发中心」技能脚本
ERP_QUERY = os.path.join(ROOT, r"技能\user\jxerp\scripts\jxerp.py")      # 「坚祥ERP连接操作」技能脚本
MAIL_HOME = os.path.join(os.path.expanduser("~"), ".jxai-mail-hub")      # 邮件技能的数据目录（账号/状态/结果）
MAIL_OUT = os.path.join(MAIL_HOME, "hooks", "mail-sample.json")         # fetch.py 的结果文件


def call(method, path, body=None):
    data = json.dumps(body).encode("utf-8") if body is not None else None
    req = urllib.request.Request(BASE + path, data=data, method=method)
    if data is not None:
        req.add_header("Content-Type", "application/json")
    with urllib.request.urlopen(req, timeout=120) as r:
        return json.loads(r.read().decode("utf-8"))


def q(s):
    """PowerShell 单引号字面量。"""
    return "'" + s.replace("'", "''") + "'"


ws = call("GET", "/api/todos/workspaces")["items"]
workspace = next((w["path"] for w in ws if w.get("default")), ws[0]["path"])

MAIL = {
    "title": "示例：监控邮箱新邮件",
    "description": ("【示例任务：命令里的路径按你自己环境改】每轮检查用「邮件收发中心」的 fetch.py 增量拉一次新邮件"
                    "（它自己记状态，只给新到的），有新邮件就把事件清单交给你。请逐封看主题和正文：是询价 / 订单 / "
                    "需要我回复的，整理成一段摘要（谁、什么事、要我做什么）汇报给我；其余一句话带过。不要主动回复邮件。"),
    "executor": "hook", "target": "manager",
    "hook": {"condition": ""},
    "command": "& {py} -B {script} --quiet --limit 50 --out {out}; Get-Content {out} -Raw".format(
        py=q(PY), script=q(MAIL_FETCH), out=q(MAIL_OUT)),
    "dir": MAIL_HOME, "shell": "powershell", "permission": "workspace-write",
    "schedule": {"kind": "interval", "everyMinutes": 10}, "enabled": True,
}

ERP = {
    "title": "示例：监控 ERP 新销售订单",
    "description": ("【示例任务：命令里的路径按你自己环境改】每轮检查用「坚祥ERP连接操作」的 jxerp.py 查最新 50 张销售订单"
                    "（按 id 倒序），和上次相比有新单据就把事件清单交给你。请用该技能按单号查每张新订单的明细"
                    "（客户、产品、数量、金额、交期），整理成一页摘要汇报给我；不要改 ERP 里的任何数据。"),
    "executor": "hook", "target": "manager",
    "hook": {"condition": ""},
    "command": "& {py} -B {script} query --entity sales-orders --sort-field id --sort-order DESC --page-size 50".format(
        py=q(PY), script=q(ERP_QUERY)),
    "dir": workspace, "shell": "powershell", "permission": "workspace-write",
    "schedule": {"kind": "interval", "everyMinutes": 10}, "enabled": True,
}

for spec in (MAIL, ERP):
    r = call("POST", "/api/todos", spec)
    t = r["task"]
    print("created:", t["id"], t["title"], "| executor =", t["executor"])
    print("  command:", t["command"])
    print("  dir    :", t["dir"])
    if RUN:
        run = call("POST", "/api/todos/run", {"id": t["id"]})
        d = call("GET", "/api/todos")
        rec = next((x for x in d["records"] if x["taskId"] == t["id"]), None)
        print("  run    :", run, "|", (rec or {}).get("status"), (rec or {}).get("summary") or (rec or {}).get("error"))
