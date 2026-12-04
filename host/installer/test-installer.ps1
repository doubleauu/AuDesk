[CmdletBinding()]
param([string]$IsccPath)

$ErrorActionPreference = 'Stop'
$installerDir = $PSScriptRoot

function Assert-True {
    param([bool]$Condition, [string]$Message)
    if (-not $Condition) { throw "ASSERTION FAILED: $Message" }
}

function Assert-Throws {
    param([scriptblock]$Action, [string]$Pattern, [string]$Message)
    $threw = $false
    try {
        & $Action | Out-Null
    } catch {
        $threw = $true
        if ($Pattern -and ($_.Exception.Message -notmatch $Pattern)) {
            throw "ASSERTION FAILED ($Message): expected error matching '$Pattern', got '$($_.Exception.Message)'"
        }
    }
    if (-not $threw) { throw "ASSERTION FAILED ($Message): expected exception was not thrown." }
}

function Get-FreeTcpPort {
    $listener = [System.Net.Sockets.TcpListener]::new([System.Net.IPAddress]::Loopback, 0)
    $listener.Start()
    $port = ([System.Net.IPEndPoint]$listener.LocalEndpoint).Port
    $listener.Stop()
    return $port
}

function Replace-FixtureFunction {
    param([string]$Source, [string]$Name, [string]$Body)
    $tree = [Management.Automation.Language.Parser]::ParseInput($Source, [ref]$null, [ref]$null)
    $fn = $tree.Find({ param($n) $n -is [Management.Automation.Language.FunctionDefinitionAst] -and $n.Name -eq $Name }, $true)
    Assert-True ($null -ne $fn) "Missing fixture interception point $Name."
    return $Source.Replace($fn.Extent.Text, "function $Name { $Body }")
}

function New-FixtureUninstaller {
    param([string]$Destination)
    $text = Get-Content -LiteralPath (Join-Path $installerDir 'Uninstall-AuDeskHost.ps1') -Raw -Encoding UTF8
    $text = Replace-FixtureFunction $text 'Remove-AuDeskApolloHooks' 'param($Manifest)'
    $admin = $text.IndexOf('$identity = [Security.Principal.WindowsIdentity]::GetCurrent()')
    $service = $text.IndexOf('$svcName = ', $admin)
    Assert-True ($admin -ge 0 -and $service -gt $admin) 'Missing uninstall fixture boundary.'
    $stubs = @'
function Get-Service { [CmdletBinding()] param([string]$Name) }
function Get-Process { [CmdletBinding()] param([string]$Name) }
function Remove-ItemProperty { [CmdletBinding()] param([string]$Path, [string]$Name) }
$fixtureRoot = [IO.Path]::GetFullPath($env:AUDESK_INSTALLER_FIXTURE_ROOT).TrimEnd('\') + '\'
if (-not $InstallDir.StartsWith($fixtureRoot, [StringComparison]::OrdinalIgnoreCase) -or
    ($PurgeConfig -and -not [IO.Path]::GetFullPath($DataDir).StartsWith($fixtureRoot, [StringComparison]::OrdinalIgnoreCase))) {
    throw 'Fixture path escaped the test directory.'
}

'@
    [IO.File]::WriteAllText($Destination, $text.Substring(0, $admin) + $stubs + $text.Substring($service))
}

function Invoke-InstallerFixtureProcess {
    param([string]$Executable, [string]$Arguments)
    $process = Start-Process -FilePath $Executable -ArgumentList $Arguments -WindowStyle Hidden -PassThru
    try {
        if (-not $process.WaitForExit(30000)) {
            $process.Kill()
            $process.WaitForExit()
            throw "Fixture process timed out: $([IO.Path]::GetFileName($Executable))"
        }
        return $process.ExitCode
    } finally { $process.Dispose() }
}

function Test-InnoCleanup {
    param([string]$Compiler, [string]$Root)
    Write-Host '=== Isolated Inno install rollback and silent uninstall ==='
    $fixture = Join-Path $Root 'inno'
    $scripts = Join-Path $fixture 'installer'
    $wg = Join-Path $fixture 'wg'
    $payload = Join-Path $fixture 'payload'
    New-Item -ItemType Directory -Path $scripts, $wg, $payload -Force | Out-Null
    $source = $issText -replace '(?m)^AppId=.*$', ('AppId={{' + [guid]::NewGuid().ToString() + '}')
    $source = $source -replace '(?m)^PrivilegesRequired=admin\r?$', "PrivilegesRequired=lowest`r`nCreateUninstallRegKey=no`r`nUsePreviousAppDir=no"
    $source = $source -replace '(?m)^DefaultDirName=.*$', ('DefaultDirName=' + (Join-Path $fixture 'unused'))
    $source = $source -replace '(?m)^SetupIconFile=.*$', ('SetupIconFile=' + (Resolve-Path (Join-Path $installerDir '..\ui\build\windows\icon.ico')).Path)
    $source = $source -replace '(?ms)^\[Icons\].*?(?=^\[UninstallRun\])', ''
    $source = $source -replace '(?m)^  IsUpgrade := RegKeyExists.*$', '  IsUpgrade := False;'
    $dataExpression = "Result := ExpandConstant('{commonappdata}\AuDeskHost');"
    Assert-True ($source.Contains($dataExpression)) 'Missing isolated Inno data directory interception point.'
    $source = $source.Replace($dataExpression, "Result := AddBackslash(ExtractFileDir(ExpandConstant('{app}'))) + 'data';")
    $fixtureIss = Join-Path $scripts 'Fixture.iss'
    [IO.File]::WriteAllText($fixtureIss, $source, [Text.UTF8Encoding]::new($true))

    foreach ($exe in @('audesk-host-service.exe', 'audesk-hook.exe', 'audesk-host-ui.exe')) {
        [IO.File]::WriteAllText((Join-Path $payload $exe), 'fixture binary')
    }
    [IO.File]::WriteAllText((Join-Path $wg 'Firewall-AuDesk.ps1'), 'function Set-AuDeskFirewallRules { param($Remove) }')
    [IO.File]::WriteAllText((Join-Path $scripts 'Stop-AuDeskExecutables.ps1'), 'function Stop-AuDeskExecutables { param($InstallDir) }')
    [IO.File]::WriteAllText((Join-Path $scripts 'Install-Apollo.ps1'), 'throw "Apollo must not run in the cleanup fixture."')
    New-FixtureUninstaller (Join-Path $scripts 'Uninstall-AuDeskHost.ps1')
    $fixtureInstall = @'
param([switch]$PreflightOnly, [switch]$PackagedInstall, [string]$InstallDir, [string]$DataDir, [string]$BinariesDir)
$ErrorActionPreference = 'Stop'
$fixtureRoot = [IO.Path]::GetFullPath($env:AUDESK_INSTALLER_FIXTURE_ROOT).TrimEnd('\') + '\'
foreach ($path in @($InstallDir, $DataDir)) {
    if (-not $path -or -not [IO.Path]::GetFullPath($path).StartsWith($fixtureRoot, [StringComparison]::OrdinalIgnoreCase)) {
        throw 'Fixture path escaped the test directory.'
    }
}
if ($PreflightOnly) { exit 0 }
if (-not $PackagedInstall) { throw 'Fixture did not reach the installation phase.' }
New-Item -ItemType Directory -Path $InstallDir,(Join-Path $DataDir 'secrets') -Force | Out-Null
[IO.File]::WriteAllText((Join-Path $InstallDir 'audesk-host-service.exe'), 'fixture binary')
[IO.File]::WriteAllText((Join-Path $DataDir 'secrets\credentials.json'), 'fixture credentials')
if ($env:AUDESK_INSTALLER_FIXTURE_FAIL -eq 'yes') { exit 1 }
exit 0
'@
    [IO.File]::WriteAllText((Join-Path $scripts 'Install-AuDeskHost.ps1'), $fixtureInstall)
    & $Compiler /Q '/DAllowUnbundledWireGuard' "/DStageDir=$payload" "/O$fixture" $fixtureIss
    Assert-True ($LASTEXITCODE -eq 0) 'Inno fixture compilation must succeed.'
    $fixtureSetup = Join-Path $fixture 'AuDesk-Host-Setup.exe'

    foreach ($scenario in 'failed-new-data', 'failed-existing-data', 'uninstall-empty', 'uninstall-user-file') {
        $caseDir = Join-Path $fixture $scenario
        $app = Join-Path $caseDir 'app'
        $data = Join-Path $caseDir 'data'
        New-Item -ItemType Directory -Path $caseDir | Out-Null
        $log = Join-Path $caseDir 'setup.log'
        $preexisting = Join-Path $data 'settings.json'
        if ($scenario -eq 'failed-existing-data') {
            New-Item -ItemType Directory -Path $data | Out-Null
            [IO.File]::WriteAllText($preexisting, 'preexisting user settings')
        }
        $env:AUDESK_INSTALLER_FIXTURE_FAIL = if ($scenario -like 'failed-*') { 'yes' } else { '' }
        $arguments = '/VERYSILENT /SUPPRESSMSGBOXES /NORESTART /TASKS="" /DIR="' + $app + '" /LOG="' + $log + '"'
        $code = Invoke-InstallerFixtureProcess $fixtureSetup $arguments
        if ($scenario -like 'failed-*') {
            Assert-True ($code -eq 7 -and -not (Test-Path -LiteralPath $app)) "Inno must clean the application directory after $scenario."
            if ($scenario -eq 'failed-new-data') {
                Assert-True (-not (Test-Path -LiteralPath $data)) 'Fresh rollback must remove the data directory and its secrets.'
            } else {
                Assert-True ([IO.File]::ReadAllText($preexisting) -ceq 'preexisting user settings') 'Rollback must preserve preexisting user data.'
            }
        } else {
            $uninstaller = Join-Path $app 'unins000.exe'
            Assert-True ($code -eq 0 -and (Test-Path -LiteralPath $uninstaller -PathType Leaf)) "Fixture setup must succeed for $scenario."
            $userFile = Join-Path $app 'user.txt'
            if ($scenario -eq 'uninstall-user-file') { [IO.File]::WriteAllText($userFile, 'user-owned bytes') }
            $code = Invoke-InstallerFixtureProcess $uninstaller '/VERYSILENT /SUPPRESSMSGBOXES /NORESTART'
            Assert-True ($code -eq 0) "Silent uninstall must succeed for $scenario."
            # Inno runs its final self-deletion after the uninstaller exits.
            $deadline = [Diagnostics.Stopwatch]::StartNew()
            do {
                $entries = @(Get-ChildItem -LiteralPath $app -Force -ErrorAction SilentlyContinue)
                $done = if ($scenario -eq 'uninstall-empty') { -not (Test-Path -LiteralPath $app) } else {
                    $entries.Count -eq 1 -and $entries[0].Name -eq 'user.txt'
                }
                if ($done) { break }
                Start-Sleep -Milliseconds 100
            } while ($deadline.Elapsed.TotalSeconds -lt 6)
            Assert-True $done "Silent uninstall left the wrong files for $scenario."
            if ($scenario -eq 'uninstall-user-file') {
                Assert-True ([IO.File]::ReadAllText($userFile) -ceq 'user-owned bytes') 'A nonempty app directory and its user file must be preserved.'
            }
        }
        Write-Host "Inno fixture passed: $scenario"
    }
}

class TestFirewallRules : System.Collections.IEnumerable {
    [Collections.Generic.List[object]] $Entries = [Collections.Generic.List[object]]::new()
    [bool] $RejectBlock
    [bool] $HideBlock

    [Collections.IEnumerator] GetEnumerator() { return $this.Entries.GetEnumerator() }

    [void] Add([object]$Rule) {
        if ($Rule.Action -eq 0 -and $this.RejectBlock) { throw 'Injected failure creating block' }
        $this.Entries.Add($Rule)
    }

    [void] Remove([string]$Name) {
        foreach ($item in @($this.Entries.ToArray())) {
            if ($item.Name -eq $Name) { [void]$this.Entries.Remove($item) }
        }
    }

    [object] Item([string]$Name) {
        foreach ($item in $this.Entries) {
            if ($item.Name -eq $Name -and -not $this.HideBlock) { return $item }
        }
        throw 'Rule not visible in policy'
    }
}

Write-Host '=== 1. PowerShell AST syntax checks ==='
foreach ($scriptName in @('Install-Apollo.ps1', 'Install-AuDeskHost.ps1', 'Uninstall-AuDeskHost.ps1', 'Stop-AuDeskExecutables.ps1', 'Stage-WireGuard.ps1', 'test-installer.ps1')) {
    $full = Join-Path $installerDir $scriptName
    $errors = $null
    [void][System.Management.Automation.Language.Parser]::ParseFile($full, [ref]$null, [ref]$errors)
    Assert-True ($errors.Count -eq 0) "Syntax errors in ${scriptName}: $($errors | Out-String)"
}

Write-Host '=== 2. Pinned Apollo metadata parity (Install-Apollo.ps1 <-> AudeskHost.iss) ==='
. (Join-Path $installerDir 'Install-Apollo.ps1')
$issText = Get-Content -LiteralPath (Join-Path $installerDir 'AudeskHost.iss') -Raw -Encoding UTF8
Assert-True ($issText -notmatch '\?{3,}' -and $issText -match '\u4e32\u6d41\u72b6\u6001\u672a\u77e5' -and $issText -match '\u4e3b\u673a\u9884\u68c0\u5931\u8d25') 'Inno preflight messages must contain valid UTF-8 Chinese.'
foreach ($pair in @(
    @{ Define = 'OfficialApolloVersion';  Value = $Script:OfficialApolloVersion },
    @{ Define = 'OfficialApolloFileName'; Value = $Script:OfficialApolloFileName },
    @{ Define = 'OfficialApolloUrl';      Value = $Script:OfficialApolloUrl },
    @{ Define = 'OfficialApolloCnbUrl';   Value = $Script:OfficialApolloCnbUrl },
    @{ Define = 'OfficialApolloSha256';   Value = $Script:OfficialApolloSha256 }
)) {
    $escaped = [regex]::Escape($pair.Value)
    Assert-True ($issText -match "(?m)^#define\s+$($pair.Define)\s+`"$escaped`"") "AudeskHost.iss mismatch for $($pair.Define)"
}
Assert-True ($issText -notmatch '(?m)^Source:\s*".*Apollo-0\.4\.6\.exe"') 'Apollo installer must NOT be bundled inside AuDesk-Host-Setup.exe [Files].'
Assert-True ($issText -match '(?m)^Name:\s*"installapollo";.*Check:\s*ShouldOfferApolloInstall') 'AudeskHost.iss must offer default-checked installapollo task guarded by ShouldOfferApolloInstall.'
Assert-True ($issText -notmatch '(?m)^Name:\s*"installapollo";.*\bunchecked\b') 'installapollo task must be checked by default when Apollo is absent.'
Assert-True ($issText -match '(?m)^Name: "\{app\}"; Flags: uninsalwaysuninstall') 'Inno must remove its app directory once empty.'
Assert-True ($issText -match "(?s)HadDataDir := DirExists\(HostDataDir\).*?if not HadDataDir then\s+CleanupParams := CleanupParams \+ ' -PurgeConfig'") 'Automatic cleanup must purge only a newly created data directory.'

Write-Host '=== 3. Download URL validation ==='
Assert-True (Test-SafeApolloDownloadUrl -Url $Script:OfficialApolloUrl) 'Official GitHub HTTPS URL should be accepted.'
Assert-True (Test-SafeApolloDownloadUrl -Url 'https://mirror.example.org/apollo/Apollo-0.4.6.exe') 'Custom HTTPS mirror URL should be accepted.'
foreach ($badUrl in @(
    'http://mirror.example.org/Apollo-0.4.6.exe',
    'file:///C:/Apollo-0.4.6.exe',
    'ftp://mirror.example.org/Apollo-0.4.6.exe',
    'https://user:pass@mirror.example.org/Apollo-0.4.6.exe',
    'https://mirror.example.org/Apollo 0.4.6.exe',
    ''
)) {
    Assert-True (-not (Test-SafeApolloDownloadUrl -Url $badUrl)) "Unsafe URL must be rejected: '$badUrl'"
}

$tempRoot = Join-Path ([System.IO.Path]::GetTempPath()) ('audesk-installer-tests-' + [Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Force -Path $tempRoot | Out-Null

$httpServer = $null
$serverRunspace = $null
$serverPowerShell = $null
try {
    $payloadBytes = [System.Text.Encoding]::UTF8.GetBytes('synthetic-official-apollo-v0.4.6-payload-for-isolated-tests')
    $goodFile = Join-Path $tempRoot 'good-apollo.exe'
    [System.IO.File]::WriteAllBytes($goodFile, $payloadBytes)
    $goodSha = (Get-FileHash -LiteralPath $goodFile -Algorithm SHA256).Hash.ToLowerInvariant()

    $badBytes = [System.Text.Encoding]::UTF8.GetBytes('tampered-apollo-payload')
    $badFile = Join-Path $tempRoot 'bad-apollo.exe'
    [System.IO.File]::WriteAllBytes($badFile, $badBytes)

    # Local HTTP test server in a background runspace serving /good and /bad endpoints.
    $port = Get-FreeTcpPort
    $prefix = "http://127.0.0.1:$port/"
    $httpServer = [System.Net.HttpListener]::new()
    $httpServer.Prefixes.Add($prefix)
    $httpServer.Start()

    $serverRunspace = [runspacefactory]::CreateRunspace()
    $serverRunspace.Open()
    $serverPowerShell = [powershell]::Create()
    $serverPowerShell.Runspace = $serverRunspace
    [void]$serverPowerShell.AddScript({
        param($Listener, $Good, $Bad)
        while ($Listener.IsListening) {
            try {
                $ctx = $Listener.GetContext()
            } catch {
                break
            }
            $resp = $ctx.Response
            try {
                if ($ctx.Request.Url.AbsolutePath -eq '/good/Apollo-0.4.6.exe') {
                    $resp.StatusCode = 200
                    $resp.ContentLength64 = $Good.Length
                    $resp.OutputStream.Write($Good, 0, $Good.Length)
                } elseif ($ctx.Request.Url.AbsolutePath -eq '/bad/Apollo-0.4.6.exe') {
                    $resp.StatusCode = 200
                    $resp.ContentLength64 = $Bad.Length
                    $resp.OutputStream.Write($Bad, 0, $Bad.Length)
                } else {
                    $resp.StatusCode = 404
                }
            } finally {
                $resp.Close()
            }
        }
    }).AddArgument($httpServer).AddArgument($payloadBytes).AddArgument($badBytes)
    $serverAsync = $serverPowerShell.BeginInvoke()

    Write-Host '=== 4. Scenario 1: Blank PC download, SHA-256 verify, /S silent install & temp cleanup ==='
    $blankApolloDir = Join-Path $tempRoot 'blank-apollo'
    $dlTemp = Join-Path $tempRoot 'dl-temp'
    $capturedArgs = @()
    $res1 = Invoke-ApolloInstallation `
        -ApolloDir $blankApolloDir `
        -DownloadUrl "${prefix}good/Apollo-0.4.6.exe" `
        -ExpectedSha256 $goodSha `
        -TempDir $dlTemp `
        -AllowLoopbackHttpForTest `
        -ServiceProbe { $false } `
        -UninstallKeyProbe { $false } `
        -ServiceWaitSeconds 5 `
        -InstallerRunner {
            param($ExePath, $Flag)
            $script:capturedArgs = @($ExePath, $Flag)
            Assert-True (Test-Path -LiteralPath $ExePath -PathType Leaf) 'Downloaded installer must exist during execution.'
            Assert-True ($Flag -eq '/S') "Expected silent NSIS flag '/S', got '$Flag'."
            New-Item -ItemType Directory -Force -Path (Join-Path $blankApolloDir 'config') | Out-Null
            Set-Content -LiteralPath (Join-Path $blankApolloDir 'sunshine.exe') -Value 'mock' -Encoding Ascii
            return 0
        }
    Assert-True ($res1.Status -eq 'Installed' -and $res1.Installed -and $res1.Source -eq 'download') "Expected Installed via download, got $($res1.Status)"
    Assert-True ($res1.Sha256 -eq $goodSha) 'Returned SHA-256 mismatch.'
    Assert-True (-not (Test-Path -LiteralPath (Join-Path $dlTemp 'Apollo-0.4.6.exe'))) 'Temp downloaded installer must be removed after installation.'
    Assert-True (Test-ApolloInstalled -ApolloDir $blankApolloDir -ServiceProbe { $false } -UninstallKeyProbe { $false }) 'Apollo should be detected after installation.'

    Write-Host '=== 5. Scenario 2: Existing Apollo skipped without download or mutation ==='
    $existingConf = Join-Path $blankApolloDir 'config\sunshine.conf'
    Set-Content -LiteralPath $existingConf -Value 'origin_web_ui_allowed = pc' -Encoding Ascii
    $res2a = Invoke-ApolloInstallation `
        -ApolloDir $blankApolloDir `
        -DownloadUrl 'https://invalid.invalid/should-never-be-called.exe' `
        -ExpectedSha256 $goodSha `
        -ServiceProbe { $false } `
        -UninstallKeyProbe { $false } `
        -InstallerRunner { throw 'Installer must NEVER run when Apollo is already installed.' }
    Assert-True ($res2a.Status -eq 'SkippedAlreadyInstalled' -and -not $res2a.Installed) 'Existing Apollo dir must be skipped.'
    Assert-True ((Get-Content -LiteralPath $existingConf -Raw).Trim() -eq 'origin_web_ui_allowed = pc') 'Existing sunshine.conf must remain untouched.'

    $missingDir = Join-Path $tempRoot 'only-service-exists'
    $res2b = Invoke-ApolloInstallation `
        -ApolloDir $missingDir `
        -DownloadUrl 'https://invalid.invalid/should-never-be-called.exe' `
        -ExpectedSha256 $goodSha `
        -ServiceProbe { param($n) $n -eq 'ApolloService' } `
        -UninstallKeyProbe { $false } `
        -InstallerRunner { throw 'Installer must NEVER run when ApolloService already exists.' }
    Assert-True ($res2b.Status -eq 'SkippedAlreadyInstalled') 'Existing ApolloService must trigger skip.'

    Write-Host '=== 6. Scenario 3: Tampered SHA-256 rejected, network failure clean, local/adjacent offline fallback ==='
    $badTemp = Join-Path $tempRoot 'bad-temp'
    $ranOnBad = $false
    Assert-Throws -Pattern 'SHA-256 mismatch' -Message 'Tampered remote payload must be rejected' -Action {
        Invoke-ApolloInstallation `
            -ApolloDir (Join-Path $tempRoot 'never-created-1') `
            -DownloadUrl "${prefix}bad/Apollo-0.4.6.exe" `
            -ExpectedSha256 $goodSha `
            -TempDir $badTemp `
            -AllowLoopbackHttpForTest `
            -ServiceProbe { $false } `
            -UninstallKeyProbe { $false } `
            -InstallerRunner { $script:ranOnBad = $true; return 0 }
    }
    Assert-True (-not $ranOnBad) 'Tampered remote installer must NEVER execute.'
    Assert-True (@(Get-ChildItem -LiteralPath $badTemp -ErrorAction SilentlyContinue).Count -eq 0) 'Tampered temp download must be cleaned up.'

    $deadPort = Get-FreeTcpPort
    $netTemp = Join-Path $tempRoot 'net-temp'
    Assert-Throws -Pattern '' -Message 'Unreachable download URL must fail cleanly' -Action {
        Invoke-ApolloInstallation `
            -ApolloDir (Join-Path $tempRoot 'never-created-2') `
            -DownloadUrl "http://127.0.0.1:$deadPort/Apollo-0.4.6.exe" `
            -ExpectedSha256 $goodSha `
            -TempDir $netTemp `
            -TimeoutSec 3 `
            -AllowLoopbackHttpForTest `
            -ServiceProbe { $false } `
            -UninstallKeyProbe { $false } `
            -InstallerRunner { throw 'Must never execute on download failure.' }
    }
    Assert-True (@(Get-ChildItem -LiteralPath $netTemp -ErrorAction SilentlyContinue).Count -eq 0) 'Failed network download must not leave partial files.'

    # Primary unreachable -> automatic fallback to verified mirror succeeds
    $fbApolloDir = Join-Path $tempRoot 'fallback-apollo-1'
    $fbTemp = Join-Path $tempRoot 'fb-temp-1'
    $res3f = Invoke-ApolloInstallation `
        -ApolloDir $fbApolloDir `
        -DownloadUrl "http://127.0.0.1:$deadPort/Apollo-0.4.6.exe" `
        -FallbackDownloadUrl "${prefix}good/Apollo-0.4.6.exe" `
        -ExpectedSha256 $goodSha `
        -TempDir $fbTemp `
        -TimeoutSec 3 `
        -AllowLoopbackHttpForTest `
        -ServiceProbe { $false } `
        -UninstallKeyProbe { $false } `
        -InstallerRunner {
            param($ExePath, $Flag)
            New-Item -ItemType Directory -Force -Path $fbApolloDir | Out-Null
            Set-Content -LiteralPath (Join-Path $fbApolloDir 'sunshine.exe') -Value 'mock' -Encoding Ascii
            return 0
        }
    Assert-True ($res3f.Status -eq 'Installed' -and $res3f.Installed) 'Fallback download must succeed when primary is unreachable.'

    # Primary tampered -> rejected & automatic fallback to verified mirror succeeds
    $fbApolloDir2 = Join-Path $tempRoot 'fallback-apollo-2'
    $fbTemp2 = Join-Path $tempRoot 'fb-temp-2'
    $res3g = Invoke-ApolloInstallation `
        -ApolloDir $fbApolloDir2 `
        -DownloadUrl "${prefix}bad/Apollo-0.4.6.exe" `
        -FallbackDownloadUrl "${prefix}good/Apollo-0.4.6.exe" `
        -ExpectedSha256 $goodSha `
        -TempDir $fbTemp2 `
        -AllowLoopbackHttpForTest `
        -ServiceProbe { $false } `
        -UninstallKeyProbe { $false } `
        -InstallerRunner {
            param($ExePath, $Flag)
            New-Item -ItemType Directory -Force -Path $fbApolloDir2 | Out-Null
            Set-Content -LiteralPath (Join-Path $fbApolloDir2 'sunshine.exe') -Value 'mock' -Encoding Ascii
            return 0
        }
    Assert-True ($res3g.Status -eq 'Installed' -and $res3g.Installed) 'Tampered primary must be rejected and fall back to verified mirror.'

    # Local explicit installer fallback (offline)
    $localApolloDir = Join-Path $tempRoot 'local-apollo'
    $res3c = Invoke-ApolloInstallation `
        -ApolloDir $localApolloDir `
        -LocalInstallerPath $goodFile `
        -ExpectedSha256 $goodSha `
        -ServiceProbe { $false } `
        -UninstallKeyProbe { $false } `
        -InstallerRunner {
            param($ExePath, $Flag)
            New-Item -ItemType Directory -Force -Path $localApolloDir | Out-Null
            Set-Content -LiteralPath (Join-Path $localApolloDir 'sunshine.exe') -Value 'mock' -Encoding Ascii
            return 0
        }
    Assert-True ($res3c.Status -eq 'Installed' -and $res3c.Source -eq 'local') 'Local installer fallback must succeed offline.'
    Assert-True (Test-Path -LiteralPath $goodFile -PathType Leaf) 'User-supplied local installer file must NOT be deleted.'

    # Adjacent installer fallback (Apollo-0.4.6.exe sitting beside setup exe)
    $adjSearchDir = Join-Path $tempRoot 'usb-dir'
    New-Item -ItemType Directory -Force -Path $adjSearchDir | Out-Null
    $adjInstaller = Join-Path $adjSearchDir 'Apollo-0.4.6.exe'
    Copy-Item -LiteralPath $goodFile -Destination $adjInstaller
    $adjApolloDir = Join-Path $tempRoot 'adj-apollo'
    $res3d = Invoke-ApolloInstallation `
        -ApolloDir $adjApolloDir `
        -SearchDir $adjSearchDir `
        -ExpectedSha256 $goodSha `
        -ServiceProbe { $false } `
        -UninstallKeyProbe { $false } `
        -InstallerRunner {
            param($ExePath, $Flag)
            New-Item -ItemType Directory -Force -Path $adjApolloDir | Out-Null
            Set-Content -LiteralPath (Join-Path $adjApolloDir 'sunshine.exe') -Value 'mock' -Encoding Ascii
            return 0
        }
    Assert-True ($res3d.Status -eq 'Installed' -and $res3d.Source -eq 'adjacent') 'Adjacent installer fallback must succeed offline.'
    Assert-True (Test-Path -LiteralPath $adjInstaller -PathType Leaf) 'Adjacent installer file must NOT be deleted.'

    # Tampered local installer must be rejected
    Assert-Throws -Pattern 'SHA-256 mismatch' -Message 'Tampered local installer must be rejected' -Action {
        Invoke-ApolloInstallation `
            -ApolloDir (Join-Path $tempRoot 'never-created-3') `
            -LocalInstallerPath $badFile `
            -ExpectedSha256 $goodSha `
            -ServiceProbe { $false } `
            -UninstallKeyProbe { $false } `
            -InstallerRunner { throw 'Tampered local installer must NEVER execute.' }
    }

    Write-Host '=== 7. Scenario 4: Hook merge on fresh Apollo & Uninstall independence ==='
    $uninstallScript = Get-Content -LiteralPath (Join-Path $installerDir 'Uninstall-AuDeskHost.ps1') -Raw
    Assert-True ($uninstallScript -notmatch '\bApolloService\b') 'Uninstall-AuDeskHost.ps1 must NEVER stop or remove ApolloService.'
    Assert-True ($uninstallScript -notmatch 'sudovda|Uninstall\.exe') 'Uninstall-AuDeskHost.ps1 must NEVER uninstall Apollo or SudoVDA.'

    # Extract and test pure hook-merge / hook-strip helpers in isolation.
    $installAst = [System.Management.Automation.Language.Parser]::ParseFile((Join-Path $installerDir 'Install-AuDeskHost.ps1'), [ref]$null, [ref]$null)
    foreach ($fnName in @('ConvertTo-JsonArray', 'Test-IsAuDeskHookEntry', 'Merge-ApolloHookArray')) {
        $fnAst = $installAst.Find({ param($n) $n -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $n.Name -eq $fnName }, $true)
        Assert-True ($null -ne $fnAst) "Missing $fnName in Install-AuDeskHost.ps1"
        Invoke-Expression $fnAst.Extent.Text
    }
    $uninstallAst = [System.Management.Automation.Language.Parser]::ParseFile((Join-Path $installerDir 'Uninstall-AuDeskHost.ps1'), [ref]$null, [ref]$null)
    $rmFnAst = $uninstallAst.Find({ param($n) $n -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $n.Name -eq 'Remove-AuDeskHooksFromJson' }, $true)
    Assert-True ($null -ne $rmFnAst) 'Missing Remove-AuDeskHooksFromJson in Uninstall-AuDeskHost.ps1'
    Invoke-Expression $rmFnAst.Extent.Text

    Write-Host '=== Firewall provider fallback and fail-closed cleanup ==='
    & {
        $firewallFile = Join-Path (Split-Path -Parent $installerDir) 'wg\Firewall-AuDesk.ps1'
        $astErrors = $null
        [void][Management.Automation.Language.Parser]::ParseFile($firewallFile, [ref]$null, [ref]$astErrors)
        Assert-True ($astErrors.Count -eq 0) 'Shared firewall helper must parse.'
        . $firewallFile

        # Run the actual firewall statements extracted from both entry scripts.
        $installFirewall = $installAst.Find({ param($n) $n -is [Management.Automation.Language.CommandAst] -and $n.GetCommandName() -eq 'Set-AuDeskFirewallRules' }, $true)
        $uninstallFirewall = $uninstallAst.Find({ param($n) $n -is [Management.Automation.Language.CommandAst] -and $n.GetCommandName() -eq 'Set-AuDeskFirewallRules' }, $true)
        Assert-True ($null -ne $installFirewall -and $null -ne $uninstallFirewall) 'Both installers must call the shared firewall backend.'
        $installAction = [scriptblock]::Create($installFirewall.Extent.Text)
        $uninstallAction = [scriptblock]::Create($uninstallFirewall.Extent.Text)
        $installedService = Join-Path $tempRoot 'fixture\audesk-host-service.exe'
        $store = [TestFirewallRules]::new()
        $fixture = @{ CimError = 'InvalidClass'; ComError = $false; PolicyState = 0; NetCreates = 0; ComOpens = 0 }
        $netRules = [Collections.Generic.List[object]]::new()

        function Get-NetFirewallRule {
            [CmdletBinding()] param([string]$PolicyStore, [string]$Name)
            switch ($fixture.CimError) {
                'InvalidClass' { throw [Runtime.InteropServices.COMException]::new('Synthetic CIM error', -2147217392) }
                'MetadataError' {
                    $errorRecord = [Management.Automation.ErrorRecord]::new([InvalidOperationException]::new('Synthetic provider load error'),
                        'ProviderLoadFailure', [Management.Automation.ErrorCategory]::MetadataError, $null)
                    $PSCmdlet.ThrowTerminatingError($errorRecord)
                }
                'AccessDenied' { throw [UnauthorizedAccessException]::new('Synthetic access denied') }
            }
            $netRules.ToArray()
        }
        function Remove-NetFirewallRule {
            [CmdletBinding()] param($InputObject)
            [void]$netRules.Remove($InputObject)
        }
        function New-NetFirewallRule {
            [CmdletBinding()] param($Name, $DisplayName, $Direction, $Profile, $Enabled, $Action, $Protocol, $LocalPort, $RemoteAddress, $Program)
            Assert-True ($Direction -eq 'Inbound' -and $Profile -eq 'Any' -and $Enabled -eq 'True' -and
                $LocalPort -eq 49017 -and $RemoteAddress -eq 'LocalSubnet4' -and $Program -eq $installedService) 'NetSecurity LAN rule must retain the original scope.'
            $fixture.NetCreates++
            $netRules.Add([pscustomobject]@{ Name = $Name; DisplayName = $DisplayName })
        }
        function New-AuDeskFirewallPolicy {
            $fixture.ComOpens++
            if ($fixture.ComError) { throw 'Injected COM provider failure' }
            return [pscustomobject]@{ Rules = $store; LocalPolicyModifyState = $fixture.PolicyState }
        }
        function New-AuDeskComFirewallRule {
            return [pscustomobject]@{ Name = ''; Direction = 0; Profiles = 0; Action = 0; Protocol = 0; LocalPorts = '';
                Interfaces = @(); IcmpTypesAndCodes = ''; LocalAddresses = ''; RemoteAddresses = ''; ApplicationName = ''; Enabled = $false }
        }

        $store.Add([pscustomobject]@{ Name = 'AuDesk-Host-ICE-UDP-Wireless'; Action = 1 })
        $store.Add([pscustomobject]@{ Name = 'AuDesk Host LAN Probe'; Action = 1 })
        $store.Add([pscustomobject]@{ Name = 'AuDesk-WG-Legacy'; Action = 1 })
        $store.Add([pscustomobject]@{ Name = 'Unrelated fixture'; Action = 1 })
        & $installAction
        $lan = $store.Item('AuDesk Host LAN Probe')
        Assert-True ($fixture.ComOpens -eq 1 -and $fixture.NetCreates -eq 0 -and $lan.Enabled -and $lan.Direction -eq 1 -and
            $lan.Action -eq 1 -and $lan.Protocol -eq 17 -and $lan.LocalPorts -eq '49017' -and $lan.ApplicationName -eq $installedService -and
            $lan.RemoteAddresses -eq 'LocalSubnet' -and $lan.LocalAddresses -eq '0.0.0.0-255.255.255.255' -and
            $store.Entries.Count -eq 3) 'CIM 0x80041010 must use COM without widening the LAN rule.'
        $fixture.CimError = 'MetadataError'
        & $uninstallAction
        Assert-True ($fixture.ComOpens -eq 2 -and $store.Entries.Count -eq 1 -and $store.Entries[0].Name -eq 'Unrelated fixture') 'COM uninstall must remove historical names, display names and WG rules.'

        $fixture.ComError = $true
        Assert-Throws -Pattern 'NetSecurity is unavailable and Windows Firewall COM failed' -Message 'Install fails closed on two backend failures' -Action $installAction
        $fixture.CimError = 'InvalidClass'
        Assert-Throws -Pattern 'NetSecurity is unavailable and Windows Firewall COM failed' -Message 'Uninstall fails closed on two backend failures' -Action $uninstallAction
        $fixture.CimError = 'AccessDenied'
        Assert-Throws -Pattern 'access denied' -Message 'Access denial must not change firewall backend' -Action $installAction
        Assert-True ($fixture.ComOpens -eq 4) 'Access denial must not use COM.'

        $fixture.CimError = ''
        $netRules.Add([pscustomobject]@{ Name = 'AuDesk-Host-ICE-UDP-Wired'; DisplayName = 'Historical rule' })
        $netRules.Add([pscustomobject]@{ Name = 'Generated rule ID'; DisplayName = 'AuDesk Host LAN Probe' })
        & $installAction
        Assert-True ($fixture.NetCreates -eq 1 -and $netRules.Count -eq 1) 'Working NetSecurity must remove by both names before creating the current rule.'
        $netRules.Add([pscustomobject]@{ Name = 'Generated rule ID'; DisplayName = 'AuDesk-WG-Legacy' })
        & $uninstallAction
        Assert-True ($netRules.Count -eq 0) 'NetSecurity uninstall must remove named and display-named managed rules.'

        $fixture.CimError = 'InvalidClass'
        $fixture.ComError = $false
        $block = @{Name = 'AuDesk-WG-Block-WebUI'; DisplayName = 'AuDesk-WG-Block-WebUI'; Action = 'Block'; Protocol = 'TCP'; InterfaceAlias = 'wg-audesk'; LocalPort = @(5001,47990)}
        $allow = @{Name = 'AuDesk-WG-Ping'; DisplayName = 'AuDesk-WG-Ping'; Action = 'Allow'; Protocol = 'ICMPv4'; InterfaceAlias = 'wg-audesk'; IcmpType = 8; RemoteAddress = '10.78.0.1'}
        foreach ($failure in 'RejectBlock','HideBlock') {
            $store.$failure = $true
            $store.Add([pscustomobject]@{ Name = 'AuDesk-WG-Ping'; Action = 1 })
            Assert-Throws -Pattern 'Windows Firewall COM failed' -Message 'WG provisioning must fail if the management block fails' -Action {
                Set-AuDeskFirewallRules -Remove 'AuDesk-WG-Block-WebUI' -Add @($block,$allow) -WithdrawOnFailure 'AuDesk-WG-Ping'
            }
            Assert-True (-not ($store.Entries.Name -contains 'AuDesk-WG-Ping')) 'WG block failure must withdraw any legacy allow.'
            $store.$failure = $false
        }
        $fixture.PolicyState = 1
        Assert-Throws -Pattern 'does not apply local inbound rules' -Message 'WG provisioning must fail when group policy overrides the block' -Action {
            Set-AuDeskFirewallRules -Remove 'AuDesk-WG-*' -Add @($block,$allow) -WithdrawOnFailure 'AuDesk-WG-Ping'
        }
        Assert-True (-not ($store.Entries.Name -contains 'AuDesk-WG-Ping')) 'WG policy override must prevent the allow.'
        $fixture.PolicyState = 0
        Set-AuDeskFirewallRules -Remove 'AuDesk-WG-*' -Add @($block,$allow) -WithdrawOnFailure 'AuDesk-WG-Ping'
        $actualBlock = $store.Item('AuDesk-WG-Block-WebUI')
        $ping = $store.Item('AuDesk-WG-Ping')
        Assert-True ($actualBlock.LocalPorts -eq '5001,47990' -and $ping.Protocol -eq 1 -and $ping.Interfaces.Count -eq 1 -and
            $ping.Interfaces[0] -eq 'wg-audesk' -and $ping.RemoteAddresses -eq '10.78.0.1' -and $ping.IcmpTypesAndCodes -eq '8:*') 'COM WG rules must retain the blocked ports, interface, peer IP and ICMP echo scope.'
    }

    $auEntries = @(
        [ordered]@{ do = '"C:\Program Files\AuDeskHost\audesk-hook.exe" lock cancel'; undo = '"C:\Program Files\AuDeskHost\audesk-hook.exe" lock end'; elevated = $false }
    )
    $freshJson = Merge-ApolloHookArray -ExistingJson '' -AuDeskEntries $auEntries
    Assert-True ($freshJson -match 'audesk-hook\.exe') 'Fresh Apollo hook JSON should include AuDesk hook.'

    $userExisting = '[{"do":"C:\\Tools\\custom.exe","undo":"","elevated":false}]'
    $mergedJson = Merge-ApolloHookArray -ExistingJson $userExisting -AuDeskEntries $auEntries
    Assert-True ($mergedJson -match 'custom\.exe' -and $mergedJson -match 'audesk-hook\.exe') 'Merged hook JSON must keep user entry and add AuDesk entry.'

    $stripped = Remove-AuDeskHooksFromJson -ExistingJson $mergedJson
    Assert-True ($stripped.Changed -and $stripped.RemainingCount -eq 1 -and ($stripped.Json -match 'custom\.exe') -and ($stripped.Json -notmatch 'audesk-hook\.exe')) `
        'Uninstall hook removal must strip ONLY AuDesk hooks and preserve user hooks.'

    Write-Host '=== Installer preflight, custom Apollo manifest, and signed URL redaction ==='
    $prepare = [regex]::Match($issText, '(?s)function PrepareToInstall\b.*?(?=\r?\nprocedure CurStepChanged)').Value
    Assert-True ($prepare -match "(?s)ExtractTemporaryFile\('Install-AuDeskHost\.ps1'\).*?-PreflightOnly.*?if ResultCode <> 0 then.*?Exit;.*?PrepareApolloBeforeInstall.*?RunAuDeskHostInstaller") 'Setup must stop in PrepareToInstall before any optional Apollo or AuDesk installation.'
    Assert-True ($issText -notmatch 'AfterInstall:\s*RunAuDeskHostInstaller') 'The formal preflight must also run before Inno copies any app files.'
    Assert-True ($issText -match '(?s)if CurPageID = ApolloSourcePage\.ID then\s+begin\s+if WizardSilent then Exit;') 'Silent mode must delegate validation to optional Apollo preparation.'
    Assert-True ($issText -match "(?s)function RedactUrlForLog.*?Pos\(S\[I\], '/\?#'\).*?Result := 'https://' \+ Host;") 'Redaction must stop before path, query and fragment.'
    Assert-True ($issText -notmatch '(?i)(?:\bLog\(|ErrText\s*:=)[^\r\n]*(?:CandidateUrls\[I\]|GetExceptionMessage|MirrorUrl)') 'Signed mirror URLs and raw errors must stay out of logs and dialogs.'
    Assert-True ($issText -match "(?s)if MirrorUrl <> '' then\s+begin\s+//[^\r\n]*\r?\n\s+if not DownloadCustomApollo\(MirrorUrl\) then.*?else\s+begin\s+ApolloDownloadPage\.Clear") 'Custom URLs must bypass native download logging.'

    $savedApolloDir = $env:APOLLO_INSTALL_DIR
    try {
        $env:APOLLO_INSTALL_DIR = Join-Path $tempRoot 'preflight-apollo'
        $app = Join-Path $tempRoot 'preflight-app'
        $data = Join-Path $tempRoot 'preflight-data'
        $mockedInstaller = Join-Path $tempRoot 'preflight.ps1'
        $testPipe = 'audesk-installer-test-' + [Guid]::NewGuid().ToString('N')
        $mockedSource = $installAst.Extent.Text.Replace("'audesk-host-ipc'", "'$testPipe'")
        $stubs = @{
            'Test-AuDeskAdministrator' = 'function Test-AuDeskAdministrator { return $true }'
            'Get-AuDeskHostServiceForPreflight' = @'
function Get-AuDeskHostServiceForPreflight {
    if ($testServiceStatus) {
        $service = [pscustomobject]@{ Status = $testServiceStatus }
        $service | Add-Member -MemberType ScriptMethod -Name Dispose -Value {}
        return $service
    }
}
function Get-NetUDPEndpoint {
    [CmdletBinding()] param()
    if ($testUdpFailure) { throw 'Injected UDP query error' }
    if ($testUdpPort) { [pscustomobject]@{ LocalPort = $testUdpPort } }
}
'@
        }
        foreach ($name in $stubs.Keys) {
            $fn = $installAst.Find({ param($n) $n -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $n.Name -eq $name }, $true)
            $mockedSource = $mockedSource.Replace($fn.Extent.Text, $stubs[$name])
        }
        [IO.File]::WriteAllText($mockedInstaller, $mockedSource)
        function Assert-PreflightExit {
            param([int]$Expected, [string]$TargetApp = $app, [string]$TargetData = $data, [switch]$Force)
            & $mockedInstaller -PreflightOnly -InstallDir $TargetApp -DataDir $TargetData -ForceWhileStreaming:$Force
            Assert-True ($LASTEXITCODE -eq $Expected) "Preflight expected $Expected, got $LASTEXITCODE."
        }

        $testServiceStatus = ''
        $testUdpFailure = $false
        $testUdpPort = 0
        Assert-PreflightExit 0
        Assert-True (-not (Test-Path -LiteralPath $app) -and -not (Test-Path -LiteralPath $data)) 'Idle preflight must leave targets absent.'
        $testServiceStatus = 'Stopped'
        Assert-PreflightExit 10
        Assert-PreflightExit 0 -Force
        Assert-True (-not (Test-Path -LiteralPath $app) -and -not (Test-Path -LiteralPath $data)) 'Stopped service preflight must leave targets absent.'
        $testServiceStatus = ''
        # Use a literal one-level Windows script root without creating a directory on the drive root.
        $shallow = 'C:\AuDeskTest'
        $mockedSource = $mockedSource.Replace('-ScriptRoot $PSScriptRoot', "-ScriptRoot '$shallow'")
        [IO.File]::WriteAllText($mockedInstaller, $mockedSource)
        Assert-PreflightExit 0
        & $mockedInstaller -InstallDir $app -DataDir $data
        Assert-True ($LASTEXITCODE -eq 11 -and -not (Test-Path -LiteralPath $app) -and -not (Test-Path -LiteralPath $data)) 'Shallow install with no binary directory must fail with 11 and leave targets absent.'
        $apolloConfig = Join-Path $env:APOLLO_INSTALL_DIR 'config'
        New-Item -ItemType Directory -Path $apolloConfig, $app | Out-Null
        Set-Content -LiteralPath (Join-Path $apolloConfig 'sunshine.conf') -Value 'port = 50000'
        $marker = Join-Path $app 'existing-file'
        Set-Content -LiteralPath $marker -Value 'original install content'
        $markerHash = (Get-FileHash -LiteralPath $marker).Hash
        $testUdpPort = 50009
        Assert-PreflightExit 10
        $testUdpPort = 0
        $testUdpFailure = $true
        Assert-PreflightExit 11
        $testUdpFailure = $false

        $testServiceStatus = 'Running'
        foreach ($case in @(
            @{ Json = '{"apollo":{"stream_state":"idle"}}'; Code = 0 },
            @{ Json = '{"apollo":{"stream_state":"active"}}'; Code = 10 },
            @{ Json = '{"apollo":{"stream_state":"idle","streaming":true}}'; Code = 10 },
            @{ Json = '{"apollo":{"stream_state":"unknown","stream_active":false}}'; Code = 10 },
            @{ Json = '{"agent":{}}'; Code = 10 }
        )) {
            $pipe = [IO.Pipes.NamedPipeServerStream]::new($testPipe, [IO.Pipes.PipeDirection]::InOut, 1, [IO.Pipes.PipeTransmissionMode]::Byte, [IO.Pipes.PipeOptions]::Asynchronous)
            $pipeWorker = [PowerShell]::Create()
            try {
                [void]$pipeWorker.AddScript({
                    param($Server, $Json)
                    $Server.WaitForConnection()
                    $reader = [IO.StreamReader]::new($Server)
                    $request = $reader.ReadLine()
                    while ($reader.ReadLine()) {}
                    if ($request -ne 'GET /status HTTP/1.0') { throw 'unexpected preflight request' }
                    $nl = [Environment]::NewLine
                    $reply = [Text.Encoding]::UTF8.GetBytes("HTTP/1.0 200 OK$nl$nl$Json")
                    $Server.Write($reply, 0, $reply.Length)
                    $Server.Flush()
                    $Server.WaitForPipeDrain()
                    $Server.Dispose()
                }).AddArgument($pipe).AddArgument($case.Json)
                $pending = $pipeWorker.BeginInvoke()
                Assert-PreflightExit $case.Code
                Assert-True ($pending.AsyncWaitHandle.WaitOne(4000)) 'Sandbox IPC server must complete.'
                $pipeWorker.EndInvoke($pending)
                Assert-True ($pipeWorker.Streams.Error.Count -eq 0) 'Sandbox IPC server must receive a status request.'
            } finally {
                $pipe.Dispose()
                $pipeWorker.Dispose()
            }
        }
        Assert-PreflightExit 10
        Assert-True (@(Get-ChildItem -LiteralPath $app -Force).Count -eq 1 -and
            (Get-FileHash -LiteralPath $marker).Hash -eq $markerHash -and
            -not (Test-Path -LiteralPath $data)) 'Failed preflights must leave installed bytes and data path untouched.'
        $testServiceStatus = ''

        $outside = Join-Path $tempRoot 'junction-target'
        New-Item -ItemType Directory -Path $outside | Out-Null
        foreach ($link in @((Join-Path $tempRoot 'linked-parent'), (Join-Path $app 'scripts'),
            (Join-Path $app 'wireguard'), (Join-Path $app 'audesk-host-service.exe'), (Join-Path $tempRoot 'linked-data'))) {
            New-Item -ItemType Junction -Path $link -Target $outside | Out-Null
            try {
                if ($link -like '*linked-parent') { Assert-PreflightExit 11 -TargetApp (Join-Path $link 'child') }
                elseif ($link -like '*linked-data') { Assert-PreflightExit 11 -TargetData $link }
                else { Assert-PreflightExit 11 }
                Assert-True (@(Get-ChildItem -LiteralPath $outside -Force).Count -eq 0) 'Preflight must never write through a reparse point.'
            } finally { [IO.Directory]::Delete($link) }
        }

        foreach ($name in @('Assert-NoReparsePoint', 'Get-AuDeskApolloConfPaths', 'Save-AuDeskInstallManifest', 'Set-AuDeskApolloHooks')) {
            $fn = $installAst.Find({ param($n) $n -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $n.Name -eq $name }, $true)
            Invoke-Expression $fn.Extent.Text
        }
        foreach ($name in @('Test-FullPathChainSafe', 'Get-AuDeskInstallManifest', 'Remove-AuDeskApolloHooks')) {
            $fn = $uninstallAst.Find({ param($n) $n -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $n.Name -eq $name }, $true)
            Invoke-Expression $fn.Extent.Text
        }
        $sunshineConf = Join-Path $apolloConfig 'sunshine.conf'
        Add-Content -LiteralPath $sunshineConf -Value ('global_prep_cmd = ' + $userExisting)
        $manifestFile = Join-Path $app '.audesk-manifest.json'
        $manifest = [ordered]@{ product = 'AuDeskHost'; files = @('audesk-hook.exe') }
        $hook = Join-Path $app 'audesk-hook.exe'
        Assert-True (Set-AuDeskApolloHooks -ApolloDir $env:APOLLO_INSTALL_DIR -InstalledHook $hook -Manifest $manifest -ManifestPath $manifestFile) 'Custom Apollo hooks must install.'
        $manifest = Get-AuDeskInstallManifest -Path $manifestFile
        Assert-True ($manifest.apollo_conf_path -ceq $sunshineConf) 'Install manifest must record the absolute custom Apollo configuration.'
        Assert-True ((Get-Content -LiteralPath $sunshineConf -Raw) -match 'audesk-hook\.exe') 'Custom Apollo must contain AuDesk hooks after install.'
        # Migrate a legacy single-path manifest, then switch to a second custom installation.
        $manifest = [ordered]@{ product = 'AuDeskHost'; files = @('audesk-hook.exe'); apollo_conf_path = $manifest.apollo_conf_path }
        $env:APOLLO_INSTALL_DIR = Join-Path $tempRoot 'second-apollo'
        $secondConf = Join-Path $env:APOLLO_INSTALL_DIR 'config\sunshine.conf'
        New-Item -ItemType Directory -Path (Split-Path -Parent $secondConf) | Out-Null
        Set-Content -LiteralPath $secondConf -Value ('global_prep_cmd = ' + $userExisting)
        Assert-True (Set-AuDeskApolloHooks -ApolloDir $env:APOLLO_INSTALL_DIR -InstalledHook $hook -Manifest $manifest -ManifestPath $manifestFile) 'Second custom installation must configure hooks.'
        Assert-True (Set-AuDeskApolloHooks -ApolloDir $env:APOLLO_INSTALL_DIR -InstalledHook $hook -Manifest $manifest -ManifestPath $manifestFile) 'Repeated setup of the second Apollo must succeed.'
        $manifest = Get-AuDeskInstallManifest -Path $manifestFile
        Assert-True ($manifest.apollo_conf_path -ceq $secondConf -and ($manifest.apollo_conf_paths -join '|') -ceq "$sunshineConf|$secondConf") 'Manifest must retain both unique custom paths and the latest legacy path.'
        $env:APOLLO_INSTALL_DIR = ''
        Remove-AuDeskApolloHooks -Manifest $manifest -DefaultApolloDir (Join-Path $tempRoot 'unused-apollo')
        foreach ($conf in @($sunshineConf, $secondConf)) {
            $afterUninstall = Get-Content -LiteralPath $conf -Raw
            Assert-True ($afterUninstall -match 'custom\.exe' -and $afterUninstall -notmatch 'audesk-hook\.exe') 'Uninstall must clean both custom paths and preserve their user hooks.'
        }
    } finally {
        $env:APOLLO_INSTALL_DIR = $savedApolloDir
    }

    Write-Host '=== 8. Upgrade and uninstall request tray exit before force-stopping survivors ==='
    foreach ($script in 'Install-AuDeskHost.ps1', 'Uninstall-AuDeskHost.ps1') {
        $content = Get-Content -LiteralPath (Join-Path $installerDir $script) -Raw
        Assert-True ($content -match "Stop-AuDeskExecutables\.ps1'" -and
            $content -match '(?m)^Stop-AuDeskExecutables -InstallDir \$InstallDir\r?$') "$script must invoke the common shutdown helper."
    }
    Assert-True ($issText -match '(?m)^Source: "Stop-AuDeskExecutables\.ps1"') 'Setup must ship the shutdown helper.'

    & {
        . (Join-Path $installerDir 'Stop-AuDeskExecutables.ps1')
        $installDir = Join-Path $tempRoot 'test-install'
        $uiPath = Join-Path $installDir 'audesk-host-ui.exe'
        $ui = [pscustomobject]@{ Id = 1; Path = $uiPath; HasExited = $false }
        $hung = [pscustomobject]@{ Id = 2; Path = $uiPath; HasExited = $false }
        $hook = [pscustomobject]@{ Id = 3; Path = (Join-Path $installDir 'audesk-hook.exe'); HasExited = $false }
        $sandbox = [pscustomobject]@{ Id = 4; Path = (Join-Path $tempRoot 'audesk-host-ui.exe'); HasExited = $false }
        $events = [System.Collections.Generic.List[string]]::new()

        function Get-Process {
            [CmdletBinding()]
            param([string[]]$Name)
            $ui, $hung, $hook, $sandbox
        }
        function Request-AuDeskUIExit {
            param($Process)
            $events.Add("request/$($Process.Id)")
        }
        function Wait-Process {
            [CmdletBinding()]
            param([Parameter(ValueFromPipeline = $true)]$InputObject, [int]$Timeout)
            process {
                $events.Add("wait/$Timeout/$($InputObject.Id)")
                if ($InputObject.Id -eq $ui.Id) { $InputObject.HasExited = $true }
            }
        }
        function Stop-Process {
            [CmdletBinding()]
            param([Parameter(ValueFromPipeline = $true)]$InputObject, [switch]$Force)
            process {
                Assert-True $Force 'Only the fallback stop may use Stop-Process.'
                $events.Add("force/$($InputObject.Id)")
                $InputObject.HasExited = $true
            }
        }

        Stop-AuDeskExecutables -InstallDir $installDir
        $expected = 'request/1,request/2,wait/3/1,wait/3/2,force/2,force/3,wait/30/2,wait/30/3'
        Assert-True (($events -join ',') -eq $expected) "Unexpected stop order: $($events -join ',')"
        Assert-True (-not $sandbox.HasExited) 'A UI outside the installation directory must be left alone.'
    }

    Write-Host '=== Joint installer runs Apollo, installs hooks, and writes its manifest ==='
    $joint = Join-Path $tempRoot 'joint'
    $jointApp = Join-Path $joint 'app'
    $jointData = Join-Path $joint 'data'
    $jointApollo = Join-Path $joint 'custom-apollo'
    $jointBin = Join-Path $joint 'bin'
    New-Item -ItemType Directory -Path $jointBin -Force | Out-Null
    foreach ($exe in @('audesk-host-service.exe', 'audesk-hook.exe', 'audesk-host-ui.exe')) {
        [IO.File]::WriteAllText((Join-Path $jointBin $exe), 'fixture binary')
    }
    [IO.File]::WriteAllText((Join-Path $joint 'Stop-AuDeskExecutables.ps1'), 'function Stop-AuDeskExecutables { param($InstallDir) }')
    [IO.File]::WriteAllText((Join-Path $joint 'Firewall-AuDesk.ps1'), 'function Set-AuDeskFirewallRules { param($Remove, $Add) }')
    $jointInstall = Get-Content -LiteralPath (Join-Path $installerDir 'Install-AuDeskHost.ps1') -Raw -Encoding UTF8
    $jointInstall = Replace-FixtureFunction $jointInstall 'Test-AuDeskAdministrator' 'return $true'
    $jointInstall = Replace-FixtureFunction $jointInstall 'Get-AuDeskHostServiceForPreflight' 'return $null'
    $jointInstall = Replace-FixtureFunction $jointInstall 'Set-ExactDirectoryAcl' 'param($Path, $Rules)'
    $jointInstall = Replace-FixtureFunction $jointInstall 'Set-ServiceBinaryPath' 'param($Action, $Name, $BinaryPath)'
    $jointStubs = @'
Add-Type -AssemblyName System.ServiceProcess
function Get-NetUDPEndpoint { [CmdletBinding()] param() }
function Get-ItemProperty { [CmdletBinding()] param([string]$Path) }
function Set-ItemProperty { [CmdletBinding()] param([string]$Path, [string]$Name, [string]$Value) }
function sc.exe {
    if ($args[1] -ne 'AuDeskHostService') { throw 'Unexpected fixture service' }
}
function Get-Service {
    [CmdletBinding()] param([string]$Name)
    if (($Name -eq 'ApolloService' -and (Test-Path -LiteralPath (Join-Path $env:APOLLO_INSTALL_DIR 'sunshine.exe'))) -or
        ($Name -eq 'AuDeskHostService' -and $script:fixtureHostStarted)) {
        $result = [pscustomobject]@{ Status = [ServiceProcess.ServiceControllerStatus]::Running }
        $result | Add-Member ScriptMethod WaitForStatus {}
        $result | Add-Member ScriptMethod Refresh {}
        $result | Add-Member ScriptMethod Dispose {}
        return $result
    }
}
function Start-Service {
    [CmdletBinding()] param([string]$Name)
    if ($Name -ne 'AuDeskHostService') { throw 'Unexpected fixture service start' }
    $script:fixtureHostStarted = $true
}
function Restart-Service {
    [CmdletBinding()] param([string]$Name)
    if ($Name -ne 'ApolloService' -or -not (Test-Path -LiteralPath (Join-Path $env:APOLLO_INSTALL_DIR 'config\sunshine.conf'))) {
        throw 'Fixture Apollo restart must follow hook installation'
    }
    [IO.File]::WriteAllText((Join-Path $env:APOLLO_INSTALL_DIR 'restarted'), 'fixture')
}
function Start-Process {
    [CmdletBinding()] param([string]$FilePath, [string]$ArgumentList, [switch]$Wait, [switch]$PassThru)
    if ($FilePath -ne $env:AUDESK_FIXTURE_APOLLO_INSTALLER -or $ArgumentList -ne '/S' -or -not $Wait -or -not $PassThru) {
        throw 'Unexpected fixture process'
    }
    New-Item -ItemType Directory -Path $env:APOLLO_INSTALL_DIR | Out-Null
    [IO.File]::WriteAllText((Join-Path $env:APOLLO_INSTALL_DIR 'sunshine.exe'), 'fixture Apollo runtime')
    return [pscustomobject]@{ ExitCode = 0 }
}

'@
    $phase0 = $jointInstall.IndexOf('# ======================== PHASE 0:')
    Assert-True ($phase0 -ge 0) 'Missing joint installer fixture boundary.'
    $jointScript = Join-Path $joint 'Install-AuDeskHost.ps1'
    [IO.File]::WriteAllText($jointScript, $jointInstall.Insert($phase0, $jointStubs))
    $apolloScript = Get-Content -LiteralPath (Join-Path $installerDir 'Install-Apollo.ps1') -Raw -Encoding UTF8
    [IO.File]::WriteAllText((Join-Path $joint 'Install-Apollo.ps1'), $apolloScript.Replace($Script:OfficialApolloSha256, $goodSha))
    $powershellExe = Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe'
    $oldApolloDir = $env:APOLLO_INSTALL_DIR
    $oldFixtureApolloInstaller = $env:AUDESK_FIXTURE_APOLLO_INSTALLER
    try {
        $env:APOLLO_INSTALL_DIR = $jointApollo
        $env:AUDESK_FIXTURE_APOLLO_INSTALLER = $goodFile
        & $powershellExe -NoProfile -ExecutionPolicy Bypass -File $jointScript -InstallApollo -ApolloInstallerPath $goodFile -InstallDir $jointApp -DataDir $jointData -BinariesDir $jointBin
        Assert-True ($LASTEXITCODE -eq 0) 'The combined fresh Apollo and AuDesk installation must succeed.'
        $jointConf = Join-Path $jointApollo 'config\sunshine.conf'
        $jointManifest = Get-Content -LiteralPath (Join-Path $jointApp '.audesk-manifest.json') -Raw | ConvertFrom-Json
        Assert-True ($jointManifest.apollo_conf_path -ceq $jointConf -and ($jointManifest.apollo_conf_paths -join '|') -ceq $jointConf) 'Both manifest fields must retain the configured Apollo directory.'
        $hooks = Get-Content -LiteralPath $jointConf -Raw
        Assert-True ($hooks -match 'global_prep_cmd\s*=.*audesk-hook\.exe' -and $hooks -match 'global_state_cmd\s*=.*audesk-hook\.exe') 'The new Apollo must receive both hooks automatically.'
        Assert-True (Test-Path -LiteralPath (Join-Path $jointApollo 'restarted')) 'Only the newly installed Apollo should receive the restart.'
    } finally {
        $env:APOLLO_INSTALL_DIR = $oldApolloDir
        $env:AUDESK_FIXTURE_APOLLO_INSTALLER = $oldFixtureApolloInstaller
    }

    $oldFixtureRoot = $env:AUDESK_INSTALLER_FIXTURE_ROOT
    $oldFixtureFailure = $env:AUDESK_INSTALLER_FIXTURE_FAIL
    try {
        $env:AUDESK_INSTALLER_FIXTURE_ROOT = $tempRoot
        $uninstallFixture = Join-Path $joint 'Uninstall-AuDeskHost.ps1'
        New-FixtureUninstaller $uninstallFixture
        $linkedParent = Join-Path $joint 'linked-parent'
        $outsideData = Join-Path $joint 'outside\data'
        New-Item -ItemType Directory -Path $outsideData -Force | Out-Null
        $outsideSettings = Join-Path $outsideData 'settings.json'
        [IO.File]::WriteAllText($outsideSettings, 'outside settings')
        New-Item -ItemType Junction -Path $linkedParent -Target (Split-Path -Parent $outsideData) | Out-Null
        try {
            & $powershellExe -NoProfile -ExecutionPolicy Bypass -File $uninstallFixture -InstallDir (Join-Path $joint 'unused-app') -PurgeConfig -DataDir (Join-Path $linkedParent 'data')
            Assert-True ($LASTEXITCODE -eq 0 -and [IO.File]::ReadAllText($outsideSettings) -ceq 'outside settings') 'PurgeConfig must preserve data beneath a linked parent.'
        } finally { [IO.Directory]::Delete($linkedParent) }
        if ($IsccPath) {
            Test-InnoCleanup -Compiler $IsccPath -Root $tempRoot
        }
    } finally {
        $env:AUDESK_INSTALLER_FIXTURE_ROOT = $oldFixtureRoot
        $env:AUDESK_INSTALLER_FIXTURE_FAIL = $oldFixtureFailure
    }

    Write-Host 'All Windows installer regression tests passed.'
} finally {
    if ($httpServer) {
        try { $httpServer.Stop() } catch {}
        try { $httpServer.Close() } catch {}
    }
    if ($serverPowerShell) { try { $serverPowerShell.Dispose() } catch {} }
    if ($serverRunspace) { try { $serverRunspace.Close(); $serverRunspace.Dispose() } catch {} }
    Remove-Item -Recurse -Force -LiteralPath $tempRoot -ErrorAction SilentlyContinue
}
