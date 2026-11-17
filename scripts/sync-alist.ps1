# sync-alist.ps1 —— vendoring 复现脚本（T-36）。
#
# 把本轮手工 vendoring 固化为可重复执行的过程：
#   1. 按 PROVENANCE.yaml 的 pinned tag 从 goproxy.cn 拉取上游 module zip；
#   2. 解包到 third_party/alist（先清空旧树，保证幂等）；
#   3. 应用 prune-manifest：目录 keep 集之外的删除 + 文件级 delete；
#   4. 重写 import 前缀 + internal/ → core/ 目录改名；
#   5. 注入 conf 裁剪与 op_minimal（这两处是手工裁决，脚本给出生成提示）；
#   6. 重建 go.mod/go.sum（go mod tidy）并编译验证；
#   7. 输出 PROVENANCE diff（上游 tag 与本地树的差异摘要）。
#
# 用法：powershell -File scripts/sync-alist.ps1 [-Tag v3.66.0]
param(
    [string]$Tag = "v3.66.0"
)
$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $PSScriptRoot
Set-Location $root

$target = Join-Path $root "third_party/alist"
$upstreamMod = "github.com/alist-org/alist/v3"
$prefix = "github.com/cloudsync/drive/third_party/alist"

Write-Host "== sync-alist: $upstreamMod@$Tag -> third_party/alist =="

# ① 读取 pinned 版本一致性。
$prov = Get-Content (Join-Path $target "PROVENANCE.yaml") -Raw -Encoding UTF8
if ($prov -notmatch [regex]::Escape($Tag)) {
    Write-Host "注意: PROVENANCE.yaml 中未记录 $Tag（首次同步或升级，请手动核对后更新）"
}

# ② 拉取 module zip（goproxy.cn；GitHub 直连在本环境被代理拦截）。
Write-Host "[1/6] go mod download $upstreamMod@$Tag"
$env:GOPROXY = "https://goproxy.cn,direct"
Push-Location $root
go mod download -x "$upstreamMod@$Tag"
if ($LASTEXITCODE -ne 0) { Pop-Location; Write-Host "FAIL: 拉取失败"; exit 1 }
Pop-Location

# 从 GOMODCACHE 的 cache/download 中找到 zip。
$zipPath = Join-Path $env:GOMODCACHE ("cache/download/github.com/alist-org/alist/v3/@v/{0}.zip" -f $Tag)
if (-not (Test-Path $zipPath)) {
    Write-Host "FAIL: 找不到 $zipPath"
    exit 1
}

# ③ 解包到临时目录并清空目标树（保留 PROVENANCE 与 prune-manifest）。
Write-Host "[2/6] 解包与清空"
$tmp = Join-Path $env:TEMP ("alist-sync-{0}" -f [guid]::NewGuid().ToString("N"))
Expand-Archive -Path $zipPath -DestinationPath $tmp -Force
$src = Join-Path $tmp ("alist-{0}" -f $Tag.TrimStart("v"))
if (-not (Test-Path $src)) { $src = Get-ChildItem $tmp | Select-Object -First 1 -ExpandProperty FullName }

$keepFiles = @("PROVENANCE.yaml", "alist-prune-manifest.yaml", "LICENSE")
$backup = @{}
foreach ($f in $keepFiles) {
    $p = Join-Path $target $f
    if (Test-Path $p) { $backup[$f] = Get-Content $p -Raw -Encoding UTF8 }
}
Remove-Item -Recurse -Force $target -Confirm:$false
New-Item -ItemType Directory -Path $target | Out-Null
foreach ($f in $keepFiles) {
    if ($backup.ContainsKey($f)) {
        Set-Content -Path (Join-Path $target $f) -Value $backup[$f] -Encoding UTF8 -NoNewline
    }
}

# ④ 按 prune-manifest 执行目录 keep + 文件 delete。
Write-Host "[3/6] 裁剪"
$manifestPath = Join-Path $target "alist-prune-manifest.yaml"
$keepDirs = @()
$deleteFiles = @()
$section = ""
foreach ($line in Get-Content $manifestPath -Encoding UTF8) {
    $t = $line.Trim()
    if ($t -match "^keep:\s*$") { $section = "keep"; continue }
    if ($t -match "^delete:\s*$") { $section = "delete"; continue }
    if ($t -eq "" -or $t.StartsWith("#")) { continue }
    if ($t -match "^-\s+(.+)$") {
        $item = $Matches[1].Trim().Trim('"')
        if ($section -eq "keep") { $keepDirs += $item }
        if ($section -eq "delete") { $deleteFiles += $item }
    }
}

foreach ($d in $keepDirs) {
    $from = Join-Path $src $d
    $to = Join-Path $target $d
    if (Test-Path $from) {
        New-Item -ItemType Directory -Path $to -Force | Out-Null
        Copy-Item -Path (Join-Path $from "*") -Destination $to -Recurse -Force
    }
}
foreach ($f in $deleteFiles) {
    $p = Join-Path $target $f
    if (Test-Path $p) { Remove-Item -Force $p -Confirm:$false }
}
# 测试文件整体删除（manifest 的 **/*_test.go）。
Get-ChildItem -Path $target -Recurse -Filter "*_test.go" | Remove-Item -Force -Confirm:$false

# ⑤ 目录改名 + import 前缀重写。
Write-Host "[4/6] 重写 module path 与目录改名"
if (Test-Path (Join-Path $target "internal")) {
    Rename-Item (Join-Path $target "internal") "core"
}
$goFiles = Get-ChildItem -Path $target -Recurse -Filter "*.go"
foreach ($f in $goFiles) {
    $c = Get-Content $f.FullName -Raw -Encoding UTF8
    $c = $c.Replace("github.com/alist-org/alist/v3/internal/", "$prefix/core/")
    $c = $c.Replace("github.com/alist-org/alist/v3/", "$prefix/")
    Set-Content -Path $f.FullName -Value $c -Encoding UTF8 -NoNewline
}

# ⑥ 手工裁决点提示（conf_freeze / op_minimal 无法自动重生成，需人工核对）。
Write-Host "[5/6] 手工裁决点"
Write-Host @"
  以下两处是脚本无法自动复现的手工裁决（对照 PROVENANCE.yaml modifications）：
  1. core/conf/config.go：删除 DefaultConfig 函数体（conf_freeze）；
  2. core/op/op_minimal.go：从 git 历史恢复本文件（minimal_op）。
  若这两处与上一版 vendored 树不一致，请人工核对 diff。
"@

# ⑦ go.mod 重建与编译验证。
Write-Host "[6/6] go.mod 重建与编译验证"
Set-Content -Path (Join-Path $target "go.mod") -Value @"
module $prefix

go 1.25.0
"@ -Encoding UTF8
Push-Location $target
go mod tidy
if ($LASTEXITCODE -ne 0) { Pop-Location; Write-Host "FAIL: third_party go mod tidy 失败"; exit 1 }
go build ./...
if ($LASTEXITCODE -ne 0) { Pop-Location; Write-Host "FAIL: third_party 编译失败"; exit 1 }
Pop-Location
Push-Location $root
go mod tidy
go build ./...
if ($LASTEXITCODE -ne 0) { Pop-Location; Write-Host "FAIL: 主模块编译失败"; exit 1 }
Pop-Location

Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
Write-Host "PASS: vendoring 完成（$Tag）。请人工核对 PROVENANCE diff 后提交。"
