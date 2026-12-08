[CmdletBinding()]
param(
    [ValidatePattern('^v\d+\.\d+\.\d+(?:-[A-Za-z0-9.-]+)?$')][string]$Tag = 'v0.2.9',
    [string]$OutputDirectory,
    [string]$WireGuardBundleDir = (Join-Path $env:ProgramFiles 'WireGuard'),
    [string]$WailsPath = 'wails',
    [string]$IsccPath,
    [string]$JdkPath = (Join-Path $env:LOCALAPPDATA 'Programs\Android Studio\jbr'),
    [ValidateRange(1, 2100000000)][int]$AndroidVersionCode,
    [ValidatePattern('^\.\d+$')][string]$AndroidVersionSuffix,
    [switch]$ReuseArtifacts,
    [switch]$Publish,
    [string]$Repository = 'doubleauu/AuDesk',
    [string]$NotesFile
)

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$androidRelease = Get-Content -LiteralPath (Join-Path $root 'client-android/release-version.json') -Raw | ConvertFrom-Json
if (!$PSBoundParameters.ContainsKey('AndroidVersionCode')) { $AndroidVersionCode = [int]$androidRelease.versionCode }
if (!$PSBoundParameters.ContainsKey('AndroidVersionSuffix')) { $AndroidVersionSuffix = [string]$androidRelease.versionSuffix }
if (!$OutputDirectory) { $OutputDirectory = Join-Path $root 'dist' }
$OutputDirectory = [IO.Path]::GetFullPath($OutputDirectory)
$version = $Tag.Substring(1)
$apk = "Artemis-AU-20.2.6$AndroidVersionSuffix-generic-arm64.apk"
if ($NotesFile) { $NotesFile = (Resolve-Path -LiteralPath $NotesFile).Path }

function Invoke-ReleaseCommand {
    param([string]$Command)
    & $Command @args
    if ($LASTEXITCODE -ne 0) { throw "$Command failed with exit code $LASTEXITCODE." }
}

Push-Location $root
try {
    if (!$ReuseArtifacts) {
        Invoke-ReleaseCommand go vet ./...
        Invoke-ReleaseCommand go test -race -count=1 -p 1 ./...
        Invoke-ReleaseCommand node --test server/web/app.test.cjs
        Push-Location 'host\ui'
        try {
            Invoke-ReleaseCommand go vet ./...
            Invoke-ReleaseCommand go test -race -count=1 ./...
            Invoke-ReleaseCommand node --test frontend/app.test.cjs
        } finally { Pop-Location }
        & "$root\host\installer\test-installer.ps1"

        New-Item -ItemType Directory -Path $OutputDirectory -Force | Out-Null
        $savedGoOS, $savedGoArch, $savedCgo = $env:GOOS, $env:GOARCH, $env:CGO_ENABLED
        try {
            $env:GOOS, $env:GOARCH, $env:CGO_ENABLED = 'linux', 'amd64', '0'
            Invoke-ReleaseCommand go build -trimpath -o (Join-Path $OutputDirectory 'audesk-server-linux-amd64') ./server/cmd/audesk-server
        } finally {
            $env:GOOS, $env:GOARCH, $env:CGO_ENABLED = $savedGoOS, $savedGoArch, $savedCgo
        }

        $windows = @{
            Version = $version
            OutputDirectory = $OutputDirectory
            WireGuardBundleDir = $WireGuardBundleDir
            WailsPath = $WailsPath
            IsccPath = $IsccPath
        }
        & "$PSScriptRoot\build-windows-release.ps1" @windows
        $android = @{
            JdkPath = $JdkPath
            OutputDirectory = $OutputDirectory
            VersionCode = $AndroidVersionCode
            VersionSuffix = $AndroidVersionSuffix
            PackageFileName = $apk
        }
        & "$root\client-android\scripts\build-generic-apk.ps1" @android
    }

    $names = @('audesk-server-linux-amd64', 'AuDesk-Host-Setup.exe', $apk)
    $manifest = Join-Path $OutputDirectory 'SHA256SUMS.txt'
    $hashes = [ordered]@{}
    foreach ($name in $names) {
        $asset = Get-Item -LiteralPath (Join-Path $OutputDirectory $name)
        if ($asset.PSIsContainer -or !$asset.Length) { throw "Invalid release asset: $name" }
        $hashes[$name] = (Get-FileHash -LiteralPath $asset.FullName -Algorithm SHA256).Hash.ToLowerInvariant()
    }
    $manifestLines = @($hashes.GetEnumerator() | ForEach-Object { "$($_.Value)  $($_.Key)" })
    [IO.File]::WriteAllText($manifest, (($manifestLines -join "`n") + "`n"), [Text.Encoding]::ASCII)
    foreach ($line in Get-Content -LiteralPath $manifest) {
        if ($line -notmatch '^([0-9a-f]{64})  ([^/\\]+)$' -or !$hashes.Contains($Matches[2])) {
            throw 'Invalid SHA256SUMS.txt entry.'
        }
        $asset = Join-Path $OutputDirectory $Matches[2]
        if ((Get-FileHash -LiteralPath $asset -Algorithm SHA256).Hash -ine $Matches[1]) {
            throw "Release checksum verification failed: $($Matches[2])"
        }
    }
    Write-Host "Verified $($names.Count) release assets in $OutputDirectory."
    if (!$Publish) { return }

    if (!$NotesFile) { throw 'Supply -NotesFile when publishing.' }
    $repo = Invoke-ReleaseCommand gh repo view $Repository --json visibility | ConvertFrom-Json
    if ($repo.visibility -notin @('PUBLIC', 'PRIVATE')) { throw "Unexpected repository visibility: $($repo.visibility)" }
    $target = Invoke-ReleaseCommand git rev-parse "$Tag^{commit}"
    $head = Invoke-ReleaseCommand git rev-parse HEAD
    if ($target -ne $head -or @(Invoke-ReleaseCommand git status --porcelain).Count -gt 0) {
        throw 'The release tag must identify the current clean checkout.'
    }
    $remoteTag = & git -c 'credential.https://github.com.helper=!gh auth git-credential' ls-remote --exit-code "https://github.com/$Repository.git" "refs/tags/$Tag^{}"
    if ($LASTEXITCODE -ne 0) { throw "git ls-remote failed with exit code $LASTEXITCODE." }
    if (($remoteTag -split '\s+')[0] -ne $target) { throw 'The remote annotated tag does not match HEAD.' }
    $assets = @($names + 'SHA256SUMS.txt' | ForEach-Object { Join-Path $OutputDirectory $_ })
    $savedErrorAction = $ErrorActionPreference
    try {
        $ErrorActionPreference = 'Continue'
        $release = @(& gh release view $Tag --repo $Repository --json isDraft 2>&1)
        $viewExit = $LASTEXITCODE
    } finally {
        $ErrorActionPreference = $savedErrorAction
    }
    if ($viewExit -ne 0) {
        if (($release -join [Environment]::NewLine) -notmatch '\brelease not found\b') {
            throw 'GitHub could not confirm whether the release exists.'
        }
        Invoke-ReleaseCommand gh release create $Tag --repo $Repository --verify-tag --draft --title "AuDesk $Tag" --notes-file $NotesFile
    } elseif (!(($release | ConvertFrom-Json).isDraft)) {
        throw 'This tag already has a published release.'
    } else {
        Invoke-ReleaseCommand gh release edit $Tag --repo $Repository --notes-file $NotesFile
    }
    Invoke-ReleaseCommand gh release upload $Tag --repo $Repository --clobber @assets
    Invoke-ReleaseCommand gh release edit $Tag --repo $Repository --draft=false
} finally { Pop-Location }
