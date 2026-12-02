[CmdletBinding()]
param(
    [string]$InstallDir = 'C:\Program Files\AuDeskHost',
    [string]$DataDir = 'C:\ProgramData\AuDeskHost',
    [switch]$PurgeConfig
)

$ErrorActionPreference = 'Stop'

$identity = [Security.Principal.WindowsIdentity]::GetCurrent()
$principal = [Security.Principal.WindowsPrincipal]::new($identity)
if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
    throw 'Uninstall-AuDeskHost.ps1 requires an elevated Administrator PowerShell.'
}

$svcName = 'AuDeskHostService'
if (Get-Service -Name $svcName -ErrorAction SilentlyContinue) {
    Stop-Service -Name $svcName -Force -ErrorAction SilentlyContinue
    & sc.exe delete $svcName | Out-Null
}
Get-Process -Name 'audesk-host-ui' -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue

Remove-ItemProperty -Path 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Run' -Name 'AuDeskHostUI' -ErrorAction SilentlyContinue

foreach ($rule in @('AuDesk-Host-ICE-UDP-Wireless', 'AuDesk-Host-ICE-UDP-Wired', 'AuDesk-Host-LAN-Probe-49017')) {
    if (Get-NetFirewallRule -Name $rule -ErrorAction SilentlyContinue) {
        Remove-NetFirewallRule -Name $rule
    }
}

if (Test-Path -LiteralPath $InstallDir) {
    Remove-Item -Recurse -Force -LiteralPath $InstallDir
}
if ($PurgeConfig -and (Test-Path -LiteralPath $DataDir)) {
    Remove-Item -Recurse -Force -LiteralPath $DataDir
}

Write-Host 'AuDesk Host uninstalled cleanly.'
