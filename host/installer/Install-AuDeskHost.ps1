[CmdletBinding()]
param(
    [string]$BinariesDir,
    [string]$InstallDir = 'C:\Program Files\AuDeskHost',
    [string]$DataDir = 'C:\ProgramData\AuDeskHost',
    [string]$OperatorSid = '',
    [switch]$AdminOnlyPipe,
    [string]$ApolloBundleDir,
    [switch]$InstallApollo,
    [string]$ApolloDownloadUrl = '',
    [string]$ApolloInstallerPath = '',
    [switch]$RestartFreshApollo,
    [string]$WireGuardBundleDir,
    [switch]$ConfigureApolloHooks,
    [switch]$ForceWhileStreaming
)

$ErrorActionPreference = 'Stop'
if (-not $BinariesDir) { $BinariesDir = Join-Path (Split-Path -Parent (Split-Path -Parent $PSScriptRoot)) 'dist' }
$InstallDir = [IO.Path]::GetFullPath($InstallDir)
$DataDir = [IO.Path]::GetFullPath($DataDir)

# Dedicated exit codes so Inno Setup can strictly distinguish zero-mutation preflight exits
# (never triggering uninstall/cleanup) from post-mutation installation failures (P0 #03).
$EXIT_PREFLIGHT_STREAMING = 10
$EXIT_PREFLIGHT_ERROR     = 11

function Resolve-NormalizedPath {
    param([Parameter(Mandatory = $true)][string]$Path)
    return [System.IO.Path]::GetFullPath($Path).TrimEnd('\', '/')
}

function Copy-FileIfDifferent {
    param(
        [Parameter(Mandatory = $true)][string]$Source,
        [Parameter(Mandatory = $true)][string]$Destination
    )
    $srcNorm = Resolve-NormalizedPath -Path $Source
    $dstNorm = Resolve-NormalizedPath -Path $Destination
    if ($srcNorm -ieq $dstNorm) {
        Write-Host "Skipping self-copy (already in place): $dstNorm"
        return
    }
    Copy-Item -Force -LiteralPath $srcNorm -Destination $dstNorm
}

function Set-ServiceBinaryPath {
    param(
        [Parameter(Mandatory = $true)][ValidateSet('create', 'config')][string]$Action,
        [Parameter(Mandatory = $true)][string]$Name,
        [Parameter(Mandatory = $true)][string]$BinaryPath
    )
    # Windows PowerShell can strip quotes and split a spaced binPath when calling sc.exe directly.
    $quotedBinaryPath = '"' + $BinaryPath.Replace('"', '\"') + '"'
    $arguments = '{0} {1} binPath= {2} start= auto' -f $Action, $Name, $quotedBinaryPath
    if ($Action -eq 'create') { $arguments += ' DisplayName= "AuDesk Host Service"' }
    $sc = Join-Path $env:SystemRoot 'System32\sc.exe'
    $process = Start-Process -FilePath $sc -ArgumentList $arguments -NoNewWindow -Wait -PassThru
    if ($process.ExitCode -ne 0) { throw "sc.exe $Action failed for $Name (exit $($process.ExitCode))" }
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
            # Composite or custom user command — never treat as exclusively AuDesk-owned (#20).
            return $false
        }
    }
    return $sawCommand
}

function Merge-ApolloHookArray {
    param(
        [AllowEmptyString()][string]$ExistingJson,
        [Parameter(Mandatory = $true)][System.Collections.IDictionary[]]$AuDeskEntries
    )
    $kept = New-Object System.Collections.Generic.List[object]
    $trimmed = if ($null -eq $ExistingJson) { '' } else { $ExistingJson.Trim() }
    if ($trimmed -ne '') {
        try {
            $parsed = ('{"items":' + $trimmed + '}') | ConvertFrom-Json
            if ($parsed.items -isnot [array]) { throw 'Expected a JSON array.' }
        } catch {
            throw 'Existing sunshine.conf hook value is not a valid JSON array.'
        }
        foreach ($item in $parsed.items) {
            if (-not (Test-IsAuDeskHookEntry -Item $item)) {
                $kept.Add($item)
            }
        }
    }
    foreach ($entry in $AuDeskEntries) {
        $kept.Add([PSCustomObject]$entry)
    }
    return ConvertTo-JsonArray -Items $kept.ToArray()
}

function Assert-NoReparsePoint {
    param([string]$Path)
    $current = [IO.Path]::GetFullPath($Path)
    while ($current) {
        try {
            $item = Get-Item -LiteralPath $current -Force -ErrorAction Stop
            if ($item.Attributes -band [IO.FileAttributes]::ReparsePoint) {
                throw "AuDesk data path contains a reparse point: $current"
            }
        } catch [System.Management.Automation.ItemNotFoundException] {
            # A new directory is expected to be missing. Its parents still need checking.
        }
        $current = Split-Path -Parent $current
    }
}

function Stop-AuDeskExecutables {
    $targets = @('audesk-host-ui.exe', 'audesk-hook.exe') | ForEach-Object { Join-Path $InstallDir $_ }
    $processes = @(Get-Process -Name 'audesk-host-ui', 'audesk-hook' -ErrorAction SilentlyContinue |
        Where-Object { $_.Path -in $targets })
    if ($processes.Count -gt 0) {
        $processes | Stop-Process -Force -ErrorAction SilentlyContinue
        $processes | Wait-Process -Timeout 30 -ErrorAction Stop
    }
}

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

function Set-ExactDirectoryAcl {
    param(
        [Parameter(Mandatory = $true)][string]$Path,
        [Parameter(Mandatory = $true)][hashtable[]]$Rules
    )
    # Build a fresh protected DACL from scratch so ZERO inherited or stale explicit ACEs survive (#35).
    Assert-NoReparsePoint -Path $Path
    $sec = New-Object System.Security.AccessControl.DirectorySecurity
    $sec.SetOwner([Security.Principal.SecurityIdentifier]::new('S-1-5-32-544'))
    $sec.SetAccessRuleProtection($true, $false)
    $inherit = [System.Security.AccessControl.InheritanceFlags]::ContainerInherit -bor [System.Security.AccessControl.InheritanceFlags]::ObjectInherit
    $prop = [System.Security.AccessControl.PropagationFlags]::None
    foreach ($r in $Rules) {
        $sidObj = New-Object System.Security.Principal.SecurityIdentifier($r.Sid)
        $rule = New-Object System.Security.AccessControl.FileSystemAccessRule(
            $sidObj,
            $r.Rights,
            $inherit,
            $prop,
            [System.Security.AccessControl.AccessControlType]::Allow
        )
        $sec.AddAccessRule($rule)
    }
    Set-Acl -LiteralPath $Path -AclObject $sec
}

# ======================== PHASE 0: ZERO-MUTATION PREFLIGHT ========================
$identity = [Security.Principal.WindowsIdentity]::GetCurrent()
$principal = [Security.Principal.WindowsPrincipal]::new($identity)
if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
    [Console]::Error.WriteLine('Install-AuDeskHost.ps1 requires an elevated Administrator PowerShell.')
    exit $EXIT_PREFLIGHT_ERROR
}

$secretsDir = Join-Path $DataDir 'secrets'
try {
    Assert-NoReparsePoint -Path $secretsDir
} catch {
    [Console]::Error.WriteLine($_.Exception.Message)
    exit $EXIT_PREFLIGHT_ERROR
}

# Host service and installer use the same Apollo installation and stream port offsets.
$apolloDir = 'C:\Program Files\Apollo'
if ($env:APOLLO_INSTALL_DIR -and $env:APOLLO_INSTALL_DIR.Trim()) {
    $apolloDir = $env:APOLLO_INSTALL_DIR.Trim()
}

# Refuse install while Apollo is actively streaming, and fail closed if UDP table query errors.
$activePorts = @()
try {
    $httpPort = 47989
    $apolloConf = Join-Path $apolloDir 'config\sunshine.conf'
    if (Test-Path -LiteralPath $apolloConf -PathType Leaf) {
        foreach ($line in [IO.File]::ReadLines($apolloConf)) {
            $port = 0
            if ($line -match '^\s*port\s*=\s*(\+?\d+)\s*(?:#.*)?$' -and
                [int]::TryParse($Matches[1], [ref]$port) -and $port -ge 6 -and $port -le 65514) {
                $httpPort = $port
            }
        }
    }
    $mediaPorts = ($httpPort + 9)..($httpPort + 11)
    $activePorts = @(Get-NetUDPEndpoint -ErrorAction Stop | Where-Object { $_.LocalPort -in $mediaPorts })
} catch {
    if (-not $ForceWhileStreaming) {
        [Console]::Error.WriteLine("Unable to query active Apollo UDP stream ports (fail-closed): $_")
        exit $EXIT_PREFLIGHT_ERROR
    }
    Write-Warning "UDP endpoint check failed, continuing because -ForceWhileStreaming was specified: $_"
}
if ($activePorts.Count -gt 0 -and -not $ForceWhileStreaming) {
    [Console]::Error.WriteLine('Active Apollo stream detected on a media UDP port. Disconnect stream before installing or pass -ForceWhileStreaming.')
    exit $EXIT_PREFLIGHT_STREAMING
}

$serviceExe = Join-Path $BinariesDir 'audesk-host-service.exe'
$hookExe = Join-Path $BinariesDir 'audesk-hook.exe'
$uiExe = Join-Path $BinariesDir 'audesk-host-ui.exe'
foreach ($f in @($serviceExe, $hookExe, $uiExe)) {
    if (-not (Test-Path -LiteralPath $f -PathType Leaf)) {
        [Console]::Error.WriteLine("Missing required binary: $f")
        exit $EXIT_PREFLIGHT_ERROR
    }
}

if (-not $WireGuardBundleDir) {
    $stagedWireGuard = Join-Path $BinariesDir 'wireguard'
    if (Test-Path -LiteralPath $stagedWireGuard -PathType Container) {
        $WireGuardBundleDir = $stagedWireGuard
    }
}
$wireGuardFiles = @('wireguard.exe', 'wg.exe')
if ($WireGuardBundleDir) {
    foreach ($name in $wireGuardFiles) {
        if (-not (Test-Path -LiteralPath (Join-Path $WireGuardBundleDir $name) -PathType Leaf)) {
            [Console]::Error.WriteLine("Incomplete WireGuard bundle: missing $name")
            exit $EXIT_PREFLIGHT_ERROR
        }
    }
}

# Validate optional single operator SID (#05). Never grants broad Interactive Users (IU).
$sidRegex = '^S-1-5-21-[0-9]+-[0-9]+-[0-9]+-[0-9]+$'
$resolvedOperatorSid = ''
if (-not $AdminOnlyPipe) {
    if ($OperatorSid -ne '') {
        if ($OperatorSid -notmatch $sidRegex) {
            [Console]::Error.WriteLine("Invalid -OperatorSid '$OperatorSid' (expected S-1-5-21-... user SID).")
            exit $EXIT_PREFLIGHT_ERROR
        }
        $resolvedOperatorSid = $OperatorSid
    } elseif ($identity.User.Value -match $sidRegex) {
        $resolvedOperatorSid = $identity.User.Value
    }
}

# ======================== PHASE 1: INSTALLATION MUTATIONS ========================
# 1. Optionally install official Apollo (online/local SHA-256 verified) or legacy bundled runtime if absent.
$apolloFreshInstalled = [bool]$RestartFreshApollo
if ($InstallApollo) {
    $apolloHelper = Join-Path $PSScriptRoot 'Install-Apollo.ps1'
    if (Test-Path -LiteralPath $apolloHelper -PathType Leaf) {
        try {
            . $apolloHelper
            $apolloResult = Invoke-ApolloInstallation -ApolloDir $apolloDir `
                -DownloadUrl $ApolloDownloadUrl -LocalInstallerPath $ApolloInstallerPath `
                -SearchDir $BinariesDir
            Write-Host $apolloResult.Message
            if ($apolloResult.Installed) { $apolloFreshInstalled = $true }
        } catch {
            Write-Warning "Optional official Apollo installation did not complete (continuing with AuDesk Host installation): $($_.Exception.Message)"
        }
    } else {
        Write-Warning "Install-Apollo.ps1 helper not found beside Install-AuDeskHost.ps1; skipping optional Apollo install."
    }
} elseif ($ApolloBundleDir -and (Test-Path -LiteralPath $ApolloBundleDir -PathType Container) -and -not (Test-Path (Join-Path $apolloDir 'sunshine.exe'))) {
    Write-Host "Installing bundled Apollo runtime to $apolloDir..."
    New-Item -ItemType Directory -Force -Path $apolloDir | Out-Null
    Copy-Item -Recurse -Force (Join-Path $ApolloBundleDir '*') $apolloDir
    $vddInf = Get-ChildItem -Path (Join-Path $apolloDir 'drivers') -Recurse -Filter '*.inf' -ErrorAction SilentlyContinue | Select-Object -First 1
    if ($vddInf) {
        & pnputil.exe /add-driver $vddInf.FullName /install | Out-Null
        if ($LASTEXITCODE -ne 0) { throw "pnputil failed to install Apollo VDD driver (exit $LASTEXITCODE)" }
    }
    $apolloFreshInstalled = $true
}

# 2. Create protected ProgramData directory + strictly isolated secrets subdirectory with freshly replaced DACLs (#35).
Assert-NoReparsePoint -Path $secretsDir
New-Item -ItemType Directory -Force -Path $DataDir | Out-Null
$dataRules = @(
    @{ Sid = 'S-1-5-18';     Rights = [System.Security.AccessControl.FileSystemRights]::FullControl },
    @{ Sid = 'S-1-5-32-544'; Rights = [System.Security.AccessControl.FileSystemRights]::FullControl }
)
if ($resolvedOperatorSid -ne '') {
    $dataRules += @{ Sid = $resolvedOperatorSid; Rights = [System.Security.AccessControl.FileSystemRights]::ReadAndExecute }
}
Set-ExactDirectoryAcl -Path $DataDir -Rules $dataRules

Assert-NoReparsePoint -Path $secretsDir
New-Item -ItemType Directory -Force -Path $secretsDir | Out-Null
Set-ExactDirectoryAcl -Path $secretsDir -Rules @(
    @{ Sid = 'S-1-5-18';     Rights = [System.Security.AccessControl.FileSystemRights]::FullControl },
    @{ Sid = 'S-1-5-32-544'; Rights = [System.Security.AccessControl.FileSystemRights]::FullControl }
)

# 3. Stop existing AuDeskHostService if present, deploy binaries without self-copy (#03).
$svcName = 'AuDeskHostService'
$service = Get-Service -Name $svcName -ErrorAction SilentlyContinue
if ($service) {
    try {
        if ($service.Status -notin @('Stopped', 'StopPending')) { $service.Stop() }
        $service.WaitForStatus([ServiceProcess.ServiceControllerStatus]::Stopped, [TimeSpan]::FromSeconds(30))
    } finally { $service.Dispose() }
}
Stop-AuDeskExecutables

New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
$installedService = Join-Path $InstallDir 'audesk-host-service.exe'
$installedHook = Join-Path $InstallDir 'audesk-hook.exe'
$installedUI = Join-Path $InstallDir 'audesk-host-ui.exe'

Copy-FileIfDifferent -Source $serviceExe -Destination $installedService
Copy-FileIfDifferent -Source $hookExe -Destination $installedHook
Copy-FileIfDifferent -Source $uiExe -Destination $installedUI

$installedWireGuard = Join-Path $InstallDir 'wireguard'
if ($WireGuardBundleDir) {
    New-Item -ItemType Directory -Force -Path $installedWireGuard | Out-Null
    $bundleChanged = $false
    foreach ($name in $wireGuardFiles) {
        $existing = Join-Path $installedWireGuard $name
        $incoming = Join-Path $WireGuardBundleDir $name
        if (-not (Test-Path -LiteralPath $existing -PathType Leaf) -or
            (Get-FileHash -LiteralPath $incoming).Hash -ne (Get-FileHash -LiteralPath $existing).Hash) {
            $bundleChanged = $true
        }
    }
    $oldWireGuard = Join-Path $installedWireGuard 'wireguard.exe'
    if ($bundleChanged) {
        if (Get-Service -Name 'WireGuardTunnel$wg-audesk' -ErrorAction SilentlyContinue) {
            if (-not (Test-Path -LiteralPath $oldWireGuard -PathType Leaf)) {
                $oldWireGuard = 'C:\Program Files\WireGuard\wireguard.exe'
            }
            $remove = Start-Process -FilePath $oldWireGuard -ArgumentList '/uninstalltunnelservice', 'wg-audesk' -WindowStyle Hidden -Wait -PassThru
            if ($remove.ExitCode -ne 0) { throw 'Could not stop the existing AuDesk WireGuard tunnel for upgrade.' }
        }
        Wait-AuDeskTunnelRemoval
        foreach ($name in $wireGuardFiles) {
            Copy-FileIfDifferent -Source (Join-Path $WireGuardBundleDir $name) -Destination (Join-Path $installedWireGuard $name)
        }
    }
}

# Write product install manifest for safe manifest-only uninstallation (#20).
$manifestFiles = New-Object System.Collections.Generic.List[string]
$manifestFiles.Add('audesk-host-service.exe')
$manifestFiles.Add('audesk-hook.exe')
$manifestFiles.Add('audesk-host-ui.exe')
foreach ($name in $wireGuardFiles) {
    if (Test-Path -LiteralPath (Join-Path $installedWireGuard $name) -PathType Leaf) {
        $manifestFiles.Add((Join-Path 'wireguard' $name))
    }
}
foreach ($relScript in @('scripts\Install-Apollo.ps1', 'scripts\Install-AuDeskHost.ps1', 'scripts\Uninstall-AuDeskHost.ps1')) {
    if (Test-Path -LiteralPath (Join-Path $InstallDir $relScript) -PathType Leaf) {
        $manifestFiles.Add($relScript)
    }
}
$manifestObj = [ordered]@{
    product        = 'AuDeskHost'
    schema_version = 1
    installed_at   = (Get-Date).ToUniversalTime().ToString('o')
    files          = $manifestFiles.ToArray()
}
$manifestPath = Join-Path $InstallDir '.audesk-manifest.json'
[System.IO.File]::WriteAllText($manifestPath, ($manifestObj | ConvertTo-Json -Depth 4), [System.Text.UTF8Encoding]::new($false))

# 4. Register / update Windows Service (Session 0, auto-start) using split settings.json and scoped operator SID (#05, #35).
#    Note: on upgrade from legacy config.json, audesk-host-service transparently migrates host_token into secrets\credentials.json and removes config.json.
$settingsPath = Join-Path $DataDir 'settings.json'
$logPath = Join-Path $DataDir 'host-service.log'
$svcBinPath = '"{0}" -config "{1}" -log "{2}"' -f $installedService, $settingsPath, $logPath
if ($resolvedOperatorSid -ne '') {
    $svcBinPath += (' -operator-sid "{0}"' -f $resolvedOperatorSid)
}

if (-not (Get-Service -Name $svcName -ErrorAction SilentlyContinue)) {
    Set-ServiceBinaryPath -Action create -Name $svcName -BinaryPath $svcBinPath
    & sc.exe description $svcName "AuDesk WireGuard and LAN Discovery Service" | Out-Null
    & sc.exe failure $svcName reset= 86400 actions= restart/5000/restart/15000/restart/30000 | Out-Null
} else {
    Set-ServiceBinaryPath -Action config -Name $svcName -BinaryPath $svcBinPath
}

# Withdraw only the obsolete AuDesk-owned firewall rules from previous releases.
foreach ($name in @('AuDesk-Host-ICE-UDP-Wireless', 'AuDesk-Host-ICE-UDP-Wired', 'AuDesk-Host-LAN-Probe-49017')) {
    Get-NetFirewallRule -Name $name -ErrorAction SilentlyContinue | Remove-NetFirewallRule
}
New-NetFirewallRule -Name 'AuDesk-Host-LAN-Probe-49017' -DisplayName 'AuDesk Host LAN Probe' `
    -Direction Inbound -Action Allow -Protocol UDP -LocalPort 49017 -RemoteAddress LocalSubnet4 `
    -Program $installedService | Out-Null

# 6. Register Tray UI startup shortcut in HKLM Run (starts minimized to tray).
Set-ItemProperty -Path 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Run' `
    -Name 'AuDeskHostUI' -Value ('"{0}" -minimized' -f $installedUI)

# 7. Optionally merge AuDesk Apollo hooks into sunshine.conf while preserving existing user commands (#20).
if ($ConfigureApolloHooks) {
    $apolloExe = Join-Path $apolloDir 'sunshine.exe'
    $confDir = Join-Path $apolloDir 'config'
    $confPath = Join-Path $confDir 'sunshine.conf'
    $confExists = Test-Path -LiteralPath $confPath -PathType Leaf
    if ($confExists -or (Test-Path -LiteralPath $apolloExe -PathType Leaf)) {
        $rawLines = @()
        $backup = ''
        if ($confExists) {
            $backup = $confPath + '.pre-audesk-' + (Get-Date -Format 'yyyyMMddHHmmss')
            Copy-Item -LiteralPath $confPath -Destination $backup
            $rawLines = @([System.IO.File]::ReadAllLines($confPath))
        } else {
            New-Item -ItemType Directory -Force -Path $confDir | Out-Null
        }

        $existingPrep = ''
        $existingState = ''
        foreach ($line in $rawLines) {
            if ($line -match '^\s*global_prep_cmd\s*=\s*(.*)$') { $existingPrep = $Matches[1] }
            if ($line -match '^\s*global_state_cmd\s*=\s*(.*)$') { $existingState = $Matches[1] }
        }

        $prepEntries = @(
            [ordered]@{
                do       = ('"{0}" lock cancel' -f $installedHook)
                undo     = ('"{0}" lock end' -f $installedHook)
                elevated = $false
            }
            [ordered]@{
                do       = ''
                undo     = ('"{0}" cursor restore' -f $installedHook)
                elevated = $false
            }
        )
        $stateEntries = @(
            [ordered]@{
                do       = ('"{0}" cursor small' -f $installedHook)
                undo     = ('"{0}" cursor restore' -f $installedHook)
                elevated = $false
            }
            [ordered]@{
                do       = ('"{0}" lock cancel' -f $installedHook)
                undo     = ('"{0}" lock pause' -f $installedHook)
                elevated = $false
            }
        )

        $mergedPrep = Merge-ApolloHookArray -ExistingJson $existingPrep -AuDeskEntries $prepEntries
        $mergedState = Merge-ApolloHookArray -ExistingJson $existingState -AuDeskEntries $stateEntries

        $outLines = New-Object System.Collections.Generic.List[string]
        $wrotePrep = $false
        $wroteState = $false
        foreach ($line in $rawLines) {
            if ($line -match '^\s*global_prep_cmd\s*=') {
                if (-not $wrotePrep) {
                    $outLines.Add("global_prep_cmd = $mergedPrep")
                    $wrotePrep = $true
                }
                continue
            }
            if ($line -match '^\s*global_state_cmd\s*=') {
                if (-not $wroteState) {
                    $outLines.Add("global_state_cmd = $mergedState")
                    $wroteState = $true
                }
                continue
            }
            $outLines.Add($line)
        }
        if (-not $wrotePrep) { $outLines.Add("global_prep_cmd = $mergedPrep") }
        if (-not $wroteState) { $outLines.Add("global_state_cmd = $mergedState") }

        [System.IO.File]::WriteAllLines($confPath, $outLines.ToArray(), [System.Text.UTF8Encoding]::new($false))
        if ($backup) {
            Write-Host "Merged AuDesk hooks into $confPath while preserving existing entries (backup saved to $backup)"
        } else {
            Write-Host "Created fresh $confPath with AuDesk hooks."
        }

        if ($apolloFreshInstalled) {
            $apolloSvc = Get-Service -Name 'ApolloService' -ErrorAction SilentlyContinue
            if ($apolloSvc) {
                try {
                    if ($apolloSvc.Status -eq [System.ServiceProcess.ServiceControllerStatus]::Running) {
                        Restart-Service -Name 'ApolloService' -ErrorAction Stop
                        Write-Host 'Restarted freshly installed ApolloService to load AuDesk hooks.'
                    }
                } catch {
                    Write-Warning "Freshly installed ApolloService could not be restarted automatically: $($_.Exception.Message)"
                } finally {
                    $apolloSvc.Dispose()
                }
            }
        }
    }
}

# 8. Start service and explicitly verify Running state (#03).
Start-Service -Name $svcName
$svcObj = Get-Service -Name $svcName
$svcObj.WaitForStatus([System.ServiceProcess.ServiceControllerStatus]::Running, [TimeSpan]::FromSeconds(15))
$svcObj.Refresh()
if ($svcObj.Status -ne [System.ServiceProcess.ServiceControllerStatus]::Running) {
    throw "Service $svcName failed to enter Running state (current state: $($svcObj.Status))."
}
Write-Host "AuDesk Host installed and service verified Running."
