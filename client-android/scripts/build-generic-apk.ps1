[CmdletBinding()]
param(
    [string]$JdkPath = (Join-Path $env:LOCALAPPDATA 'Programs\Android Studio\jbr'),
    [string]$SdkPath = (Join-Path $env:LOCALAPPDATA 'Android\Sdk'),
    [string]$NdkVersion = '28.2.13676358',
    [string]$SigningDirectory = (Join-Path $env:LOCALAPPDATA 'ArtemisAUReleaseSigning'),
    [string]$TransportAar = (Join-Path (Split-Path -Parent (Split-Path -Parent $PSScriptRoot)) 'dist\audesk-transport-0.1.0-arm64.aar'),
    [string]$OutputDirectory = (Join-Path (Split-Path -Parent (Split-Path -Parent $PSScriptRoot)) 'dist'),
    [int]$VersionCode = 74,
    [string]$VersionSuffix = '.5',
    [string]$PackageFileName
)

$ErrorActionPreference = 'Stop'
$androidRoot = Split-Path -Parent $PSScriptRoot

if (-not (Test-Path -LiteralPath (Join-Path $JdkPath 'bin\java.exe'))) { throw "JDK missing: $JdkPath" }
if (-not (Test-Path -LiteralPath (Join-Path $SdkPath ('ndk\' + $NdkVersion)))) { throw "NDK missing: $NdkVersion" }
if (-not (Test-Path -LiteralPath $TransportAar -PathType Leaf)) { throw "Transport AAR missing: $TransportAar" }

$keystore = Join-Path $SigningDirectory 'touchpad-test.p12'
$passwordFile = Join-Path $SigningDirectory 'signing-password.txt'
if (-not (Test-Path -LiteralPath $keystore) -or -not (Test-Path -LiteralPath $passwordFile)) {
    throw "Release signing identity not found in $SigningDirectory"
}

$oldJava = $env:JAVA_HOME
try {
    $env:JAVA_HOME = $JdkPath
    $env:ARTEMIS_TOUCHPAD_KEYSTORE = $keystore
    $env:ARTEMIS_TOUCHPAD_KEYSTORE_PASSWORD = [IO.File]::ReadAllText($passwordFile)
    [IO.File]::WriteAllText(
        (Join-Path $androidRoot 'local.properties'),
        'sdk.dir=' + $SdkPath.Replace('\', '/') + [Environment]::NewLine,
        [Text.UTF8Encoding]::new($false)
    )

    Push-Location $androidRoot
    try {
        $resolvedAar = (Resolve-Path -LiteralPath $TransportAar).Path
        # Generic APK: intentionally passes NO BuildConfig URL, NO host fingerprint, NO relay IPs!
        $gradleArgs = @(
            "-PtouchpadNdkVersion=$NdkVersion",
            '-Pandroid.injected.testOnly=false',
            "-PtouchpadVersionCode=$VersionCode",
            "-PtouchpadVersionSuffix=$VersionSuffix",
            "-PapolloIceAar=$resolvedAar",
            '--no-daemon', '--console=plain', '--max-workers=2',
            ':app:testNonRoot_gameTouchpadTestUnitTest',
            '--tests', 'com.limelight.binding.input.touchpad.*',
            '--tests', 'com.limelight.binding.input.keyboard.*',
            '--tests', 'com.limelight.nvstream.ApolloRouteSelectorTest',
            '--tests', 'com.limelight.nvstream.ApolloRouteConfigAndUiTest',
            '--tests', 'com.limelight.nvstream.ApolloRouteStoreTest',
            ':app:assembleNonRoot_gameTouchpadTest'
        )
        & .\gradlew.bat @gradleArgs
        if ($LASTEXITCODE -ne 0) { throw "Gradle test/build failed with exit code $LASTEXITCODE" }

        $apk = $null
        foreach ($meta in (Get-ChildItem 'app\build\outputs\apk' -Recurse -Filter 'output-metadata.json')) {
            $info = Get-Content $meta.FullName -Raw | ConvertFrom-Json
            if ($info.variantName -eq 'nonRoot_gameTouchpadTest' -and $info.elements[0].versionCode -eq $VersionCode) {
                $cand = Join-Path $meta.DirectoryName $info.elements[0].outputFile
                if (Test-Path -LiteralPath $cand) {
                    $apk = $cand
                    if (-not $PackageFileName) {
                        $PackageFileName = "Artemis-AU-$($info.elements[0].versionName)-generic-arm64.apk"
                    }
                    break
                }
            }
        }
        if (-not $apk) { throw 'Built APK not found' }

        New-Item -ItemType Directory -Force -Path $OutputDirectory | Out-Null
        $dest = Join-Path $OutputDirectory $PackageFileName
        Copy-Item -LiteralPath $apk -Destination $dest -Force

        $buildTools = Get-ChildItem (Join-Path $SdkPath 'build-tools') -Directory | Sort-Object { [version]$_.Name } -Descending | Select-Object -First 1
        $manifest = & (Join-Path $buildTools.FullName 'aapt.exe') dump xmltree $dest AndroidManifest.xml
        if ($LASTEXITCODE -ne 0) { throw 'aapt manifest inspection failed' }
        if ($manifest -match 'android:testOnly.*0xffffffff') { throw 'APK is testOnly=true!' }

        $hash = Get-FileHash -LiteralPath $dest -Algorithm SHA256
        Write-Host "Built generic APK: $dest"
        Write-Host "SHA256: $($hash.Hash)"
        $hash
    } finally {
        Pop-Location
    }
} finally {
    $env:JAVA_HOME = $oldJava
    Remove-Item Env:ARTEMIS_TOUCHPAD_KEYSTORE_PASSWORD -ErrorAction SilentlyContinue
    Remove-Item Env:ARTEMIS_TOUCHPAD_KEYSTORE -ErrorAction SilentlyContinue
}
