package com.limelight.nvstream;

import android.content.Context;
import android.util.Base64;

import androidx.test.core.app.ApplicationProvider;

import com.limelight.LoopbackHttpServer;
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
    @Test
    public void testHttpsOriginHostBoundaries() {
        String label = new String(new char[63]).replace('\0', 'a');
        String longHost = label + "." + label + "." + label + ".";
        String lastLabel = new String(new char[61]).replace('\0', 'b');
        for (String valid : new String[]{
                "https://A-1.example", "https://localhost", "https://1.example", "https://a.1a",
                "https://0.0.0.0", "https://255.255.255.255:65535", "https://[::1]:1",
                "https://" + longHost + lastLabel
        }) {
            assertTrue(valid, ApolloRouteStore.isValidServerOrigin(valid));
        }
        for (String invalid : new String[]{
                "https://a..b.com", "https://.example.com", "https://example.com.",
                "https://-a.example", "https://a-.example", "https://a_b.example", "https://é.example",
                "https://a.1", "https://123", "https://203.0.113.256", "https://999.1.2.3",
                "https://203.0.113.01", "https://[::ffff:203.0.113.1]", "https://[::ffff:cb00:7101]",
                "https://[::1%25zone]", "https://example.com/.", "https://example.com:",
                "https://" + label + "a.example", "https://" + longHost + lastLabel + "b"
        }) {
            assertFalse(invalid, ApolloRouteStore.isValidServerOrigin(invalid));
        }
    }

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
                "audesk://pair?v=2&server=https://audesk.example.com/prefix&host=0123456789abcdef&cert=" + cert + "&code=" + code,
                "audesk://pair?v=2&server=https://audesk.example.com&host=short&cert=" + cert + "&code=" + code,
                "audesk://pair?v=2&server=https://audesk.example.com&host=0123456789abcdef&cert=deadbeef&code=" + code,
                "audesk://pair?v=2&server=https://audesk.example.com&host=0123456789abcdef&cert=" + cert + "&code=short"
        };
        assertFalse(ApolloRouteStore.isValidServerOrigin("https://audesk.example.com/subpath"));
        assertFalse(ApolloRouteStore.isValidServerOrigin("https://audesk.example.com?"));
        assertFalse(ApolloRouteStore.isValidServerOrigin("https://audesk.example.com#"));
        assertTrue(ApolloRouteStore.isValidServerOrigin("https://audesk.example.com/"));
        assertTrue(ApolloRouteStore.isValidServerOrigin("https://audesk.example.com"));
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
                47989, 0, "203.0.113.10", "2001:db8::10", 1700000000L);
        Profile p2 = new Profile("https://vps1.example.com", "fedcba9876543210", "Office-PC", repeatHex("cd", 32),
                47989, 100, "203.0.113.10", "", 1700000100L);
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
        assertEquals(48089, ApolloRouteStore.findByCertSha256(p2.apolloCertSha256).getRelayAddress(false).port);
        assertEquals("[2001:db8::10]:47989", found.getRelayAddress(true).toString());
        assertEquals("203.0.113.10:47989", found.getRelayAddress(false).toString());

        // Dynamic relay endpoint update persists cleanly AND empty string clears withdrawn IPv6 (#28).
        JSONObject update = new JSONObject().put("apollo_http_port", 47989).put("relay_port_offset", 100)
                .put("relay_ipv4", "203.0.113.99").put("relay_ipv6", "2001:db8::99");
        ApolloRouteStore.updateRelayEndpoints(found, update);
        ApolloRouteStore.clearCacheForTest();
        Profile refreshed = ApolloRouteStore.findByCert(cert);
        assertNotNull(refreshed);
        assertEquals(100, refreshed.getRelayPortOffset());
        assertEquals("[2001:db8::99]:48089", refreshed.getRelayAddress(true).toString());
        assertEquals("203.0.113.99:48089", refreshed.getRelayAddress(false).toString());

        ApolloRouteStore.updateRelayEndpoints(refreshed, update.put("relay_ipv6", ""));
        ApolloRouteStore.clearCacheForTest();
        Profile clearedV6 = ApolloRouteStore.findByCert(cert);
        assertNotNull(clearedV6);
        assertNull(clearedV6.getRelayAddress(true));

        // Legacy profile JSON missing pending_pc_add & apollo_uuid defaults to pendingPcAdd=true (#13).
        JSONObject legacyJson = new JSONObject();
        legacyJson.put("server_url", "https://vps3.example.com");
        legacyJson.put("host_id", "1122334455667788");
        legacyJson.put("host_name", "Legacy-PC");
        legacyJson.put("apollo_cert_sha256", repeatHex("ee", 32));
        Profile parsedLegacy = Profile.fromJson(legacyJson);
        assertNotNull(parsedLegacy);
        assertTrue("Upgraded legacy profile without apollo_uuid must default to pendingPcAdd=true", parsedLegacy.pendingPcAdd);

        assertTrue(ApolloRouteStore.removeProfile(context, fp));
        assertFalse(ApolloRouteSelector.appliesTo(cert));
    }

    @Test
    public void audeskV2SignatureMatchesCanonicalPayloadAndVerifiesWithClientCert() throws Exception {
        LimelightCryptoProvider identity = PlatformBinding.getCryptoProvider(context);
        byte[] body = "{\"ipv4\":\"192.168.50.2\"}".getBytes(StandardCharsets.UTF_8);
        HttpUrl url = HttpUrl.parse("https://audesk.example.com/api/v2/hosts/0123456789abcdef/lan");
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
        assertTrue(new String(canonical, StandardCharsets.UTF_8).startsWith("audesk-v2\nPOST\n/api/v2/hosts/0123456789abcdef/lan\n"));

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
                    resp.put("apollo_http_port", 47989);
                    resp.put("relay_port_offset", 0);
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
            assertEquals("203.0.113.55:47989", bound.getRelayAddress(false).toString());
            assertEquals("[2001:db8::55]:47989", bound.getRelayAddress(true).toString());
            assertNotNull(ApolloRouteStore.findByCertSha256(hostCert));
            assertTrue("Newly claimed host must be marked pendingPcAdd until registered in Moonlight DB (#13)", bound.pendingPcAdd);
            assertFalse("Newly claimed host must not claim apolloPaired before PIN pairing (#01)", bound.apolloPaired);
        }
    }

    @Test
    public void hostNameRefreshPreservesLifecycleAndIgnoresAbsentOrUnchangedNames() throws Exception {
        String cert = repeatHex("ab", 32);
        Profile original = new Profile("https://audesk.example.com", "0123456789abcdef",
                "Lab-PC (Sandbox)", cert, 47989, 0, "", "", 1, "test-uuid", true, true);
        ApolloRouteStore.saveProfile(context, original);

        ApolloRouteStore.updateHostName(original, new JSONObject());
        ApolloRouteStore.updateHostName(original, new JSONObject().put("host_name", JSONObject.NULL));
        ApolloRouteStore.updateHostName(original, new JSONObject().put("host_name", " "));
        ApolloRouteStore.updateHostName(original, new JSONObject().put("host_name", "Lab-PC (Sandbox)"));
        assertSame(original, ApolloRouteStore.findByCertSha256(cert));

        ApolloRouteStore.updateHostName(original, new JSONObject().put("host_name", " Lab-PC "));
        ApolloRouteStore.clearCacheForTest();
        Profile refreshed = ApolloRouteStore.findByCertSha256(cert);
        assertEquals("Lab-PC", refreshed.hostName);
        assertEquals("test-uuid", refreshed.apolloUuid);
        assertTrue(refreshed.pendingPcAdd);
        assertTrue(refreshed.apolloPaired);
        assertEquals(original.relayPortOffset, refreshed.relayPortOffset);

        ApolloRouteStore.removeProfile(context, cert);
        ApolloRouteStore.updateHostName(original, new JSONObject().put("host_name", "Ignored"));
        assertNull(ApolloRouteStore.findByCertSha256(cert));
    }

    @Test
    public void reclaimUpdatesNameAndPreservesItWhenOlderVpsResponseOmitsName() throws Exception {
        LimelightCryptoProvider identity = PlatformBinding.getCryptoProvider(context);
        String fingerprint = repeatHex("ab", 32);
        String origin = "https://audesk.example.com";
        String hostId = "0123456789abcdef";
        Profile original = new Profile(origin, hostId, "Lab-PC (Sandbox)", fingerprint,
                47989, 0, "", "", 1, "test-uuid", false, true);
        ApolloRouteStore.saveProfile(context, original);
        String pairUri = "audesk://pair?v=2&server=https%3A%2F%2Faudesk.example.com&host=" + hostId +
                "&name=Lab-PC+%28Sandbox%29&cert=" + fingerprint + "&code=" + "A".repeat(43);
        AtomicReference<String> response = new AtomicReference<>();
        try (LoopbackHttpServer server = new LoopbackHttpServer(
                new ServerSocket(0, 1, InetAddress.getByName("127.0.0.1")), response::get)) {
            String localOrigin = "http://127.0.0.1:" + server.port();
            JSONObject payload = new JSONObject().put("host_id", hostId).put("apollo_cert_sha256", fingerprint);
            response.set(payload.put("host_name", "Lab-PC").toString());
            assertEquals("Lab-PC", ApolloRouteStore.claimPairUri(context, pairUri, "Client", identity, localOrigin).hostName);

            payload.remove("host_name");
            response.set(payload.toString());
            Profile reclaimed = ApolloRouteStore.claimPairUri(context, pairUri, "Client", identity, localOrigin);
            assertEquals("Lab-PC", reclaimed.hostName);
            assertEquals("test-uuid", reclaimed.apolloUuid);
            assertFalse(reclaimed.pendingPcAdd);
            assertTrue(reclaimed.apolloPaired);
        }
    }

    /**
     * Cross-language integration test (#37):
     * Launches the REAL Go audesk-server binary/source in this monorepo, enrolls a host, mints a pair code,
     * has Java ApolloRouteStore.claimPairUri + buildSignedRequest sign real HTTP requests with AndroidCryptoProvider,
     * and verifies Go's protocol.VerifyRequest accepts valid Java signatures on /pair/claim and /lan
     * while rejecting a tampered signature with HTTP 401.
     */
    @Test
    public void crossLanguageJavaSignedRequestsVerifiedByRealGoServer() throws Exception {
        java.io.File repoRoot = locateMonorepoRoot();
        java.io.File goExe = locateGoExecutable(repoRoot);
        org.junit.Assume.assumeTrue("Go toolchain and AuDesk monorepo required for cross-language test",
                repoRoot != null && goExe != null);

        java.io.File tmpData = java.nio.file.Files.createTempDirectory("audesk-xlang-").toFile();
        java.io.File serverBin = new java.io.File(tmpData, isWindows() ? "audesk-server-test.exe" : "audesk-server-test");

        try {
            Process buildProc = new ProcessBuilder(
                    goExe.getAbsolutePath(), "test", "-c", "-o", serverBin.getAbsolutePath(), "./server/api"
            ).directory(repoRoot).redirectErrorStream(true).start();
            String buildOut = readAllText(buildProc.getInputStream());
            assertEquals("Go API fixture build failed: " + buildOut, 0, buildProc.waitFor());

            for (String origin : new String[]{"https://203.0.113.10", "https://203.0.113.10:8443",
                    "https://[2001:db8::1]", "https://[2001:db8::1]:8443"}) {
                java.io.File stateDir = java.nio.file.Files.createTempDirectory(tmpData.toPath(), "state-").toFile();
                verifyJavaSignedRequests(serverBin, stateDir, origin);
            }
        } finally {
            deleteRecursively(tmpData);
        }
    }

    private void verifyJavaSignedRequests(java.io.File serverBin, java.io.File stateDir,
                                          String origin) throws Exception {
        int httpPort = findFreeTcpPort();
        String enrollToken = "xlang-enroll-token-9876543210";
        ProcessBuilder pb = new ProcessBuilder(serverBin.getAbsolutePath(),
                "-test.run=^TestAndroidControlPlaneFixture$");
        pb.environment().put("AUDESK_ANDROID_TEST_PORT", Integer.toString(httpPort));
        pb.environment().put("AUDESK_ANDROID_TEST_DIR", stateDir.getAbsolutePath());
        pb.environment().put("AUDESK_ANDROID_TEST_TOKEN", enrollToken);
        pb.environment().put("AUDESK_ANDROID_TEST_ORIGIN", origin);
        pb.redirectErrorStream(true);
        Process serverProc = pb.start();
        try {
            String baseUrl = "http://127.0.0.1:" + httpPort;
            okhttp3.OkHttpClient http = new okhttp3.OkHttpClient.Builder()
                    .proxy(java.net.Proxy.NO_PROXY)
                    .connectTimeout(3, java.util.concurrent.TimeUnit.SECONDS)
                    .readTimeout(5, java.util.concurrent.TimeUnit.SECONDS)
                    .build();

            // Wait for Go server /healthz to come up.
            boolean healthy = false;
            for (int i = 0; i < 40; i++) {
                try (okhttp3.Response r = http.newCall(new Request.Builder().url(baseUrl + "/healthz").get().build()).execute()) {
                    if (r.isSuccessful()) {
                        healthy = true;
                        break;
                    }
                } catch (IOException ignored) {
                }
                Thread.sleep(100);
            }
            assertTrue("Real Go audesk-server did not become healthy", healthy);

            // 1. Enroll a host against real Go server.
            String hostCert = repeatHex("7a", 32);
            JSONObject enrollBody = new JSONObject();
            enrollBody.put("name", "XLang-PC");
            enrollBody.put("apollo_cert_sha256", hostCert);
            byte[] wgKey = new byte[32];
            wgKey[0] = 42;
            enrollBody.put("wg_public_key", Base64.encodeToString(wgKey, Base64.NO_WRAP));
            okhttp3.MediaType jsonType = okhttp3.MediaType.parse("application/json; charset=utf-8");
            String hostId;
            String hostToken;
            try (okhttp3.Response r = http.newCall(new Request.Builder()
                    .url(baseUrl + "/api/v2/hosts/enroll")
                    .header("Authorization", "Bearer " + enrollToken)
                    .post(okhttp3.RequestBody.create(enrollBody.toString().getBytes(StandardCharsets.UTF_8), jsonType))
                    .build()).execute()) {
                assertEquals(200, r.code());
                JSONObject obj = new JSONObject(r.body().string());
                hostId = obj.getString("host_id");
                hostToken = obj.getString("host_token");
            }

            // 2. Mint a real one-time pair code from Go server.
            String pairUri;
            try (okhttp3.Response r = http.newCall(new Request.Builder()
                    .url(baseUrl + "/api/v2/hosts/" + hostId + "/pair-codes")
                    .header("Authorization", "Bearer " + hostToken)
                    .post(okhttp3.RequestBody.create("{\"ttl_seconds\":120}".getBytes(StandardCharsets.UTF_8), jsonType))
                    .build()).execute()) {
                assertEquals(200, r.code());
                JSONObject obj = new JSONObject(r.body().string());
                pairUri = obj.getString("pair_uri");
            }

            // 3. Java ApolloRouteStore.claimPairUri signs with AndroidCryptoProvider RSA key -> verified by REAL Go server!
            assertTrue(ApolloRouteStore.isValidServerOrigin(origin));
            PairInvite invite = ApolloRouteStore.parsePairUri(pairUri);
            assertEquals(origin, invite.serverUrl);
            LimelightCryptoProvider identity = PlatformBinding.getCryptoProvider(context);
            Profile claimed = ApolloRouteStore.claimPairUri(context, pairUri, "Android-XLang", identity, baseUrl);
            assertEquals(origin, claimed.serverUrl);
            assertEquals(hostId, claimed.hostId);
            assertEquals(hostCert, claimed.apolloCertSha256);

            // 4. Java signed GET /lan -> verified by REAL Go server!
            String lanPath = "/api/v2/hosts/" + hostId + "/lan";
            HttpUrl lanUrl = HttpUrl.parse(claimed.serverUrl + lanPath);
            assertNotNull(lanUrl);
            assertTrue(lanUrl.isHttps());
            assertEquals(origin.endsWith(":8443") ? 8443 : 443, lanUrl.port());
            assertEquals(origin.contains("[") ? "2001:db8::1" : "203.0.113.10", lanUrl.host());
            assertEquals(lanPath, lanUrl.encodedPath());
            Request signed = ApolloRouteStore.buildSignedRequest(lanUrl, "GET", new byte[0], identity, true);
            // Send the already signed path to the local Go API without dialing documentation addresses.
            Request lanReq = signed.newBuilder().url(lanUrl.newBuilder().scheme("http")
                    .host("127.0.0.1").port(httpPort).build()).build();
            try (okhttp3.Response r = http.newCall(lanReq).execute()) {
                assertEquals("Go server rejected Java signed GET /lan", 200, r.code());
                JSONObject lanJson = new JSONObject(r.body().string());
                assertEquals(0, lanJson.getInt("relay_port_offset"));
                assertEquals(47989, lanJson.getInt("apollo_http_port"));
            }

            // A byte-for-byte signed request may be used only once.
            try (okhttp3.Response replay = http.newCall(lanReq).execute()) {
                assertEquals(401, replay.code());
            }

            Request tampered = lanReq.newBuilder()
                    .header(ApolloRouteStore.HEADER_SIGNATURE, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
                    .build();
            try (okhttp3.Response r = http.newCall(tampered).execute()) {
                assertEquals(401, r.code());
            }
        } finally {
            serverProc.destroyForcibly();
            serverProc.waitFor(3, java.util.concurrent.TimeUnit.SECONDS);
        }
    }

    private static java.io.File locateMonorepoRoot() {
        java.io.File cur = new java.io.File(System.getProperty("user.dir", ".")).getAbsoluteFile();
        for (int i = 0; i < 6 && cur != null; i++) {
            if (new java.io.File(cur, "go.mod").isFile() && new java.io.File(cur, "server/cmd/audesk-server/main.go").isFile()) {
                return cur;
            }
            cur = cur.getParentFile();
        }
        return null;
    }

    private static java.io.File locateGoExecutable(java.io.File repoRoot) {
        if (repoRoot != null) {
            java.io.File workspaceGo = new java.io.File(repoRoot.getParentFile(), "build-tools/go/bin/" + (isWindows() ? "go.exe" : "go"));
            if (workspaceGo.isFile()) return workspaceGo;
        }
        String pathEnv = System.getenv("PATH");
        if (pathEnv != null) {
            for (String dir : pathEnv.split(java.io.File.pathSeparator)) {
                java.io.File cand = new java.io.File(dir, isWindows() ? "go.exe" : "go");
                if (cand.isFile()) return cand;
            }
        }
        return null;
    }

    private static boolean isWindows() {
        return System.getProperty("os.name", "").toLowerCase(Locale.ROOT).contains("win");
    }

    private static int findFreeTcpPort() throws IOException {
        try (ServerSocket ss = new ServerSocket(0, 1, InetAddress.getByName("127.0.0.1"))) {
            return ss.getLocalPort();
        }
    }

    private static String readAllText(java.io.InputStream in) throws IOException {
        byte[] buf = in.readAllBytes();
        return new String(buf, StandardCharsets.UTF_8);
    }

    private static void deleteRecursively(java.io.File f) {
        if (f == null || !f.exists()) return;
        java.io.File[] children = f.listFiles();
        if (children != null) {
            for (java.io.File c : children) deleteRecursively(c);
        }
        f.delete();
    }

    private static String repeatHex(String pair, int count) {
        StringBuilder sb = new StringBuilder(pair.length() * count);
        for (int i = 0; i < count; i++) sb.append(pair);
        return sb.toString();
    }
}
