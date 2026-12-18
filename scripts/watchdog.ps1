#requires -Version 5.1
<#
  统一看门狗：同时守护
    1) 网关 llm-gateway (127.0.0.1:8090)
    2) Hub workbuddy2api-hub (127.0.0.1:8788)
  任何一段挂掉都会自动拉起；顺带自愈 ucrt64 Python 的 CA 证书（MSYS2 升级会删掉它）。
  由「登录时启动」的 llm-gateway.cmd 调用 watchdog.vbs 隐藏运行。
#>
$ErrorActionPreference = 'Continue'

$Dir      = 'D:\study_ai\llm-gateway'
$BinDir   = Join-Path $Dir 'bin'
$LogFile  = Join-Path $BinDir 'watchdog.log'
$Interval = 5

$HubDir   = 'C:\Users\Tim\workbuddy2api-hub'
$HubPort  = 8788

$CaFile   = 'D:\vscode\ucrt64\etc\ssl\cert.pem'
$CaSource = 'C:\Users\Tim\AppData\Local\Programs\Python\Python312\Lib\site-packages\certifi\cacert.pem'

New-Item -ItemType Directory -Force -Path $BinDir | Out-Null
Set-Location $Dir

# 单实例锁：重复启动直接退出
$mutex = New-Object System.Threading.Mutex($false, 'Local\llm-stack-watchdog')
if (-not $mutex.WaitOne(0)) { exit 0 }

function Write-Log([string]$msg) {
  $line = "[watch] $(Get-Date -Format 'yyyy-MM-dd HH:mm:ss') $msg"
  try {
    if ((Test-Path -LiteralPath $LogFile) -and (Get-Item -LiteralPath $LogFile).Length -gt 1MB) {
      Move-Item -LiteralPath $LogFile -Destination "$LogFile.old" -Force
    }
    Add-Content -LiteralPath $LogFile -Value $line -Encoding UTF8
  } catch { }
}

function Test-Gateway {
  try {
    $r = Invoke-WebRequest -UseBasicParsing -Uri 'http://127.0.0.1:8090/healthz' -TimeoutSec 3
    return ($r.StatusCode -eq 200 -and $r.Content -match '"status"\s*:\s*"ok"|^\s*ok\s*$')
  } catch { return $false }
}

function Test-Hub {
  try {
    $client = New-Object System.Net.Sockets.TcpClient
    $connected = $client.ConnectAsync('127.0.0.1', $HubPort).Wait(2000)
    $client.Close()
    if (-not $connected) { return $false }
    $r = Invoke-WebRequest -UseBasicParsing -Uri "http://127.0.0.1:$HubPort/health" -TimeoutSec 4
    return ($r.StatusCode -eq 200 -and $r.Content -match 'accounts')
  } catch { return $false }
}

function Repair-Ca {
  if (-not (Test-Path $CaFile) -and (Test-Path $CaSource)) {
    New-Item -ItemType Directory -Force -Path (Split-Path $CaFile) | Out-Null
    Copy-Item -LiteralPath $CaSource -Destination $CaFile -Force
    Write-Log 'CA 证书缺失，已从 certifi 补回'
  }
}

function Ensure-CodexModelCatalog {
  try {
    $codexDir = Join-Path $env:USERPROFILE '.codex'
    $models = Join-Path $codexDir 'models.json'
    $source = Join-Path $Dir 'data\codex-models.json'
    if ((Test-Path -LiteralPath $source) -and (-not (Test-Path -LiteralPath $models))) {
      Copy-Item -LiteralPath $source -Destination $models -Force
      Write-Log 'Codex models.json 缺失，已从本地模板恢复'
    }
    $cfg = Join-Path $codexDir 'config.toml'
    if (-not (Test-Path -LiteralPath $cfg)) { return }
    $lines = [System.IO.File]::ReadAllLines($cfg)
    foreach ($l in $lines) {
      if ($l -match '^\s*model_catalog_json\s*=') { return }
    }
    $idx = -1
    for ($i = 0; $i -lt $lines.Length; $i++) {
      if ($lines[$i] -match '^\s*model_provider\s*=') { $idx = $i; break }
    }
    if ($idx -lt 0) {
      for ($i = 0; $i -lt $lines.Length; $i++) {
        if ($lines[$i] -match '^\s*model\s*=') { $idx = $i; break }
      }
    }
    if ($idx -ge 0) {
      $escaped = $models.Replace('\', '\\')
      $entry = "model_catalog_json = `"$escaped`""
      $before = if ($idx -gt 0) { @($lines[0..($idx - 1)]) } else { @() }
      $after = if ($idx -lt $lines.Length - 1) { @($lines[($idx + 1)..($lines.Length - 1)]) } else { @() }
      $new = @($before) + @($lines[$idx]) + @($entry) + @($after)
      [System.IO.File]::WriteAllLines($cfg, $new, (New-Object System.Text.UTF8Encoding($false)))
      Write-Log 'Codex config.toml 缺少 model_catalog_json，已静默补回'
    }
  } catch { }
}

Write-Log '看门狗启动（网关 8090 + Hub 8788 + Codex 模型目录静默守护）'
$tick = 0

while ($true) {
  Repair-Ca
  if (($tick % 12) -eq 0) { Ensure-CodexModelCatalog }
  $tick++

  if (-not (Test-Gateway)) {
    Write-Log '网关不可用，尝试拉起...'
    try { & (Join-Path $PSScriptRoot 'start.ps1') -NoBuild | Out-Null } catch { Write-Log "拉起网关异常: $($_.Exception.Message)" }
    Start-Sleep -Seconds 10
    if (Test-Gateway) { Write-Log '网关已拉起' }
    else { Write-Log '网关拉起失败，30s 后重试'; Start-Sleep -Seconds 30 }
  }

  if (-not (Test-Hub)) {
    Write-Log 'Hub 不可用，尝试拉起...'
    try {
      Start-Process -FilePath 'cmd.exe' -ArgumentList '/c', "`"$HubDir\start-wb-proxy.bat`"" -WindowStyle Hidden -WorkingDirectory $HubDir
    } catch { Write-Log "拉起 Hub 异常: $($_.Exception.Message)" }
    Start-Sleep -Seconds 12
    if (Test-Hub) { Write-Log 'Hub 已拉起' }
    else { Write-Log 'Hub 拉起失败，30s 后重试'; Start-Sleep -Seconds 30 }
  }

  Start-Sleep -Seconds $Interval
}
