[CmdletBinding()]
param(
    [string]$WireGuardBundleDir = 'C:\Program Files\WireGuard',
    [string]$OutputDirectory
)

$ErrorActionPreference = 'Stop'
if (-not $OutputDirectory) {
    $repoRoot = Split-Path -Parent (Split-Path -Parent $PSScriptRoot)
    $OutputDirectory = Join-Path $repoRoot 'dist\wireguard'
}
$files = @('wireguard.exe', 'wg.exe')
foreach ($name in $files) {
    if (-not (Test-Path -LiteralPath (Join-Path $WireGuardBundleDir $name) -PathType Leaf)) {
        throw "Missing WireGuard bundle file: $name"
    }
}
[void][IO.Directory]::CreateDirectory($OutputDirectory)
foreach ($name in $files) {
    $source = [IO.Path]::GetFullPath((Join-Path $WireGuardBundleDir $name))
    $target = [IO.Path]::GetFullPath((Join-Path $OutputDirectory $name))
    if ($source -ine $target) {
        Copy-Item -LiteralPath $source -Destination $target -Force
    }
}
Write-Host 'WireGuard bundle staged for Inno Setup.'
