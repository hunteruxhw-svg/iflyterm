<#
.SYNOPSIS
    iFlyTerm Windows 一键无痕卸载脚本。
.DESCRIPTION
    干净回滚 install.ps1 所做的全部改动，不破坏用户的终端主题/快捷键或其它 CLI Hook：
    1. 停止并删除计划任务 iFlyTerm-Web（含旧名 TailTerm-Web / wt-mirror-web）
    2. 精准还原 Windows Terminal settings.json 默认 Profile 的原始 commandline
    3. 移除 hooks.json 中本工具注入的 agy-wt-bridge.ps1 Hook 条目
    4. 从用户 PATH 移除安装目录并清理程序文件（可选 -PurgeState 一并清理 ~/.wt-mirror）
.EXAMPLE
    .\scripts\uninstall.ps1
    .\scripts\uninstall.ps1 -PurgeState
    .\scripts\uninstall.ps1 -DryRun
#>
[CmdletBinding()]
param(
    [string]$InstallDir = (Join-Path $env:LOCALAPPDATA 'iFlyTerm'),
    [int]$Port = 0,
    [switch]$PurgeState,
    [switch]$DryRun
)

$ErrorActionPreference = 'Stop'
$taskNames = @('iFlyTerm-Web', 'TailTerm-Web', 'wt-mirror-web')
$legacyInstallDir = Join-Path $env:LOCALAPPDATA 'TailTerm'
if (-not (Test-Path (Join-Path $InstallDir 'install-manifest.json')) -and (Test-Path (Join-Path $legacyInstallDir 'install-manifest.json'))) {
    $InstallDir = $legacyInstallDir
}
$manifestPath = Join-Path $InstallDir 'install-manifest.json'
$manifest = $null
if (Test-Path $manifestPath) {
    try { $manifest = (Get-Content $manifestPath -Raw -Encoding UTF8) | ConvertFrom-Json } catch {}
}
if ($Port -le 0) {
    $Port = if ($manifest -and $manifest.port) { [int]$manifest.port } else { 7681 }
}

function Write-Step([string]$msg) { Write-Host "`n==> $msg" -ForegroundColor Cyan }
function Write-Ok([string]$msg)   { Write-Host "  [OK] $msg" -ForegroundColor Green }
function Write-Warn([string]$msg) { Write-Host "  [WARN] $msg" -ForegroundColor Yellow }

Write-Host "iFlyTerm Windows 一键卸载程序" -ForegroundColor White
if ($DryRun) { Write-Warn "当前处于 -DryRun 演练模式，不会执行实际删除。" }

# 1. Stop & unregister Scheduled Task
Write-Step "1/4 停止并移除计划任务"
foreach ($tn in $taskNames) {
    $existingTask = Get-ScheduledTask -TaskName $tn -ErrorAction SilentlyContinue
    if ($existingTask) {
        if (-not $DryRun) {
            Stop-ScheduledTask -TaskName $tn -ErrorAction SilentlyContinue
            Unregister-ScheduledTask -TaskName $tn -Confirm:$false -ErrorAction SilentlyContinue
        }
        Write-Ok "已移除计划任务 $tn"
    }
}
if (-not $DryRun) {
    foreach ($stopExe in @(
        (Join-Path $InstallDir 'iflyterm.exe'),
        (Join-Path $InstallDir 'tailterm.exe'),
        (Join-Path $InstallDir 'wt-mirror.exe')
    )) {
        if (Test-Path $stopExe) {
            try { & $stopExe web-daemon stop 2>$null | Out-Null } catch {}
            break
        }
    }
    $webCmdRe = '(?i)(?:^|["\\])(?:iflyterm|tailterm|wt-mirror)(?:\.exe)?"?\s+web(?:\s|$)'
    $webProcs = Get-CimInstance Win32_Process -Filter "Name='iflyterm.exe' OR Name='tailterm.exe' OR Name='wt-mirror.exe'" -ErrorAction SilentlyContinue |
        Where-Object { $_.CommandLine -match $webCmdRe }
    foreach ($p in $webProcs) {
        Stop-Process -Id $p.ProcessId -Force -ErrorAction SilentlyContinue
    }
}

# Clean up any iFlyTerm-Web firewall rules (covers custom ports as well as default 7681).
$fwRules = @(Get-NetFirewallRule -DisplayName 'iFlyTerm-Web (Port *)' -ErrorAction SilentlyContinue)
if ($fwRules.Count -gt 0) {
    $ruleNames = ($fwRules | Select-Object -ExpandProperty DisplayName -Unique) -join ', '
    if ($DryRun) {
        Write-Ok "[DryRun] 将移除 Windows 防火墙规则：$ruleNames"
    } else {
        $removedFw = $false
        try {
            $fwRules | Remove-NetFirewallRule -ErrorAction Stop
            $removedFw = $true
        } catch {
            Write-Warn "移除防火墙规则（$ruleNames）需要管理员权限，正在请求系统确认（UAC）..."
            try {
                $psExe = if (Get-Command powershell.exe -ErrorAction SilentlyContinue) { 'powershell.exe' } else { 'pwsh.exe' }
                $rmCmd = "Get-NetFirewallRule -DisplayName 'iFlyTerm-Web (Port *)' -ErrorAction SilentlyContinue | Remove-NetFirewallRule -ErrorAction Stop"
                $proc = Start-Process -FilePath $psExe -ArgumentList @('-NoProfile', '-ExecutionPolicy', 'Bypass', '-Command', $rmCmd) -Verb RunAs -WindowStyle Hidden -Wait -PassThru -ErrorAction Stop
                if ($proc -and $proc.ExitCode -eq 0) {
                    $removedFw = (@(Get-NetFirewallRule -DisplayName 'iFlyTerm-Web (Port *)' -ErrorAction SilentlyContinue).Count -eq 0)
                }
            } catch {}
        }
        if ($removedFw) {
            Write-Ok "已移除 Windows 防火墙规则：$ruleNames"
        } else {
            Write-Warn "未能自动移除防火墙规则（$ruleNames），如需清理请以管理员身份执行：Get-NetFirewallRule -DisplayName 'iFlyTerm-Web (Port *)' | Remove-NetFirewallRule"
        }
    }
}

# 2. Restore Windows Terminal settings.json
Write-Step "2/4 还原 Windows Terminal 配置"
$localAppRoot = [System.IO.Path]::GetFullPath($env:LOCALAPPDATA).TrimEnd('\') + '\'
$manifestWtPath = if ($manifest -and $manifest.wt_settings) {
    try { [System.IO.Path]::GetFullPath([string]$manifest.wt_settings) } catch { '' }
} else { '' }
$wtSettings = if ($manifestWtPath -and $manifestWtPath.StartsWith($localAppRoot, [System.StringComparison]::OrdinalIgnoreCase) -and (Test-Path $manifestWtPath)) {
    $manifestWtPath
} else {
    @(
        (Join-Path $env:LOCALAPPDATA 'Packages\Microsoft.WindowsTerminal_8wekyb3d8bbwe\LocalState\settings.json'),
        (Join-Path $env:LOCALAPPDATA 'Packages\Microsoft.WindowsTerminalPreview_8wekyb3d8bbwe\LocalState\settings.json'),
        (Join-Path $env:LOCALAPPDATA 'Microsoft\Windows Terminal\settings.json')
    ) | Where-Object { Test-Path $_ } | Select-Object -First 1
}

if ($wtSettings) {
    try {
        $rawJson = Get-Content $wtSettings -Raw -Encoding UTF8
        $cleanJson = [regex]::Replace($rawJson, '(?m)^\s*//.*$', '')
        $cfg = $cleanJson | ConvertFrom-Json
        $changed = $false
        foreach ($prof in $cfg.profiles.list) {
            if ($prof.PSObject.Properties['commandline'] -and ([string]$prof.commandline -match '(iflyterm|tailterm|wt-mirror)\.exe"?\s+run\s+--\s*(.+)$')) {
                $inner = $Matches[2].Trim()
                if ($manifest -and $manifest.wt_profile_guid -eq $prof.guid) {
                    if ($manifest.wt_had_cmdline) {
                        $prof.commandline = [string]$manifest.wt_orig_cmdline
                    } else {
                        $prof.PSObject.Properties.Remove('commandline')
                    }
                } else {
                    $prof.commandline = $inner
                }
                $changed = $true
            }
        }
        if ($changed) {
            if (-not $DryRun) {
                $bakPath = "$wtSettings.before-uninstall.$(Get-Date -Format 'yyyyMMddHHmmss')"
                Copy-Item $wtSettings $bakPath -Force
                ($cfg | ConvertTo-Json -Depth 20) | Set-Content -Path $wtSettings -Encoding UTF8
            }
            Write-Ok "已精准还原 $wtSettings 中的默认 Shell 命令"
        } else {
            Write-Ok "Windows Terminal 配置中未包含 iFlyTerm 包装，无需修改"
        }
    } catch {
        Write-Warn "还原 settings.json 失败：$($_.Exception.Message)"
    }
}

# 3. Remove injected AI CLI hook entries (Antigravity + Claude Code)
Write-Step "3/4 清理 AI CLI Hook 条目"
$uninstallExeCandidates = @(
    (Join-Path $InstallDir 'iflyterm.exe'),
    (Join-Path $InstallDir 'tailterm.exe'),
    (Join-Path $InstallDir 'wt-mirror.exe')
)
$hookUninstalledByCli = $false
if (-not $DryRun) {
    foreach ($candExe in $uninstallExeCandidates) {
        if (Test-Path $candExe) {
            try {
                & $candExe hook uninstall | Out-Null
                if ($LASTEXITCODE -eq 0) {
                    $hookUninstalledByCli = $true
                    Write-Ok "已通过原生子命令清理 AI CLI Hook 配置"
                    break
                }
            } catch {}
        }
    }
}
$geminiRoot = [System.IO.Path]::GetFullPath((Join-Path $env:USERPROFILE '.gemini')).TrimEnd('\') + '\'
$manifestHooksPath = if ($manifest -and $manifest.hooks_json) {
    try { [System.IO.Path]::GetFullPath([string]$manifest.hooks_json) } catch { '' }
} else { '' }
$agyHooksJson = if ($manifestHooksPath -and $manifestHooksPath.StartsWith($geminiRoot, [System.StringComparison]::OrdinalIgnoreCase)) {
    $manifestHooksPath
} else {
    Join-Path $env:USERPROFILE '.gemini\config\hooks.json'
}
$hookFiles = @(
    $agyHooksJson,
    (Join-Path $env:USERPROFILE '.gemini\config\hooks.json'),
    (Join-Path $env:USERPROFILE '.gemini\antigravity-cli\hooks.json'),
    (Join-Path $env:USERPROFILE '.claude\settings.json')
) | Select-Object -Unique
$ourHookPattern = '(?i)(?:agy-wt-bridge\.ps1|iflyterm-hook\.sh|(?:iflyterm|wt-mirror|tailterm).*hook\s+notify\b|hook\s+notify\b.*(?:--port\s+\d+.*--event|--event\s+\S+.*--port))'
foreach ($hooksJson in $hookFiles) {
    if (-not (Test-Path $hooksJson)) { continue }
    try {
        $hooksObj = (Get-Content $hooksJson -Raw -Encoding UTF8) | ConvertFrom-Json
        $hookChanged = $false
        if ($hooksObj.PSObject.Properties['iflyterm']) {
            $hooksObj.PSObject.Properties.Remove('iflyterm')
            $hookChanged = $true
        }
        if ($hooksObj.PSObject.Properties['hooks']) {
            foreach ($prop in @($hooksObj.hooks.PSObject.Properties)) {
                $keptGroups = @()
                $groupChanged = $false
                foreach ($grp in @($prop.Value)) {
                    if ($null -ne $grp -and $grp.PSObject.Properties['hooks']) {
                        $origInner = @($grp.hooks)
                        $keptInner = @($origInner | Where-Object { -not ($_.command -match $ourHookPattern) })
                        if ($keptInner.Count -ne $origInner.Count) {
                            $groupChanged = $true
                        }
                        if ($keptInner.Count -gt 0) {
                            $grp.hooks = $keptInner
                            $keptGroups += $grp
                        }
                    } else {
                        $keptGroups += $grp
                    }
                }
                if ($groupChanged) {
                    $hooksObj.hooks.($prop.Name) = $keptGroups
                    $hookChanged = $true
                }
            }
        }
        if ($hookChanged) {
            if (-not $DryRun) {
                # Write UTF-8 WITHOUT BOM so Claude Code (~/.claude/settings.json) and JSON parsers never choke on PS 5.1 BOM.
                $hookJsonText = ($hooksObj | ConvertTo-Json -Depth 15)
                [System.IO.File]::WriteAllText($hooksJson, $hookJsonText, (New-Object System.Text.UTF8Encoding($false)))
            }
            Write-Ok "已从 $hooksJson 移除 iFlyTerm Hook（保留了其它已有 Hook）"
        } elseif (-not $hookUninstalledByCli) {
            Write-Ok "未在 $hooksJson 中发现残留条目"
        }
    } catch {
        Write-Warn "清理 $hooksJson 失败：$($_.Exception.Message)"
    }
}

# 4. Clean PATH & install directory
Write-Step "4/4 清理 PATH 与安装目录"
if (-not $DryRun) {
    $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
    $keptPath = @($userPath -split ';' | Where-Object {
        $_ -ne '' -and ($_.TrimEnd('\') -ine $InstallDir.TrimEnd('\')) -and ($_.TrimEnd('\') -ine $legacyInstallDir.TrimEnd('\'))
    })
    [Environment]::SetEnvironmentVariable('Path', ($keptPath -join ';'), 'User')
    [Environment]::SetEnvironmentVariable('WT_MIRROR_DEFAULT_CWD', $null, 'User')

    if (Test-Path $InstallDir) {
        $resolvedInstallDir = [System.IO.Path]::GetFullPath($InstallDir).TrimEnd('\')
        $rawUnsafe = @(
            [System.IO.Path]::GetPathRoot($resolvedInstallDir),
            $env:USERPROFILE,
            $env:LOCALAPPDATA,
            $env:APPDATA,
            $env:SystemRoot,
            $env:ProgramFiles
        ) | Where-Object { -not [string]::IsNullOrWhiteSpace($_) }
        $unsafeDirs = @($rawUnsafe | ForEach-Object { [System.IO.Path]::GetFullPath($_).TrimEnd('\') })
        if ($unsafeDirs | Where-Object { $_ -ieq $resolvedInstallDir }) {
            Write-Warn "安全拦截：拒绝递归删除系统或用户根目录 $resolvedInstallDir"
        } else {
            try {
                # Step out of InstallDir if current working directory is inside it so Remove-Item won't fail with file-in-use.
                $curDir = [System.IO.Path]::GetFullPath((Get-Location).Path).TrimEnd('\')
                if ($curDir -ieq $resolvedInstallDir -or $curDir.StartsWith("$resolvedInstallDir\", [System.StringComparison]::OrdinalIgnoreCase)) {
                    Set-Location $env:USERPROFILE
                }
                Remove-Item $resolvedInstallDir -Recurse -Force -ErrorAction Stop
                Write-Ok "已删除安装目录 $resolvedInstallDir"
            } catch {
                Write-Warn "部分文件正被活跃终端占用，请关闭所有旧终端标签后手动删除 $resolvedInstallDir"
            }
        }
    }
    if ($PurgeState) {
        $stateDirs = @(
            (Join-Path $env:LOCALAPPDATA 'wt-mirror'),
            (Join-Path $env:USERPROFILE '.wt-mirror')
        )
        foreach ($sd in $stateDirs) {
            if (Test-Path $sd) {
                Remove-Item $sd -Recurse -Force -ErrorAction SilentlyContinue
                Write-Ok "已清理状态目录 $sd"
            }
        }
    }
} else {
    Write-Ok "[DryRun] 将清理 PATH 与 $InstallDir"
}

Write-Host "`n卸载完成！" -ForegroundColor Green
