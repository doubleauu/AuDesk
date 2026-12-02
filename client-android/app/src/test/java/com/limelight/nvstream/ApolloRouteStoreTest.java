package com.limelight.nvstream;

import android.content.Context;
import android.util.Base64;

import androidx.test.core.app.ApplicationProvider;

import com.limelight.binding.PlatformBinding;
import com.limelight.nvstream.ApolloRouteStore.PairInvite;
import com.limelight.nvstream.ApolloRouteStore.Profile;
import com.limelight.nvstream.http.LimelightCryptoProvider;

import org.json.JSONObject;
import org.junit.After;
import org.junit.Before;
import org.junit.Test;
import org.junit.runner.RunWith;
import org.robolectric.RobolectricTestRunner;
import org.robolectric.annotation.Config;

import java.io.BufferedReader;
import java.io.IOException;
import java.io.InputStreamReader;
import java.io.OutputStream;
import java.net.InetAddress;
import java.net.ServerSocket;
import java.net.Socket;
import java.nio.charset.StandardCharsets;
import java.security.Signature;
import java.security.cert.X509Certificate;
import java.util.HashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.concurrent.atomic.AtomicReference;

import okhttp3.HttpUrl;
import okhttp3.Request;

import static org.junit.Assert.*;

@RunWith(RobolectricTestRunner.class)
@Config(sdk = 33, shadows = {com.limelight.shadows.ShadowMoonBridge.class,
        com.limelight.shadows.ShadowGameManager.class})
public class ApolloRouteStoreTest {
    private Context context;

    @Before
    public void setUp() {
        context = ApplicationProvider.getApplicationContext();
        context.getSharedPreferences("audesk_route_profiles_v2", Context.MODE_PRIVATE).edit().clear().commit();
        ApolloRouteStore.clearCacheForTest();
        ApolloRouteStore.init(context);
    }

    @After
    public void tearDown() {
        context.getSharedPreferences("audesk_route_profiles_v2", Context.MODE_PRIVATE).edit().clear().commit();
        ApolloRouteStore.clearCacheForTest();
    }

    @Test
    public void pairUriParsesValidAndRejectsMalformedInputs() throws Exception {
        String cert = repeatHex("ab", 32);
        String code = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdef0123456789_";
        String uri = "audesk://pair?v=2&server=https%3A%2F%2Faudesk.example.com%2F&host=0123456789abcdef&name=Gaming+PC&cert=" + cert + "&code=" + code;
        PairInvite invite = ApolloRouteStore.parsePairUri(uri);
        assertEquals("https://audesk.example.com", invite.serverUrl);
        assertEquals("0123456789abcdef", invite.hostId);
        assertEquals("Gaming PC", invite.hostName);
        assertEquals(cert, invite.apolloCertSha256);
        assertEquals(code, invite.pairCode);

        String[] badInputs = new String[]{
                "",
                "https://audesk.example.com",
                "audesk://pair?v=1&server=https://audesk.example.com&host=0123456789abcdef&cert=" + cert + "&code=" + code,
                "audesk://pair?v=2&server=http://insecure.example.com&host=0123456789abcdef&cert=" + cert + "&code=" + code,
                "audesk://pair?v=2&server=https://audesk.example.com&host=short&cert=" + cert + "&code=" + code,
                "audesk://pair?v=2&server=https://audesk.example.com&host=0123456789abcdef&cert=deadbeef&code=" + code,
                "audesk://pair?v=2&server=https://audesk.example.com&host=0123456789abcdef&cert=" + cert + "&code=short"
        };
        for (String bad : badInputs) {
            try {
                ApolloRouteStore.parsePairUri(bad);
                fail("Expected invalid pair URI to fail: " + bad);
            } catch (IOException expected) {
                // expected
            }
        }
    }

    @Test
    public void runtimeMultiHostStoreDrivesSelectorWithoutBuildConfigSecrets() throws Exception {
        LimelightCryptoProvider identity = PlatformBinding.getCryptoProvider(context);
        X509Certificate cert = identity.getClientCertificate();
        String fp = ApolloRouteStore.certificateSha256(cert);

        assertFalse(ApolloRouteStore.hasAnyProfile(context));
        assertFalse(ApolloRouteSelector.appliesTo(cert));

        Profile p1 = new Profile("https://vps1.example.com", "0123456789abcdef", "Dorm-PC", fp,
                3478, 3479, "203.0.113.10", "2001:db8::10", 1700000000L);
        Profile p2 = new Profile("https://vps2.example.com", "fedcba9876543210", "Office-PC", repeatHex("cd", 32),
                3478, 3479, "198.51.100.20", "", 1700000100L);
        ApolloRouteStore.saveProfile(context, p1);
        ApolloRouteStore.saveProfile(context, p2);

        // Reload from SharedPreferences to verify persistence.
        ApolloRouteStore.clearCacheForTest();
        List<Profile> loaded = ApolloRouteStore.listProfiles(context);
        assertEquals(2, loaded.size());
        assertTrue(ApolloRouteSelector.isConfigured());
        assertTrue(ApolloRouteSelector.appliesTo(cert));

        Profile found = ApolloRouteStore.findByCert(cert);
        assertNotNull(found);
        assertEquals("stun:vps1.example.com:3478", found.getStunUrl());
        assertEquals("[2001:db8::10]:3479", found.getRelayTarget(true));
        assertEquals("203.0.113.10:3479", found.getRelayTarget(false));

        // Dynamic relay endpoint update persists cleanly.
        ApolloRouteStore.updateRelayEndpoints(fp, 3488, 3489, "203.0.113.99", "2001:db8::99");
        ApolloRouteStore.clearCacheForTest();
        Profile refreshed = ApolloRouteStore.findByCert(cert);
        assertNotNull(refreshed);
        assertEquals("stun:vps1.example.com:3488", refreshed.getStunUrl());
        assertEquals("[2001:db8::99]:3489", refreshed.getRelayTarget(true));
        assertEquals("203.0.113.99:3489", refreshed.getRelayTarget(false));

        assertTrue(ApolloRouteStore.removeProfile(context, fp));
        assertFalse(ApolloRouteSelector.appliesTo(cert));
    }

    @Test
    public void audeskV2SignatureMatchesCanonicalPayloadAndVerifiesWithClientCert() throws Exception {
        LimelightCryptoProvider identity = PlatformBinding.getCryptoProvider(context);
        byte[] body = "{\"mode\":\"relay\"}".getBytes(StandardCharsets.UTF_8);
        HttpUrl url = HttpUrl.parse("https://audesk.example.com/api/v2/hosts/0123456789abcdef/sessions");
        assertNotNull(url);

        Request req = ApolloRouteStore.buildSignedRequest(url, "POST", body, identity, true);
        String clientHeader = req.header(ApolloRouteStore.HEADER_CLIENT);
        String timeHeader = req.header(ApolloRouteStore.HEADER_TIME);
        String nonceHeader = req.header(ApolloRouteStore.HEADER_NONCE);
        String sigHeader = req.header(ApolloRouteStore.HEADER_SIGNATURE);
        assertEquals(ApolloRouteStore.certificateSha256(identity.getClientCertificate()), clientHeader);
        assertNotNull(timeHeader);
        assertNotNull(nonceHeader);
        assertNotNull(sigHeader);

        byte[] canonical = ApolloRouteStore.canonicalV2SigningPayload("POST", url.encodedPath(), timeHeader, nonceHeader, body);
        assertTrue(new String(canonical, StandardCharsets.UTF_8).startsWith("audesk-v2\nPOST\n/api/v2/hosts/0123456789abcdef/sessions\n"));

        Signature verifier = Signature.getInstance("SHA256withRSA");
        verifier.initVerify(identity.getClientCertificate().getPublicKey());
        verifier.update(canonical);
        byte[] sigBytes = Base64.decode(sigHeader, Base64.URL_SAFE | Base64.NO_WRAP | Base64.NO_PADDING);
        assertTrue(verifier.verify(sigBytes));
    }

    @Test
    public void claimPairUriSendsProofOfPossessionAndPersistsProfile() throws Exception {
        LimelightCryptoProvider identity = PlatformBinding.getCryptoProvider(context);
        String hostCert = repeatHex("ef", 32);
        String pairCode = "0123456789abcdefABCDEF_-0123456789abcdef123";
        AtomicReference<String> receivedSig = new AtomicReference<>();
        AtomicReference<String> receivedPath = new AtomicReference<>();

        try (ServerSocket server = new ServerSocket(0, 1, InetAddress.getByName("127.0.0.1"))) {
            int port = server.getLocalPort();
            Thread t = new Thread(() -> {
                try (Socket s = server.accept()) {
                    BufferedReader reader = new BufferedReader(new InputStreamReader(s.getInputStream(), StandardCharsets.UTF_8));
                    String reqLine = reader.readLine();
                    if (reqLine != null) {
                        String[] parts = reqLine.split(" ");
                        if (parts.length >= 2) receivedPath.set(parts[1]);
                    }
                    Map<String, String> headers = new HashMap<>();
                    String line;
                    int contentLen = 0;
                    while ((line = reader.readLine()) != null && !line.isEmpty()) {
                        int idx = line.indexOf(':');
                        if (idx > 0) {
                            String k = line.substring(0, idx).trim().toLowerCase(Locale.ROOT);
                            String v = line.substring(idx + 1).trim();
                            headers.put(k, v);
                            if ("content-length".equals(k)) contentLen = Integer.parseInt(v);
                        }
                    }
                    char[] bodyChars = new char[contentLen];
                    int read = 0;
                    while (read < contentLen) {
                        int n = reader.read(bodyChars, read, contentLen - read);
                        if (n < 0) break;
                        read += n;
                    }
                    receivedSig.set(headers.get("x-audesk-signature"));

                    JSONObject reqJson = new JSONObject(new String(bodyChars, 0, read));
                    assertEquals(pairCode, reqJson.getString("pair_code"));
                    assertTrue(reqJson.getString("client_cert_pem").contains("BEGIN CERTIFICATE"));

                    JSONObject resp = new JSONObject();
                    resp.put("host_id", "0123456789abcdef");
                    resp.put("host_name", "Lab-PC");
                    resp.put("apollo_cert_sha256", hostCert);
                    resp.put("client_cert_sha256", ApolloRouteStore.certificateSha256(identity.getClientCertificate()));
                    resp.put("stun_port", 3478);
                    resp.put("relay_port", 3479);
                    resp.put("relay_ipv4", "203.0.113.55");
                    resp.put("relay_ipv6", "2001:db8::55");

                    byte[] payload = resp.toString().getBytes(StandardCharsets.UTF_8);
                    OutputStream out = s.getOutputStream();
                    out.write(("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: "
                            + payload.length + "\r\nConnection: close\r\n\r\n").getBytes(StandardCharsets.US_ASCII));
                    out.write(payload);
                    out.flush();
                } catch (Exception ignored) {
                }
            });
            t.start();

            String pairUri = "audesk://pair?v=2&server=https%3A%2F%2Faudesk.example.com&host=0123456789abcdef&name=Lab-PC&cert="
                    + hostCert + "&code=" + pairCode;
            Profile bound = ApolloRouteStore.claimPairUri(context, pairUri, "XiaoMi-Pad", identity, "http://127.0.0.1:" + port);
            t.join(3000);

            assertEquals("/api/v2/pair/claim", receivedPath.get());
            assertNotNull(receivedSig.get());
            assertEquals("Lab-PC", bound.hostName);
            assertEquals("203.0.113.55:3479", bound.getRelayTarget(false));
            assertEquals("[2001:db8::55]:3479", bound.getRelayTarget(true));
            assertNotNull(ApolloRouteStore.findByCertSha256(hostCert));
        }
    }

    private static String repeatHex(String pair, int count) {
        StringBuilder sb = new StringBuilder(pair.length() * count);
        for (int i = 0; i < count; i++) sb.append(pair);
        return sb.toString();
    }
}
