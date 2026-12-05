[CmdletBinding()]
param(
    [string]$ApolloDir = '',
    [string]$DownloadUrl = '',
    [string]$DownloadUrlFile = '',
    [string]$FallbackDownloadUrl = '',
    [string]$ExpectedSha256 = '',
    [string]$LocalInstallerPath = '',
    [string]$SearchDir = '',
    [string]$TempDir = '',
    [switch]$PreferCnbMirror,
    [switch]$DownloadOnly,
    [switch]$AllowLoopbackHttpForTest
)

$ErrorActionPreference = 'Stop'

# Pinned official ClassicOldSong/Apollo Windows installer release.
$OfficialApolloVersion  = 'v0.4.6'
$OfficialApolloFileName = 'Apollo-0.4.6.exe'
$OfficialApolloUrl      = 'https://github.com/ClassicOldSong/Apollo/releases/download/v0.4.6/Apollo-0.4.6.exe'
$OfficialApolloCnbUrl   = 'https://cnb.cool/doubleauu/AuDesk/-/releases/download/deps-v1/Apollo-0.4.6.exe'
$OfficialApolloSha256   = '42b2aefaacb3474511517a56b96ee9f0517f30ac38b5dd2fda9fd5b478f5021a'

function Get-DefaultApolloDir {
    if ($env:APOLLO_INSTALL_DIR -and $env:APOLLO_INSTALL_DIR.Trim()) {
        return $env:APOLLO_INSTALL_DIR.Trim()
    }
    return 'C:\Program Files\Apollo'
}

function Test-ApolloInstalled {
    [CmdletBinding()]
    param(
        [string]$ApolloDir = '',
        [scriptblock]$ServiceProbe,
        [scriptblock]$UninstallKeyProbe
    )

    if (-not $ApolloDir) { $ApolloDir = Get-DefaultApolloDir }
    $sunshineExe = Join-Path $ApolloDir 'sunshine.exe'
    if (Test-Path -LiteralPath $sunshineExe -PathType Leaf) {
        return $true
    }

    if ($ServiceProbe) {
        if (& $ServiceProbe 'ApolloService') { return $true }
    } else {
        $svc = Get-Service -Name 'ApolloService' -ErrorAction SilentlyContinue
        if ($svc) {
            $svc.Dispose()
            return $true
        }
    }

    if ($UninstallKeyProbe) {
        if (& $UninstallKeyProbe) { return $true }
    } else {
        $regPaths = @(
            'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\*',
            'HKLM:\SOFTWARE\WOW6432Node\Microsoft\Windows\CurrentVersion\Uninstall\*'
        )
        foreach ($regPath in $regPaths) {
            $entries = @(Get-ItemProperty -Path $regPath -ErrorAction SilentlyContinue |
                Where-Object { $_.DisplayName -eq 'Apollo' -and $_.UninstallString })
            foreach ($entry in $entries) {
                $raw = ([string]$entry.UninstallString).Trim()
                $exePath = ''
                if ($raw -match '^"([^"]+)"') {
                    $exePath = $Matches[1]
                } elseif ($raw -match '^([^\s]+)') {
                    $exePath = $Matches[1]
                }
                if ($exePath -and (Test-Path -LiteralPath $exePath -PathType Leaf)) {
                    return $true
                }
            }
        }
    }

    return $false
}

function Test-SafeApolloDownloadUrl {
    [CmdletBinding()]
    param(
        [Parameter(Mandatory = $true)][AllowEmptyString()][string]$Url,
        [switch]$AllowLoopbackHttpForTest
    )

    $trimmed = $Url.Trim()
    if (-not $trimmed -or $trimmed -match '[\s\r\n]') {
        return $false
    }
    $uri = $null
    if (-not [System.Uri]::TryCreate($trimmed, [System.UriKind]::Absolute, [ref]$uri)) {
        return $false
    }
    if (-not [string]::IsNullOrEmpty($uri.UserInfo) -or [string]::IsNullOrEmpty($uri.Host)) {
        return $false
    }
    if ($uri.Scheme -eq 'https') {
        return $true
    }
    if ($AllowLoopbackHttpForTest -and $uri.Scheme -eq 'http' -and $uri.IsLoopback) {
        return $true
    }
    return $false
}

function Assert-ApolloFileSha256 {
    [CmdletBinding()]
    param(
        [Parameter(Mandatory = $true)][string]$Path,
        [string]$ExpectedSha256 = $OfficialApolloSha256
    )

    $expected = $ExpectedSha256.Trim().ToLowerInvariant()
    if ($expected -notmatch '^[0-9a-f]{64}$') {
        throw "Invalid expected SHA-256 format for Apollo installer: '$ExpectedSha256'."
    }
    if (-not (Test-Path -LiteralPath $Path -PathType Leaf)) {
        throw "Apollo installer file not found: $Path"
    }
    $item = Get-Item -LiteralPath $Path -ErrorAction Stop
    if ($item.Length -le 0) {
        throw "Apollo installer file is empty: $Path"
    }
    $actual = (Get-FileHash -LiteralPath $Path -Algorithm SHA256).Hash.ToLowerInvariant()
    if ($actual -ne $expected) {
        throw "Apollo installer SHA-256 mismatch (expected $expected, got $actual)."
    }
    return $actual
}

function Resolve-ApolloInstallerFile {
    [CmdletBinding()]
    param(
        [string]$DownloadUrl = '',
        [string]$FallbackDownloadUrl = '',
        [string]$ExpectedSha256 = '',
        [string]$LocalInstallerPath = '',
        [string]$SearchDir = '',
        [string]$TempDir = '',
        [int]$TimeoutSec = 180,
        [switch]$PreferCnbMirror,
        [switch]$AllowLoopbackHttpForTest
    )

    if (-not $ExpectedSha256) { $ExpectedSha256 = $OfficialApolloSha256 }

    if ($LocalInstallerPath -and $LocalInstallerPath.Trim()) {
        $resolvedLocal = [System.IO.Path]::GetFullPath($LocalInstallerPath.Trim())
        $sha = Assert-ApolloFileSha256 -Path $resolvedLocal -ExpectedSha256 $ExpectedSha256
        return [pscustomobject]@{
            Path       = $resolvedLocal
            Sha256     = $sha
            Source     = 'local'
            Downloaded = $false
        }
    }

    if ($SearchDir -and $SearchDir.Trim()) {
        $adjacent = Join-Path $SearchDir.Trim() $OfficialApolloFileName
        if (Test-Path -LiteralPath $adjacent -PathType Leaf) {
            $sha = Assert-ApolloFileSha256 -Path $adjacent -ExpectedSha256 $ExpectedSha256
            return [pscustomobject]@{
                Path       = [System.IO.Path]::GetFullPath($adjacent)
                Sha256     = $sha
                Source     = 'adjacent'
                Downloaded = $false
            }
        }
    }

    $candidates = New-Object System.Collections.Generic.List[string]
    if ($DownloadUrl -and $DownloadUrl.Trim()) {
        $candidates.Add($DownloadUrl.Trim())
        if ($FallbackDownloadUrl -and $FallbackDownloadUrl.Trim()) {
            $candidates.Add($FallbackDownloadUrl.Trim())
        }
    } else {
        if ($PreferCnbMirror) {
            $candidates.Add($OfficialApolloCnbUrl)
            $candidates.Add($OfficialApolloUrl)
        } else {
            $candidates.Add($OfficialApolloUrl)
            $candidates.Add($OfficialApolloCnbUrl)
        }
    }

    foreach ($candUrl in $candidates) {
        if (-not (Test-SafeApolloDownloadUrl -Url $candUrl -AllowLoopbackHttpForTest:$AllowLoopbackHttpForTest)) {
            throw 'Refusing unsafe Apollo download URL (HTTPS is required).'
        }
    }

    if (-not $TempDir) {
        $TempDir = Join-Path ([System.IO.Path]::GetTempPath()) ('audesk-apollo-' + [Guid]::NewGuid().ToString('N'))
    }
    New-Item -ItemType Directory -Force -Path $TempDir | Out-Null

    $partPath = Join-Path $TempDir ($OfficialApolloFileName + '.part')
    $finalPath = Join-Path $TempDir $OfficialApolloFileName
    $errors = New-Object System.Collections.Generic.List[string]

    $savedProgress = $ProgressPreference
    try {
        $ProgressPreference = 'SilentlyContinue'
        try {
            [System.Net.ServicePointManager]::SecurityProtocol = `
                [System.Net.ServicePointManager]::SecurityProtocol -bor `
                [System.Net.SecurityProtocolType]::Tls12
        } catch {
            # Newer .NET runtimes manage TLS negotiation automatically.
        }
        $iwrHasBasic = (Get-Command Invoke-WebRequest).Parameters.ContainsKey('UseBasicParsing')

        foreach ($candUrl in $candidates) {
            Remove-Item -Force -LiteralPath $partPath, $finalPath -ErrorAction SilentlyContinue
            try {
                $iwrParams = @{
                    Uri                = $candUrl
                    OutFile            = $partPath
                    TimeoutSec         = $TimeoutSec
                    MaximumRedirection = 5
                    ErrorAction        = 'Stop'
                }
                if ($iwrHasBasic) { $iwrParams['UseBasicParsing'] = $true }
                Invoke-WebRequest @iwrParams
                $sha = Assert-ApolloFileSha256 -Path $partPath -ExpectedSha256 $ExpectedSha256
                Move-Item -Force -LiteralPath $partPath -Destination $finalPath
                $srcKind = if ($candUrl -eq $OfficialApolloCnbUrl) { 'download-cnb' } else { 'download' }
                return [pscustomobject]@{
                    Path       = $finalPath
                    Sha256     = $sha
                    Source     = $srcKind
                    Downloaded = $true
                }
            } catch {
                Remove-Item -Force -LiteralPath $partPath, $finalPath -ErrorAction SilentlyContinue
                if ($_.Exception.Message -match 'SHA-256 mismatch') {
                    $errors.Add('SHA-256 mismatch')
                } else {
                    # Network exceptions may include the full signed URL or redirect.
                    $errors.Add('download failed')
                }
            }
        }
    } finally {
        $ProgressPreference = $savedProgress
    }

    throw ("Failed to download and verify official Apollo installer from all sources ({0})." -f ($errors -join '; '))
}

function Get-ApolloVirtualDisplayState {
    try {
        $devices = @(Get-CimInstance -ClassName Win32_PnPEntity -Filter "PNPClass = 'Display' AND Present = TRUE" -ErrorAction Stop |
            Where-Object { $_.HardwareID -contains 'root\sudomaker\sudovda' -or $_.HardwareID -contains 'sudomaker\sudovda' })
        if ($devices.Count -eq 0) { return 'missing' }
        if (@($devices | Where-Object { $_.ConfigManagerErrorCode -ne 0 }).Count -gt 0) { return 'not_ready' }
        return 'ready'
    } catch {
        return 'unknown'
    }
}

function Invoke-ApolloInstallation {
    [CmdletBinding()]
    param(
        [string]$ApolloDir = '',
        [string]$DownloadUrl = '',
        [string]$FallbackDownloadUrl = '',
        [string]$ExpectedSha256 = '',
        [string]$LocalInstallerPath = '',
        [string]$SearchDir = '',
        [string]$TempDir = '',
        [switch]$PreferCnbMirror,
        [switch]$DownloadOnly,
        [switch]$AllowLoopbackHttpForTest,
        [int]$TimeoutSec = 180,
        [int]$ServiceWaitSeconds = 20,
        [scriptblock]$ServiceProbe,
        [scriptblock]$UninstallKeyProbe,
        [scriptblock]$InstallerRunner,
        [scriptblock]$DriverProbe
    )

    if (-not $ApolloDir) { $ApolloDir = Get-DefaultApolloDir }
    if (-not $DownloadOnly) {
        $alreadyInstalled = Test-ApolloInstalled -ApolloDir $ApolloDir `
            -ServiceProbe $ServiceProbe -UninstallKeyProbe $UninstallKeyProbe
        if ($alreadyInstalled) {
            return [pscustomobject]@{
                Status    = 'SkippedAlreadyInstalled'
                Installed = $false
                Source    = 'existing'
                Path      = $ApolloDir
                Sha256    = ''
                Message   = "Apollo is already installed at $ApolloDir; skipping installation."
            }
        }
    }

    $resolved = Resolve-ApolloInstallerFile -DownloadUrl $DownloadUrl -FallbackDownloadUrl $FallbackDownloadUrl `
        -ExpectedSha256 $ExpectedSha256 -LocalInstallerPath $LocalInstallerPath -SearchDir $SearchDir `
        -TempDir $TempDir -TimeoutSec $TimeoutSec -PreferCnbMirror:$PreferCnbMirror `
        -AllowLoopbackHttpForTest:$AllowLoopbackHttpForTest

    if ($DownloadOnly) {
        return [pscustomobject]@{
            Status    = 'Downloaded'
            Installed = $false
            Source    = $resolved.Source
            Path      = $resolved.Path
            Sha256    = $resolved.Sha256
            Message   = "Verified official Apollo $($OfficialApolloVersion) installer ($($resolved.Source))."
        }
    }

    try {
        $exitCode = 0
        if ($InstallerRunner) {
            $exitCode = [int](& $InstallerRunner $resolved.Path '/S')
        } else {
            $proc = Start-Process -FilePath $resolved.Path -ArgumentList '/S' -Wait -PassThru
            $exitCode = $proc.ExitCode
        }
        if ($exitCode -ne 0) {
            throw "Official Apollo installer exited with code $exitCode."
        }

        $deadline = [Diagnostics.Stopwatch]::StartNew()
        $detected = $false
        do {
            $detected = Test-ApolloInstalled -ApolloDir $ApolloDir `
                -ServiceProbe $ServiceProbe -UninstallKeyProbe $UninstallKeyProbe
            if ($detected) { break }
            Start-Sleep -Milliseconds 500
        } while ($deadline.Elapsed.TotalSeconds -lt $ServiceWaitSeconds)

        if (-not $detected) {
            throw "Apollo installer finished, but neither ApolloService nor $ApolloDir\sunshine.exe was detected."
        }

        $driverState = if ($DriverProbe) { & $DriverProbe } else { Get-ApolloVirtualDisplayState }
        return [pscustomobject]@{
            Status    = 'Installed'
            Installed = $true
            DriverState = $driverState
            Source    = $resolved.Source
            Path      = $ApolloDir
            Sha256    = $resolved.Sha256
            Message   = "Installed official Apollo $($OfficialApolloVersion) ($($resolved.Source))."
        }
    } finally {
        if ($resolved.Downloaded -and (Test-Path -LiteralPath $resolved.Path -PathType Leaf)) {
            Remove-Item -Force -LiteralPath $resolved.Path -ErrorAction SilentlyContinue
        }
    }
}

if ($MyInvocation.InvocationName -ne '.') {
    if ($DownloadUrlFile) {
        $DownloadUrl = [IO.File]::ReadAllText($DownloadUrlFile).Trim()
        if (-not $DownloadUrl) { throw 'The custom Apollo mirror URL is empty.' }
    }
    $result = Invoke-ApolloInstallation -ApolloDir $ApolloDir -DownloadUrl $DownloadUrl `
        -FallbackDownloadUrl $FallbackDownloadUrl -ExpectedSha256 $ExpectedSha256 `
        -LocalInstallerPath $LocalInstallerPath -SearchDir $SearchDir -TempDir $TempDir `
        -PreferCnbMirror:$PreferCnbMirror -DownloadOnly:$DownloadOnly `
        -AllowLoopbackHttpForTest:$AllowLoopbackHttpForTest
    Write-Host $result.Message
    if ($result.Installed -and $result.DriverState -ne 'ready') {
        Write-Warning "Apollo virtual display driver was not confirmed ready ($($result.DriverState))."
    }
}
