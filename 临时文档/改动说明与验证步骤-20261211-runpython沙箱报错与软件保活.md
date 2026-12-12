# 改动说明与验证步骤：run_python 沙箱报错清晰化 + 软件持续使用与复用引导

（2026-12-11，用户主诉两项 + 追加一项，分两次提交：6c1e107b16 机制 /
后续引导）

## 用户主诉

1. 沙箱内跑 Python（run_python）失败时模型不知道为什么——以为是命令
   通道坏了，实际是沙箱拦的；run_command 能收到 [sandbox: …] 通知，
   run_python 收不到。
2. 模型用命令行开软件，命令一执行完软件就跟着关掉（要保持后台得用
   额外参数）。
3. 希望别反复打开关闭 Excel/Office/SolidWorks 等软件反复弹前台——
   开了就接着用，用完再关。

## 根因定位

- 普通「写工作区外文件被拒」其实有 marker（PermissionError 文本命中
  winDenialSigs，run_command 与 run_python 同一条 runChild→runDeniedMarker
  链路，TestRunPythonSandboxBlocksOutsideWrite 已扩断言验证送达）。真正
  收不到通知的是四个缺口：
  - 脚本用 win32com/comtypes → 沙箱内**挂起** → 60 秒超时只显示
    「[命令超时或被取消，已终止]」→ 模型反复重试后误判通道坏了（主场景）；
  - 脚本启动浏览器/GUI → 沙箱内静默秒退，无报错无 marker（run_command
    有 browserLaunchHit 预拦命令文本，run_python 的命令行只有 python.exe，
    扫不到脚本内容）；
  - 后台脚本（run_in_background）被拒 → 【后台脚本回报】不带 marker
    （job_output 有、自动回报没有）；
  - run_command 的 PowerShell COM（New-Object -ComObject）同样挂起超时。
- 软件随命令关闭：kill-on-close Job 纪律——前台命令结束（沙箱
  spawnConfinedWindows cleanup / 完全访问 runUnconfinedLocal tree.finish）
  关 Job 句柄，还在跑的子进程被**静默**终止。
- Office 反复起停：com 分册旧纪律「每次 Dispatch、finally 必须 Quit」，
  一步一脚本就是反复开关 Excel；浏览器 browser_* 本身持久（复用已内置）。

## 改动内容

### 提交①：机制（6c1e107b16）

- `run_python.go`：`pySandboxPrecheck`（联网装配前秒回）——COM 特征
  （win32com/comtypes/pythoncom/xlwings/EnsureDispatch/GetActiveObject/
  ProgID）报错指路 office_skill(kind=com) 的 com 通道；浏览器/GUI 启动
  特征（browserLaunchRes + webbrowser.open + os.startfile）报错指路
  browser_* / windows-mcp。code 与 path 重跑都扫；com=true 与沙箱外档
  （full / 允许工作区外执行命令）不拦。前台超时输出附指路一句。
- `perm.go`：`comLaunchHit`（`-ComObject` / `GetTypeFromProgID`）在
  authorize exec 分支预拦（policy != full），与浏览器预拦并列。
- `run_python.go` reportPythonJob / reportCommandJob：后台回报正文补
  runDeniedMarker（对齐 job_output）。
- `sandbox_windows.go` + `proctree_windows.go`（+`proctree_other.go` 空
  实现）：`lingeringProcs()` / `lingering()` 用 QueryInformationJobObject
  查 ActiveProcesses；`spawnConfinedWindows` 与 `runUnconfinedLocal` 在
  收口前检测，>0 时附 `lingeringProcNote`（tools.go）：被终止数 +
  两条出路（run_in_background 服务本体长驻 / windows-mcp 启动应用）。

### 提交②：引导（提示词/工具描述/技能）

- `agent.go` 环境提示词：①「沙箱内写沙箱外文件/启动外部程序/跑 COM 都会
  失败或挂起——被拦输出带 [sandbox: …] 标记与出路，不是命令通道故障」
  总预告；② COM 行补「同一任务系列尽量合并进一个脚本，不要一步一脚本
  反复起停 Office」；③「操作电脑」能力开启时附桌面软件复用纪律（先查
  窗口/进程确认已开就复用；给用户开软件走 windows-mcp 启动应用；网页
  browser_*；别用 Start-Process——命令一结束软件就被连坐关闭）。
- `tools.go` / `run_python.go` 的 run_in_background 参数描述：补「给用户
  开可见软件/文件不走本参数」与正确出路。
- `技能/office/SKILL.md`：com 分册「复用与收尾」——多步优先合并进一个
  脚本（一次 Dispatch 一次 Quit）；必须分步则首步起实例不 Quit + 记
  `app.Hwnd`、后续 GetActiveObject 接续（核对 Hwnd 防接到用户自己的
  Excel）、系列末步才 Quit；通用纪律补「不要用打开软件来查看/校验文档」。
- `AGENT.md`：Job 兜底条目更新 + COM 预拦/后台回报 marker 两条新注记。

## 验证步骤（已执行）

1. `go build` 通过。
2. 机制测试全绿：
   - `go test -run 'TestRunPythonPrecheck|TestRunPythonComPrecheckBlocked|TestRunPythonLaunchPrecheckBlocked' -v .`
     （COM/浏览器特征秒回明确报错；com=true 与 full 档放行；path 重跑被扫；
     自定义 dispatch() 不误拦）
   - `go test -run 'TestComLaunchBlocked' -v .`（-ComObject 各形态 rw/ro 拦、
     full 与沙箱外档放行、非 COM 的 New-Object 不误拦）
   - `go test -run 'TestLingeringProcNote' -v .`（沙箱与完全访问两路：
     Start-Process 残留子进程 → 输出带收口注记与出路）
   - `go test -run 'TestRunPythonSandboxBlocksOutsideWrite' -v .`
     （**新断言**：写工作区外被拒时 [sandbox: file access denied] marker
     真的送达模型侧）
3. 引导层：`go build` + 提示词相关既有测试（TestAssistantPromptPlannedFileRule
   等不涉及本次段落，跑一遍确认无回归）。

## 手工真机验收（发布前建议）

- 开一个 workspace-write 会话，让模型用 run_python 跑 `import win32com` 的
  脚本 → 应秒回「[sandbox: COM automation blocked …] 指路 office_skill
  (kind=com)」而不是挂 60 秒。
- 同会话跑 `run_command`：`New-Object -ComObject Excel.Application` → 同款
  预拦报错。
- 跑 `Start-Process notepad` 类命令 → 输出末尾出现「命令已结束：它启动的
  N 个子进程已随命令收口被一并终止…」注记。
- 后台 `run_python(run_in_background=true)` 跑一个写工作区外的脚本 →
  【后台脚本回报】带 [sandbox: …] marker 与升级出路。

## 未做（明确范围）

- 常驻 COM broker 组件（Excel 实例池）：独立大件，本轮以技能引导层的
  「合并脚本 + GetActiveObject 复用」拿八成收益；要做再立项。
- 连接器包内部工具说明（solidworks 桥自己的描述）：属市场包，另行处理。
- 本轮未重启在跑的产品实例（开发验证以编译+单测为准）；正式生效随下次
  发布/重启。
