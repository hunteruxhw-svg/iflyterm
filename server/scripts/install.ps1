<#
.SYNOPSIS
    iFlyTerm Windows 一键安装与初始化脚本（支持公网加密中转、局域网/反代直连、Windows Terminal 透明包壳与计划任务常驻）。
.DESCRIPTION
    1. 安装 iflyterm.exe 到 %LOCALAPPDATA%\iFlyTerm 并加入用户 PATH
    2. 自动备份并安全配置 Windows Terminal 默认 Profile 透明包壳（可由 uninstall.ps1 无痕还原）
    3. 注册用户级计划任务 iFlyTerm-Web（开机自启 + 立即拉起）
    4. 若检测到 Antigravity CLI，自动安装会话状态上报 Hook
    5. 输出手机端配对与直连指引（无需依赖 Tailscale，支持公网加密中转或局域网/反代直连）
.EXAMPLE
    .\scripts\install.ps1
    .\scripts\install.ps1 -NoAuth -Port 7681
    .\scripts\install.ps1 -DryRun
#>
[CmdletBinding()]
param(
    [string]$BinaryPath = '',
    [string]$InstallDir = (Join-Path $env:LOCALAPPDATA 'iFlyTerm'),
    [ValidateRange(1, 65535)]
    [int]$Port = 7681,
    [string]$DefaultCwd = '',
    [switch]$UseHttps,
    [switch]$NoAuth,
    [switch]$SkipTerminalConfig,
    [switch]$SkipHook,
    [switch]$SkipTailscale,
    [switch]$DryRun
)

$ErrorActionPreference = 'Stop'
$taskName = 'iFlyTerm-Web'
$repoRoot = Split-Path -Parent $PSScriptRoot
$manifestPath = Join-Path $InstallDir 'install-manifest.json'

function Write-Step([string]$msg) { Write-Host "`n==> $msg" -ForegroundColor Cyan }
function Write-Ok([string]$msg)   { Write-Host "  [OK] $msg" -ForegroundColor Green }
function Write-Warn([string]$msg) { Write-Host "  [WARN] $msg" -ForegroundColor Yellow }

Write-Host "iFlyTerm Windows 一键安装程序" -ForegroundColor White
if ($DryRun) { Write-Warn "当前处于 -DryRun 演练模式，不会修改系统文件或计划任务。" }

# ----------------------------------------------------------------------------
# 1. 解析并安装 iflyterm.exe
# ----------------------------------------------------------------------------
Write-Step "1/5 安装 iflyterm.exe 到 $InstallDir"
if (-not $BinaryPath) {
    $candidates = @(
        (Join-Path $repoRoot 'iflyterm.exe'),
        (Join-Path $PSScriptRoot 'iflyterm.exe'),
        (Join-Path $repoRoot 'tailterm.exe'),
        (Join-Path $PSScriptRoot 'tailterm.exe'),
        (Join-Path $repoRoot 'wt-mirror.exe'),
        (Join-Path $PSScriptRoot 'wt-mirror.exe')
    )
    foreach ($c in $candidates) {
        if (Test-Path $c) { $BinaryPath = $c; break }
    }
}
if (-not $BinaryPath -or -not (Test-Path $BinaryPath)) {
    $goCmd = Get-Command go -ErrorAction SilentlyContinue
    if ($goCmd -and (Test-Path (Join-Path $repoRoot 'go.mod'))) {
        Write-Host "  未找到预编译 iflyterm.exe，尝试从源码构建..."
        if (-not $DryRun) {
            $builtExe = Join-Path $repoRoot 'iflyterm.exe'
            $prevEAP = $ErrorActionPreference
            $ErrorActionPreference = 'Continue'
            try {
                & go -C $repoRoot build -trimpath -ldflags '-s -w' -o $builtExe .
                $goBuildRc = $LASTEXITCODE
            } finally {
                $ErrorActionPreference = $prevEAP
            }
            if ($goBuildRc -ne 0) { throw "go build 失败 (exit=$goBuildRc)" }
            $BinaryPath = $builtExe
        } else {
            $BinaryPath = Join-Path $repoRoot 'iflyterm.exe'
        }
    } else {
        throw "未找到 iflyterm.exe，请通过 -BinaryPath 指定预编译路径或先安装 Go 从源码构建。"
    }
}

$installedExe = Join-Path $InstallDir 'iflyterm.exe'
$resolvedBinaryPath = [System.IO.Path]::GetFullPath($BinaryPath)
$resolvedInstalledExe = [System.IO.Path]::GetFullPath($installedExe)
$isSameBinary = ($resolvedBinaryPath -ieq $resolvedInstalledExe)
if (-not $DryRun) {
    # Pre-install smoke test: refuse to overwrite working binary with a broken executable.
    $prevEAP = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try {
        $smokeOut = & $resolvedBinaryPath --version 2>&1
        $smokeRc = $LASTEXITCODE
    } finally {
        $ErrorActionPreference = $prevEAP
    }
    if ($smokeRc -ne 0) {
        throw "待安装的二进制启动自检失败 (exit=$smokeRc): $smokeOut"
    }

    New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
    # Stop ONLY existing web daemon processes cleanly before replacing binary (NEVER kill active `run` tabs!).
    $webCmdRe = '^(?i)(?:"[^"]*\\|[^"\s]*\\)?(?:iflyterm|tailterm|wt-mirror)(?:\.exe)?"?\s+web(?:\s|$)'
    $webProcs = Get-CimInstance Win32_Process -Filter "Name='iflyterm.exe' OR Name='tailterm.exe' OR Name='wt-mirror.exe'" -ErrorAction SilentlyContinue |
        Where-Object { $_.CommandLine -match $webCmdRe }
    foreach ($p in $webProcs) {
        Stop-Process -Id $p.ProcessId -Force -ErrorAction SilentlyContinue
    }
    Start-Sleep -Milliseconds 400
    if ((Test-Path $installedExe) -and (-not $isSameBinary)) {
        try {
            Remove-Item $installedExe -Force -ErrorAction Stop
        } catch {
            Rename-Item $installedExe "$installedExe.old.$(Get-Date -Format 'yyyyMMddHHmmss')" -Force
        }
    }
    if (-not $isSameBinary) {
        Copy-Item $resolvedBinaryPath $installedExe -Force
    }
    # Add InstallDir to User PATH idempotently (and clean legacy TailTerm path when migrating).
    $legacyDir = Join-Path $env:LOCALAPPDATA 'TailTerm'
    $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
    $parts = @($userPath -split ';' | Where-Object { $_ -ne '' })
    $filtered = @($parts | Where-Object {
        ($_.TrimEnd('\') -ine $legacyDir.TrimEnd('\')) -or ($InstallDir.TrimEnd('\') -ieq $legacyDir.TrimEnd('\'))
    })
    if (-not ($filtered | Where-Object { $_.TrimEnd('\') -ieq $InstallDir.TrimEnd('\') })) {
        $filtered = @($filtered) + $InstallDir
    }
    $newPath = $filtered -join ';'
    if ($newPath -ne $userPath) {
        [Environment]::SetEnvironmentVariable('Path', $newPath, 'User')
        Write-Ok "已更新用户 PATH -> $InstallDir"
    }
    if ($DefaultCwd) {
        [Environment]::SetEnvironmentVariable('WT_MIRROR_DEFAULT_CWD', $DefaultCwd, 'User')
    }
}
Write-Ok "程序路径：$installedExe"

# Track manifest for clean uninstall (inheriting original WT settings from legacy TailTerm manifest if migrating).
$legacyManifest = $null
$legacyManifestPath = Join-Path (Join-Path $env:LOCALAPPDATA 'TailTerm') 'install-manifest.json'
if (Test-Path $legacyManifestPath) {
    try { $legacyManifest = (Get-Content $legacyManifestPath -Raw -Encoding UTF8) | ConvertFrom-Json } catch {}
}
$manifest = [ordered]@{
    installed_at    = (Get-Date).ToString('o')
    install_dir     = $InstallDir
    exe_path        = $installedExe
    port            = $Port
    task_name       = $taskName
    wt_settings     = ''
    wt_profile_guid = ''
    wt_orig_cmdline = if ($legacyManifest) { $legacyManifest.wt_orig_cmdline } else { $null }
    wt_had_cmdline  = if ($legacyManifest) { [bool]$legacyManifest.wt_had_cmdline } else { $false }
    hook_script     = ''
    hooks_json      = ''
}

# ----------------------------------------------------------------------------
# 2. 配置 Windows Terminal 默认 Profile 透明包壳
# ----------------------------------------------------------------------------
Write-Step "2/5 配置 Windows Terminal 透明镜像"
if ($SkipTerminalConfig) {
    Write-Warn "已指定 -SkipTerminalConfig，跳过 Windows Terminal 配置。"
} else {
    $wtCandidates = @(
        (Join-Path $env:LOCALAPPDATA 'Packages\Microsoft.WindowsTerminal_8wekyb3d8bbwe\LocalState\settings.json'),
        (Join-Path $env:LOCALAPPDATA 'Packages\Microsoft.WindowsTerminalPreview_8wekyb3d8bbwe\LocalState\settings.json'),
        (Join-Path $env:LOCALAPPDATA 'Microsoft\Windows Terminal\settings.json')
    )
    $wtSettings = $wtCandidates | Where-Object { Test-Path $_ } | Select-Object -First 1
    if (-not $wtSettings) {
        Write-Warn "未检测到 Windows Terminal settings.json，跳过自动包壳（仍可使用 Web 新建标签或手动执行 iflyterm run）。"
    } else {
        $rawJson = Get-Content $wtSettings -Raw -Encoding UTF8
        # Strip // line comments before parsing JSONC if any.
        $cleanJson = [regex]::Replace($rawJson, '(?m)^\s*//.*$', '')
        try {
            $cfg = $cleanJson | ConvertFrom-Json
            $defGuid = $cfg.defaultProfile
            $prof = $cfg.profiles.list | Where-Object { $_.guid -eq $defGuid } | Select-Object -First 1
            if (-not $prof) {
                $prof = $cfg.profiles.list | Select-Object -First 1
            }
            if ($prof) {
                $curCmd = if ($prof.PSObject.Properties['commandline']) { [string]$prof.commandline } else { '' }
                $manifest.wt_settings = $wtSettings
                $manifest.wt_profile_guid = [string]$prof.guid
                if ($curCmd -match 'iflyterm\.exe"?\s+run') {
                    Write-Ok "Windows Terminal 默认 Profile 已配置过 iFlyTerm，跳过重复包装。"
                } elseif ($curCmd -match '(tailterm|wt-mirror)\.exe"?\s+run\s+--\s*(.+)$') {
                    $innerShell = $Matches[2].Trim()
                    $wrappedCmd = "`"$installedExe`" run -- $innerShell"
                    if (-not $legacyManifest) {
                        $manifest.wt_had_cmdline = $true
                        $manifest.wt_orig_cmdline = $innerShell
                    }
                    if (-not $DryRun) {
                        $bakPath = "$wtSettings.iflyterm.bak.$(Get-Date -Format 'yyyyMMddHHmmss')"
                        Copy-Item $wtSettings $bakPath -Force
                        $prof.commandline = $wrappedCmd
                        ($cfg | ConvertTo-Json -Depth 20) | Set-Content -Path $wtSettings -Encoding UTF8
                        ($manifest | ConvertTo-Json -Depth 8) | Set-Content -Path $manifestPath -Encoding UTF8
                        Write-Ok "已将旧版包装迁移为 $installedExe（原配置已备份至 $bakPath）"
                    } else {
                        Write-Ok "[DryRun] 将迁移 $wtSettings -> $wrappedCmd"
                    }
                } else {
                    $pwshExe = (Get-Command pwsh.exe -ErrorAction SilentlyContinue).Source
                    if (-not $pwshExe) { $pwshExe = 'powershell.exe' }
                    $innerShell = if ($curCmd) { $curCmd } else { $pwshExe }
                    $wrappedCmd = "`"$installedExe`" run -- $innerShell"
                    $manifest.wt_had_cmdline = [bool]$prof.PSObject.Properties['commandline']
                    $manifest.wt_orig_cmdline = $curCmd
                    if (-not $DryRun) {
                        $bakPath = "$wtSettings.wt-mirror.bak.$(Get-Date -Format 'yyyyMMddHHmmss')"
                        Copy-Item $wtSettings $bakPath -Force
                        if ($prof.PSObject.Properties['commandline']) {
                            $prof.commandline = $wrappedCmd
                        } else {
                            $prof | Add-Member -NotePropertyName 'commandline' -NotePropertyValue $wrappedCmd
                        }
                        ($cfg | ConvertTo-Json -Depth 20) | Set-Content -Path $wtSettings -Encoding UTF8
                        ($manifest | ConvertTo-Json -Depth 8) | Set-Content -Path $manifestPath -Encoding UTF8
                        Write-Ok "已备份至 $bakPath 并更新默认 Profile"
                    } else {
                        Write-Ok "[DryRun] 将更新 $wtSettings (guid=$($prof.guid)) -> $wrappedCmd"
                    }
                }
            }
        } catch {
            Write-Warn "解析 Windows Terminal settings.json 失败（可能含块注释）：$($_.Exception.Message)，跳过自动修改。"
        }
    }
}

# ----------------------------------------------------------------------------
# 3. 注册并启动用户级计划任务 iFlyTerm-Web
# ----------------------------------------------------------------------------
Write-Step "3/5 注册计划任务 $taskName"
$webArgs = "web --bind 127.0.0.1 --port $Port"
if ($NoAuth) { $webArgs += ' --no-auth' }

if (-not $DryRun) {
    # Clean legacy scheduled tasks so old binaries do not compete for the same port after logon.
    foreach ($oldTask in @('TailTerm-Web', 'wt-mirror-web')) {
        if (Get-ScheduledTask -TaskName $oldTask -ErrorAction SilentlyContinue) {
            Stop-ScheduledTask -TaskName $oldTask -ErrorAction SilentlyContinue
            Unregister-ScheduledTask -TaskName $oldTask -Confirm:$false -ErrorAction SilentlyContinue
            Write-Ok "已清理旧版计划任务 $oldTask"
        }
    }
    $taskUserId = [System.Security.Principal.WindowsIdentity]::GetCurrent().Name
    $action = New-ScheduledTaskAction -Execute $installedExe -Argument $webArgs
    $trigger = New-ScheduledTaskTrigger -AtLogOn -User $taskUserId
    $settings = New-ScheduledTaskSettingsSet `
        -AllowStartIfOnBatteries `
        -DontStopIfGoingOnBatteries `
        -ExecutionTimeLimit ([TimeSpan]::Zero) `
        -RestartCount 3 `
        -RestartInterval (New-TimeSpan -Minutes 1) `
        -MultipleInstances IgnoreNew
    $principal = New-ScheduledTaskPrincipal -UserId $taskUserId -LogonType Interactive -RunLevel Limited
    Register-ScheduledTask -TaskName $taskName -Action $action -Trigger $trigger -Settings $settings -Principal $principal -Force | Out-Null
    Start-ScheduledTask -TaskName $taskName
    Start-Sleep -Seconds 2
    Write-Ok "计划任务 $taskName 已注册并启动（监听 127.0.0.1:$Port）"
} else {
    Write-Ok "[DryRun] 将注册计划任务 $taskName -> `"$installedExe`" $webArgs"
}

# ----------------------------------------------------------------------------
# 4. 可选安装 Antigravity Hook（实时上报会话绑定与状态）
# ----------------------------------------------------------------------------
Write-Step "4/5 配置 Antigravity 会话状态 Hook"
$agyDir = Join-Path $env:USERPROFILE '.gemini\antigravity-cli'
if ($SkipHook -or -not (Test-Path $agyDir)) {
    Write-Warn "未检测到 Antigravity CLI 目录或已跳过 Hook 安装。"
} else {
    $hookScript = Join-Path $InstallDir 'agy-wt-bridge.ps1'
    $hooksJson = Join-Path $agyDir 'hooks.json'
    $manifest.hook_script = $hookScript
    $manifest.hooks_json = $hooksJson

    $hookCode = @"
param([string]`$Event = 'PreToolUse')
`$ErrorActionPreference = 'SilentlyContinue'
`$convId = `$env:ANTIGRAVITY_CONVERSATION_ID
if (-not `$convId) { exit 0 }
`$tokFile = Join-Path `$env:LOCALAPPDATA 'wt-mirror\hook-token'
`$hookTok = if (Test-Path `$tokFile) { (Get-Content `$tokFile -Raw).Trim() } else { '' }
`$payload = @{ wt_pid = 0; agy_pid = `$PID; conversation_id = `$convId; event = `$Event } | ConvertTo-Json -Compress
try {
    `$req = [System.Net.HttpWebRequest]::Create('http://127.0.0.1:$Port/api/agy/hook')
    `$req.Method = 'POST'; `$req.ContentType = 'application/json'
    if (`$hookTok) { `$req.Headers.Add('X-Hook-Token', `$hookTok) }
    `$req.Timeout = 500; `$req.ReadWriteTimeout = 500; `$req.Proxy = `$null
    `$bytes = [System.Text.Encoding]::UTF8.GetBytes(`$payload)
    `$req.ContentLength = `$bytes.Length
    `$s = `$req.GetRequestStream(); `$s.Write(`$bytes, 0, `$bytes.Length); `$s.Close()
    `$r = `$req.GetResponse(); `$r.Close()
} catch {}
exit 0
"@
    if (-not $DryRun) {
        Set-Content -Path $hookScript -Value $hookCode -Encoding UTF8
        $hooksObj = if (Test-Path $hooksJson) {
            (Get-Content $hooksJson -Raw -Encoding UTF8) | ConvertFrom-Json
        } else {
            [PSCustomObject]@{ hooks = [PSCustomObject]@{} }
        }
        if (-not $hooksObj.PSObject.Properties['hooks']) {
            $hooksObj | Add-Member -NotePropertyName 'hooks' -NotePropertyValue ([PSCustomObject]@{})
        }
        foreach ($ev in @('SessionStart', 'PreToolUse', 'Stop')) {
            $cmdLine = "pwsh -NoProfile -NonInteractive -File `"$hookScript`" -Event $ev"
            $entry = [PSCustomObject]@{
                matcher = ''
                hooks   = @([PSCustomObject]@{ type = 'command'; command = $cmdLine; timeout = 3 })
            }
            $existing = if ($hooksObj.hooks.PSObject.Properties[$ev]) { @($hooksObj.hooks.$ev) } else { @() }
            $already = $existing | Where-Object { ($_.hooks | Where-Object { $_.command -match 'agy-wt-bridge\.ps1' }) }
            if (-not $already) {
                $newList = @($existing) + $entry
                if ($hooksObj.hooks.PSObject.Properties[$ev]) {
                    $hooksObj.hooks.$ev = $newList
                } else {
                    $hooksObj.hooks | Add-Member -NotePropertyName $ev -NotePropertyValue $newList
                }
            }
        }
        ($hooksObj | ConvertTo-Json -Depth 15) | Set-Content -Path $hooksJson -Encoding UTF8
        Write-Ok "已安装 Hook 脚本并合并至 $hooksJson"
    } else {
        Write-Ok "[DryRun] 将写入 $hookScript 并合并至 $hooksJson"
    }
}

# Save install manifest
if (-not $DryRun) {
    ($manifest | ConvertTo-Json -Depth 8) | Set-Content -Path $manifestPath -Encoding UTF8
}

# ----------------------------------------------------------------------------
# 5. 手机端配对与直连指引（不依赖任何第三方组网工具）
# ----------------------------------------------------------------------------
Write-Step "5/5 输出手机端配对与直连指引"
Write-Ok "本地服务已就绪：http://127.0.0.1:$Port/"
Write-Host "`n连接方式（按需选择，均不强制依赖 Tailscale）：" -ForegroundColor Cyan
Write-Host "  1) 公网端到端加密中转（推荐，跨网即用）：" -ForegroundColor White
Write-Host "     iflyterm pair --relay --relay-url wss://<你的中转域名>/v1 --relay-token <令牌> --wait" -ForegroundColor Yellow
Write-Host "  2) 局域网 / 自建反向代理直连：" -ForegroundColor White
Write-Host "     将反向代理指向 http://127.0.0.1:$Port/，或按需以 --bind 监听指定地址" -ForegroundColor Gray
Write-Host "`n常用管理命令：" -ForegroundColor Cyan
Write-Host "  查看/吊销已授权手机：iflyterm devices list / iflyterm devices revoke <设备ID>" -ForegroundColor Gray
Write-Host "  检查/升级服务端：    iflyterm upgrade --check / iflyterm upgrade" -ForegroundColor Gray
if (-not $NoAuth) {
    Write-Host "`n提示：当前默认启用了 Bearer Token 鉴权（位于 $env:LOCALAPPDATA\wt-mirror\web-token）。" -ForegroundColor Gray
    Write-Host "如仅在本机或受信任私有网络使用且希望免 Token 访问，可重跑：.\scripts\install.ps1 -NoAuth" -ForegroundColor Gray
}
Write-Host "`n安装完成！请重开一个 Windows Terminal 窗口使透明包壳生效。" -ForegroundColor Green
