# check-alist-import.ps1 —— CI 反向校验（铁律 §3.8.1）：
# third_party/alist 只允许被 internal/driver/alistadapter import。
#
# 实现：go list -f 展开 ./... 的直接依赖，收集所有 import 了
# github.com/cloudsync/drive/third_party/alist 的包，断言其路径
# 只有 internal/driver/alistadapter（及其测试二进制）。
# 用法：powershell -File scripts/check-alist-import.ps1
$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $PSScriptRoot
Set-Location $root

Write-Host "== alist 反向导入校验 =="
$prefix = "github.com/cloudsync/drive/third_party/alist"

$lines = go list -f '{{.ImportPath}}|{{join .Imports \" \"}}|{{join .TestImports \" \"}}|{{join .XTestImports \" \"}}' ./... 2>$null
if ($LASTEXITCODE -ne 0) {
    Write-Host "FAIL: go list 失败"
    exit 1
}

$violations = @()
foreach ($line in $lines) {
    $parts = $line -split "\|", 4
    $pkg = $parts[0]
    $imports = ($parts[1..3] -join " ") -split " " | Where-Object { $_ }
    $hit = $imports | Where-Object { $_.StartsWith($prefix) }
    if ($hit -and -not $pkg.StartsWith("github.com/cloudsync/drive/internal/driver/alistadapter")) {
        $violations += "{0} -> {1}" -f $pkg, ($hit -join ", ")
    }
}

# third_party 树内部的自引用合法（同 module），已按前缀排除规则豁免——
# 但 third_party 的包路径以 third_party/alist 开头，同样被豁免。
if ($violations.Count -gt 0) {
    Write-Host "FAIL: 以下包违规 import third_party/alist："
    $violations | ForEach-Object { Write-Host "  $_" }
    exit 1
}
Write-Host "PASS: third_party/alist 仅被 alistadapter 引用"
exit 0
