[CmdletBinding()]
param()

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

Write-Host '=== 1. PowerShell AST syntax checks ==='
foreach ($scriptName in @('Install-Apollo.ps1', 'Install-AuDeskHost.ps1', 'Uninstall-AuDeskHost.ps1', 'Stop-AuDeskExecutables.ps1', 'Stage-WireGuard.ps1', 'test-installer.ps1')) {
    $full = Join-Path $installerDir $scriptName
    $errors = $null
    [void][System.Management.Automation.Language.Parser]::ParseFile($full, [ref]$null, [ref]$errors)
    Assert-True ($errors.Count -eq 0) "Syntax errors in ${scriptName}: $($errors | Out-String)"
}

Write-Host '=== 2. Pinned Apollo metadata parity (Install-Apollo.ps1 <-> AudeskHost.iss) ==='
. (Join-Path $installerDir 'Install-Apollo.ps1')
$issText = Get-Content -LiteralPath (Join-Path $installerDir 'AudeskHost.iss') -Raw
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
