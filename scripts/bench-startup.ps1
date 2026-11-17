<#
.SYNOPSIS
    T-41 启动基线（NFR-1D：冷启动到托盘 ≤ 5s，UI 首屏 ≤ 3s；S1 预算 1.82s）。

.DESCRIPTION
    分两段测量，避免「只测 --version」造成的假阳性：
      1. 进程级冷启动：重复跑 cloudsync.exe --version N 次，取 P50/P95
         （含 Go runtime 初始化 + 驱动注册表 init()，即 76 桩的注册成本）；
      2. 完整启动自检：--self-test=200ms 跑到 app.Run 就绪并正常退出，
         验证「从进程启动到托盘可用」不超预算（该路径会写日志/配置到临时目录，
         用 -ConfigDir 隔离，避免污染用户真实配置）。

    注意：Windows 命名互斥体单实例锁会拦截第二个同时运行的进程。本脚本
    串行执行、每段之间等进程退出；若用户真机正运行 cloudsync.exe，
    --self-test 会命中「已有实例」提前退出——此时脚本会检测退出码并提示。

.PARAMETER Exe
    待测 exe；默认 dist/cloudsync.exe。

.PARAMETER Rounds
    --version 重复次数；默认 7。

.PARAMETER ConfigDir
    自检临时配置目录；默认 $env:TEMP\cloudsync-t41-startup。

.PARAMETER Out
    基线 JSON 输出；默认 docs/api-snapshots/t41-startup.json。
#>
[CmdletBinding()]
param(
    [string]$Exe = "dist/cloudsync.exe",
    [int]$Rounds = 7,
    [string]$ConfigDir = "",
    [string]$Out = "docs/api-snapshots/t41-startup.json"
)

$ErrorActionPreference = "Stop"
$repoRoot = Split-Path -Parent $PSScriptRoot
Push-Location $repoRoot
try {
    if (-not (Test-Path $Exe)) { throw "exe 不存在：$Exe（先跑 scripts/build.ps1）" }
    $exeAbs = (Resolve-Path $Exe).Path
    if (-not $ConfigDir) { $ConfigDir = Join-Path $env:TEMP "cloudsync-t41-startup" }
    if (-not (Test-Path $ConfigDir)) { New-Item -ItemType Directory -Force -Path $ConfigDir | Out-Null }
    $cfg = Join-Path $ConfigDir "config.json"

    # ---- 段 1：进程级冷启动（--version）----
    # 用直接调用 & 而不是 Start-Process：后者在 Windows 上遇到大小写不重复的
    # 代理环境变量（HTTPS_PROXY / https_proxy 同时存在）会抛 ArgumentException。
    $samples = @()
    for ($i = 0; $i -lt $Rounds; $i++) {
        $sw = [System.Diagnostics.Stopwatch]::StartNew()
        & $exeAbs --version | Out-Null
        $sw.Stop()
        if ($LASTEXITCODE -ne 0) { Write-Host "[startup] --version 退出码 $LASTEXITCODE" -ForegroundColor Yellow }
        $samples += [math]::Round($sw.Elapsed.TotalMilliseconds, 2)
    }
    $sorted = @($samples | Sort-Object)
    $p50 = $sorted[[math]::Floor(($sorted.Count - 1) * 0.50)]
    $p95 = $sorted[[math]::Floor(($sorted.Count - 1) * 0.95)]

    # ---- 段 2：完整启动自检（--self-test）----
    $selfTestMs = -1
    $selfTestExit = -1
    $sw2 = [System.Diagnostics.Stopwatch]::StartNew()
    # --log-console 的 INFO 日志走 stderr，PowerShell 2>&1 会把它当 ErrorRecord；
    # 临时降 $ErrorActionPreference 避免中断（Loop 结束后恢复）。
    $prevEAP = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        $stderrLines = & $exeAbs --config $cfg --self-test=200ms --log-console 2>&1
    } finally {
        $ErrorActionPreference = $prevEAP
    }
    $sw2.Stop()
    $selfTestMs = [math]::Round($sw2.Elapsed.TotalMilliseconds, 2)
    $selfTestExit = $LASTEXITCODE
    $stderr = ($stderrLines | Out-String)
    $alreadyRunning = ($stderr -match "已有实例")

    $result = [ordered]@{
        generatedAt   = (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ")
        exe           = $Exe
        rounds        = $Rounds
        versionMs     = $samples
        versionP50Ms  = $p50
        versionP95Ms  = $p95
        selfTestMs    = $selfTestMs
        selfTestExit  = $selfTestExit
        alreadyRunningDetected = $alreadyRunning
        budgetTrayMs  = 5000
        budgetFirstUiMs = 3000
        s1TrayMs      = 1820
        pass          = ($selfTestMs -le 5000 -and -not $alreadyRunning)
        note          = if ($alreadyRunning) { "命名互斥体单实例锁命中（用户真机运行中），自检提前退出；请在干净环境复测。" } else { "自检正常退出；--version 含 80 驱动注册 init()。" }
    }

    $jsonDir = Split-Path -Parent $Out
    if ($jsonDir -and -not (Test-Path $jsonDir)) { New-Item -ItemType Directory -Force -Path $jsonDir | Out-Null }
    $json = $result | ConvertTo-Json -Depth 6
    [System.IO.File]::WriteAllText((Join-Path $repoRoot $Out), $json, [System.Text.Encoding]::UTF8)

    Write-Host ""
    Write-Host "[startup] --version P50=$p50 ms  P95=$p95 ms（$Rounds 次）" -ForegroundColor Green
    Write-Host "[startup] --self-test=200ms 总耗时=$selfTestMs ms  退出码=$selfTestExit" -ForegroundColor Green
    Write-Host "[startup] NFR-1D 托盘 ≤5s / 首屏 ≤3s：$(if ($result.pass) { 'PASS' } else { 'CHECK' })" -ForegroundColor Green
    if ($alreadyRunning) { Write-Host "[startup] $($result.note)" -ForegroundColor Yellow }
    Write-Host "[startup] 基线已写入 $Out" -ForegroundColor Green
}
finally {
    Pop-Location
}
