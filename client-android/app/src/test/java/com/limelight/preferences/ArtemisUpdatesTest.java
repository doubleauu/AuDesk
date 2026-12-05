package com.limelight.preferences;

import android.content.Context;
import android.content.pm.PackageInfo;
import android.content.pm.PackageManager;
import android.content.pm.Signature;
import android.content.pm.SigningInfo;

import org.junit.Test;
import org.junit.runner.RunWith;
import org.robolectric.RobolectricTestRunner;
import org.robolectric.annotation.Config;

import java.io.File;
import java.io.IOException;

import okhttp3.HttpUrl;

import static org.junit.Assert.assertArrayEquals;
import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertThrows;
import static org.junit.Assert.assertTrue;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.when;

@RunWith(RobolectricTestRunner.class)
@Config(sdk = 33)
public class ArtemisUpdatesTest {
    private static final String HASH = "ab".repeat(32);
    private static final String APK = "Artemis-AU-20.2.6.17-generic-arm64.apk";

    @Test
    public void releasePinsSignedAssetNameVersionAndChecksum() throws IOException {
        String manifest = HASH + "  AuDesk-Host-Setup.exe\r\n" + HASH + " *" + APK + "\r\n";
        ArtemisUpdates.Release release = ArtemisUpdates.parseManifest("v0.2.4", ArtemisUpdates.Source.CNB, manifest);
        assertEquals("20.2.6.17", release.version);
        assertEquals(APK, release.filename);
        byte[] expected = new byte[32];
        java.util.Arrays.fill(expected, (byte) 0xab);
        assertArrayEquals(expected, release.checksum);
        assertEquals("https://github.com/doubleauu/AuDesk/releases/download/v0.2.4/" + APK,
                release.downloadUrl(ArtemisUpdates.Source.GitHub, APK));
        assertThrows(IOException.class, () -> ArtemisUpdates.parseManifest("v0.2.4", ArtemisUpdates.Source.CNB,
                HASH + "  Artemis-AU-20.2.6.17-generic-arm64-unsigned.apk\n"));
        assertThrows(IOException.class, () -> ArtemisUpdates.parseManifest("v0.2.4", ArtemisUpdates.Source.CNB,
                HASH + "  " + APK + "\n" + HASH + "  " + APK));
        assertThrows(IOException.class, () -> ArtemisUpdates.parseManifest("v0.2.4-beta", ArtemisUpdates.Source.CNB, manifest));
    }

    @Test
    public void versionComparisonIsNumericAndReleaseRedirectsAreConstrained() throws IOException {
        assertTrue(ArtemisUpdates.isNewerVersion("20.2.6.17", "20.2.6.9"));
        assertFalse(ArtemisUpdates.isNewerVersion("20.2.6.17", "20.2.6.17"));
        assertFalse(ArtemisUpdates.isNewerVersion("20.2.6.17", "20.2.7"));
        assertTrue(ArtemisUpdates.allowedRedirect(ArtemisUpdates.Source.CNB, HttpUrl.get("https://asset.cnb.cool/file")));
        assertFalse(ArtemisUpdates.allowedRedirect(ArtemisUpdates.Source.CNB, HttpUrl.get("http://asset.cnb.cool/file")));
        assertFalse(ArtemisUpdates.allowedRedirect(ArtemisUpdates.Source.CNB, HttpUrl.get("https://asset.cnb.cool.example/file")));
        assertFalse(ArtemisUpdates.allowedRedirect(ArtemisUpdates.Source.CNB, HttpUrl.get("https://release-assets.githubusercontent.com/file")));
    }

    @Test
    @SuppressWarnings("deprecation")
    public void onlyMatchingPackageWithHigherCodeAndSameSigningCertificateCanInstall() throws IOException, PackageManager.NameNotFoundException {
        ArtemisUpdates.Release release = ArtemisUpdates.parseManifest("v0.2.4", ArtemisUpdates.Source.CNB, HASH + "  " + APK);
        Context context = mock(Context.class);
        PackageManager manager = mock(PackageManager.class);
        when(context.getPackageName()).thenReturn(ArtemisUpdates.PACKAGE_NAME);
        when(context.getPackageManager()).thenReturn(manager);
        Signature currentSignature = new Signature(new byte[]{1, 2, 3});
        PackageInfo installed = new PackageInfo();
        installed.packageName = ArtemisUpdates.PACKAGE_NAME;
        installed.versionCode = 85;
        installed.signingInfo = mock(SigningInfo.class);
        when(installed.signingInfo.getApkContentsSigners()).thenReturn(new Signature[]{currentSignature});
        when(manager.getPackageInfo(ArtemisUpdates.PACKAGE_NAME, PackageManager.GET_SIGNING_CERTIFICATES)).thenReturn(installed);
        PackageInfo candidate = new PackageInfo();
        candidate.packageName = ArtemisUpdates.PACKAGE_NAME;
        candidate.versionName = "20.2.6.17";
        candidate.versionCode = 86;
        candidate.signingInfo = mock(SigningInfo.class);
        when(candidate.signingInfo.getApkContentsSigners()).thenReturn(new Signature[]{new Signature(new byte[]{1, 2, 3})});
        File apk = new File("update.apk").getAbsoluteFile();
        when(manager.getPackageArchiveInfo(apk.getPath(), PackageManager.GET_SIGNING_CERTIFICATES)).thenReturn(candidate);

        ArtemisUpdates.verifyInstalledPackage(context, release, apk);
        candidate.versionCode = 85;
        assertThrows(ArtemisUpdates.InvalidUpgradeException.class, () -> ArtemisUpdates.verifyInstalledPackage(context, release, apk));
        candidate.versionCode = 86;
        when(candidate.signingInfo.getApkContentsSigners()).thenReturn(new Signature[]{new Signature(new byte[]{4})});
        assertThrows(ArtemisUpdates.InvalidUpgradeException.class, () -> ArtemisUpdates.verifyInstalledPackage(context, release, apk));
        when(candidate.signingInfo.getApkContentsSigners()).thenReturn(new Signature[]{currentSignature});
        candidate.packageName = "example.unrelated";
        assertThrows(ArtemisUpdates.InvalidUpgradeException.class, () -> ArtemisUpdates.verifyInstalledPackage(context, release, apk));
    }
}
