package com.limelight.nvstream.http;

import android.content.Context;

import androidx.test.core.app.ApplicationProvider;

import com.limelight.binding.PlatformBinding;
import com.limelight.nvstream.ApolloRouteStore;

import org.junit.Test;
import org.junit.runner.RunWith;
import org.robolectric.RobolectricTestRunner;
import org.robolectric.annotation.Config;

import java.nio.charset.StandardCharsets;
import java.security.cert.X509Certificate;
import java.util.Locale;

import static org.junit.Assert.*;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.ArgumentMatchers.anyBoolean;
import static org.mockito.ArgumentMatchers.anyString;
import static org.mockito.Mockito.*;

@RunWith(RobolectricTestRunner.class)
@Config(sdk = 33, shadows = {com.limelight.shadows.ShadowMoonBridge.class,
        com.limelight.shadows.ShadowGameManager.class})
public class PairingManagerPinningTest {

    @Test
    public void pairingManagerAbortsImmediatelyOnMismatchedHostCertFingerprint() throws Exception {
        Context context = ApplicationProvider.getApplicationContext();
        LimelightCryptoProvider crypto = PlatformBinding.getCryptoProvider(context);
        X509Certificate actualCert = crypto.getClientCertificate();
        String pemHex = toHex(ApolloRouteStore.certificateToPem(actualCert).getBytes(StandardCharsets.UTF_8));
        String wrongExpectedFp = "00".repeat(32);

        NvHTTP mockHttp = mock(NvHTTP.class);
        when(mockHttp.getServerMajorVersion(anyString())).thenReturn(7);
        when(mockHttp.executePairingCommand(anyString(), anyBoolean()))
                .thenReturn("<root status_code=\"200\"><paired>1</paired><plaincert>" + pemHex + "</plaincert></root>");

        PairingManager pm = new PairingManager(mockHttp, crypto);
        pm.setExpectedCertSha256(wrongExpectedFp);
        PairingManager.PairState state = pm.pair("<root><appversion>7.1.431.0</appversion></root>", "1234", null);

        assertEquals(PairingManager.PairState.FAILED, state);
        assertTrue("Expected certMismatch flag when server cert does not match QR fingerprint (#12)", pm.isCertMismatch());
        assertNull("Mismatched host certificate must NOT be saved", pm.getPairedCert());
        verify(mockHttp, never()).setServerCert(any());
        verify(mockHttp, times(1)).unpair();
    }

    private static String toHex(byte[] bytes) {
        StringBuilder sb = new StringBuilder(bytes.length * 2);
        for (byte b : bytes) sb.append(String.format(Locale.ROOT, "%02x", b & 0xff));
        return sb.toString();
    }
}
