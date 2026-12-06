[CmdletBinding()]
param(
    [ValidatePattern('^\d+\.\d+\.\d+(?:-[A-Za-z0-9.-]+)?$')][string]$Version = '0.2.7',
    [string]$OutputDirectory,
    [string]$WireGuardBundleDir = (Join-Path $env:ProgramFiles 'WireGuard'),
    [string]$IsccPath,
    [string]$WailsPath = 'wails'
)

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
if (!$OutputDirectory) { $OutputDirectory = Join-Path $root 'dist' }
$OutputDirectory = [IO.Path]::GetFullPath($OutputDirectory)
if (!$IsccPath) {
    $candidates = @(
        (Get-Command ISCC.exe -ErrorAction SilentlyContinue | Select-Object -ExpandProperty Source)
        (Join-Path ${env:ProgramFiles(x86)} 'Inno Setup 6\ISCC.exe')
        (Join-Path $env:LOCALAPPDATA 'Programs\Inno Setup 6\ISCC.exe')
    )
    $IsccPath = $candidates | Where-Object { $_ -and (Test-Path -LiteralPath $_ -PathType Leaf) } | Select-Object -First 1
}
if (!$IsccPath) { throw 'Install Inno Setup 6 or set -IsccPath.' }

function Invoke-BuildCommand {
    param([string]$Command)
    & $Command @args
    if ($LASTEXITCODE -ne 0) { throw "$Command failed with exit code $LASTEXITCODE." }
}

$savedGoOS, $savedGoArch, $savedCgo = $env:GOOS, $env:GOARCH, $env:CGO_ENABLED
Push-Location $root
try {
    $env:GOOS, $env:GOARCH, $env:CGO_ENABLED = 'windows', 'amd64', '0'
    New-Item -ItemType Directory -Path $OutputDirectory -Force | Out-Null
    Invoke-BuildCommand go build -trimpath -o (Join-Path $OutputDirectory 'audesk-host-service.exe') ./host/cmd/audesk-host-service
    Invoke-BuildCommand go build -trimpath -o (Join-Path $OutputDirectory 'audesk-hook.exe') ./host/cmd/audesk-hook
    Push-Location (Join-Path $root 'host\ui')
    try {
        Invoke-BuildCommand $WailsPath build -platform windows/amd64 -s -ldflags "-X main.hostUpdateVersion=$Version" -o audesk-host-ui.exe
        Copy-Item -LiteralPath 'build\bin\audesk-host-ui.exe' -Destination $OutputDirectory -Force
    } finally { Pop-Location }

    $wgStage = Join-Path $OutputDirectory 'wireguard'
    & (Join-Path $root 'host\installer\Stage-WireGuard.ps1') -WireGuardBundleDir $WireGuardBundleDir -OutputDirectory $wgStage
    foreach ($file in 'wireguard.exe', 'wg.exe') {
        $signature = Get-AuthenticodeSignature (Join-Path $wgStage $file)
        if ($signature.Status -ne 'Valid' -or $signature.SignerCertificate.Subject -notmatch '\bWireGuard LLC\b') {
            throw "WireGuard bundle signature validation failed for $file."
        }
    }
    $iss = Join-Path $root 'host\installer\AudeskHost.iss'
    Invoke-BuildCommand $IsccPath "/DMyAppVersion=$Version" "/DStageDir=$OutputDirectory" $iss
    $setup = Join-Path $OutputDirectory 'AuDesk-Host-Setup.exe'
    $hash = (Get-FileHash -LiteralPath $setup -Algorithm SHA256).Hash.ToLowerInvariant()
    Set-Content -LiteralPath "$setup.sha256" -Encoding Ascii -Value "$hash  AuDesk-Host-Setup.exe"
} finally {
    Pop-Location
    $env:GOOS, $env:GOARCH, $env:CGO_ENABLED = $savedGoOS, $savedGoArch, $savedCgo
}
