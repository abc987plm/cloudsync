# check-license-compat.ps1 —— 许可证合规 CI 门禁（T-36 / P1-07）。
#
# 逻辑本体在 scripts/license-audit（Go），本脚本只是 CI 入口薄封装：
#   1. go run ./scripts/license-audit -check（非零码即失败）；
#   2. 校验 vendored 树的 PROVENANCE.yaml 存在且含 pinned 版本；
#   3. 输出结论供 CI 日志归档。
# 用法：powershell -File scripts/check-license-compat.ps1
$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $PSScriptRoot
Set-Location $root

Write-Host "== 许可证合规门禁 =="

# ① 驱动矩阵 ↔ 事实源交叉校验 + AGPL 回填断言 + SPDX 白名单 + 依赖闭包 ≤18。
Write-Host "[1/3] go run ./scripts/license-audit -check"
go run ./scripts/license-audit -check
if ($LASTEXITCODE -ne 0) {
    Write-Host "FAIL: license-audit 报告不一致，见上方 failures 清单"
    exit 1
}

# ② vendored 树溯源文件存在性。
$prov = Join-Path $root "third_party/alist/PROVENANCE.yaml"
if (-not (Test-Path $prov)) {
    Write-Host "FAIL: 缺少 third_party/alist/PROVENANCE.yaml"
    exit 1
}
$content = Get-Content $prov -Raw -Encoding UTF8
if ($content -notmatch "v3\.66\.0") {
    Write-Host "FAIL: PROVENANCE.yaml 缺 pinned 版本 v3.66.0"
    exit 1
}
Write-Host "[2/3] third_party/alist/PROVENANCE.yaml OK (pinned v3.66.0)"

# ③ NOTICE 已生成且含 AGPL 归属段。
$notice = Join-Path $root "NOTICE"
if (-not (Test-Path $notice)) {
    Write-Host "FAIL: 缺少 NOTICE（运行 scripts/gen-notices.ps1 生成）"
    exit 1
}
$noticeContent = Get-Content $notice -Raw -Encoding UTF8
if ($noticeContent -notmatch "AGPL") {
    Write-Host "FAIL: NOTICE 缺 AGPL 归属段"
    exit 1
}
Write-Host "[3/3] NOTICE OK"

Write-Host "PASS: 许可证合规门禁全绿"
exit 0
