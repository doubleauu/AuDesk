[CmdletBinding()]
param(
    [string]$InstallDir = 'C:\Program Files\AuDeskHost',
    [string]$DataDir = 'C:\ProgramData\AuDeskHost',
    [switch]$PurgeConfig,
    [switch]$KeepApolloHooks
)

$ErrorActionPreference = 'Stop'
$InstallDir = [IO.Path]::GetFullPath($InstallDir)
. (Join-Path $PSScriptRoot 'Stop-AuDeskExecutables.ps1')
$firewallHelper = Join-Path $PSScriptRoot 'Firewall-AuDesk.ps1'
if (-not (Test-Path -LiteralPath $firewallHelper -PathType Leaf)) {
    $firewallHelper = Join-Path (Split-Path -Parent $PSScriptRoot) 'wg\Firewall-AuDesk.ps1'
}
. $firewallHelper

function Wait-AuDeskTunnelRemoval {
    $path = Join-Path $InstallDir 'wireguard\wireguard.exe'
    $timeout = [Diagnostics.Stopwatch]::StartNew()
    do {
        $tunnel = Get-Service -Name 'WireGuardTunnel$wg-audesk' -ErrorAction SilentlyContinue
        $running = @(Get-Process -Name 'wireguard' -ErrorAction SilentlyContinue |
            Where-Object { $_.Path -ieq $path })
        if (-not $tunnel -and $running.Count -eq 0) { return }
        if ($tunnel) { $tunnel.Dispose() }
        Start-Sleep -Milliseconds 150
    } while ($timeout.Elapsed.TotalSeconds -lt 10)
    throw 'Timed out waiting for the AuDesk WireGuard tunnel and bundled process to exit.'
}

function Test-IsReparsePoint {
    param([Parameter(Mandatory = $true)][string]$Path)
    if (-not (Test-Path -LiteralPath $Path)) { return $false }
    $item = Get-Item -LiteralPath $Path -Force
    return (($item.Attributes -band [System.IO.FileAttributes]::ReparsePoint) -ne 0)
}

function Test-PathChainSafe {
    param(
        [Parameter(Mandatory = $true)][string]$RootDir,
        [Parameter(Mandatory = $true)][string]$RelativePath
    )
    $rootFull = [System.IO.Path]::GetFullPath($RootDir).TrimEnd('\', '/')
    if (Test-IsReparsePoint -Path $rootFull) { return $false }
    $cur = $rootFull
    foreach ($seg in ($RelativePath -split '[\\/]+')) {
        if ($seg -eq '' -or $seg -eq '.' -or $seg -eq '..' -or $seg.Contains(':')) { return $false }
        $cur = Join-Path $cur $seg
        if ((Test-Path -LiteralPath $cur) -and (Test-IsReparsePoint -Path $cur)) {
            return $false
        }
    }
    $targetFull = [System.IO.Path]::GetFullPath($cur)
    return $targetFull.StartsWith($rootFull + '\', [System.StringComparison]::OrdinalIgnoreCase)
}

function ConvertTo-JsonArray {
    param([AllowNull()]$Items)
    if ($null -eq $Items) { return '[]' }
    return (ConvertTo-Json -InputObject @($Items) -Compress -Depth 100)
}

function Test-IsAuDeskHookEntry {
    param([AllowNull()]$Item)
    if ($Item -isnot [PSCustomObject]) { return $false }
    if (@($Item.PSObject.Properties.Name | Where-Object { $_ -notin @('do', 'undo', 'pause', 'elevated') }).Count) { return $false }
    if ($Item.PSObject.Properties['elevated'] -and ($Item.elevated -isnot [bool] -or $Item.elevated)) { return $false }

    # Match one executable token and one verb. Reject shell operators, expansion and trailing commands.
    $cmdRegex = '\A[ \t]*(?:"(?:(?:[a-z]:)?[\w .()\\/-]*[\\/])?audesk-hook\.exe"|(?:(?:[a-z]:)?[\w.\\/-]*[\\/])?audesk-hook\.exe)[ \t]+(?:cursor[ \t]+(?:small|restore)|lock[ \t]+(?:cancel|pause|end))[ \t]*\z'
    $sawCommand = $false
    # Recognize the obsolete pause field so upgrades can remove old AuDesk-only entries.
    foreach ($prop in @('do', 'undo', 'pause')) {
        $val = $Item.$prop
        if ($null -eq $val) { continue }
        if ($val -isnot [string]) { return $false }
        if ($val -match '\A[ \t]*\z') { continue }
        $sawCommand = $true
        if ($val -notmatch $cmdRegex) {
            return $false
        }
    }
    return $sawCommand
}

function Remove-AuDeskHooksFromJson {
    param([AllowEmptyString()][string]$ExistingJson)
    $result = @{ Changed = $false; RemainingCount = 0; Json = '[]' }
    $trimmed = if ($null -eq $ExistingJson) { '' } else { $ExistingJson.Trim() }
    if ($trimmed -eq '') { return $result }
    try {
        $parsed = ('{"items":' + $trimmed + '}') | ConvertFrom-Json
        if ($parsed.items -isnot [array]) { throw 'Expected a JSON array.' }
    } catch {
        Write-Warning 'Skipping hook value in sunshine.conf because it is not a valid JSON array.'
        return $result
    }
    $kept = New-Object System.Collections.Generic.List[object]
    foreach ($item in $parsed.items) {
        if (Test-IsAuDeskHookEntry -Item $item) {
            $result.Changed = $true
        } else {
            $kept.Add($item)
        }
    }
    $result.RemainingCount = $kept.Count
    $result.Json = ConvertTo-JsonArray -Items $kept.ToArray()
    return $result
}

function Test-FullPathChainSafe {
    param([string]$Path)
    $current = [IO.Path]::GetFullPath($Path)
    while ($current) {
        try {
            $item = Get-Item -LiteralPath $current -Force -ErrorAction Stop
            if ($item.Attributes -band [IO.FileAttributes]::ReparsePoint) { return $false }
        } catch [System.Management.Automation.ItemNotFoundException] {
            # Also check the parents of a missing leaf.
        }
        $current = Split-Path -Parent $current
    }
    return $true
}

function Get-AuDeskInstallManifest {
    param([string]$Path)
    try {
        if ((Test-FullPathChainSafe -Path $Path) -and (Test-Path -LiteralPath $Path -PathType Leaf)) {
            $result = Get-Content -LiteralPath $Path -Raw | ConvertFrom-Json
            if ($result.product -eq 'AuDeskHost') { return $result }
        }
    } catch {
        Write-Warning 'AuDesk install manifest could not be read.'
    }
}

function Remove-AuDeskApolloHooks {
    param($Manifest, [string]$DefaultApolloDir = 'C:\Program Files\Apollo')
    $candidates = @(@($Manifest.apollo_conf_paths) + @($Manifest.apollo_conf_path) |
        Where-Object { $_ -is [string] -and $_ -match '^(?:[A-Za-z]:[\\/]|\\\\[^\\?.]+\\[^\\]+\\)' })
    if ($env:APOLLO_INSTALL_DIR -and $env:APOLLO_INSTALL_DIR.Trim()) {
        $candidates += Join-Path $env:APOLLO_INSTALL_DIR.Trim() 'config\sunshine.conf'
    }
    $candidates += Join-Path $DefaultApolloDir 'config\sunshine.conf'
    $seen = [Collections.Generic.HashSet[string]]::new([StringComparer]::OrdinalIgnoreCase)
    foreach ($candidate in $candidates) {
        try {
            $confPath = [IO.Path]::GetFullPath($candidate)
            if ([IO.Path]::GetFileName($confPath) -ine 'sunshine.conf' -or -not $seen.Add($confPath)) { continue }
            if (-not (Test-FullPathChainSafe -Path $confPath)) {
                Write-Warning 'Skipping an Apollo configuration path with a reparse point.'
                continue
            }
        } catch {
            Write-Warning 'Skipping an invalid Apollo configuration path.'
            continue
        }
        if (-not (Test-Path -LiteralPath $confPath -PathType Leaf)) { continue }
        $rawLines = @([System.IO.File]::ReadAllLines($confPath))
        $outLines = New-Object System.Collections.Generic.List[string]
        $anyChanged = $false
        foreach ($line in $rawLines) {
            if ($line -match '^\s*(global_prep_cmd|global_state_cmd)\s*=\s*(.*)$') {
                $key = $Matches[1]
                $val = $Matches[2]
                $res = Remove-AuDeskHooksFromJson -ExistingJson $val
                if ($res.Changed) {
                    $anyChanged = $true
                    if ($res.RemainingCount -gt 0) {
                        $outLines.Add("$key = $($res.Json)")
                    }
                    continue
                }
            }
            $outLines.Add($line)
        }
        if ($anyChanged) {
            $backup = $confPath + '.pre-audesk-uninstall-' + (Get-Date -Format 'yyyyMMddHHmmssfffffff')
            [IO.File]::Copy($confPath, $backup)
            [System.IO.File]::WriteAllLines($confPath, $outLines.ToArray(), [System.Text.UTF8Encoding]::new($false))
            Write-Host "Removed AuDesk hook entries from $confPath (backup saved to $backup)"
        }
    }
}

$identity = [Security.Principal.WindowsIdentity]::GetCurrent()
$principal = [Security.Principal.WindowsPrincipal]::new($identity)
if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
    throw 'Uninstall-AuDeskHost.ps1 requires an elevated Administrator PowerShell.'
}

$svcName = 'AuDeskHostService'
$service = Get-Service -Name $svcName -ErrorAction SilentlyContinue
if ($service) {
    try {
        if ($service.Status -notin @('Stopped', 'StopPending')) { $service.Stop() }
        $service.WaitForStatus([ServiceProcess.ServiceControllerStatus]::Stopped, [TimeSpan]::FromSeconds(30))
    } finally { $service.Dispose() }
    & "$env:SystemRoot\System32\sc.exe" delete $svcName | Out-Null
    if ($LASTEXITCODE -ne 0) { throw 'AuDesk host service could not be removed.' }
}
Stop-AuDeskExecutables -InstallDir $InstallDir
$tunnelService = 'WireGuardTunnel$wg-audesk'
if (Get-Service -Name $tunnelService -ErrorAction SilentlyContinue) {
    $wireguardExe = Join-Path $InstallDir 'wireguard\wireguard.exe'
    if (-not (Test-Path -LiteralPath $wireguardExe -PathType Leaf)) {
        $wireguardExe = 'C:\Program Files\WireGuard\wireguard.exe'
    }
    if (Test-Path -LiteralPath $wireguardExe -PathType Leaf) {
        $remove = Start-Process -FilePath $wireguardExe -ArgumentList '/uninstalltunnelservice', 'wg-audesk' -WindowStyle Hidden -Wait -PassThru
        if ($remove.ExitCode -ne 0) { throw 'AuDesk WireGuard tunnel could not be uninstalled.' }
    } else {
        $tunnel = Get-Service -Name $tunnelService -ErrorAction Stop
        try {
            if ($tunnel.Status -notin @('Stopped', 'StopPending')) { $tunnel.Stop() }
        } finally { $tunnel.Dispose() }
        & "$env:SystemRoot\System32\sc.exe" delete $tunnelService | Out-Null
        if ($LASTEXITCODE -ne 0) { throw 'AuDesk WireGuard service could not be removed.' }
    }
}
Wait-AuDeskTunnelRemoval
Set-AuDeskFirewallRules -Remove ($AuDeskHostFirewallNames + 'AuDesk-WG-*')

Remove-ItemProperty -Path 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Run' -Name 'AuDeskHostUI' -ErrorAction SilentlyContinue

$manifestPath = Join-Path $InstallDir '.audesk-manifest.json'
$manifest = Get-AuDeskInstallManifest -Path $manifestPath
if (-not $KeepApolloHooks) { Remove-AuDeskApolloHooks -Manifest $manifest }

# Manifest-verified file removal with full path-chain reparse-point verification (#20).
if (Test-Path -LiteralPath $InstallDir -PathType Container) {
    if (-not (Test-FullPathChainSafe -Path $InstallDir)) {
        Write-Warning "Refusing to delete reparse point / symlink InstallDir: $InstallDir"
    } else {
        $installFull = [System.IO.Path]::GetFullPath($InstallDir).TrimEnd('\', '/')
        $filesToRemove = New-Object System.Collections.Generic.List[string]
        if ($manifest.files) {
            foreach ($rel in @($manifest.files)) {
                if ($rel -is [string] -and $rel.Trim() -ne '') {
                    $filesToRemove.Add($rel.Trim())
                }
            }
        } else {
            foreach ($known in @('audesk-host-service.exe', 'audesk-hook.exe', 'audesk-host-ui.exe', 'wireguard\wireguard.exe', 'wireguard\wg.exe')) {
                $filesToRemove.Add($known)
            }
        }

        foreach ($rel in $filesToRemove) {
            if (-not (Test-PathChainSafe -RootDir $installFull -RelativePath $rel)) {
                Write-Warning "Skipping unsafe or symlinked path under InstallDir: $rel"
                continue
            }
            $target = [System.IO.Path]::GetFullPath((Join-Path $installFull $rel))
            if (Test-Path -LiteralPath $target -PathType Leaf) {
                Remove-Item -Force -LiteralPath $target
            }
        }
        if ((Test-Path -LiteralPath $manifestPath -PathType Leaf) -and -not (Test-IsReparsePoint -Path $manifestPath)) {
            Remove-Item -Force -LiteralPath $manifestPath
        }

        foreach ($subdir in @('scripts', 'wireguard')) {
            $path = Join-Path $installFull $subdir
            if ((Test-Path -LiteralPath $path -PathType Container) -and -not (Test-IsReparsePoint -Path $path) -and
                @(Get-ChildItem -Force -LiteralPath $path).Count -eq 0) {
                Remove-Item -Force -LiteralPath $path
            }
        }
        if (@(Get-ChildItem -Force -LiteralPath $installFull).Count -eq 0) {
            Remove-Item -Force -LiteralPath $installFull
        } else {
            Write-Warning "Preserved non-empty InstallDir (contains unmanaged files): $installFull"
        }
    }
}

# Safe known-file purge of $DataDir with full path-chain reparse check when -PurgeConfig is explicitly requested (#20).
if ($PurgeConfig -and (Test-Path -LiteralPath $DataDir -PathType Container)) {
    if (-not (Test-FullPathChainSafe -Path $DataDir)) {
        Write-Warning "Refusing to purge reparse point DataDir: $DataDir"
    } else {
        $dataFull = [System.IO.Path]::GetFullPath($DataDir).TrimEnd('\', '/')
        $knownDataFiles = @(
            'settings.json',
            'config.json',
            'credentials.json',
            'secrets\credentials.json',
            'secrets\wg-audesk.conf',
            'secrets\apollo-session.dpapi',
            'host-service.log',
            'host-service.log.prev',
            'autolock-state.json'
        )
        foreach ($rel in $knownDataFiles) {
            if (-not (Test-PathChainSafe -RootDir $dataFull -RelativePath $rel)) {
                Write-Warning "Skipping unsafe or symlinked path under DataDir: $rel"
                continue
            }
            $p = Join-Path $dataFull $rel
            if (Test-Path -LiteralPath $p -PathType Leaf) {
                Remove-Item -Force -LiteralPath $p
            }
        }
        $secretsDir = Join-Path $dataFull 'secrets'
        if ((Test-Path -LiteralPath $secretsDir -PathType Container) -and -not (Test-IsReparsePoint -Path $secretsDir)) {
            if (@(Get-ChildItem -Force -LiteralPath $secretsDir).Count -eq 0) {
                Remove-Item -Force -LiteralPath $secretsDir
            }
        }
        if (@(Get-ChildItem -Force -LiteralPath $dataFull).Count -eq 0) {
            Remove-Item -Force -LiteralPath $dataFull
        } else {
            Write-Warning "Preserved non-empty DataDir (contains unmanaged files): $dataFull"
        }
    }
}

Write-Host 'AuDesk Host uninstalled cleanly.'
