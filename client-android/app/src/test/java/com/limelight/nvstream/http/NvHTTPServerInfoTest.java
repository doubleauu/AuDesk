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
import javax.net.ssl.SSLServerSocket;
import javax.net.ssl.TrustManagerFactory;

import static org.junit.Assert.*;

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

            NvHTTP unpinned = new NvHTTP(address, tlsPort, "test-client", null, identity);
            assertFalse(unpinned.getComputerDetails(true).httpsServerInfoSynced);
        }
    }
}
