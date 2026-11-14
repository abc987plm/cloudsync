<#
.SYNOPSIS
    Spike-3 存储基准（T-03 门禁）。

.DESCRIPTION
    跑两个 benchmark：
      1. BenchmarkNodesList   —— 10 万条目目录首页查询的 P95（门禁 ≤120ms）
      2. BenchmarkNodesUpsert —— 500 行/事务的批量 upsert 速率（门禁 ≥800 行/s）

    行数由 -Rows 控制（等价环境变量 CSD_BENCH_ROWS）：
      -Rows 200000   本轮默认（本机可跑完，约 20–60s 建库）
      -Rows 2000000  Spike-3 的完整门禁口径（很慢，约 10–20min，按需执行）

.EXAMPLE
    powershell -File scripts/bench-store.ps1
    powershell -File scripts/bench-store.ps1 -Rows 2000000
#>
[CmdletBinding()]
param(
    [int]$Rows = 200000,
    [string]$Bench = "."
)

$ErrorActionPreference = "Stop"
$repoRoot = Split-Path -Parent $PSScriptRoot
Push-Location $repoRoot
try {
    $env:CGO_ENABLED = "0"
    $env:CSD_BENCH_ROWS = "$Rows"
    Write-Host "[bench] CSD_BENCH_ROWS=$Rows （建库阶段会先写入 $Rows 行，请耐心等待）" -ForegroundColor Cyan

    & go test ./internal/store/... -bench=$Bench -benchtime=1x -run='^$' -v -timeout 60m
    if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }

    Write-Host ""
    Write-Host "[bench] 判读口径：" -ForegroundColor Green
    Write-Host "  p95_ms  ≤ 120   目录枚举单次 P95（Spike-3 门禁）"
    Write-Host "  rows/s  ≥ 800   批量 upsert 速率（Spike-3 门禁）"
    Write-Host "  不达标则按 SDD §3.3 切 mattn/go-sqlite3（0.5 人日）"
}
finally {
    Remove-Item Env:CSD_BENCH_ROWS -ErrorAction SilentlyContinue
    Pop-Location
}
