#requires -Version 5.1
<#
  一键启动 llm-gateway。
  - 自动释放端口（只结束网关/编译产物；加 -Force 可强制结束其它进程）
  - 编译到 bin\gateway.exe
  - 后台启动、等待健康检查、打印端口与免填 token 的看板地址
  用法:
    .\start.cmd                      # 双击或从终端运行（结束时停住窗口）
    powershell -ExecutionPolicy Bypass -File scripts\start.ps1 -NoBuild   # 跳过编译
    powershell -ExecutionPolicy Bypass -File scripts\start.ps1 -Force     # 强制结束占用端口的进程
#>
param(
  [switch]$NoBuild,
  [switch]$Force
)
$ErrorActionPreference = 'Stop'
try { [Console]::OutputEncoding = New-Object System.Text.UTF8Encoding($false) } catch { }
$root = Split-Path -Parent $PSScriptRoot
Set-Location $root

function Fail([string]$msg) { Write-Host $msg -ForegroundColor Red; exit 1 }

# 1) .env（必须以 UTF-8 读取，否则中文注释会吞掉换行）
$envFile = Join-Path $root '.env'
if (-not (Test-Path -LiteralPath $envFile)) {
  Copy-Item -LiteralPath (Join-Path $root 'configs\.env.example') -Destination $envFile
  Write-Host "已从 configs/.env.example 生成 .env。请填入 DASHSCOPE_API_KEY 和 GATEWAY_TOKEN 后重新运行。" -ForegroundColor Yellow
  exit 1
}
$lines = Get-Content -LiteralPath $envFile -Encoding UTF8
$tokenLine = $lines | Where-Object { $_ -match '^GATEWAY_TOKEN\s*=' } | Select-Object -First 1
$token = if ($tokenLine) { ($tokenLine -replace '^GATEWAY_TOKEN\s*=\s*', '').Trim() } else { '' }
if (-not $token) { Fail ".env 里 GATEWAY_TOKEN 为空，请先设置。" }

$listenLine = $lines | Where-Object { $_ -match '^LISTEN_ADDR\s*=' } | Select-Object -First 1
$listen = if ($listenLine) { ($listenLine -replace '^LISTEN_ADDR\s*=\s*', '').Trim() } else { ':8090' }
$port = if ($listen -match ':(\d+)\s*$') { $Matches[1] } else { '8090' }

$badLines = @($lines | Where-Object { $_ -match '^\s*#.*\b[A-Z][A-Z0-9_]*\s*=\s*\S' })
if ($badLines.Count -gt 0) { Fail ".env 疑似换行损坏（注释行里出现了 KEY=VALUE）。请用编辑器修正换行后重试。" }
$hasProvider = @($lines | Where-Object { $_ -match '^[ \t]*(DASHSCOPE|OPENAI|DEEPSEEK)_API_KEY[ \t]*=[ \t]*\S' }).Count -gt 0

# ChatGPT 订阅：`codex login` 会把 OAuth 登录态写到 auth.json，网关启动时自动挂载。
$codexHome = if ($env:CODEX_HOME) { $env:CODEX_HOME } else { Join-Path $env:USERPROFILE '.codex' }
$codexAuthFile = Join-Path $codexHome 'auth.json'
$hasSubscription = Test-Path -LiteralPath $codexAuthFile

if (-not $hasProvider -and -not $hasSubscription) {
  Fail ".env 里没有可用的 provider API_KEY（DASHSCOPE/OPENAI/DEEPSEEK），也没有检测到 ChatGPT 登录态。`n       请填写 API_KEY，或先运行 codex login，然后重试。"
}

# 2) 释放端口（只结束本目录的 bin\gateway.exe，避免误杀 go/docker 等进程）
$binDir = Join-Path $root 'bin'
$exe = Join-Path $binDir 'gateway.exe'
$exeFull = [System.IO.Path]::GetFullPath($exe)
$pids = @(netstat -ano | Select-String ":$port\s+.*LISTENING" | ForEach-Object { ($_.ToString() -split '\s+')[-1] } | Sort-Object -Unique)
foreach ($procId in $pids) {
  $proc = Get-Process -Id $procId -ErrorAction SilentlyContinue
  if (-not $proc) { continue }
  $path = try { $proc.Path } catch { '' }
  $isOurGateway = $path -and ([System.IO.Path]::GetFullPath($path) -eq $exeFull)
  if ($isOurGateway) {
    Write-Host "结束旧网关：PID $($proc.Id) ($path)" -ForegroundColor DarkGray
    Stop-Process -Id $proc.Id -Force
  } elseif ($Force) {
    Write-Host "强制结束占用 $port 的进程：PID $($proc.Id) ($($proc.ProcessName))" -ForegroundColor Yellow
    Stop-Process -Id $proc.Id -Force
  } else {
    $extra = ''
    if ($proc.ProcessName -match 'docker|wslrelay|vpnkit|com\.docker') {
      $extra = " 这通常是 Docker 端口转发（宿主机 $port -> 容器端口）。`n       请把 .env 的 LISTEN_ADDR 改成其它端口（例如 :8090），或先停掉对应容器。"
    }
    Fail "端口 $port 被 $($proc.ProcessName) (PID $($proc.Id)) 占用。$path`n$extra`n       确认安全后可加 -Force 强制结束（注意：不要误杀 Docker）。`n       安全做法：改 .env 的 LISTEN_ADDR 到空闲端口，或手动结束该进程。"
  }
}
Start-Sleep -Milliseconds 400

# 3) 编译
New-Item -ItemType Directory -Force -Path $binDir | Out-Null
if (-not $NoBuild) {
  Write-Host "编译中..." -ForegroundColor DarkGray
  & go build -o $exe ./cmd/server
  if ($LASTEXITCODE -ne 0) { Fail "编译失败。" }
}

# 4) 后台启动
$outLog = Join-Path $binDir 'gateway.out.log'
$errLog = Join-Path $binDir 'gateway.err.log'
Remove-Item -LiteralPath $outLog, $errLog -ErrorAction SilentlyContinue
$p = Start-Process -FilePath $exe -WorkingDirectory $root -PassThru -WindowStyle Hidden `
  -RedirectStandardOutput $outLog -RedirectStandardError $errLog
Set-Content -LiteralPath (Join-Path $binDir 'gateway.pid') -Value $p.Id

# 5) 等待健康检查
$healthy = $false
for ($i = 0; $i -lt 40; $i++) {
  Start-Sleep -Milliseconds 250
  try {
    $r = Invoke-WebRequest -UseBasicParsing -Uri "http://localhost:$port/healthz" -TimeoutSec 2
    if ($r.StatusCode -eq 200) { $healthy = $true; break }
  } catch { }
}
if (-not $healthy) {
  Write-Host "启动失败，最近的日志：" -ForegroundColor Red
  Get-Content -LiteralPath $errLog -Tail 20 -ErrorAction SilentlyContinue
  exit 1
}

# 6) 状态
$auth = @{ Authorization = "Bearer $token" }
$pricingSource = 'unknown'
try {
  $pr = Invoke-RestMethod -Uri "http://localhost:$port/v1/admin/pricing" -Headers $auth -TimeoutSec 5
  $pricingSource = $pr.source
} catch { }

Write-Host ""
Write-Host "网关已启动 (PID $($p.Id))" -ForegroundColor Green
Write-Host "PORT=$port"
Write-Host "URL=http://localhost:$port/?token=$token"
Write-Host "端口:             $port"
Write-Host "看板(免填 token): http://localhost:$port/?token=$token"
Write-Host "健康检查:         http://localhost:$port/healthz"
Write-Host "价格表来源:       $pricingSource"
if ($hasSubscription) {
  Write-Host "ChatGPT 订阅:     已检测到登录态 ($codexAuthFile)" -ForegroundColor Green
} else {
  Write-Host "ChatGPT 订阅:     未检测到 $codexAuthFile（codex login 后重启网关即可启用）" -ForegroundColor Yellow
}
Write-Host "停止:             powershell -ExecutionPolicy Bypass -File scripts\stop.ps1"
Write-Host ""
Write-Host "opencode 无需重启（它每次请求时才连网关）；只有改过 opencode.json 才需要重启 opencode。" -ForegroundColor Cyan