<#
.SYNOPSIS
    T-41 崩溃/隔离基线：panic → DRIVER_PANIC → 连续 3 次熔断 → 其余驱动零影响。

.DESCRIPTION
    跑 internal/driver 与 internal/service 下 T-41 隔离用例各 -Rounds 轮：
      - TestT41PanicBreakerIsPerInstance   驱动层：4 实例，1 个熔断，3 个零污染
      - TestT41ProtocolChangeIsolation     服务层：协议变更后 3 账号任务 100% done
      - TestT41PanicIsolated               service 授权面 panic → DRIVER_PANIC
    每轮计时，输出总耗时与通过率；任何一轮失败即 exit 1（CI 门禁）。

.PARAMETER Rounds
    重复轮数；默认 3。

.PARAMETER Out
    基线 JSON 输出；默认 docs/api-snapshots/t41-crash.json。
#>
[CmdletBinding()]
param(
    [int]$Rounds = 3,
    [string]$Out = "docs/api-snapshots/t41-crash.json"
)

$ErrorActionPreference = "Stop"
$repoRoot = Split-Path -Parent $PSScriptRoot
Push-Location $repoRoot
try {
    $env:CGO_ENABLED = "0"
    $pattern = 'TestT41PanicBreakerIsPerInstance|TestT41ProtocolChangeIsolation|TestT41PanicIsolated'
    $samples = @()
    $allPass = $true
    for ($i = 0; $i -lt $Rounds; $i++) {
        $sw = [System.Diagnostics.Stopwatch]::StartNew()
        & go test ./internal/driver ./internal/service -run $pattern -count=1
        $code = $LASTEXITCODE
        $sw.Stop()
        $ms = [math]::Round($sw.Elapsed.TotalMilliseconds, 2)
        $samples += $ms
        Write-Host "[crash] 第 $($i + 1)/$Rounds 轮：$ms ms，exit=$code" -ForegroundColor $(if ($code -eq 0) { 'Green' } else { 'Red' })
        if ($code -ne 0) { $allPass = $false; break }
    }

    $p50 = 0
    if ($samples.Count -gt 0) {
        $sorted = @($samples | Sort-Object)
        $p50 = $sorted[[math]::Floor(($sorted.Count - 1) * 0.50)]
    }
    $result = [ordered]@{
        generatedAt    = (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ")
        testPattern    = $pattern
        rounds         = $Rounds
        completedRounds = $samples.Count
        elapsedMs      = $samples
        elapsedP50Ms   = $p50
        pass           = $allPass
        assertions     = @(
            "panic -> DRIVER_PANIC（SafeCall 隔离，进程不崩）",
            "连续 3 次 panic -> DRIVER_PANIC_DISABLED（30min 熔断）",
            "熔断按实例独立，其余 3 驱动可用性 100%",
            "协议变更变更后其余 3 账号任务 100% done、队列不堵塞"
        )
        note           = "真机 mitm 注入与真实 panic 观测见 docs/uat-m15-manual.md UAT-27（账号未提供，留待后续）。"
    }

    $jsonDir = Split-Path -Parent $Out
    if ($jsonDir -and -not (Test-Path $jsonDir)) { New-Item -ItemType Directory -Force -Path $jsonDir | Out-Null }
    $json = $result | ConvertTo-Json -Depth 6
    [System.IO.File]::WriteAllText((Join-Path $repoRoot $Out), $json, [System.Text.Encoding]::UTF8)

    Write-Host ""
    Write-Host "[crash] 通过率：$($samples.Count)/$Rounds，P50=$p50 ms" -ForegroundColor $(if ($allPass) { 'Green' } else { 'Red' })
    Write-Host "[crash] 基线已写入 $Out" -ForegroundColor Green
    if (-not $allPass) { exit 1 }
}
finally {
    Pop-Location
}
