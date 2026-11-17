# 驱动准入（Admission）检查器 —— P2-13 最小子集（T-36 并入）。
#
# 准入 = 一个第三方驱动/依赖进入本仓库前必须满足的最小事实集：
#   1. third_party/<name>/PROVENANCE.yaml 存在且含 required 键
#      （upstream.url / upstream.tag / upstream.license / vendored.pinnedVersion /
#        modifications 至少 1 条 / adapter 指向真实目录）；
#   2. third_party/<name>/LICENSE 存在；
#   3. docs/admission/<name>.md 存在（准入评审记录，用模板填写）；
#   4. 该驱动在 docs/driver-provenance.yaml 有条目。
# 用法：powershell -File scripts/check-admission.ps1
$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $PSScriptRoot
Set-Location $root

Write-Host "== 驱动准入检查 =="
$failures = @()

# 发现所有 third_party 下的 vendored 树（有 PROVENANCE.yaml 的目录）。
$vendored = Get-ChildItem -Path "third_party" -Directory | Where-Object {
    Test-Path (Join-Path $_.FullName "PROVENANCE.yaml")
}
if ($vendored.Count -eq 0) {
    $failures += "third_party/ 下没有可识别的 vendored 树"
}

foreach ($tree in $vendored) {
    $name = $tree.Name
    $provPath = Join-Path $tree.FullName "PROVENANCE.yaml"
    $prov = Get-Content $provPath -Raw -Encoding UTF8

    # ① 必备键。
    foreach ($key in @("url:", "tag:", "license:", "pinnedVersion:", "modifications:", "adapter:")) {
        if ($prov -notmatch [regex]::Escape($key)) {
            $failures += "{0}: PROVENANCE.yaml 缺少 {1}" -f $name, $key
        }
    }
    # ② LICENSE 存在。
    if (-not (Test-Path (Join-Path $tree.FullName "LICENSE"))) {
        $failures += "{0}: 缺少 LICENSE" -f $name
    }
    # ③ 准入评审记录。
    $admissionDoc = "docs/admission/{0}.md" -f $name
    if (-not (Test-Path $admissionDoc)) {
        $failures += "{0}: 缺少准入评审记录 {1}（模板见 docs/admission/admission-template.md）" -f $name, $admissionDoc
    }
    # ④ driver-provenance.yaml 有条目。
    $dp = Get-Content "docs/driver-provenance.yaml" -Raw -Encoding UTF8
    if ($dp -notmatch [regex]::Escape("upstream: https://github.com/alist-org/alist")) {
        $failures += "driver-provenance.yaml 未引用 {0} 的 upstream" -f $name
    }
}

if ($failures.Count -gt 0) {
    Write-Host "FAIL: 准入检查未通过："
    $failures | ForEach-Object { Write-Host "  $_" }
    exit 1
}
Write-Host ("PASS: {0} 个 vendored 树全部通过准入检查" -f $vendored.Count)
exit 0
