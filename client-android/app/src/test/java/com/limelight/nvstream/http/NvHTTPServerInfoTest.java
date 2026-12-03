package com.limelight.nvstream.http;

import androidx.test.core.app.ApplicationProvider;

import com.limelight.LoopbackHttpServer;
import com.limelight.binding.PlatformBinding;

import org.junit.Test;
import org.junit.runner.RunWith;
import org.robolectric.RobolectricTestRunner;
import org.robolectric.annotation.Config;
import org.robolectric.annotation.ConscryptMode;

import java.net.InetAddress;
import java.net.ServerSocket;
import java.security.KeyStore;
import java.security.cert.Certificate;
import java.util.concurrent.atomic.AtomicReference;

import javax.net.ssl.KeyManagerFactory;
import javax.net.ssl.SSLContext;
import javax.net.ssl.SSLHandshakeException;
import javax.net.ssl.SSLServerSocket;
import javax.net.ssl.TrustManagerFactory;

import static org.junit.Assert.*;
import static org.mockito.Mockito.doThrow;
import static org.mockito.Mockito.spy;

@RunWith(RobolectricTestRunner.class)
@Config(sdk = 33)
@ConscryptMode(ConscryptMode.Mode.OFF)
public class NvHTTPServerInfoTest {
    private static final String INFO = "<root status_code='200'><hostname>Test PC</hostname>" +
            "<uniqueid>test-pc</uniqueid><appversion>7.1.431.0</appversion><state>SUNSHINE_SERVER_FREE</state>";
    private static final String PAIRED = "<PairStatus>1</PairStatus></root>";
    private static final String VDISPLAY = "<VirtualDisplayCapable>true</VirtualDisplayCapable>" +
            "<VirtualDisplayDriverReady>true</VirtualDisplayDriverReady>";

    @Test
    public void advertisedHttpsPortMapsExactlyOnceAndRejectsOverflow() throws Exception {
        LimelightCryptoProvider identity = PlatformBinding.getCryptoProvider(ApplicationProvider.getApplicationContext());
        NvHTTP standard = new NvHTTP(new ComputerDetails.AddressTuple("192.0.2.10", 47989),
                47984, "client", null, identity);
        NvHTTP slotOne = new NvHTTP(new ComputerDetails.AddressTuple("192.0.2.10", 48089),
                48084, "client", null, identity, 100);
        String serverInfo = INFO + "<HttpsPort>47984</HttpsPort>" + PAIRED;
        assertEquals(47984, standard.getHttpsPort(serverInfo));
        assertEquals(48084, slotOne.getHttpsPort(serverInfo));
        assertEquals(48084, slotOne.getHttpsPort(INFO + PAIRED));
        assertEquals(48084, slotOne.getHttpsUrl(false).port());
        try {
            slotOne.getHttpsPort(INFO + "<HttpsPort>65500</HttpsPort>" + PAIRED);
            fail("Port above 65535 must fail rather than wrap");
        } catch (java.io.IOException expected) {
            assertTrue(expected.getMessage().contains("HTTPS port"));
        }
    }

    @Test
    public void rejectedClientCertificateFallsBackWithoutTrustingPlaintextPairStatus() throws Exception {
        LimelightCryptoProvider identity = PlatformBinding.getCryptoProvider(ApplicationProvider.getApplicationContext());
        try (LoopbackHttpServer http = new LoopbackHttpServer(
                new ServerSocket(0, 1, InetAddress.getByName("127.0.0.1")), () -> INFO + PAIRED)) {
            ComputerDetails.AddressTuple address = new ComputerDetails.AddressTuple("127.0.0.1", http.port());
            NvHTTP pinned = spy(new NvHTTP(address, 47984, "test-client", identity.getClientCertificate(), identity));
            doThrow(new SSLHandshakeException("Received fatal alert: bad_certificate"))
                    .when(pinned).getPairedRouteDetails();
            ComputerDetails details = pinned.getPollingRouteDetails();
            assertEquals(ComputerDetails.State.ONLINE, details.state);
            assertEquals(PairingManager.PairState.NOT_PAIRED, details.pairState);
            assertFalse(details.httpsServerInfoSynced);
        }
    }

    @Test
    public void onlyPinnedPairedHttpsMarksServerInfoSynced() throws Exception {
        LimelightCryptoProvider identity = PlatformBinding.getCryptoProvider(ApplicationProvider.getApplicationContext());
        KeyStore keys = KeyStore.getInstance(KeyStore.getDefaultType());
        keys.load(null);
        char[] password = new char[0];
        keys.setKeyEntry("test", identity.getClientPrivateKey(), password,
                new Certificate[]{identity.getClientCertificate()});
        KeyManagerFactory keyManager = KeyManagerFactory.getInstance(KeyManagerFactory.getDefaultAlgorithm());
        keyManager.init(keys, password);
        TrustManagerFactory trustManager = TrustManagerFactory.getInstance(TrustManagerFactory.getDefaultAlgorithm());
        trustManager.init(keys);
        SSLContext tls = SSLContext.getInstance("TLS", "SunJSSE");
        tls.init(keyManager.getKeyManagers(), trustManager.getTrustManagers(), null);

        InetAddress localhost = InetAddress.getByName("127.0.0.1");
        SSLServerSocket tlsSocket = (SSLServerSocket) tls.getServerSocketFactory().createServerSocket(0, 1, localhost);
        tlsSocket.setNeedClientAuth(true);
        AtomicReference<String> httpsInfo = new AtomicReference<>(INFO + VDISPLAY + PAIRED);
        try (LoopbackHttpServer https = new LoopbackHttpServer(tlsSocket, httpsInfo::get);
             LoopbackHttpServer http = new LoopbackHttpServer(new ServerSocket(0, 1, localhost), () -> INFO + PAIRED)) {
            ComputerDetails.AddressTuple address = new ComputerDetails.AddressTuple("127.0.0.1", http.port());
            int tlsPort = https.port();
            NvHTTP pinned = new NvHTTP(address, tlsPort, "test-client", identity.getClientCertificate(), identity);
            ComputerDetails synced = pinned.getComputerDetails(true);
            assertTrue(synced.httpsServerInfoSynced);
            assertTrue(new ComputerDetails(synced).httpsServerInfoSynced);
            assertTrue(synced.vDisplaySupported);
            assertTrue(synced.vDisplayDriverReady);
            assertTrue(pinned.getPairedRouteDetails().httpsServerInfoSynced);
            assertFalse(pinned.getComputerDetails(httpsInfo.get()).httpsServerInfoSynced);

            httpsInfo.set(INFO + VDISPLAY + "<PairStatus>0</PairStatus></root>");
            assertFalse(pinned.getComputerDetails(true).httpsServerInfoSynced);

            httpsInfo.set("<root status_code='401' status_message='Unpaired'/>");
            ComputerDetails fallback = pinned.getComputerDetails(true);
            assertEquals(PairingManager.PairState.PAIRED, fallback.pairState);
            assertFalse(fallback.httpsServerInfoSynced);
            assertFalse(fallback.vDisplaySupported);

            ComputerDetails unpaired = pinned.getPollingRouteDetails();
            assertEquals(ComputerDetails.State.ONLINE, unpaired.state);
            assertEquals(PairingManager.PairState.NOT_PAIRED, unpaired.pairState);
            assertFalse(unpaired.httpsServerInfoSynced);

            NvHTTP unpinned = new NvHTTP(address, tlsPort, "test-client", null, identity);
            assertEquals("test-pc", unpinned.getUnpairedRouteDetails().uuid);
            assertEquals(PairingManager.PairState.NOT_PAIRED, unpinned.getPollingRouteDetails().pairState);
            assertFalse(unpinned.getComputerDetails(true).httpsServerInfoSynced);

            // Once Apollo accepts the device again, the same pin authenticates the new pairing.
            httpsInfo.set(INFO + PAIRED);
            assertTrue(pinned.getPollingRouteDetails().httpsServerInfoSynced);
        }
    }
}
