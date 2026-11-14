# e2e-webdav.ps1：真实 WebDAV 全链路端到端验证（任务 2）。
#
# 链路：webdav-fixture（BasicAuth + 可选降级开关）→ cloudsync.exe → HTTP API → 驱动 → fixture。
#
# 步骤：
#   1. 构建 fixture 与（必要时）cloudsync.exe；
#   2. 起 fixture（:17001）与 cloudsync（:17002，数据目录隔离到临时目录）；
#   3. 创建 webdav 账号（真实驱动 Init 校验凭据）；
#   4. mkdir → 上传 8MB（走暂存盘 + 传输队列，轮询任务 done）→ 上传中文/空格/# 文件名；
#   5. 列目录（游标分页）→ 流式下载 → SHA-256 逐字节比对；
#   6. 清理：删账号、杀进程、删临时目录。
#
# 注意：本机系统代理会拦 127.0.0.1，所有 curl 必须带 --noproxy '*'。
param(
    [int]$FixturePort = 17001,
    [int]$AppPort = 17002,
    [int]$SizeMB = 8
)

$ErrorActionPreference = 'Stop'
# curl 的输出是 UTF-8 字节；PS 5.1 默认按控制台代码页（GBK）解码会打碎中文，
# 导致 ConvertFrom-Json 解析含中文的响应失败。这里把控制台解码统一成 UTF-8。
try {
    [Console]::OutputEncoding = [System.Text.Encoding]::UTF8
    $OutputEncoding = [System.Text.Encoding]::UTF8
} catch {}
# 注意：本会话环境里同时存在 HTTPS_PROXY 与 https_proxy（大小写不同的重复键），
# PS 5.1 的 Start-Process **带重定向**时会因此抛"已添加项"异常，Env: 盘符枚举也会炸。
# 所以本脚本全程使用"无重定向"的 Start-Process + TCP/HTTP 探活，
# 诊断信息读应用自身的日志文件（数据目录已隔离到 $work）。
$repo = Split-Path -Parent $PSScriptRoot
$stamp = [guid]::NewGuid().ToString('N').Substring(0, 8)
$work = Join-Path $env:TEMP ("csd-e2e-" + $stamp)
$Base = "http://127.0.0.1:$AppPort/api/v1"
$Alias = "e2e"
$script:FixtureProc = $null
$script:AppProc = $null

function Write-Step([string]$msg) { Write-Host "[E2E] $msg" -ForegroundColor Cyan }

function New-CurlBody([string]$json) {
    # 中文 JSON 体必须走 UTF-8 文件，避免 PS 5.1 控制台代码页把中文打碎。
    $p = Join-Path $work ("body-" + [guid]::NewGuid().ToString('N').Substring(0, 6) + ".json")
    [System.IO.File]::WriteAllText($p, $json, (New-Object System.Text.UTF8Encoding($false)))
    return $p
}

function Invoke-Api {
    param([string]$Method, [string]$Url, [string]$BodyFile)
    $a = @('--noproxy', '*', '-s', '-S', '-X', $Method,
        '-H', 'Content-Type: application/json', '-H', 'X-CSD-Request: 1')
    if ($BodyFile) { $a += @('--data-binary', "@$BodyFile") }
    $a += $Url
    $out = & curl.exe @a
    if ($LASTEXITCODE -ne 0) { throw "curl 失败: $Method $Url (exit=$LASTEXITCODE)" }
    return ($out -join "`n")
}

function Assert-Envelope([string]$raw, [string]$what, [int]$expectCode = 0) {
    if (-not $raw) { throw "$what ：空响应" }
    $env2 = $raw | ConvertFrom-Json
    if ($env2.code -ne $expectCode) { throw "$what ：code=$($env2.code)（期望 $expectCode）msg=$($env2.msg) raw=$raw" }
    return $env2
}

function Wait-TaskDone([string]$taskId, [int]$timeoutSec = 120) {
    $deadline = (Get-Date).AddSeconds($timeoutSec)
    while ((Get-Date) -lt $deadline) {
        $raw = Invoke-Api GET "$Base/transfers/$taskId" $null
        $env2 = Assert-Envelope $raw "查询任务 $taskId"
        $st = $env2.data.state
        if ($st -eq 'done') { return $env2.data }
        if ($st -eq 'failed' -or $st -eq 'canceled') {
            throw "任务 $taskId 终态 $st code=$($env2.data.errorCode) detail=$($env2.data.errorDetail)"
        }
        Start-Sleep -Milliseconds 500
    }
    throw "任务 $taskId 超时（${timeoutSec}s）未完成"
}

function Stop-E2E {
    foreach ($p in @($script:AppProc, $script:FixtureProc)) {
        if ($p -and -not $p.HasExited) { try { $p.Kill() } catch {} }
    }
}

try {
    Write-Step "工作目录：$work"
    foreach ($d in @('share', 'appdata', 'local', 'dl')) {
        New-Item -ItemType Directory -Path (Join-Path $work $d) -Force | Out-Null
    }

    # ---- 1. 构建 ----
    Write-Step "构建 webdav-fixture"
    $fixtureExe = Join-Path $work 'webdav-fixture.exe'
    & go build -C $repo -o $fixtureExe ./cmd/webdav-fixture
    if ($LASTEXITCODE -ne 0) { throw "fixture 构建失败" }
    $appExe = Join-Path $repo 'dist\cloudsync.exe'
    if (-not (Test-Path $appExe)) {
        Write-Step "dist/cloudsync.exe 不存在，重新构建"
        & go build -C $repo -o $appExe ./cmd/cloudsync
        if ($LASTEXITCODE -ne 0) { throw "cloudsync 构建失败" }
    }

    # ---- 2. 启动 fixture 与 cloudsync ----
    Write-Step "启动 fixture（:$FixturePort）"
    $script:FixtureProc = Start-Process -FilePath $fixtureExe `
        -ArgumentList @("--addr", ":$FixturePort", "--dir", (Join-Path $work 'share'), "--user", "csd", "--pass", "csd123") `
        -PassThru -WindowStyle Hidden
    $ok = $false
    for ($i = 0; $i -lt 60; $i++) {
        $c = New-Object System.Net.Sockets.TcpClient
        try { $c.Connect('127.0.0.1', $FixturePort); $ok = $true } catch {} finally { $c.Dispose() }
        if ($ok) { break }
        Start-Sleep -Milliseconds 250
    }
    if (-not $ok) { throw "fixture 端口 :$FixturePort 未就绪" }
    Write-Step "fixture 就绪（BasicAuth=csd/csd123）"

    Write-Step "启动 cloudsync（:$AppPort，数据目录隔离到临时目录）"
    $env:LOCALAPPDATA = Join-Path $work 'local'
    $env:APPDATA = Join-Path $work 'appdata'
    $script:AppProc = Start-Process -FilePath $appExe `
        -ArgumentList @("--port", "$AppPort", "--log-console", "--log-level", "INFO") `
        -PassThru -WindowStyle Hidden
    $ok = $false
    for ($i = 0; $i -lt 60; $i++) {
        $raw = (& curl.exe --noproxy '*' -s "$Base/system/health") -join "`n"
        if ($raw -match '"code":0') { $ok = $true; break }
        Start-Sleep -Milliseconds 500
    }
    if (-not $ok) { throw "cloudsync 未就绪（日志见 $($work)\local\logs）" }
    Write-Step "cloudsync 就绪"

    # ---- 3. 创建账号（真实驱动 Init）----
    Write-Step "创建 WebDAV 账号（settings.url=http://127.0.0.1:$FixturePort/）"
    $accBody = New-CurlBody ('{"driveId":"webdav","alias":"' + $Alias + '","settings":{"url":"http://127.0.0.1:' + $FixturePort + '/","authMode":"basic"},"credentials":{"user":"csd","pass":"csd123"}}')
    $raw = Invoke-Api POST "$Base/accounts" $accBody
    $acc = Assert-Envelope $raw "创建账号"
    $accId = $acc.data.id
    Write-Step ("账号创建成功 id=" + $accId)

    # 错误凭据必须被拒（401 → AUTH_FAILED），证明 Init 真的在校验。
    $badBody = New-CurlBody ('{"driveId":"webdav","alias":"e2e-bad","settings":{"url":"http://127.0.0.1:' + $FixturePort + '/","authMode":"basic"},"credentials":{"user":"csd","pass":"WRONG"}}')
    $raw = Invoke-Api POST "$Base/accounts" $badBody
    $env2 = $raw | ConvertFrom-Json
    if ($env2.data) { throw "错误凭据不应创建成功" }
    Write-Step ("错误凭据被拒（code=" + $env2.code + "，期望 AUTH_FAILED）")

    # ---- 4. 建目录 + 上传 ----
    $dirPath = "/webdav/$Alias/根目录/e2e"
    $dirEnc = [uri]::EscapeDataString($dirPath)
    Write-Step "建目录 $dirPath"
    $mkBody = New-CurlBody ('{"path":"' + $dirPath + '"}')
    $raw = Invoke-Api POST "$Base/files/mkdir" $mkBody
    Assert-Envelope $raw "建目录" | Out-Null

    # 上传 8MB 随机文件（走暂存盘 + 传输队列）
    Write-Step "生成 $SizeMB MB 随机文件并上传"
    $bigFile = Join-Path $work 'e2e-big.bin'
    $bytes = New-Object byte[] ($SizeMB * 1024 * 1024)
    (New-Object System.Random([int]([DateTime]::UtcNow.Ticks % 2147483647))).NextBytes($bytes)
    [System.IO.File]::WriteAllBytes($bigFile, $bytes)
    $srcHash = (Get-FileHash -Algorithm SHA256 $bigFile).Hash.ToLower()
    $dst = "$dirPath/e2e-big.bin"
    $upOut = & curl.exe --noproxy '*' -s -S -X POST `
        -H 'X-CSD-Request: 1' -H 'Content-Type: application/octet-stream' `
        -T $bigFile "$Base/files/upload?path=$([uri]::EscapeDataString($dst))"
    if ($LASTEXITCODE -ne 0) { throw "上传失败 exit=$LASTEXITCODE" }
    $up = Assert-Envelope ($upOut -join "`n") "上传 8MB"
    $taskId = $up.data.taskId
    Write-Step ("上传已入队 taskId=" + $taskId)
    $task = Wait-TaskDone $taskId
    Write-Step ("任务完成 state=" + $task.state + " size=" + $task.size)

    # 中文 + 空格 + # 文件名（URL 编码链的真实协议验证）
    $cnName = "中文 名称#1.txt"
    $cnContent = "你好 WebDAV——中文/空格/# 混合文件名"
    $cnFile = Join-Path $work 'cn.txt'
    [System.IO.File]::WriteAllText($cnFile, $cnContent, (New-Object System.Text.UTF8Encoding($false)))
    $cnDst = "$dirPath/$cnName"
    $cnOut = & curl.exe --noproxy '*' -s -S -X POST `
        -H 'X-CSD-Request: 1' -H 'Content-Type: application/octet-stream' `
        -T $cnFile "$Base/files/upload?path=$([uri]::EscapeDataString($cnDst))"
    $cnUp = Assert-Envelope ($cnOut -join "`n") "上传中文文件名"
    Wait-TaskDone $cnUp.data.taskId | Out-Null
    Write-Step "中文/空格/# 文件名上传完成：$cnName"

    # ---- 5. 列目录 + 下载 + SHA-256 比对 ----
    Write-Step "列目录 $dirPath"
    $raw = Invoke-Api GET "$Base/files?path=$([uri]::EscapeDataString($dirPath))" $null
    $list = Assert-Envelope $raw "列目录"
    $names = @($list.data.entries | ForEach-Object { $_.name })
    Write-Step ("目录条目：" + ($names -join ', '))
    if ($names -notcontains 'e2e-big.bin' -or $names -notcontains $cnName) {
        throw "列目录缺少上传的文件：$($names -join ', ')"
    }

    Write-Step "流式下载并比对 SHA-256"
    $dl = Join-Path $work 'dl\e2e-big.bin'
    & curl.exe --noproxy '*' -s -S -o $dl "$Base/files/download?path=$([uri]::EscapeDataString($dst))"
    if ($LASTEXITCODE -ne 0) { throw "下载失败" }
    $dlHash = (Get-FileHash -Algorithm SHA256 $dl).Hash.ToLower()
    Write-Step ("源  SHA256 = " + $srcHash)
    Write-Step ("下载 SHA256 = " + $dlHash)
    if ($srcHash -ne $dlHash) { throw "SHA-256 不一致：上传/下载链路丢字节" }
    Write-Step "SHA-256 一致 ✓"

    Write-Step "中文文件名下载比对"
    $cnDl = Join-Path $work 'dl\cn.txt'
    & curl.exe --noproxy '*' -s -S -o $cnDl "$Base/files/download?path=$([uri]::EscapeDataString($cnDst))"
    $cnGot = [System.IO.File]::ReadAllText($cnDl, [System.Text.Encoding]::UTF8)
    if ($cnGot -ne $cnContent) { throw "中文文件内容不一致：$cnGot" }
    Write-Step "中文文件内容一致 ✓"

    # ---- 6. 清理 ----
    Write-Step "删除账号"
    $raw = Invoke-Api DELETE "$Base/accounts/$accId" $null
    if (-not $raw) { } else { Assert-Envelope $raw "删除账号" | Out-Null }
    Write-Step "E2E 全部通过 ✓"
    exit 0
}
catch {
    Write-Host "[E2E] 失败：$_" -ForegroundColor Red
    $logDir = Join-Path $work 'local\logs'
    if (Test-Path $logDir) {
        Write-Host "---- cloudsync 日志（末 15 行）----" -ForegroundColor DarkGray
        Get-ChildItem $logDir -Filter *.jsonl -ErrorAction SilentlyContinue |
            Sort-Object LastWriteTime -Descending | Select-Object -First 1 |
            ForEach-Object { Get-Content $_.FullName -Tail 15 } |
            ForEach-Object { Write-Host $_ -ForegroundColor DarkGray }
    }
    Stop-E2E
    exit 1
}
finally {
    Stop-E2E
    Start-Sleep -Milliseconds 300
    if (Test-Path $work) { Remove-Item -Recurse -Force $work -ErrorAction SilentlyContinue }
}
