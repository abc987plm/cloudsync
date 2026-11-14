<#
.SYNOPSIS
    开发期一键启动（T-01）。目前只起后端；T-10 之后再起 Vite dev server。

.DESCRIPTION
    以 info 级别在前台启动，Ctrl+C 退出。会自动带上 -self-test 之外的默认参数。
    如果已经有一个实例在跑，第二个进程会打印「已有实例在运行」并退出（单实例锁验证）。

.PARAMETER Port
    覆盖 HTTP 端口。0 表示用配置文件的 5244。

.PARAMETER LogLevel
    日志级别，默认 DEBUG。

.PARAMETER SelfTest
    自检模式：启动后运行 N 秒自动退出（CI/冒烟用）。
#>
[CmdletBinding()]
param(
    [int]$Port = 0,
    [string]$LogLevel = "DEBUG",
    [int]$SelfTest = 0
)

$ErrorActionPreference = "Stop"
$repoRoot = Split-Path -Parent $PSScriptRoot
Push-Location $repoRoot
try {
    $env:CGO_ENABLED = "0"
    $args = @("run", "./cmd/cloudsync", "--log-level=$LogLevel")
    if ($Port -gt 0) { $args += "--port=$Port" }
    if ($SelfTest -gt 0) { $args += "--self-test=${SelfTest}s" }

    Write-Host "[dev] go $($args -join ' ')" -ForegroundColor Cyan
    Write-Host "[dev] Ctrl+C 退出" -ForegroundColor DarkGray
    & go @args
    exit $LASTEXITCODE
}
finally {
    Pop-Location
}
