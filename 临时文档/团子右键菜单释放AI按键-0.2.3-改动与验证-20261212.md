# 团子右键菜单「释放 AI 按住的按键」— 改动与验证（2026-12-12）

组件 tuanzi-guide 0.2.2 → **0.2.3**。对接契约见同目录《团子对接-按键状态显示-20261212.md》（第二版）。

## 改动（组件/user/tuanzi-guide/）

| 文件 | 改动 |
|---|---|
| client.js | ① 右键菜单加一项 `releasekeys`「释放 AI 按住的按键<span>AI 卡键时一键抬起</span>」（放在 隐藏 与 大小滑块 之间，动作项与参数项分组保持原样）；② 菜单点击分发加 `releasekeys` 分支 → `releaseAIKeys()`：POST /api/keyboard/release（全局一键、幂等），返回后 `window.TuanziGuide.say()` 冒气泡——`已释放` 时「已经把 Ctrl、… 放开了～」，无键时「现在没有 AI 按着的键哦」；③ `openMenu` 时 `refreshReleaseItem()` 预查 GET /api/keyboard/held：`keys.some(k => k.source !== 'user')` 为真才可点，查失败/接口不在（旧引擎）也置灰——先置灰再亮，避免空档误点 |
| client.css | 菜单按钮 disabled 态样式（灰字、无 hover 背景、说明文字降不透明度） |
| manifest.json | version 0.2.3；description 补「右键菜单可一键释放 AI 按住的按键（全局）」 |

不动团子其他功能（拖拽/物理/声音/爬墙/滚轮缩放均未触碰）。

## 验证（隔离实例 + 浏览器驱动，2026-12-12 18:0x）

- 引擎：当前工作区代码新编测试 exe（`go build` 到 .jxai/tmp，不动在用的 AI数字助理.exe），
  独立 data 目录 + `-port 8327` + `JX_DESKTOP_MUTEX` 独立锁（避开老板主实例的单实例互斥）；
  `GET /api/keyboard/held` → 200 `{"busy":false,"keys":[]}`。
- 引擎单测：`go test -run 'TestHeld|TestReleaseHeldAIKeys|TestHandleKeyboard' -count=1 .` → ok
  （含真钩子装/卸 + 真注入冒烟）。
- UI 链路（浏览器 headless→headed，1800×900 让空白区达标）：
  1. **无键置灰**：右键团子 → 菜单四项，释放项 disabled、灰字（真实 held 空账本驱动）；
  2. **有键可点（映射逻辑）**：页面内临时劫持 `/api/keyboard/held` 返回一条 `source:"injected"` 的
     Ctrl → 重开菜单 → 释放项自动转可点（disabled=false、颜色恢复）；
  3. **点击→物理释放**：PowerShell `keybd_event(0xA2)` 注入真实左 Ctrl 按住（模拟 AI 卡键）→
     点击菜单项 → POST release → **GetAsyncKeyState(0xA2) 实测从按住转清零** → 团子气泡
     「已经把 Ctrl 放开了～」；菜单点后即关；
  4. **无键幂等**：点击（物理无键）→ released:[] → 气泡「现在没有 AI 按着的键哦」。
- 截图：右键菜单置灰态 / 可点态 / 气泡反馈 已随验证会话留存。
- 验证边界（如实说明）：隔离实例无法开启「桌面戒备窗口」（需真实桌面连接器调用），
  步骤 2 的键账本数据为页面内 mock；「账本有 AI 键 → 菜单可点」的数据层由引擎单测覆盖
  （httptest 走同一 handler），映射逻辑与点击链路为真实执行。步骤 3 的物理注入与释放端到端全真。

## ⚠️ 生效时序（本机）

老板实机正在跑的 `AI数字助理.exe` 编于 16:27，早于 keyboard API 提交（17:53 的 d87683ea93）——
**实机引擎还没有 /api/keyboard/held|release**。组件本体已落位（资产接口每次现读磁盘，
刷新页面即新 client.js），但菜单项在引擎更新前会一直置灰（catch 分支，点击无效果也点不了）；
引擎随下次发版部署后菜单自动可用。**按指示本轮先不部署。**

## 分发说明（重要）

`组件/user/` 按项目约定**不进打包、不上 git、不参与热更**（AGENT.md / .gitignore:59），
本提交进 git 的只有本文档；组件改动落在本机工作区（老板实机），刷新页面即生效。
要给其他机器/同事分发需走市场发布（market_publish）或发行渠道——属于「部署」范畴，
等老板发话。
