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
    [switch]$ForceWhileStreaming,
    [switch]$PreflightOnly,
    [switch]$PackagedInstall
)

$ErrorActionPreference = 'Stop'

# Dedicated exit codes so Inno Setup can strictly distinguish zero-mutation preflight exits
# (never triggering uninstall/cleanup) from post-mutation installation failures (P0 #03).
$EXIT_PREFLIGHT_STREAMING = 10
$EXIT_PREFLIGHT_ERROR     = 11

function Resolve-NormalizedPath {
    param([Parameter(Mandatory = $true)][string]$Path)
    return [System.IO.Path]::GetFullPath($Path).TrimEnd('\', '/')
}

function Resolve-AuDeskBinariesDir {
    param([string]$Path, [string]$ScriptRoot)
    if ([string]::IsNullOrWhiteSpace($Path)) {
        $parent = Split-Path -Parent $ScriptRoot
        if (-not $parent) { return }
        $root = Split-Path -Parent $parent
        if (-not $root) { return }
        $Path = Join-Path $root 'dist'
    }
    return [IO.Path]::GetFullPath($Path)
}

function Get-AuDeskApolloConfPaths {
    param($Manifest, [string]$NewPath)
    $seen = [Collections.Generic.HashSet[string]]::new([StringComparer]::OrdinalIgnoreCase)
    foreach ($candidate in (@($Manifest.apollo_conf_paths) + @($Manifest.apollo_conf_path, $NewPath))) {
        if ($candidate -isnot [string] -or $candidate -notmatch '^(?:[A-Za-z]:[\\/]|\\\\[^\\?.]+\\[^\\]+\\)') { continue }
        try { $path = [IO.Path]::GetFullPath($candidate) } catch { continue }
        if ([IO.Path]::GetFileName($path) -ieq 'sunshine.conf' -and $seen.Add($path)) { $path }
    }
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

function Test-AuDeskAdministrator {
    $principal = [Security.Principal.WindowsPrincipal]::new([Security.Principal.WindowsIdentity]::GetCurrent())
    return $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
}

function Get-AuDeskApolloStreamState {
    param([string]$PipeName = 'audesk-host-ipc')
    $pipe = [IO.Pipes.NamedPipeClientStream]::new('.', $PipeName, [IO.Pipes.PipeDirection]::InOut, [IO.Pipes.PipeOptions]::Asynchronous)
    $reader = $null
    try {
        $pipe.Connect(2000)
        # HTTP/1.0 closes the response without chunk framing.
        $crlf = [Environment]::NewLine
        $request = [Text.Encoding]::ASCII.GetBytes("GET /status HTTP/1.0$($crlf)Host: localhost$crlf$crlf")
        if (-not $pipe.WriteAsync($request, 0, $request.Length).Wait(2000)) { return 'unknown' }
        $reader = [IO.StreamReader]::new($pipe)
        $read = $reader.ReadToEndAsync()
        if (-not $read.Wait(3000)) { return 'unknown' }
        $response = $read.GetAwaiter().GetResult()
        $split = $response.IndexOf($crlf+$crlf)
        if ($split -lt 0 -or $response -notmatch '\AHTTP/1\.[01] 200(?: |\r\n)') { return 'unknown' }
        $apollo = ($response.Substring($split + 4) | ConvertFrom-Json).apollo
        if ($apollo.stream_state -ceq 'active' -or $apollo.streaming -eq $true -or $apollo.stream_active -eq $true) {
            return 'active'
        }
        if ($apollo.stream_state -ceq 'idle') { return 'idle' }
        return 'unknown'
    } catch {
        return 'unknown'
    } finally {
        if ($reader) { $reader.Dispose() }
        $pipe.Dispose()
    }
}

function Get-AuDeskHostServiceForPreflight {
    try {
        return Get-Service -Name 'AuDeskHostService' -ErrorAction Stop
    } catch {
        if ($_.FullyQualifiedErrorId -notlike 'NoServiceFoundForGivenName,*') { throw }
    }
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

function Set-AuDeskApolloHooks {
    param([string]$ApolloDir, [string]$InstalledHook, [System.Collections.IDictionary]$Manifest, [string]$ManifestPath)
    $apolloExe = Join-Path $apolloDir 'sunshine.exe'
    $confDir = Join-Path $apolloDir 'config'
    $confPath = Join-Path $confDir 'sunshine.conf'
    Assert-NoReparsePoint -Path $confPath
    $confExists = Test-Path -LiteralPath $confPath -PathType Leaf
    if ($confExists -or (Test-Path -LiteralPath $apolloExe -PathType Leaf)) {
        $rawLines = @()
        $backup = ''
        if ($confExists) {
            $backup = $confPath + '.pre-audesk-' + (Get-Date -Format 'yyyyMMddHHmmssfffffff')
            [IO.File]::Copy($confPath, $backup)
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

        $Manifest.apollo_conf_paths = @(Get-AuDeskApolloConfPaths -Manifest $Manifest -NewPath $confPath)
        $Manifest.apollo_conf_path = [IO.Path]::GetFullPath($confPath)
        Save-AuDeskInstallManifest -Path $ManifestPath -Manifest $Manifest
        return $true
    }
    return $false
}

function Save-AuDeskInstallManifest {
    param([string]$Path, [System.Collections.IDictionary]$Manifest)
    Assert-NoReparsePoint -Path $Path
    [IO.File]::WriteAllText($Path, ($Manifest | ConvertTo-Json -Depth 4), [Text.UTF8Encoding]::new($false))
}

# ======================== PHASE 0: ZERO-MUTATION PREFLIGHT ========================
if (-not (Test-AuDeskAdministrator)) {
    [Console]::Error.WriteLine('Install-AuDeskHost.ps1 requires an elevated Administrator PowerShell.')
    exit $EXIT_PREFLIGHT_ERROR
}

$apolloDir = 'C:\Program Files\Apollo'
if ($env:APOLLO_INSTALL_DIR -and $env:APOLLO_INSTALL_DIR.Trim()) { $apolloDir = $env:APOLLO_INSTALL_DIR.Trim() }
$wireGuardFiles = @('wireguard.exe', 'wg.exe')
$managedScripts = @('scripts\Install-Apollo.ps1', 'scripts\Install-AuDeskHost.ps1', 'scripts\Uninstall-AuDeskHost.ps1',
    'scripts\Stop-AuDeskExecutables.ps1', 'scripts\Firewall-AuDesk.ps1')
$managedBinaries = @('audesk-host-service.exe', 'audesk-hook.exe', 'audesk-host-ui.exe')
try {
    $InstallDir = [IO.Path]::GetFullPath($InstallDir)
    $DataDir = [IO.Path]::GetFullPath($DataDir)
    $secretsDir = Join-Path $DataDir 'secrets'
    $apolloDir = [IO.Path]::GetFullPath($apolloDir)
    $apolloConf = Join-Path $apolloDir 'config\sunshine.conf'
    $manifestPath = Join-Path $InstallDir '.audesk-manifest.json'
    Assert-NoReparsePoint -Path $InstallDir
    Assert-NoReparsePoint -Path $DataDir
    Assert-NoReparsePoint -Path $secretsDir
    Assert-NoReparsePoint -Path $apolloConf
    $installPaths = $managedBinaries + $managedScripts + @('scripts', 'wireguard', '.audesk-manifest.json')
    $installPaths += $wireGuardFiles | ForEach-Object { Join-Path 'wireguard' $_ }
    foreach ($relative in $installPaths) {
        Assert-NoReparsePoint -Path (Join-Path $InstallDir $relative)
    }
    foreach ($relative in @('settings.json', 'config.json', 'credentials.json', 'secrets\credentials.json',
        'secrets\wg-audesk.conf', 'secrets\apollo-session.dpapi', 'host-service.log', 'host-service.log.prev', 'autolock-state.json')) {
        Assert-NoReparsePoint -Path (Join-Path $DataDir $relative)
    }
    if (Test-Path -LiteralPath $InstallDir -PathType Container) {
        Get-ChildItem -LiteralPath $InstallDir -Filter 'unins*' -Force |
            ForEach-Object { Assert-NoReparsePoint -Path $_.FullName }
    }
} catch {
    [Console]::Error.WriteLine($_.Exception.Message)
    exit $EXIT_PREFLIGHT_ERROR
}

# Both probes must confirm idle when the host service is running.
try {
    $httpPort = 47989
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
    $service = Get-AuDeskHostServiceForPreflight
    $streamState = 'idle'
    if ($service) {
        try {
            if ($service.Status -eq 'Running') {
                $streamState = Get-AuDeskApolloStreamState
            } else {
                $streamState = 'unknown'
            }
        } finally { $service.Dispose() }
    }
} catch {
    [Console]::Error.WriteLine('Could not verify the Apollo UDP endpoints or query AuDesk Host service status.')
    exit $EXIT_PREFLIGHT_ERROR
}
if (($activePorts.Count -gt 0 -or $streamState -ne 'idle') -and -not $ForceWhileStreaming) {
    [Console]::Error.WriteLine('Apollo is streaming or its stream state could not be confirmed. Disconnect any streams and retry.')
    exit $EXIT_PREFLIGHT_STREAMING
}
if ($PreflightOnly) { exit 0 }

try {
    $BinariesDir = Resolve-AuDeskBinariesDir -Path $BinariesDir -ScriptRoot $PSScriptRoot
    if (-not $BinariesDir -or -not (Test-Path -LiteralPath $BinariesDir -PathType Container)) {
        throw 'Missing binary directory.'
    }
} catch {
    [Console]::Error.WriteLine('A valid AuDesk binary directory is required. Pass -BinariesDir explicitly.')
    exit $EXIT_PREFLIGHT_ERROR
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
    } else {
        $userSid = [Security.Principal.WindowsIdentity]::GetCurrent().User.Value
        if ($userSid -match $sidRegex) { $resolvedOperatorSid = $userSid }
    }
}

# ======================== PHASE 1: INSTALLATION MUTATIONS ========================
. (Join-Path $PSScriptRoot 'Stop-AuDeskExecutables.ps1')
$firewallHelper = Join-Path $PSScriptRoot 'Firewall-AuDesk.ps1'
if (-not (Test-Path -LiteralPath $firewallHelper -PathType Leaf)) {
    $firewallHelper = Join-Path (Split-Path -Parent $PSScriptRoot) 'wg\Firewall-AuDesk.ps1'
}
. $firewallHelper
# Stop the running host as soon as the final preflight has passed.
$svcName = 'AuDeskHostService'
$service = Get-Service -Name $svcName -ErrorAction SilentlyContinue
if ($service) {
    try {
        if ($service.Status -notin @('Stopped', 'StopPending')) { $service.Stop() }
        $service.WaitForStatus([ServiceProcess.ServiceControllerStatus]::Stopped, [TimeSpan]::FromSeconds(30))
    } finally { $service.Dispose() }
}
Stop-AuDeskExecutables -InstallDir $InstallDir


# 1. Optionally install official Apollo (online/local SHA-256 verified) or legacy bundled runtime if absent.
$apolloFreshInstalled = [bool]$RestartFreshApollo
if ($InstallApollo) {
    $apolloHelper = Join-Path $PSScriptRoot 'Install-Apollo.ps1'
    if (Test-Path -LiteralPath $apolloHelper -PathType Leaf) {
        try {
            # The helper's script parameters would overwrite $apolloDir if loaded here.
            $apolloResult = & {
                param($helper, $targetDir, $sourceUrl, $installerPath, $searchPath)
                . $helper
                Invoke-ApolloInstallation -ApolloDir $targetDir -DownloadUrl $sourceUrl `
                    -LocalInstallerPath $installerPath -SearchDir $searchPath
            } $apolloHelper $apolloDir $ApolloDownloadUrl $ApolloInstallerPath $BinariesDir
            Write-Host $apolloResult.Message
            if ($apolloResult.Installed) {
                $apolloFreshInstalled = $true
                if ($apolloResult.DriverState -and $apolloResult.DriverState -ne 'ready') {
                    Write-Host 'APOLLO_VDD_NOT_CONFIRMED'
                }
            }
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

# 3. Deploy binaries without self-copy (#03).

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
foreach ($binary in $managedBinaries) { $manifestFiles.Add($binary) }
foreach ($name in $wireGuardFiles) {
    if (Test-Path -LiteralPath (Join-Path $installedWireGuard $name) -PathType Leaf) {
        $manifestFiles.Add((Join-Path 'wireguard' $name))
    }
}
foreach ($relScript in $managedScripts) {
    if ($PackagedInstall -or (Test-Path -LiteralPath (Join-Path $InstallDir $relScript) -PathType Leaf)) {
        $manifestFiles.Add($relScript)
    }
}
$manifestObj = [ordered]@{
    product        = 'AuDeskHost'
    schema_version = 1
    installed_at   = (Get-Date).ToUniversalTime().ToString('o')
    files          = $manifestFiles.ToArray()
}
if (Test-Path -LiteralPath $manifestPath -PathType Leaf) {
    try {
        $previousManifest = Get-Content -LiteralPath $manifestPath -Raw | ConvertFrom-Json
        if ($previousManifest.product -eq 'AuDeskHost') {
            $manifestObj.apollo_conf_paths = @(Get-AuDeskApolloConfPaths -Manifest $previousManifest)
            if ($previousManifest.apollo_conf_path -is [string]) {
                $manifestObj.apollo_conf_path = $previousManifest.apollo_conf_path
            }
        }
    } catch {
        Write-Warning 'Existing AuDesk install manifest could not be read.'
    }
}
Save-AuDeskInstallManifest -Path $manifestPath -Manifest $manifestObj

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

Set-AuDeskFirewallRules -Remove $AuDeskHostFirewallNames -Add @{
    Name = 'AuDesk-Host-LAN-Probe-49017'; DisplayName = 'AuDesk Host LAN Probe'
    Action = 'Allow'; Protocol = 'UDP'; LocalPort = 49017; RemoteAddress = 'LocalSubnet4'; Program = $installedService
}

# 6. Register Tray UI startup shortcut in HKLM Run (starts minimized to tray).
Set-ItemProperty -Path 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Run' `
    -Name 'AuDeskHostUI' -Value ('"{0}" -minimized' -f $installedUI)

# Configure and restart fresh Apollo automatically. An existing Apollo requires the explicit task.
if ($ConfigureApolloHooks -or $apolloFreshInstalled) {
    if ((Set-AuDeskApolloHooks -ApolloDir $apolloDir -InstalledHook $installedHook -Manifest $manifestObj -ManifestPath $manifestPath) -and $apolloFreshInstalled) {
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

# 8. Start service and explicitly verify Running state (#03).
Start-Service -Name $svcName
$svcObj = Get-Service -Name $svcName
$svcObj.WaitForStatus([System.ServiceProcess.ServiceControllerStatus]::Running, [TimeSpan]::FromSeconds(15))
$svcObj.Refresh()
if ($svcObj.Status -ne [System.ServiceProcess.ServiceControllerStatus]::Running) {
    throw "Service $svcName failed to enter Running state (current state: $($svcObj.Status))."
}
Write-Host "AuDesk Host installed and service verified Running."
