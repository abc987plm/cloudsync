<#
.SYNOPSIS
    CloudSync Drive 构建脚本（T-01）。

.DESCRIPTION
    默认以 CGO_ENABLED=0 构建（本机没有 MinGW）。所有版本信息通过 -ldflags -X 注入
    internal/version 的四个变量。

.PARAMETER Version
    语义化版本号，默认 dev。

.PARAMETER Cgo
    1 表示走 cgo 构建（需 MinGW-w64）；默认 0。

.PARAMETER LintOnly
    只做 gofmt 检查与 go vet。

.PARAMETER DepsCheck
    断言 model/store/transport/sync 不依赖任何 cgo 包（CI 门禁）。

.PARAMETER Clean
    清理 dist/ 产物。

.EXAMPLE
    powershell -File scripts/build.ps1 -Version 1.0.0
#>
[CmdletBinding()]
param(
    [string]$Version = "dev",
    [string]$Cgo = "0",
    [switch]$LintOnly,
    [switch]$DepsCheck,
    [switch]$Clean
)

$ErrorActionPreference = "Stop"
$repoRoot = Split-Path -Parent $PSScriptRoot
Push-Location $repoRoot
try {
    if ($Clean) {
        if (Test-Path "dist") { Remove-Item -Recurse -Force "dist" }
        Write-Host "[clean] dist/ 已清理" -ForegroundColor Green
        return
    }

    if ($LintOnly) {
        Write-Host "[lint] gofmt 检查 ..." -ForegroundColor Cyan
        $unformatted = & gofmt -l ./cmd ./internal
        if ($unformatted) {
            Write-Host "[lint] 以下文件未格式化：" -ForegroundColor Red
            $unformatted | ForEach-Object { Write-Host "  $_" }
            exit 1
        }
        Write-Host "[lint] go vet ..." -ForegroundColor Cyan
        $env:CGO_ENABLED = "0"
        & go vet ./...
        if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
        Write-Host "[lint] OK（golangci-lint 如已安装可另行执行）" -ForegroundColor Green
        return
    }

    if ($DepsCheck) {
        # 核心层禁止间接依赖 cgo 包：否则 Linux CI 跑不了单测、用户机器必须装 MinGW。
        $corePkgs = @(
            "./internal/model/...",
            "./internal/store/...",
            "./internal/transport/...",
            "./internal/sync/..."
        )
        $leaks = @()
        foreach ($pkg in $corePkgs) {
            # 目录尚未创建的包跳过（M1 只有 model/store/driver，transport/sync 属后续批次）：
            # 这样门禁现在就能跑通，等包出现后自动纳入检查，不需要改脚本。
            $dir = $pkg -replace '^\./', '' -replace '/\.\.\.$', ''
            if (-not (Test-Path $dir)) {
                Write-Host "[deps-check] 跳过（尚未创建）：$dir" -ForegroundColor DarkGray
                continue
            }
            $cgoFiles = & go list -deps -f '{{if .CgoFiles}}{{.ImportPath}}{{end}}' $pkg 2>$null
            $bad = $cgoFiles | Where-Object { $_ -and ($_ -notmatch '^github\.com/cloudsync/drive') }
            if ($bad) { $leaks += $bad }
        }
        if ($leaks.Count -gt 0) {
            Write-Host "[deps-check] 核心层泄漏了 cgo 依赖：" -ForegroundColor Red
            $leaks | Sort-Object -Unique | ForEach-Object { Write-Host "  $_" }
            exit 1
        }
        Write-Host "[deps-check] OK：model/store/transport/sync 均无 cgo 依赖" -ForegroundColor Green
        return
    }

    $commit = "dev"
    if (Test-Path ".git") {
        $commit = (& git rev-parse --short HEAD 2>$null)
        if (-not $commit) { $commit = "dev" }
    }
    $buildTime = (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ")
    $gitTree = "clean"
    if (Test-Path ".git") {
        $dirty = & git status --porcelain 2>$null
        if ($dirty) { $gitTree = "dirty" }
    }

    $ldflags = @(
        "-X github.com/cloudsync/drive/internal/version.Version=$Version",
        "-X github.com/cloudsync/drive/internal/version.Commit=$commit",
        "-X github.com/cloudsync/drive/internal/version.BuildTime=$buildTime",
        "-X github.com/cloudsync/drive/internal/version.GitTree=$gitTree"
    ) -join " "

    if (-not (Test-Path "dist")) { New-Item -ItemType Directory -Path "dist" | Out-Null }

    $env:CGO_ENABLED = $Cgo
    Write-Host "[build] CGO_ENABLED=$Cgo version=$Version commit=$commit" -ForegroundColor Cyan
    & go build -trimpath -ldflags $ldflags -o dist/cloudsync.exe ./cmd/cloudsync
    if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }

    $size = [math]::Round((Get-Item "dist/cloudsync.exe").Length / 1MB, 2)
    Write-Host "[build] 产物 dist/cloudsync.exe（$size MB）" -ForegroundColor Green
}
finally {
    Pop-Location
}
