# 编译 im-bridge 组件里的独立 Go worker（组件\im-bridge）
#
# 为什么需要单独一步：worker 是个**独立 Go 模块**（有自己的 go.mod），
# 主程序的 `go build ./...` 不会带上它（Go 有意跳过嵌套模块）。
# 而它又必须随组件块/安装包分发，于是各构建脚本在出包前统一调本脚本
# （与 编译语音输入法.ps1 同口径——内置组件的编译产物不入 git，出包现场编译）。
#
# 用法：powershell -NoProfile -ExecutionPolicy Bypass -File 打包\编译im-bridge.ps1
#   -SkipIfRunning  正在运行就跳过（默认关：会先关掉旧实例再编，避免文件占用）
param([switch]$SkipIfRunning)
$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $PSScriptRoot
$srcDir = Join-Path $root "组件\im-bridge\src"
$exe = Join-Path $root "组件\im-bridge\im-bridge.exe"

if (-not (Test-Path (Join-Path $srcDir "go.mod"))) {
  Write-Host "跳过：组件\im-bridge\src\go.mod 不存在"
  exit 0
}

# 它可能正被主程序当作子进程持有（exe 被占用时 go build 写不进去）→ 先关掉
$old = @(Get-CimInstance Win32_Process -Filter "Name='im-bridge.exe'" -ErrorAction SilentlyContinue |
  Where-Object { $_.ExecutablePath -eq $exe })
if ($SkipIfRunning -and $old.Count -gt 0) {
  Write-Host "im-bridge 正在运行，按 -SkipIfRunning 跳过编译"
  exit 0
}
foreach ($p in $old) {
  Write-Host ("关闭旧 im-bridge 实例 pid=" + $p.ProcessId)
  try { Stop-Process -Id $p.ProcessId -Force -ErrorAction Stop } catch { }
}
if ($old.Count -gt 0) { Start-Sleep -Milliseconds 800 }

Push-Location $srcDir
try {
  # 与 README 开发口径一致：GOPROXY 走国内镜像、跳过 sumdb 校验
  $env:GOPROXY = "https://goproxy.cn,direct"
  $env:GOSUMDB = "off"
  go build -ldflags "-s -w" -o $exe .
  if ($LASTEXITCODE -ne 0) { throw "im-bridge go build 失败（组件\im-bridge\src）" }
  $size = [math]::Round((Get-Item $exe).Length / 1MB, 1)
  Write-Host "完成：$exe（${size}MB，随组件一起编译）"
} finally {
  Pop-Location
}
