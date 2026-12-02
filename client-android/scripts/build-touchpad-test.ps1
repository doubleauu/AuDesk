param(
    [string]$JdkPath = (Join-Path $env:LOCALAPPDATA 'Programs\Android Studio\jbr'),
    [string]$SdkPath = (Join-Path $env:LOCALAPPDATA 'Android\Sdk'),
    [string]$NdkVersion = '28.2.13676358',
    [string]$SigningDirectory = (Join-Path $env:LOCALAPPDATA 'ArtemisAUReleaseSigning'),
    [string]$OutputDirectory,
    [string]$ApolloRouteDiscoveryUrl,
    [string]$ApolloRouteHostCertSha256,
    [string]$ApolloRouteRelayIpv4,
    [string]$ApolloRouteRelayIpv6,
    [string]$ApolloRouteStunUrl,
    [string]$ApolloIceAar,
    [int]$VersionCode = 70,
    [string]$VersionSuffix = '.1',
    [string]$PackageFileName,
    [switch]$CreateNewSigningIdentity
)
$ErrorActionPreference = 'Stop'
$taskRepo = Split-Path $PSScriptRoot -Parent
if (-not $OutputDirectory) { $OutputDirectory = Join-Path $taskRepo 'touchpad-artifacts' }
if ([bool]$ApolloRouteDiscoveryUrl -ne [bool]$ApolloRouteHostCertSha256) {
    throw 'Specify both Apollo route discovery URL and host certificate SHA-256, or omit both'
}
if ($PackageFileName -and ([IO.Path]::GetFileName($PackageFileName) -ne $PackageFileName -or !$PackageFileName.EndsWith('.apk'))) {
    throw 'PackageFileName must be a single APK file name'
}
if ($VersionSuffix -notmatch '^\.[0-9]+$') {
    throw 'VersionSuffix must be a numeric build revision, such as .1'
}
if (-not (Test-Path (Join-Path $JdkPath 'bin\java.exe'))) { throw 'JDK 17 or newer required; select -JdkPath' }
if (-not (Test-Path (Join-Path $SdkPath ('ndk\'+$NdkVersion)))) { throw 'Selected Android NDK not installed' }
$taskKey = Join-Path $SigningDirectory 'touchpad-test.p12'
$taskPasswordFile = Join-Path $SigningDirectory 'signing-password.txt'
if (-not (Test-Path $taskKey)) {
    if (-not $CreateNewSigningIdentity) { throw 'Provide the existing release keystore for updates. Use -CreateNewSigningIdentity only for a new release identity.' }
    New-Item -ItemType Directory -Path $SigningDirectory -Force | Out-Null
    $taskSid = [Security.Principal.WindowsIdentity]::GetCurrent().User.Value
    & icacls $SigningDirectory /inheritance:r /grant:r ("*"+$taskSid+":(OI)(CI)F") '*S-1-5-18:(OI)(CI)F' '*S-1-5-32-544:(OI)(CI)F' | Out-Null
    if ($LASTEXITCODE -ne 0) { throw 'Unable to protect signing directory' }
    $taskRandom = New-Object byte[] 32
    [Security.Cryptography.RandomNumberGenerator]::Create().GetBytes($taskRandom)
    [IO.File]::WriteAllText($taskPasswordFile,[Convert]::ToBase64String($taskRandom),[Text.UTF8Encoding]::new($false))
    & (Join-Path $JdkPath 'bin\keytool.exe') -genkeypair -keystore $taskKey -storetype PKCS12 -storepass:file $taskPasswordFile -alias touchpad-test -keyalg RSA -keysize 3072 -validity 3650 -dname 'CN=Artemis AU, O=Personal Build' -noprompt
    if ($LASTEXITCODE -ne 0) { throw 'Key generation failed' }
}
if (-not (Test-Path $taskPasswordFile)) { throw 'Signing password file missing' }
$taskOldJava = $env:JAVA_HOME
try {
    $env:JAVA_HOME = $JdkPath
    $env:ARTEMIS_TOUCHPAD_KEYSTORE = $taskKey
    $env:ARTEMIS_TOUCHPAD_KEYSTORE_PASSWORD = [IO.File]::ReadAllText($taskPasswordFile)
    [IO.File]::WriteAllText((Join-Path $taskRepo 'local.properties'),'sdk.dir='+$SdkPath.Replace('\','/')+[Environment]::NewLine,[Text.UTF8Encoding]::new($false))
    Push-Location $taskRepo
    try {
        $taskArgs = @(('-PtouchpadNdkVersion='+$NdkVersion),'-Pandroid.injected.testOnly=false','--no-daemon','--console=plain','--max-workers=2',':app:assembleNonRoot_gameTouchpadTest',':app:testNonRoot_gameTouchpadTestUnitTest','--tests','com.limelight.binding.input.touchpad.*','--tests','com.limelight.nvstream.ApolloRouteSelectorTest')
        $taskArgs += "-PtouchpadVersionCode=$VersionCode"
        if ($VersionSuffix) { $taskArgs += "-PtouchpadVersionSuffix=$VersionSuffix" }
        if ($ApolloRouteDiscoveryUrl) {
            $taskArgs += "-PapolloRouteDiscoveryUrl=$ApolloRouteDiscoveryUrl", "-PapolloRouteHostCertSha256=$ApolloRouteHostCertSha256"
        }
        if ($ApolloRouteRelayIpv4) { $taskArgs += "-PapolloRouteRelayIpv4=$ApolloRouteRelayIpv4" }
        if ($ApolloRouteRelayIpv6) { $taskArgs += "-PapolloRouteRelayIpv6=$ApolloRouteRelayIpv6" }
        if ($ApolloRouteStunUrl) { $taskArgs += "-PapolloRouteStunUrl=$ApolloRouteStunUrl" }
        if ($ApolloIceAar) {
            $taskArgs += "-PapolloIceAar=$((Resolve-Path -LiteralPath $ApolloIceAar).Path)"
        }
        & .\gradlew.bat @taskArgs
        if ($LASTEXITCODE -ne 0) { throw 'Build or tests failed' }
        $taskApk = $null
        foreach ($taskMetadata in (Get-ChildItem 'app\build\outputs\apk' -Recurse -Filter 'output-metadata.json')) {
            $taskInfo = Get-Content $taskMetadata.FullName -Raw | ConvertFrom-Json
            if ($taskInfo.variantName -eq 'nonRoot_gameTouchpadTest' -and $taskInfo.artifactType.type -eq 'APK' -and $taskInfo.elements[0].versionCode -eq $VersionCode) {
                $taskCandidate = Join-Path $taskMetadata.DirectoryName $taskInfo.elements[0].outputFile
                if (Test-Path $taskCandidate) {
                    $taskApk = $taskCandidate
                    if (-not $PackageFileName) { $PackageFileName = 'Artemis-AU-{0}-arm64.apk' -f $taskInfo.elements[0].versionName }
                    break
                }
            }
        }
        if (-not $taskApk) { throw 'Built APK not found' }
        New-Item -ItemType Directory -Path $OutputDirectory -Force | Out-Null
        $taskDestination = Join-Path $OutputDirectory $PackageFileName
        Copy-Item -LiteralPath $taskApk -Destination $taskDestination -Force
        $taskBuildTools = Get-ChildItem (Join-Path $SdkPath 'build-tools') -Directory | Sort-Object { [version]$_.Name } -Descending | Select-Object -First 1
        $taskManifest = & (Join-Path $taskBuildTools.FullName 'aapt.exe') dump xmltree $taskDestination AndroidManifest.xml
        if ($LASTEXITCODE -ne 0) { throw 'Unable to inspect final APK manifest' }
        if ($taskManifest -match 'android:testOnly.*0xffffffff') { throw 'Final APK is test-only and cannot be normally installed' }
        Get-FileHash $taskDestination -Algorithm SHA256
    } finally { Pop-Location }
} finally {
    $env:JAVA_HOME = $taskOldJava
    Remove-Item Env:ARTEMIS_TOUCHPAD_KEYSTORE_PASSWORD -ErrorAction SilentlyContinue
    Remove-Item Env:ARTEMIS_TOUCHPAD_KEYSTORE -ErrorAction SilentlyContinue
}
