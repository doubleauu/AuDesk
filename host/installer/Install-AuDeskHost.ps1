[CmdletBinding()]
param(
    [string]$BinariesDir = (Join-Path (Split-Path -Parent (Split-Path -Parent $PSScriptRoot)) 'dist'),
    [string]$InstallDir = 'C:\Program Files\AuDeskHost',
    [string]$DataDir = 'C:\ProgramData\AuDeskHost',
    [string]$ApolloBundleDir,
    [switch]$ConfigureApolloHooks,
    [switch]$ForceWhileStreaming
)

$ErrorActionPreference = 'Stop'

$identity = [Security.Principal.WindowsIdentity]::GetCurrent()
$principal = [Security.Principal.WindowsPrincipal]::new($identity)
if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
    throw 'Install-AuDeskHost.ps1 requires an elevated Administrator PowerShell.'
}

$activePorts = Get-NetUDPEndpoint -LocalPort 47998,47999,48000 -ErrorAction SilentlyContinue
if ($activePorts -and -not $ForceWhileStreaming) {
    throw 'Active Apollo stream detected (UDP 47998-48000). Disconnect stream before installing or pass -ForceWhileStreaming.'
}

$serviceExe = Join-Path $BinariesDir 'audesk-host-service.exe'
$hookExe = Join-Path $BinariesDir 'audesk-hook.exe'
$uiExe = Join-Path $BinariesDir 'audesk-host-ui.exe'
foreach ($f in @($serviceExe, $hookExe, $uiExe)) {
    if (-not (Test-Path -LiteralPath $f -PathType Leaf)) {
        throw "Missing required binary: $f"
    }
}

# 1. Optionally install bundled stable Apollo runtime if Apollo is not yet installed.
$apolloDir = 'C:\Program Files\Apollo'
if ($ApolloBundleDir -and (Test-Path -LiteralPath $ApolloBundleDir -PathType Container) -and -not (Test-Path (Join-Path $apolloDir 'sunshine.exe'))) {
    Write-Host "Installing bundled Apollo runtime to $apolloDir..."
    New-Item -ItemType Directory -Force -Path $apolloDir | Out-Null
    Copy-Item -Recurse -Force (Join-Path $ApolloBundleDir '*') $apolloDir
    $vddInf = Get-ChildItem -Path (Join-Path $apolloDir 'drivers') -Recurse -Filter '*.inf' -ErrorAction SilentlyContinue | Select-Object -First 1
    if ($vddInf) {
        & pnputil.exe /add-driver $vddInf.FullName /install | Out-Null
    }
}

# 2. Create protected ProgramData directory (SYSTEM + Administrators + current interactive user).
New-Item -ItemType Directory -Force -Path $DataDir | Out-Null
$userSid = $identity.User.Value
& icacls.exe $DataDir /inheritance:r /grant:r '*S-1-5-18:(OI)(CI)F' '*S-1-5-32-544:(OI)(CI)F' ("*" + $userSid + ":(OI)(CI)RX") | Out-Null
if ($LASTEXITCODE -ne 0) { throw 'Failed to apply restrictive ACL on ProgramData\AuDeskHost' }

# 3. Stop existing AuDeskHostService if present, copy binaries.
$svcName = 'AuDeskHostService'
if (Get-Service -Name $svcName -ErrorAction SilentlyContinue) {
    Stop-Service -Name $svcName -Force -ErrorAction SilentlyContinue
    Start-Sleep -Seconds 1
}
Get-Process -Name 'audesk-host-ui' -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue

New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
Copy-Item -Force -LiteralPath $serviceExe -Destination (Join-Path $InstallDir 'audesk-host-service.exe')
Copy-Item -Force -LiteralPath $hookExe -Destination (Join-Path $InstallDir 'audesk-hook.exe')
Copy-Item -Force -LiteralPath $uiExe -Destination (Join-Path $InstallDir 'audesk-host-ui.exe')

$installedService = Join-Path $InstallDir 'audesk-host-service.exe'
$installedHook = Join-Path $InstallDir 'audesk-hook.exe'
$installedUI = Join-Path $InstallDir 'audesk-host-ui.exe'

# 4. Register / update Windows Service (Session 0, auto-start).
$svcBinPath = '"{0}" -config "{1}" -log "{2}"' -f $installedService, (Join-Path $DataDir 'config.json'), (Join-Path $DataDir 'host-service.log')
if (-not (Get-Service -Name $svcName -ErrorAction SilentlyContinue)) {
    & sc.exe create $svcName binPath= $svcBinPath start= auto DisplayName= "AuDesk Host Service" | Out-Null
    & sc.exe description $svcName "AuDesk WireGuard-free ICE/QUIC Relay and LAN Discovery Service" | Out-Null
    & sc.exe failure $svcName reset= 86400 actions= restart/5000/restart/15000/restart/30000 | Out-Null
} else {
    & sc.exe config $svcName binPath= $svcBinPath start= auto | Out-Null
}

# 5. Scoped Windows Firewall rules (ICE UDP 47320-47399 + LAN probe UDP 49017).
$rules = @(
    @{ Name = 'AuDesk-Host-ICE-UDP-Wireless'; DisplayName = 'AuDesk Host ICE (Wireless)'; Protocol = 'UDP'; LocalPort = '47320-47399'; InterfaceType = 'Wireless'; Program = $installedService },
    @{ Name = 'AuDesk-Host-ICE-UDP-Wired';    DisplayName = 'AuDesk Host ICE (Wired)';    Protocol = 'UDP'; LocalPort = '47320-47399'; InterfaceType = 'Wired';    Program = $installedService },
    @{ Name = 'AuDesk-Host-LAN-Probe-49017';  DisplayName = 'AuDesk Host LAN Probe';      Protocol = 'UDP'; LocalPort = '49017';       RemoteAddress = 'LocalSubnet4'; Program = $installedService }
)
foreach ($r in $rules) {
    if (Get-NetFirewallRule -Name $r.Name -ErrorAction SilentlyContinue) {
        Remove-NetFirewallRule -Name $r.Name
    }
    New-NetFirewallRule -Direction Inbound -Action Allow @r | Out-Null
}

# 6. Register Tray UI startup shortcut in HKLM Run (starts minimized to tray).
Set-ItemProperty -Path 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Run' `
    -Name 'AuDeskHostUI' -Value ('"{0}" -minimized' -f $installedUI)

# 7. Optionally configure Apollo sunshine.conf hooks (with automatic backup).
if ($ConfigureApolloHooks) {
    $confPath = Join-Path $apolloDir 'config\sunshine.conf'
    if (Test-Path -LiteralPath $confPath -PathType Leaf) {
        $backup = $confPath + '.pre-audesk-' + (Get-Date -Format 'yyyyMMddHHmmss')
        Copy-Item -LiteralPath $confPath -Destination $backup
        $prepJson = '[{"do":"\"' + ($installedHook -replace '\\','\\\\') + '\" cursor small","undo":"\"' + ($installedHook -replace '\\','\\\\') + '\" cursor restore","elevated":false}]'
        $stateJson = '[{"do":"\"' + ($installedHook -replace '\\','\\\\') + '\" lock cancel","pause":"\"' + ($installedHook -replace '\\','\\\\') + '\" lock pause","undo":"\"' + ($installedHook -replace '\\','\\\\') + '\" lock end","elevated":false}]'
        $lines = Get-Content -LiteralPath $confPath
        $lines = $lines | Where-Object { $_ -notmatch '^\s*global_prep_cmd\s*=' -and $_ -notmatch '^\s*global_state_cmd\s*=' }
        $lines += "global_prep_cmd = $prepJson"
        $lines += "global_state_cmd = $stateJson"
        Set-Content -LiteralPath $confPath -Value $lines -Encoding UTF8
        Write-Host "Updated Apollo hooks in $confPath (backup saved to $backup)"
    }
}

Start-Service -Name $svcName
Write-Host "AuDesk Host installed and service started successfully."
