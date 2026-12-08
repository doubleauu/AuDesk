package com.limelight.nvstream;

import android.os.Handler;
import android.os.Looper;

import com.limelight.binding.input.cursor.RemoteCursorSource;
import com.limelight.binding.input.cursor.RemoteCursorStateTracker;
import com.limelight.binding.input.cursor.SoftCursorShape;
import com.limelight.nvstream.http.LimelightCryptoProvider;

import org.json.JSONObject;
import org.junit.After;
import org.junit.Before;
import org.junit.Test;
import org.junit.runner.RunWith;
import org.robolectric.RobolectricTestRunner;
import org.robolectric.annotation.Config;
import org.robolectric.annotation.ConscryptMode;

import java.io.IOException;
import java.math.BigInteger;
import java.net.InetAddress;
import java.net.ServerSocket;
import java.net.Socket;
import java.nio.charset.StandardCharsets;
import java.security.KeyPair;
import java.security.KeyPairGenerator;
import java.security.PrivateKey;
import java.security.Signature;
import java.security.cert.X509Certificate;
import java.util.ArrayList;
import java.util.Collections;
import java.util.Date;
import java.util.List;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicLong;

import okhttp3.HttpUrl;
import okhttp3.OkHttpClient;
import okio.BufferedSource;
import okio.Okio;

import static org.junit.Assert.*;
import static org.robolectric.Shadows.shadowOf;

@RunWith(RobolectricTestRunner.class)
@Config(sdk = 33)
@ConscryptMode(ConscryptMode.Mode.OFF)
public class AuDeskRelayCursorSourceTest {
    @Test
    public void onlyCursorReportsUseShortFailureBackoff() {
        assertEquals(15, AuDeskStreamReporter.retrySeconds(null, 1));
        assertEquals(2, AuDeskStreamReporter.retrySeconds("cursor", 1));
        assertEquals(5, AuDeskStreamReporter.retrySeconds("cursor", 2));
        assertEquals(15, AuDeskStreamReporter.retrySeconds("cursor", 3));
    }

    private LimelightCryptoProvider crypto;

    @Before
    public void setUp() throws Exception {
        AuDeskRelayCursorSource.clearUnsupportedCacheForTest();
        crypto = createTestCrypto();
    }

    @After
    public void tearDown() {
        AuDeskRelayCursorSource.clearUnsupportedCacheForTest();
    }

    @Test
    public void routeEligibilityAllowsOnlyRelaySteps() {
        assertTrue(AuDeskRelayCursorSource.isEligibleRoute(ApolloRouteSelector.RouteStep.RELAY_IPV4));
        assertTrue(AuDeskRelayCursorSource.isEligibleRoute(ApolloRouteSelector.RouteStep.RELAY_IPV6));
        assertFalse(AuDeskRelayCursorSource.isEligibleRoute(ApolloRouteSelector.RouteStep.P2P));
        assertFalse(AuDeskRelayCursorSource.isEligibleRoute(ApolloRouteSelector.RouteStep.DIRECT));
        assertFalse(AuDeskRelayCursorSource.isEligibleRoute(null));

        ApolloRouteStore.Profile profile = new ApolloRouteStore.Profile(
                "https://relay.example.test", "0123456789abcdef", "Host",
                "ab".repeat(32), 47989, 0, "198.51.100.1", "", 1L, "", false, true);
        assertNull(AuDeskRelayCursorSource.create(profile, ApolloRouteSelector.RouteStep.P2P, crypto, null));
        assertNull(AuDeskRelayCursorSource.create(profile, ApolloRouteSelector.RouteStep.DIRECT, crypto, null));
        assertNull(AuDeskRelayCursorSource.create(profile, null, crypto, null));
        assertNotNull(AuDeskRelayCursorSource.create(profile, ApolloRouteSelector.RouteStep.RELAY_IPV4, crypto, null));
        assertNotNull(AuDeskRelayCursorSource.create(profile, ApolloRouteSelector.RouteStep.RELAY_IPV6, crypto, null));
    }

    @Test
    public void snapshotValidationRejectsMalformedAndOverflowPayloads() throws Exception {
        assertNotNull(AuDeskRelayCursorSource.parseSnapshot(
                new JSONObject("{\"generation\":\"1\",\"seq\":\"9223372036854775807\",\"visible\":true,\"shape_id\":32513}"),
                "ep1", 100L));
        assertNotNull(AuDeskRelayCursorSource.parseSnapshot(
                new JSONObject("{\"generation\":\"1\",\"seq\":\"1\",\"visible\":true,\"shape_id\":0}"),
                "ep1", 100L));
        String[] invalid = new String[]{
                "{\"generation\":\"1\",\"seq\":\"1\",\"shape_id\":32512}", // missing visible
                "{\"generation\":\"1\",\"seq\":\"1\",\"visible\":false,\"shape_id\":0}", // unknown hidden
                "{\"generation\":\"1\",\"seq\":\"1\",\"visible\":true,\"shape_id\":32647}", // non-standard shape
                "{\"generation\":\"0\",\"seq\":\"1\",\"visible\":true,\"shape_id\":32512}", // zero gen
                "{\"generation\":\"01\",\"seq\":\"1\",\"visible\":true,\"shape_id\":32512}", // leading zero
                "{\"generation\":\"-1\",\"seq\":\"1\",\"visible\":true,\"shape_id\":32512}", // negative
                "{\"generation\":\"9223372036854775808\",\"seq\":\"1\",\"visible\":true,\"shape_id\":32512}" // overflow
        };
        for (String raw : invalid) {
            assertNull("expected rejection for " + raw,
                    AuDeskRelayCursorSource.parseSnapshot(new JSONObject(raw), "ep1", 100L));
        }
    }

    @Test
    public void happyPathDeliversSnapshotsCoalescesAndFallsBackOnHidden() throws Exception {
        List<String> pollBodies = new CopyOnWriteArrayList<>();
        List<String> streamBodies = new CopyOnWriteArrayList<>();
        AtomicInteger pollStep = new AtomicInteger();
        CountDownLatch deliveredIBeam = new CountDownLatch(1);
        CountDownLatch deliveredHidden = new CountDownLatch(1);
        CountDownLatch streamReportedWithId = new CountDownLatch(1);

        try (MiniHttpServer server = new MiniHttpServer((method, path, body) -> {
            if (path.endsWith("/clients/self/stream")) {
                streamBodies.add(body);
                if (body.contains("cursor_stream_id")) {
                    streamReportedWithId.countDown();
                }
                return new HttpReply(204, "");
            }
            if (path.endsWith("/clients/self/cursor/poll")) {
                pollBodies.add(body);
                int step = pollStep.incrementAndGet();
                if (step == 1) {
                    return new HttpReply(200, "{\"state\":\"pending\",\"after\":\"p:e1:i1\"}");
                }
                if (step == 2) {
                    return new HttpReply(200, "{\"state\":\"active\",\"after\":\"a:e1:s1:1\",\"source_epoch\":\"s1\"," +
                            "\"snapshot\":{\"generation\":\"1\",\"seq\":\"1\",\"visible\":true,\"shape_id\":32513}}");
                }
                if (step == 3) {
                    try { deliveredIBeam.await(2, TimeUnit.SECONDS); } catch (InterruptedException ignored) {}
                    return new HttpReply(204, "");
                }
                if (step == 4) {
                    return new HttpReply(200, "{\"state\":\"active\",\"after\":\"a:e1:s1:2\",\"source_epoch\":\"s1\"," +
                            "\"snapshot\":{\"generation\":\"1\",\"seq\":\"2\",\"visible\":false,\"shape_id\":32649}}");
                }
                try { deliveredHidden.await(2, TimeUnit.SECONDS); } catch (InterruptedException ignored) {}
                return new HttpReply(204, "");
            }
            return new HttpReply(404, "");
        })) {
            OkHttpClient client = new OkHttpClient.Builder().callTimeout(3, TimeUnit.SECONDS).build();
            HttpUrl streamUrl = HttpUrl.parse("http://127.0.0.1:" + server.port() + "/api/v2/hosts/0123456789abcdef/clients/self/stream");
            HttpUrl pollUrl = HttpUrl.parse("http://127.0.0.1:" + server.port() + "/api/v2/hosts/0123456789abcdef/clients/self/cursor/poll");

            try (AuDeskStreamReporter reporter = AuDeskStreamReporter.startWithEndpoint(
                    client, streamUrl, "relay_ipv4", crypto, null)) {
                AuDeskRelayCursorSource source = AuDeskRelayCursorSource.createForTest(
                        client, pollUrl, "test|happy", crypto, reporter, null, 0L, 10_000L);

                RemoteCursorStateTracker tracker = new RemoteCursorStateTracker();
                List<String> observed = Collections.synchronizedList(new ArrayList<>());
                Handler mainHandler = new Handler(Looper.getMainLooper());

                source.attach(mainHandler, new RemoteCursorSource.Listener() {
                    @Override
                    public void onSnapshot(long generation, long seq, boolean visible, int shapeId,
                                           long receivedAt, String sourceEpoch, boolean allowHide,
                                           boolean allowSamePosition) {
                        assertFalse("Relay transport must always pass allowHide=false", allowHide);
                        tracker.accept(sourceEpoch, generation, seq, visible, shapeId, receivedAt, receivedAt, allowHide, allowSamePosition);
                        observed.add(tracker.getShape().name() + ":" + tracker.isVisible());
                        if (seq == 1) {
                            deliveredIBeam.countDown();
                        }
                        if (seq == 2) {
                            deliveredHidden.countDown();
                        }
                    }

                    @Override
                    public void onUnavailable() {
                        tracker.reset();
                    }
                });

                assertTrue("stream reporter should include cursor_stream_id",
                        streamReportedWithId.await(3, TimeUnit.SECONDS));

                // Pump Robolectric main looper until both snapshots arrive.
                long deadline = System.currentTimeMillis() + 3000;
                while (System.currentTimeMillis() < deadline && deliveredHidden.getCount() > 0) {
                    shadowOf(Looper.getMainLooper()).idle();
                    Thread.sleep(15);
                }
                shadowOf(Looper.getMainLooper()).idle();
                source.detach();

                assertEquals(2, observed.size());
                assertEquals(SoftCursorShape.IBEAM.name() + ":true", observed.get(0));
                assertEquals(SoftCursorShape.ARROW.name() + ":true", observed.get(1));
                assertEquals(SoftCursorShape.ARROW, tracker.getShape());
                assertTrue(tracker.isVisible());
                assertTrue("subsequent poll must forward after cursor",
                        pollBodies.size() >= 2 && pollBodies.get(1).contains("\"after\":\"p:e1:i1\""));
            }
        }
    }

    @Test
    public void oversizedResponseOver2KiBFallsBackToUnavailable() throws Exception {
        CountDownLatch unavailable = new CountDownLatch(1);
        String huge = "{\"state\":\"active\",\"pad\":\"" + "x".repeat(3000) + "\"}";
        try (MiniHttpServer server = new MiniHttpServer((method, path, body) -> new HttpReply(200, huge))) {
            OkHttpClient client = new OkHttpClient.Builder().callTimeout(3, TimeUnit.SECONDS).build();
            HttpUrl pollUrl = HttpUrl.parse("http://127.0.0.1:" + server.port() + "/api/v2/hosts/0123456789abcdef/clients/self/cursor/poll");
            AuDeskRelayCursorSource source = AuDeskRelayCursorSource.createForTest(
                    client, pollUrl, "test|oversize", crypto, null, null, 0L, 10_000L);
            source.attach(new Handler(Looper.getMainLooper()), new RemoteCursorSource.Listener() {
                @Override
                public void onSnapshot(long g, long s, boolean v, int id, long r, String e, boolean a, boolean rs) {
                    fail("oversized response must never deliver a snapshot");
                }
                @Override
                public void onUnavailable() {
                    unavailable.countDown();
                }
            });
            long deadline = System.currentTimeMillis() + 3000;
            while (System.currentTimeMillis() < deadline && unavailable.getCount() > 0) {
                shadowOf(Looper.getMainLooper()).idle();
                Thread.sleep(15);
            }
            assertEquals(0, unavailable.getCount());
            source.detach();
        }
    }

    @Test
    public void legacy404Trips30MinuteCircuitBreakerAndStopsPolling() throws Exception {
        AtomicInteger hits = new AtomicInteger();
        CountDownLatch unavailableLatch = new CountDownLatch(1);
        try (MiniHttpServer server = new MiniHttpServer((method, path, body) -> {
            hits.incrementAndGet();
            return new HttpReply(404, "{\"error\":\"not found\"}");
        })) {
            OkHttpClient client = new OkHttpClient.Builder().callTimeout(3, TimeUnit.SECONDS).build();
            HttpUrl pollUrl = HttpUrl.parse("http://127.0.0.1:" + server.port() + "/api/v2/hosts/0123456789abcdef/clients/self/cursor/poll");
            AuDeskRelayCursorSource source = AuDeskRelayCursorSource.createForTest(
                    client, pollUrl, "test|legacy404", crypto, null, null, 0L, 10_000L);

            Handler handler = new Handler(Looper.getMainLooper());
            source.attach(handler, new RemoteCursorSource.Listener() {
                @Override
                public void onSnapshot(long g, long s, boolean v, int id, long r, String e, boolean a, boolean rs) {}
                @Override
                public void onUnavailable() {
                    unavailableLatch.countDown();
                }
            });

            long deadline = System.currentTimeMillis() + 3000;
            while (System.currentTimeMillis() < deadline && unavailableLatch.getCount() > 0) {
                shadowOf(Looper.getMainLooper()).idle();
                Thread.sleep(15);
            }
            assertEquals(1, hits.get());

            // Second attach within 30 minutes must NOT make any HTTP call.
            CountDownLatch secondUnavailable = new CountDownLatch(1);
            source.attach(handler, new RemoteCursorSource.Listener() {
                @Override
                public void onSnapshot(long g, long s, boolean v, int id, long r, String e, boolean a, boolean rs) {}
                @Override
                public void onUnavailable() {
                    secondUnavailable.countDown();
                }
            });
            shadowOf(Looper.getMainLooper()).idle();
            assertEquals(0, secondUnavailable.getCount());
            assertEquals("404 circuit breaker should suppress repeat HTTP probes", 1, hits.get());
            source.detach();
        }
    }

    @Test
    public void silentOldHostStopsAfterPendingTimeout() throws Exception {
        AtomicInteger hits = new AtomicInteger();
        AtomicLong fakeUptime = new AtomicLong(1000L);
        CountDownLatch done = new CountDownLatch(1);
        AuDeskRelayCursorSource.Clock fakeClock = new AuDeskRelayCursorSource.Clock() {
            @Override
            public long uptimeMillis() {
                return fakeUptime.get();
            }

            @Override
            public void sleep(long millis) {
                fakeUptime.addAndGet(millis);
            }
        };

        try (MiniHttpServer server = new MiniHttpServer((method, path, body) -> {
            int n = hits.incrementAndGet();
            if (n >= 2) {
                fakeUptime.addAndGet(50_000L); // Exceed 45s cap
            }
            return new HttpReply(200, "{\"state\":\"pending\",\"after\":\"p:e1:i1\"}");
        })) {
            OkHttpClient client = new OkHttpClient.Builder().callTimeout(3, TimeUnit.SECONDS).build();
            HttpUrl pollUrl = HttpUrl.parse("http://127.0.0.1:" + server.port() + "/api/v2/hosts/0123456789abcdef/clients/self/cursor/poll");
            AuDeskRelayCursorSource source = AuDeskRelayCursorSource.createForTest(
                    client, pollUrl, "test|silent-host", crypto, null, fakeClock, 0L, 45_000L);

            Handler handler = new Handler(Looper.getMainLooper());
            source.attach(handler, new RemoteCursorSource.Listener() {
                @Override
                public void onSnapshot(long g, long s, boolean v, int id, long r, String e, boolean a, boolean rs) {}
                @Override
                public void onUnavailable() {
                    done.countDown();
                }
            });

            long deadline = System.currentTimeMillis() + 3000;
            while (System.currentTimeMillis() < deadline && done.getCount() > 0) {
                shadowOf(Looper.getMainLooper()).idle();
                Thread.sleep(15);
            }
            assertEquals(0, done.getCount());
            int countAfterStop = hits.get();
            Thread.sleep(100);
            assertEquals("poller should stop after 45s silent cap", countAfterStop, hits.get());
            source.detach();
        }
    }

    @Test
    public void nonRelayStreamReporterNeverEmitsCursorStreamId() throws Exception {
        List<String> bodies = new CopyOnWriteArrayList<>();
        CountDownLatch reported = new CountDownLatch(1);
        try (MiniHttpServer server = new MiniHttpServer((method, path, body) -> {
            bodies.add(body);
            reported.countDown();
            return new HttpReply(204, "");
        })) {
            OkHttpClient client = new OkHttpClient.Builder().callTimeout(3, TimeUnit.SECONDS).build();
            HttpUrl streamUrl = HttpUrl.parse("http://127.0.0.1:" + server.port() + "/api/v2/hosts/0123456789abcdef/clients/self/stream");
            try (AuDeskStreamReporter reporter = AuDeskStreamReporter.startWithEndpoint(
                    client, streamUrl, "p2p", crypto, null)) {
                reporter.setCursorStreamId("stream_0123456789abcdef");
                assertTrue(reported.await(3, TimeUnit.SECONDS));
                for (String body : bodies) {
                    assertFalse("p2p route must never send cursor_stream_id: " + body,
                            body.contains("cursor_stream_id"));
                }
            }
        }
    }

    @Test
    public void rateLimit429ClearsAfterAndResyncsSameSnapshotOnRecovery() throws Exception {
        List<String> pollBodies = new CopyOnWriteArrayList<>();
        AtomicInteger step = new AtomicInteger();
        CountDownLatch gotFirst = new CountDownLatch(1);
        CountDownLatch gotUnavailable = new CountDownLatch(1);
        CountDownLatch gotResync = new CountDownLatch(1);
        AtomicLong fakeUptime = new AtomicLong(1000L);
        AuDeskRelayCursorSource.Clock fakeClock = new AuDeskRelayCursorSource.Clock() {
            @Override public long uptimeMillis() { return fakeUptime.get(); }
            @Override public void sleep(long millis) { fakeUptime.addAndGet(millis); }
        };

        try (MiniHttpServer server = new MiniHttpServer((method, path, body) -> {
            pollBodies.add(body);
            int n = step.incrementAndGet();
            if (n == 1) {
                return new HttpReply(200, "{\"state\":\"active\",\"after\":\"a:e1:s1:1\",\"source_epoch\":\"s1\"," +
                        "\"snapshot\":{\"generation\":\"1\",\"seq\":\"1\",\"visible\":true,\"shape_id\":32513}}");
            }
            if (n == 2) {
                try { gotFirst.await(2, TimeUnit.SECONDS); } catch (InterruptedException ignored) {}
                return new HttpReply(429, "{\"error\":\"rate limited\"}");
            }
            if (n == 3) {
                try { gotUnavailable.await(2, TimeUnit.SECONDS); } catch (InterruptedException ignored) {}
                return new HttpReply(200, "{\"state\":\"active\",\"after\":\"a:e1:s1:1\",\"source_epoch\":\"s1\"," +
                        "\"snapshot\":{\"generation\":\"1\",\"seq\":\"1\",\"visible\":true,\"shape_id\":32513}}");
            }
            try { gotResync.await(2, TimeUnit.SECONDS); } catch (InterruptedException ignored) {}
            return new HttpReply(204, "");
        })) {
            OkHttpClient client = new OkHttpClient.Builder().callTimeout(3, TimeUnit.SECONDS).build();
            HttpUrl pollUrl = HttpUrl.parse("http://127.0.0.1:" + server.port() + "/api/v2/hosts/0123456789abcdef/clients/self/cursor/poll");
            AuDeskRelayCursorSource source = AuDeskRelayCursorSource.createForTest(
                    client, pollUrl, "test|429resync", crypto, null, fakeClock, 0L, 10_000L);
            RemoteCursorStateTracker tracker = new RemoteCursorStateTracker();
            AtomicInteger deliveries = new AtomicInteger();

            source.attach(new Handler(Looper.getMainLooper()), new RemoteCursorSource.Listener() {
                @Override
                public void onSnapshot(long g, long s, boolean v, int id, long r, String e, boolean a, boolean resync) {
                    if (tracker.accept(e, g, s, v, id, r, r, a, resync)) {
                        int count = deliveries.incrementAndGet();
                        if (count == 1) gotFirst.countDown();
                        if (count == 2) {
                            assertTrue("recovery snapshot after 429 must set resync=true", resync);
                            gotResync.countDown();
                        }
                    }
                }

                @Override
                public void onUnavailable() {
                    tracker.reset();
                    gotUnavailable.countDown();
                }
            });

            long deadline = System.currentTimeMillis() + 3000;
            while (System.currentTimeMillis() < deadline && gotResync.getCount() > 0) {
                shadowOf(Looper.getMainLooper()).idle();
                Thread.sleep(15);
            }
            source.detach();
            assertEquals("tracker must restore IBEAM at same (1,1) after 429 recovery",
                    SoftCursorShape.IBEAM, tracker.getShape());
            assertTrue("3rd poll after 429 must omit stale after cursor",
                    pollBodies.size() >= 3 && !pollBodies.get(2).contains("\"after\""));
        }
    }

    @Test
    public void streamReporterCoalescesInFlightChangesWithoutDuplicatingTimer() throws Exception {
        List<String> bodies = new CopyOnWriteArrayList<>();
        CountDownLatch firstInFlight = new CountDownLatch(1);
        CountDownLatch releaseFirst = new CountDownLatch(1);
        CountDownLatch secondReceived = new CountDownLatch(1);
        AtomicInteger count = new AtomicInteger();

        try (MiniHttpServer server = new MiniHttpServer((method, path, body) -> {
            bodies.add(body);
            int n = count.incrementAndGet();
            if (n == 1) {
                firstInFlight.countDown();
                try { releaseFirst.await(2, TimeUnit.SECONDS); } catch (InterruptedException ignored) {}
            } else if (n == 2) {
                secondReceived.countDown();
            }
            return new HttpReply(204, "");
        })) {
            OkHttpClient client = new OkHttpClient.Builder().callTimeout(3, TimeUnit.SECONDS).build();
            HttpUrl streamUrl = HttpUrl.parse("http://127.0.0.1:" + server.port() + "/api/v2/hosts/0123456789abcdef/clients/self/stream");
            try (AuDeskStreamReporter reporter = AuDeskStreamReporter.startWithEndpoint(
                    client, streamUrl, "relay_ipv4", crypto, null)) {
                assertTrue(firstInFlight.await(2, TimeUnit.SECONDS));
                // Trigger multiple stream ID changes while 1st report is blocked in-flight.
                reporter.setCursorStreamId("stream_first_0123456789");
                reporter.setCursorStreamId("stream_second_012345678");
                reporter.setCursorStreamId("stream_final_0123456789");
                releaseFirst.countDown();

                assertTrue("coalesced follow-up report should fire immediately after in-flight finishes",
                        secondReceived.await(2, TimeUnit.SECONDS));
                Thread.sleep(250);
                assertEquals("must schedule strictly one coalesced follow-up, never duplicate chains",
                        2, count.get());
                assertTrue("follow-up must carry the latest stream ID",
                        bodies.get(1).contains("stream_final_0123456789"));
            }
        }
    }

    // Minimal deterministic test identity for audesk-v2 request signing.
    private static LimelightCryptoProvider createTestCrypto() throws Exception {
        KeyPairGenerator kpg = KeyPairGenerator.getInstance("RSA");
        kpg.initialize(2048);
        KeyPair kp = kpg.generateKeyPair();
        byte[] fakeDer = kp.getPublic().getEncoded();
        X509Certificate cert = new X509Certificate() {
            @Override public byte[] getEncoded() { return fakeDer; }
            @Override public java.security.PublicKey getPublicKey() { return kp.getPublic(); }
            @Override public void verify(java.security.PublicKey key) {}
            @Override public void verify(java.security.PublicKey key, String sigProvider) {}
            @Override public String toString() { return "TestCert"; }
            @Override public void checkValidity() {}
            @Override public void checkValidity(Date date) {}
            @Override public int getVersion() { return 3; }
            @Override public BigInteger getSerialNumber() { return BigInteger.ONE; }
            @Override public java.security.Principal getIssuerDN() { return () -> "CN=test"; }
            @Override public java.security.Principal getSubjectDN() { return () -> "CN=test"; }
            @Override public Date getNotBefore() { return new Date(0); }
            @Override public Date getNotAfter() { return new Date(Long.MAX_VALUE); }
            @Override public byte[] getTBSCertificate() { return fakeDer; }
            @Override public byte[] getSignature() { return new byte[0]; }
            @Override public String getSigAlgName() { return "SHA256withRSA"; }
            @Override public String getSigAlgOID() { return "1.2.840.113549.1.1.11"; }
            @Override public byte[] getSigAlgParams() { return null; }
            @Override public boolean[] getIssuerUniqueID() { return null; }
            @Override public boolean[] getSubjectUniqueID() { return null; }
            @Override public boolean[] getKeyUsage() { return null; }
            @Override public int getBasicConstraints() { return -1; }
            @Override public boolean hasUnsupportedCriticalExtension() { return false; }
            @Override public java.util.Set<String> getCriticalExtensionOIDs() { return Collections.emptySet(); }
            @Override public java.util.Set<String> getNonCriticalExtensionOIDs() { return Collections.emptySet(); }
            @Override public byte[] getExtensionValue(String oid) { return null; }
        };
        return new LimelightCryptoProvider() {
            @Override public X509Certificate getClientCertificate() { return cert; }
            @Override public PrivateKey getClientPrivateKey() { return kp.getPrivate(); }
            @Override public byte[] getPemEncodedClientCertificate() { return fakeDer; }
            @Override public String encodeBase64String(byte[] data) { return android.util.Base64.encodeToString(data, android.util.Base64.NO_WRAP); }
        };
    }

    private interface HttpHandler {
        HttpReply handle(String method, String path, String body);
    }

    private static final class HttpReply {
        final int status;
        final String body;
        HttpReply(int status, String body) {
            this.status = status;
            this.body = body;
        }
    }

    private static final class MiniHttpServer implements AutoCloseable {
        private final ServerSocket socket;
        private final Thread thread;

        MiniHttpServer(HttpHandler handler) throws IOException {
            socket = new ServerSocket(0, 16, InetAddress.getByName("127.0.0.1"));
            thread = new Thread(() -> {
                while (!socket.isClosed()) {
                    try (Socket client = socket.accept();
                         BufferedSource in = Okio.buffer(Okio.source(client))) {
                        String reqLine = in.readUtf8LineStrict();
                        String[] parts = reqLine.split(" ");
                        String method = parts.length > 0 ? parts[0] : "";
                        String path = parts.length > 1 ? parts[1] : "";
                        long contentLength = 0;
                        String line;
                        while (!(line = in.readUtf8LineStrict()).isEmpty()) {
                            if (line.regionMatches(true, 0, "Content-Length:", 0, 15)) {
                                contentLength = Long.parseLong(line.substring(15).trim());
                            }
                        }
                        String body = contentLength > 0 ? in.readUtf8(contentLength) : "";
                        HttpReply reply = handler.handle(method, path, body);
                        byte[] bytes = reply.body.getBytes(StandardCharsets.UTF_8);
                        String reason = reply.status == 200 ? "OK" :
                                reply.status == 204 ? "No Content" :
                                reply.status == 404 ? "Not Found" :
                                reply.status == 401 ? "Unauthorized" : "Error";
                        StringBuilder head = new StringBuilder();
                        head.append("HTTP/1.1 ").append(reply.status).append(' ').append(reason).append("\r\n");
                        if (reply.status != 204) {
                            head.append("Content-Type: application/json\r\n");
                            head.append("Content-Length: ").append(bytes.length).append("\r\n");
                        }
                        head.append("Connection: close\r\n\r\n");
                        client.getOutputStream().write(head.toString().getBytes(StandardCharsets.US_ASCII));
                        if (reply.status != 204 && bytes.length > 0) {
                            client.getOutputStream().write(bytes);
                        }
                        client.getOutputStream().flush();
                    } catch (IOException ignored) {
                    }
                }
            }, "mini-http-test");
            thread.setDaemon(true);
            thread.start();
        }

        int port() {
            return socket.getLocalPort();
        }

        @Override
        public void close() throws IOException {
            socket.close();
            thread.interrupt();
        }
    }
}
