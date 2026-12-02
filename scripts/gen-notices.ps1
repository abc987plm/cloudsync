# gen-notices.ps1 —— 生成 NOTICE（T-36 / gen-notices）。
#
# NOTICE 是二进制分发的第三方归属声明：由 docs/driver-provenance.yaml
# 的受控格式生成，包含：
#   1. 本项目许可证声明头；
#   2. vendored alist（AGPL-3.0-or-later）的完整归属与源码提供义务；
#   3. 全部直接依赖的名称/版本/许可证清单。
# 每次依赖闭包或驱动矩阵变化后必须重跑本脚本（check-license-compat 会校验）。
# 用法：powershell -File scripts/gen-notices.ps1
$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $PSScriptRoot
Set-Location $root

$doc = Get-Content (Join-Path $root "docs/driver-provenance.yaml") -Encoding UTF8
$alistLicense = Get-Content (Join-Path $root "third_party/alist/LICENSE") -Raw -Encoding UTF8

$lines = @()
$lines += "NOTICE"
$lines += "======"
$lines += ""
$lines += "本产品以 AGPL-3.0-or-later 开源，并包含第三方开源组件。本文件列出"
$lines += "全部第三方组件的归属与许可证信息。各组件的完整许可证文本见其"
$lines += "源码仓库或 docs/driver-provenance.yaml 的出处链接。"
$lines += ""

# ---- 驱动归属 ----
$inDrivers = $false
$inDeps = $false
$drivers = @()
$deps = @()
foreach ($line in $doc) {
    $t = $line.Trim()
    if ($t -match "^drivers:\s*$") { $inDrivers = $true; $inDeps = $false; continue }
    if ($t -match "^dependencies:\s*$") { $inDeps = $true; $inDrivers = $false; continue }
    if ($t -eq "" -or $t.StartsWith("#")) { continue }
    if ($inDrivers) {
        if ($t.StartsWith("- id:")) {
            $drivers += @{ id = $t.Substring(5).Trim(); license = ""; origin = ""; host = "" }
        } elseif ($drivers.Count -gt 0) {
            $parts = $t -split ":", 2
            if ($parts.Count -eq 2) {
                $drivers[$drivers.Count - 1][$parts[0].Trim()] = $parts[1].Trim()
            }
        }
    }
    if ($inDeps) {
        if ($t.StartsWith("- name:")) {
            $deps += @{ name = $t.Substring(7).Trim(); version = ""; license = "" }
        } elseif ($deps.Count -gt 0) {
            $parts = $t -split ":", 2
            if ($parts.Count -eq 2) {
                $deps[$deps.Count - 1][$parts[0].Trim()] = $parts[1].Trim()
            }
        }
    }
}

$lines += "1. 驱动组件"
$lines += "----------"
foreach ($d in $drivers) {
    $lines += ("  - {0}  许可证: {1}  来源: {2}  宿主: {3}" -f $d.id, $d.license, $d.origin, $d.host)
    if ($d.ContainsKey("upstream") -and $d.upstream) {
        $lines += ("    上游: {0} (pinned {1})" -f $d.upstream, $d.pinned)
    }
}
$lines += ""

# ---- AGPL 关键声明 ----
$lines += "2. AGPL-3.0-or-later 组件（第三方派生驱动）"
$lines += "----------"
$lines += "本产品包含源自 alist (https://github.com/alist-org/alist) v3.66.0 的"
$lines += "驱动代码（vendored 于 third_party/alist，经最小裁剪与 import 前缀重写）。"
$lines += "该部分代码以 GNU Affero General Public License v3.0 或更高版本许可。"
$lines += "按照 AGPL-3.0 第 13 条，本产品的完整对应源码（含该部分修改）可在以下地址获取："
$lines += "  https://github.com/cloudsync/drive"
$lines += ""
$lines += "alist 许可证声明（摘自 third_party/alist/LICENSE 前部）："
$firstLicense = ($alistLicense -split "`n" | Select-Object -First 8) -join "`n"
$lines += $firstLicense
$lines += "...（完整文本见 third_party/alist/LICENSE）"
$lines += ""

# ---- 依赖清单 ----
$lines += "3. 直接依赖（{0} 个）" -f $deps.Count
$lines += "----------"
foreach ($dep in $deps) {
    $lines += ("  - {0} {1}  [{2}]" -f $dep.name, $dep.version, $dep.license)
}
$lines += ""

Set-Content -Path (Join-Path $root "NOTICE") -Value ($lines -join "`r`n") -Encoding UTF8
Write-Host ("NOTICE 已生成: 驱动 {0} 个，依赖 {1} 个" -f $drivers.Count, $deps.Count)
