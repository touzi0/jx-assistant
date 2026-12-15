# mac 发版载荷（runtime / skills / voice）

> mac 通道走**分块静默更新**：客户端（mac 安装版）轮询 `/updates/mac/latest`，按容量分三段
> 下载 `runtime` → `skills` → `voice` 三个包各自热更新，不用重建 dmg。这三个包就是本目录
> 脚本产出的「载荷」。

## 一、发一次 mac 版需要什么

| 东西 | 从哪来 | 作用 |
|---|---|---|
| `runtime-macos-py3.12.zip` | `打包/gen_payloads.py` | 纯 macOS 共享 Python 运行时（`技能/_runtime/macos`，顶层 `_runtime/macos/`） |
| `skills-builtin.zip` | 同上 | 7 个内置技能目录（`builtinSkillOrder` 同名同序，顶层 `<技能名>/`） |
| `voice-<版本>.zip` | 同上 | 语音组件（`组件/voice`，顶层 `voice/`，含 `models/xasr` 模型） |
| `blocks.json` | 同上（**参考件**） | 服务端 `rebuildBlocksJSON` 的等价清单，仅用于核对 sha256/文件名 |
| 最小包 dmg | `打包/打包Mac版*.py` | 装 `-installer`：`/updates/mac/latest` 没安装包就 404 |
| 主程序/引擎 | `打包/打包Mac版*.py` | **不进载荷、也不上服务端**（见纪律二） |

## 二、生成 + 上传

```sh
# 1) 生成（8 秒左右，跑完自动自检：条目数 / __MACOSX 计数 / 符号链接数 / 三个 sha256）
python3 打包/gen_payloads.py --version 20261213-7
#   → 打包/输出/payloads-20261213-7/{runtime-macos-py3.12.zip, skills-builtin.zip,
#                                   voice-1.4.0.zip, blocks.json}
#   版本号只影响输出目录名与 blocks.json，不写进包里，所以同一份代码重打 hash 不变。

# 2) 上传到 Gitea Release（匿名可下载，供另一台机器取件上服务器）
#    凭据取 JX_GITEA_USER / JX_GITEA_PASSWORD，没设就退回 git credential fill（钥匙串）
export JX_GITEA_USER=你的账号   # 不设这两项就走 git credential fill（钥匙串）
export JX_GITEA_PASSWORD=你的密码
python3 打包/upload_payloads.py --version 20261213-7 \
    --extra 打包/输出/坚祥数字助理-mac-arm64-20261213-7-minimal.dmg
```

上传脚本**不含任何密码**：凭据只从环境变量或 `git credential fill`（macOS 钥匙串）来，
密码只在进程内存里；大文件流式 multipart，每 10MB 打进度；release 已在就复用、同名附件已在就跳过（`--replace` 先删后传）。

## 三、服务端发版命令模板

```sh
jxai-server publish-update -platform mac -version <版本> \
  -installer 坚祥数字助理-mac-arm64-<版本>-minimal.dmg \
  -runtime runtime-macos-py3.12.zip -runtime-version py3.12 \
  -skills skills-builtin.zip \
  -component voice=voice-<语音组件版本>.zip
```

`-runtime-version` 写什么：上一版最小包用户的数据区 marker 是 `py3.12.1`，写 `py3.12` 会让
他们**多下一次** 80MB（内容一样，只是 marker 不等）；想让老用户直接跳过就写 `py3.12.1`。
两种写法客户端都能判（`runtimeBlockSkipReason`：marker 相等 → same；无 marker 时按
`tagMatchesVersion("3.12", …)`）。

## 四、两条纪律（违反就是事故）

1. **必须带 `-installer`**。mac 通道的 `/updates/mac/latest` 没有安装包直接 404，新用户装不上。
2. **绝不能带 `-engine`**。`-engine` 会把主程序替换进 `.app` 里，破坏签名与升级基线；
   mac 的主程序只随 dmg 走。

## 五、三处「别改」的实现细节（`gen_payloads.py` 里有注释）

1. **过滤器元数据条目**：`__MACOSX` / `.DS_Store` / `._*` 一条都不能有。上一版用
   `ditto --sequesterRsrc` 打包混进一条 `._sitecustomize.py`，客户端 `darwinRuntimeBlockReject`
   下钻业务子目录时把它当业务文件，判「找不到根」**直接拒收整包**。
2. **必须写 `external_attr=(mode<<16)` + `create_system=3`**：Python `zipfile` 默认丢权限位
   → 符号链接退化成普通文件、`bin/python3` 没有执行位（0644）→ `smokeTestRuntime` 必死。
3. **条目 mtime 沿用源文件**：重打产物 hash 稳定、能与上一版逐个比对；全改成当前时间会让
   所有条目看起来「刚改过」。

## 六、历史验收记录（20261213-7 版，供回归比对）

用仓库里真正的判定函数（`unzip` / `findRootWith` / `darwinRuntimeBlockReject` /
`planSkillDirs` / `smokeTestRuntime`，摘出来编译成独立校验程序，产物直接喂进去）：

| 包 | 字节数 | sha256 |
|---|---|---|
| `runtime-macos-py3.12.zip` | 80,752,847 | `b727e5d57123988a2ce94a0f5d6cce49795ca03769b0a2f04bc1729ae3f92ba1` |
| `skills-builtin.zip` | 2,550,960 | `4761f3e7355704f2392fc557291a3a92d5af6fa7365f17b8acbfbc22249ae498` |
| `voice-1.4.0.zip` | 134,146,357 | `f51079dfe83117359e8b7ea53af347c1b7a42f31743ab037252cee1b8f7b29a6` |

| 检查 | 结果 |
|---|---|
| runtime 包纯度（只有 `macos/`） | ✅ |
| `findRootWith(tmp, macos/bin/python3)` → 根 = `_runtime` | ✅ |
| 8 条符号链接（`bin/python3 → python3.12` 等）完好可达 | ✅ |
| `smokeTestRuntime`（真起 python 打印版本） | ✅ |
| `planSkillDirs` 7 个内置技能全过，无 `user`/`_runtime` | ✅ |
| voice `manifest.json` → `id=voice` / `version=1.4.0` | ✅ |
| `__MACOSX` / `.DS_Store` / `._*` 条目 | ✅ 0 条 |
| `testzip()` 三个包完整性 | ✅ 完好 |

> `blocks.json` **不要手工塞进服务端 `files/` 目录**：服务端发布时以自己生成的为准，
> 手工覆盖会让 `latest.json` 的 size/sha 与实际附件对不上。
