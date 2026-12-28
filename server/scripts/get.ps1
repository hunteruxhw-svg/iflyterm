# iFlyTerm Windows One-Line Bootstrapper (Pure ASCII, No-BOM)
# Usage:
#   irm https://gh.ifly.qzz.io/iflyterm/main/server/scripts/get.ps1 | iex
# Downloads install.ps1 via built-in Cloudflare acceleration (gh.ifly.qzz.io) first
# with direct GitHub raw fallback (trusted first-party HTTPS sources only), enforces
# UTF-8 BOM for Chinese Windows PowerShell 5.1, runs it with forwarded args, and cleans up.

$origEAP = $ErrorActionPreference
$ErrorActionPreference = 'Stop'
try {
    try {
        [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
    } catch {}

    $rawHost = 'raw.githubusercontent.com'
    $repoSlug = 'kegechen/iflyterm'
    $rawPath = "https://$rawHost/$repoSlug/main/server/scripts/install.ps1"

    # Trusted first-party HTTPS sources only (never download unsigned scripts from third-party proxies).
    $urls = @(
        "https://gh.ifly.qzz.io/iflyterm/main/server/scripts/install.ps1",
        "https://gh.ifly.qzz.io/$rawPath",
        $rawPath
    )

    $extra = @{}
    if ($PSVersionTable.PSVersion.Major -lt 6) {
        $extra['UseBasicParsing'] = $true
    }

    $tmp = Join-Path ([System.IO.Path]::GetTempPath()) ("iflyterm-install-" + [Guid]::NewGuid().ToString('N').Substring(0, 8) + ".ps1")
    $downloaded = $false
    $lastErr = ''
    try {
        foreach ($u in $urls) {
            try {
                if (Test-Path $tmp) { Remove-Item $tmp -Force -ErrorAction SilentlyContinue }
                $resp = Invoke-WebRequest -Uri $u -TimeoutSec 25 -ErrorAction Stop @extra
                $finalUri = $null
                if ($resp.BaseResponse -and $resp.BaseResponse.PSObject.Properties['ResponseUri'] -and $resp.BaseResponse.ResponseUri) {
                    $finalUri = $resp.BaseResponse.ResponseUri
                } elseif ($resp.BaseResponse -and $resp.BaseResponse.PSObject.Properties['RequestMessage'] -and $resp.BaseResponse.RequestMessage.RequestUri) {
                    $finalUri = $resp.BaseResponse.RequestMessage.RequestUri
                }
                if ($finalUri -and ($finalUri.Scheme -ine 'https')) {
                    throw "Refused HTTPS->HTTP downgrade redirect: $finalUri"
                }
                $bytes = $null
                if ($resp.Content -is [byte[]]) {
                    $bytes = $resp.Content
                    if ($bytes.Length -lt 3 -or $bytes[0] -ne 0xEF -or $bytes[1] -ne 0xBB -or $bytes[2] -ne 0xBF) {
                        $bytes = [System.Text.Encoding]::UTF8.GetPreamble() + $bytes
                    }
                } else {
                    $text = [string]$resp.Content
                    if ($text.Length -gt 0 -and $text[0] -eq [char]0xFEFF) {
                        $text = $text.Substring(1)
                    }
                    $bytes = [System.Text.Encoding]::UTF8.GetPreamble() + [System.Text.Encoding]::UTF8.GetBytes($text)
                }
                if ($bytes -and $bytes.Length -gt 512) {
                    $head = [System.Text.Encoding]::UTF8.GetString($bytes, 0, [Math]::Min(512, $bytes.Length))
                    if ($head -match 'iFlyTerm' -and $head -notmatch '(?i)<html') {
                        [System.IO.File]::WriteAllBytes($tmp, $bytes)
                        $downloaded = $true
                        break
                    }
                }
            } catch {
                $lastErr = $_.Exception.Message
            }
        }
        if (-not $downloaded) {
            throw "Failed to download install.ps1 from Cloudflare mirror (gh.ifly.qzz.io) and GitHub raw: $lastErr"
        }
        & $tmp @args
    } finally {
        if (Test-Path $tmp) {
            Remove-Item $tmp -Force -ErrorAction SilentlyContinue
        }
    }
} finally {
    $ErrorActionPreference = $origEAP
}
