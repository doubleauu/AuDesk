[CmdletBinding()]
param(
    [string]$JdkPath = (Join-Path $env:LOCALAPPDATA 'Programs\Android Studio\jbr'),
    [string]$SdkPath = (Join-Path $env:LOCALAPPDATA 'Android\Sdk'),
    [string]$NdkVersion = '28.2.13676358',
    [string]$SigningDirectory = (Join-Path $env:LOCALAPPDATA 'ArtemisAUReleaseSigning'),
    [string]$TransportAar = (Join-Path (Split-Path -Parent (Split-Path -Parent $PSScriptRoot)) 'dist\audesk-transport-0.2.0-arm64.aar'),
    [string]$OutputDirectory = (Join-Path (Split-Path -Parent (Split-Path -Parent $PSScriptRoot)) 'dist'),
    [int]$VersionCode = 76,
    [string]$VersionSuffix = '.7',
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

# Preserve existing environment variables and local.properties so developer workspace stays clean (#43).
$hadOldJava = Test-Path Env:JAVA_HOME
$oldJava = $env:JAVA_HOME
$hadOldKeystore = Test-Path Env:ARTEMIS_TOUCHPAD_KEYSTORE
$oldKeystore = $env:ARTEMIS_TOUCHPAD_KEYSTORE
$hadOldPassword = Test-Path Env:ARTEMIS_TOUCHPAD_KEYSTORE_PASSWORD
$oldPassword = $env:ARTEMIS_TOUCHPAD_KEYSTORE_PASSWORD

$localPropsPath = Join-Path $androidRoot 'local.properties'
$hadLocalProps = Test-Path -LiteralPath $localPropsPath -PathType Leaf
$savedLocalProps = $null
if ($hadLocalProps) {
    $savedLocalProps = [IO.File]::ReadAllBytes($localPropsPath)
}

$stagedApk = $null
try {
    $env:JAVA_HOME = $JdkPath
    $env:ARTEMIS_TOUCHPAD_KEYSTORE = $keystore
    $env:ARTEMIS_TOUCHPAD_KEYSTORE_PASSWORD = [IO.File]::ReadAllText($passwordFile)
    if (-not $hadLocalProps) {
        [IO.File]::WriteAllText(
            $localPropsPath,
            'sdk.dir=' + $SdkPath.Replace('\', '/') + [Environment]::NewLine,
            [Text.UTF8Encoding]::new($false)
        )
    }

    Push-Location $androidRoot
    try {
        $resolvedAar = (Resolve-Path -LiteralPath $TransportAar).Path
        # Generic APK: -PgenericBuild=true enforces empty BuildConfig route fields and fails if any external apolloRoute* property is injected (#36).
        $gradleArgs = @(
            '-PgenericBuild=true',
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
            '--tests', 'com.limelight.nvstream.AuDeskBridgeManagerTest',
            '--tests', 'com.limelight.nvstream.http.PairingManagerPinningTest',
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

        # Stage APK in temp location and complete ALL binary/signature/DEX checks BEFORE promoting to $OutputDirectory (#36).
        $stagedApk = Join-Path ([IO.Path]::GetTempPath()) ("audesk-stage-" + [Guid]::NewGuid().ToString('N') + ".apk")
        Copy-Item -LiteralPath $apk -Destination $stagedApk -Force

        $buildTools = Get-ChildItem (Join-Path $SdkPath 'build-tools') -Directory | Sort-Object { [version]$_.Name } -Descending | Select-Object -First 1
        if (-not $buildTools) { throw "No Android build-tools found under $SdkPath\build-tools" }

        # 1. Verify manifest flags (must not be testOnly).
        $aaptExe = Join-Path $buildTools.FullName 'aapt.exe'
        $manifest = & $aaptExe dump xmltree $stagedApk AndroidManifest.xml
        if ($LASTEXITCODE -ne 0) { throw 'aapt manifest inspection failed' }
        if ($manifest -match 'android:testOnly.*0xffffffff') { throw 'APK is testOnly=true!' }

        # 2. Verify APK signature with apksigner.
        $apksigner = Join-Path $buildTools.FullName 'apksigner.bat'
        if (-not (Test-Path -LiteralPath $apksigner)) { $apksigner = Join-Path $buildTools.FullName 'apksigner.exe' }
        & $apksigner verify --print-certs $stagedApk
        if ($LASTEXITCODE -ne 0) { throw 'apksigner verification failed' }

        # 3 & 4. Verify required native JNI libraries and R8-retained DEX class descriptors inside APK archive (#36).
        Add-Type -AssemblyName System.IO.Compression.FileSystem
        $zip = [IO.Compression.ZipFile]::OpenRead($stagedApk)
        try {
            $entryNames = @($zip.Entries | ForEach-Object { $_.FullName })
            foreach ($reqLib in @('lib/arm64-v8a/libgojni.so', 'lib/arm64-v8a/libmoonlight-core.so')) {
                if ($entryNames -notcontains $reqLib) {
                    throw "Missing required native library inside APK: $reqLib"
                }
            }

            # Confirm the native Go library inside the APK was built with audesk-relay-v2 (ADR2/ADK2/ADCL), rejecting stale 0.1.0 AARs.
            $goJniEntry = $zip.GetEntry('lib/arm64-v8a/libgojni.so')
            $jniMs = New-Object System.IO.MemoryStream
            $jniStream = $goJniEntry.Open()
            try { $jniStream.CopyTo($jniMs) } finally { $jniStream.Dispose() }
            $jniText = [Text.Encoding]::GetEncoding('ISO-8859-1').GetString($jniMs.ToArray())
            $jniMs.Dispose()
            if (-not $jniText.Contains('audesk-relay-v2')) {
                throw 'libgojni.so inside APK does not contain audesk-relay-v2 wire marker (stale AAR?)'
            }

            $dexEntries = @($zip.Entries | Where-Object { $_.FullName -match '^classes\d*\.dex$' })
            if ($dexEntries.Count -eq 0) {
                throw 'No classes*.dex found inside APK'
            }
            $missingMarkers = New-Object System.Collections.Generic.HashSet[string]
            foreach ($reqMarker in @(
                'Lcom/limelight/ice/mobile/Mobile;',
                'Lcom/limelight/ice/mobile/RelayClient;',
                'Lcom/limelight/nvstream/ApolloRouteStore;',
                'Lcom/limelight/nvstream/AuDeskBridgeManager;',
                'protocolVersion',
                'audesk-relay-v2'
            )) {
                [void]$missingMarkers.Add($reqMarker)
            }
            foreach ($dexEntry in $dexEntries) {
                $ms = New-Object System.IO.MemoryStream
                $stream = $dexEntry.Open()
                try {
                    $stream.CopyTo($ms)
                } finally {
                    $stream.Dispose()
                }
                $dexBytes = $ms.ToArray()
                $ms.Dispose()
                if ($dexBytes.Length -lt 8 -or [Text.Encoding]::ASCII.GetString($dexBytes, 0, 4) -ne "dex`n") {
                    throw "Invalid DEX header in $($dexEntry.FullName)"
                }
                $dexAscii = [Text.Encoding]::GetEncoding('ISO-8859-1').GetString($dexBytes)
                foreach ($cand in @($missingMarkers)) {
                    if ($dexAscii.Contains($cand + "`0")) {
                        [void]$missingMarkers.Remove($cand)
                    }
                }
            }
            if ($missingMarkers.Count -gt 0) {
                throw ("Required classes/protocol markers missing from minified APK DEX (stale AAR?): " + (@($missingMarkers) -join ', '))
            }
        } finally {
            $zip.Dispose()
        }

        # Promote verified APK atomically via same-volume temp file + Move-Item so prior APK is never corrupted (#36).
        New-Item -ItemType Directory -Force -Path $OutputDirectory | Out-Null
        $dest = Join-Path $OutputDirectory $PackageFileName
        $destTmp = $dest + '.tmp.' + [Guid]::NewGuid().ToString('N')
        Copy-Item -LiteralPath $stagedApk -Destination $destTmp -Force
        Move-Item -LiteralPath $destTmp -Destination $dest -Force

        $hash = Get-FileHash -LiteralPath $dest -Algorithm SHA256
        Write-Host "Verified & published generic APK: $dest"
        Write-Host "SHA256: $($hash.Hash)"
        $hash
    } finally {
        Pop-Location
    }
} finally {
    if ($stagedApk -and (Test-Path -LiteralPath $stagedApk)) {
        Remove-Item -Force -LiteralPath $stagedApk -ErrorAction SilentlyContinue
    }
    if ($hadLocalProps -and $null -ne $savedLocalProps) {
        [IO.File]::WriteAllBytes($localPropsPath, $savedLocalProps)
    } elseif (-not $hadLocalProps -and (Test-Path -LiteralPath $localPropsPath)) {
        Remove-Item -Force -LiteralPath $localPropsPath -ErrorAction SilentlyContinue
    }
    if ($hadOldJava) { $env:JAVA_HOME = $oldJava } else { Remove-Item Env:JAVA_HOME -ErrorAction SilentlyContinue }
    if ($hadOldKeystore) { $env:ARTEMIS_TOUCHPAD_KEYSTORE = $oldKeystore } else { Remove-Item Env:ARTEMIS_TOUCHPAD_KEYSTORE -ErrorAction SilentlyContinue }
    if ($hadOldPassword) { $env:ARTEMIS_TOUCHPAD_KEYSTORE_PASSWORD = $oldPassword } else { Remove-Item Env:ARTEMIS_TOUCHPAD_KEYSTORE_PASSWORD -ErrorAction SilentlyContinue }
}
