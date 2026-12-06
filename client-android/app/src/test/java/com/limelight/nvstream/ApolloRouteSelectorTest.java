package com.limelight.nvstream;

import android.util.Base64;

import androidx.test.core.app.ApplicationProvider;

import com.limelight.binding.PlatformBinding;
import com.limelight.nvstream.ApolloRouteSelector.CancelHandle;
import com.limelight.nvstream.ApolloRouteSelector.ProgressListener;
import com.limelight.nvstream.ApolloRouteSelector.RouteMode;
import com.limelight.nvstream.ApolloRouteSelector.RouteStep;
import com.limelight.nvstream.ApolloRouteSelector.Selection;
import com.limelight.nvstream.ApolloRouteSelector.StepExecutor;
import com.limelight.nvstream.http.ComputerDetails;
import com.limelight.nvstream.http.LimelightCryptoProvider;
import com.limelight.nvstream.http.NvHTTP;

import org.junit.Test;
import org.junit.runner.RunWith;
import org.robolectric.RobolectricTestRunner;
import org.robolectric.annotation.Config;

import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Collections;
import java.util.List;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.FutureTask;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicReference;

import javax.crypto.Mac;
import javax.crypto.spec.SecretKeySpec;

import okhttp3.Call;

import static org.junit.Assert.*;
import static com.limelight.nvstream.ApolloRouteSelector.RouteStep.DIRECT;
import static com.limelight.nvstream.ApolloRouteSelector.RouteStep.RELAY_IPV4;
import static com.limelight.nvstream.ApolloRouteSelector.RouteStep.RELAY_IPV6;

@RunWith(RobolectricTestRunner.class)
@Config(sdk = 33, shadows = {com.limelight.shadows.ShadowMoonBridge.class,
        com.limelight.shadows.ShadowGameManager.class})
public class ApolloRouteSelectorTest {
    @Test
    public void storedRouteModesAndUnknownValuesResolveCorrectly() {
        assertEquals(RouteMode.AUTO, RouteMode.fromPreference("auto"));
        assertEquals(RouteMode.P2P, RouteMode.fromPreference("p2p"));
        assertEquals(RouteMode.DIRECT, RouteMode.fromPreference("direct"));
        assertEquals(RouteMode.RELAY_IPV6, RouteMode.fromPreference("relay_v6"));
        assertEquals(RouteMode.RELAY_IPV4, RouteMode.fromPreference("relay_v4"));
        for (String invalid : Arrays.asList(null, "", "unknown")) {
            assertEquals(RouteMode.AUTO, RouteMode.fromPreference(invalid));
        }
    }

    @Test
    public void unansweredLanProbeRetriesOnceWithinShortBudget() throws Exception {
        try (java.net.DatagramSocket sink = new java.net.DatagramSocket(0, java.net.InetAddress.getByName("127.0.0.1"))) {
            long start = System.nanoTime();
            try {
                ApolloRouteSelector.verifyUdp("127.0.0.1", sink.getLocalPort(), new byte[32], null);
                fail("Expected unanswered LAN verification to fail");
            } catch (IOException expected) {
                assertTrue(TimeUnit.NANOSECONDS.toMillis(System.nanoTime() - start) < 1100);
            }
            sink.setSoTimeout(100);
            java.net.DatagramPacket packet = new java.net.DatagramPacket(new byte[64], 64);
            sink.receive(packet);
            sink.receive(packet);
        }
    }

    @Test
    public void autoAlwaysUsesDefaultOrder() {
        List<RouteStep> expected = Arrays.asList(DIRECT, RouteStep.P2P, RELAY_IPV6, RELAY_IPV4);
        assertEquals(expected, ApolloRouteSelector.planSteps(RouteMode.AUTO, true));
        assertEquals(expected, ApolloRouteSelector.planSteps(RouteMode.AUTO, false));
        assertEquals(expected, ApolloRouteSelector.planSteps(null, true));
        assertEquals(expected, ApolloRouteSelector.planSteps(null, false));
    }

    @Test
    public void preferredRouteIsFirstAndRemainingRoutesKeepTheirDefaultOrder() {
        assertPlan(RouteMode.DIRECT, DIRECT);
        assertPlan(RouteMode.P2P, RouteStep.P2P, DIRECT, RELAY_IPV6, RELAY_IPV4);
        assertPlan(RouteMode.RELAY_IPV6, RELAY_IPV6, DIRECT, RouteStep.P2P, RELAY_IPV4);
        assertPlan(RouteMode.RELAY_IPV4, RELAY_IPV4, DIRECT, RouteStep.P2P, RELAY_IPV6);
    }

    @Test
    public void ipv6CooldownRequiresWorkingFallbackAndDoesNotBlockManualRetry() {
        ApolloRouteStore.Profile profile = new ApolloRouteStore.Profile("", "0123456789abcdef",
                "Test PC", String.join("", Collections.nCopies(32, "ab")),
                47989, 0, "192.0.2.1", "2001:db8::1", 0);
        CallableRoutes routes = new CallableRoutes(profile);

        ApolloRouteSelector.resetIpv6Cooldown();
        try {
            assertNull(routes.select(RouteMode.AUTO, null, true));
            assertEquals(Arrays.asList(RELAY_IPV6, RELAY_IPV4), routes.attempted);
            assertEquals(RELAY_IPV4, routes.select(RouteMode.AUTO, RELAY_IPV4, true));
            assertEquals(Arrays.asList(RELAY_IPV6, RELAY_IPV4), routes.attempted);
            assertEquals(RELAY_IPV4, routes.select(RouteMode.AUTO, RELAY_IPV4, true));
            assertEquals(Collections.singletonList(RELAY_IPV4), routes.attempted);

            assertEquals(RELAY_IPV6, routes.select(RouteMode.RELAY_IPV6, RELAY_IPV6, false));
            assertEquals(Collections.singletonList(RELAY_IPV6), routes.attempted);
            assertEquals(RELAY_IPV6, routes.select(RouteMode.AUTO, RELAY_IPV6, true));

            assertEquals(RELAY_IPV4, routes.select(RouteMode.AUTO, RELAY_IPV4, true));
            ApolloRouteSelector.resetIpv6Cooldown();
            assertEquals(RELAY_IPV6, routes.select(RouteMode.AUTO, RELAY_IPV6, true));
        } finally {
            ApolloRouteSelector.resetIpv6Cooldown();
        }
    }

    private static final class CallableRoutes {
        final ApolloRouteStore.Profile profile;
        final List<RouteStep> attempted = new ArrayList<>();

        CallableRoutes(ApolloRouteStore.Profile profile) {
            this.profile = profile;
        }

        RouteStep select(RouteMode mode, RouteStep success, boolean globalIpv6) {
            attempted.clear();
            return ApolloRouteSelector.tryRoutes(profile, null, mode, true, null, null, route -> {
                attempted.add(route.step);
                return route.step == success ? route.step : null;
            }, () -> globalIpv6);
        }
    }

    private static void assertPlan(RouteMode mode, RouteStep... expected) {
        assertEquals(Arrays.asList(expected), ApolloRouteSelector.planSteps(mode, true));
        assertEquals(Collections.singletonList(expected[0]), ApolloRouteSelector.planSteps(mode, false));
    }

    @Test
    public void preferredSuccessStopsAfterFirstStep() {
        ProbeLog probe = new ProbeLog(DIRECT);
        assertSame(probe.success, ApolloRouteSelector.selectWithExecutor(
                ApolloRouteSelector.planSteps(RouteMode.DIRECT, true), probe, probe, null));
        assertEquals(Collections.singletonList(DIRECT), probe.attempted);
        assertEquals(Collections.singletonList("1/1 DIRECT after null"), probe.progress);
    }

    @Test
    public void fallbackReportsImmediatelyPrecedingFailureAndStopsAtSuccess() {
        ProbeLog probe = new ProbeLog(DIRECT);
        assertSame(probe.success, ApolloRouteSelector.selectWithExecutor(
                ApolloRouteSelector.planSteps(RouteMode.RELAY_IPV4, true), probe, probe, null));
        assertEquals(Arrays.asList(RELAY_IPV4, DIRECT), probe.attempted);
        assertEquals(Arrays.asList("1/4 RELAY_IPV4 after null", "2/4 DIRECT after RELAY_IPV4"), probe.progress);
    }

    @Test
    public void preferredFailureWithoutFallbackOnlyAttemptsPreferredStep() {
        ProbeLog probe = new ProbeLog(DIRECT);
        assertNull(ApolloRouteSelector.selectWithExecutor(
                ApolloRouteSelector.planSteps(RouteMode.RELAY_IPV6, false), probe, probe, null));
        assertEquals(Collections.singletonList(RELAY_IPV6), probe.attempted);
        assertEquals(Collections.singletonList("1/1 RELAY_IPV6 after null"), probe.progress);
    }

    @Test
    public void autoOmitsUnconfiguredRelaysFromProgressTotals() {
        ProbeLog probe = new ProbeLog(RELAY_IPV4);
        List<RouteStep> steps = ApolloRouteSelector.configuredSteps(RouteMode.AUTO, false, false, true);
        assertSame(probe.success, ApolloRouteSelector.selectWithExecutor(steps, probe, probe, null));
        assertEquals(Arrays.asList(DIRECT, RELAY_IPV4), probe.attempted);
        assertEquals(Arrays.asList("1/2 DIRECT after null", "2/2 RELAY_IPV4 after DIRECT"), probe.progress);
        assertEquals(Collections.singletonList(DIRECT),
                ApolloRouteSelector.configuredSteps(null, true, false, false));
    }

    @Test
    public void explicitlySelectedMissingRelayReportsFailureBeforeConfiguredFallback() {
        ProbeLog probe = new ProbeLog(DIRECT);
        List<RouteStep> steps = ApolloRouteSelector.configuredSteps(RouteMode.RELAY_IPV6, true, false, false);
        assertEquals(Arrays.asList(RELAY_IPV6, DIRECT), steps);
        assertSame(probe.success, ApolloRouteSelector.selectWithExecutor(steps, probe, probe, null));
        assertEquals(Arrays.asList("1/2 RELAY_IPV6 after null", "2/2 DIRECT after RELAY_IPV6"), probe.progress);

        probe = new ProbeLog(DIRECT);
        steps = ApolloRouteSelector.configuredSteps(RouteMode.RELAY_IPV4, false, true, false);
        assertNull(ApolloRouteSelector.selectWithExecutor(steps, probe, probe, null));
        assertEquals(Collections.singletonList(RELAY_IPV4), probe.attempted);
    }

    @Test
    public void cancellationBeforeSelectionSkipsProgressAndExecution() {
        CancelHandle cancel = new CancelHandle();
        AtomicInteger cleanups = new AtomicInteger();
        cancel.registerHook(cleanups::incrementAndGet);
        cancel.cancel();
        cancel.cancel();

        ProbeLog probe = new ProbeLog(DIRECT);
        assertNull(ApolloRouteSelector.selectWithExecutor(
                ApolloRouteSelector.planSteps(RouteMode.AUTO, true), probe, probe, cancel));
        assertTrue(probe.attempted.isEmpty());
        assertTrue(probe.progress.isEmpty());
        assertEquals(1, cleanups.get());
    }

    @Test
    public void cancellationFromProgressStopsBeforeExecutingStep() {
        CancelHandle cancel = new CancelHandle();
        ProbeLog probe = new ProbeLog(DIRECT);
        assertNull(ApolloRouteSelector.selectWithExecutor(ApolloRouteSelector.planSteps(RouteMode.AUTO, true),
                probe, (step, previous, index, total) -> cancel.cancel(), cancel));
        assertTrue(probe.attempted.isEmpty());
    }

    @Test
    public void cancellationDuringProbeInterruptsWorkerAndDiscardsLateResult() throws Exception {
        CancelHandle cancel = new CancelHandle();
        Selection lateResult = new Selection(new ComputerDetails.AddressTuple("192.0.2.10", 48089), RELAY_IPV4, 100);
        CountDownLatch stepStarted = new CountDownLatch(1);
        AtomicInteger interrupted = new AtomicInteger();
        AtomicInteger hookRuns = new AtomicInteger();
        List<RouteStep> attempted = new ArrayList<>();
        FutureTask<Selection> result = new FutureTask<>(() -> ApolloRouteSelector.selectWithExecutor(
                ApolloRouteSelector.planSteps(RouteMode.AUTO, true), step -> {
                    attempted.add(step);
                    cancel.registerHook(hookRuns::incrementAndGet);
                    stepStarted.countDown();
                    try {
                        new CountDownLatch(1).await();
                    } catch (InterruptedException expected) {
                        interrupted.incrementAndGet();
                    }
                    return lateResult;
                }, null, cancel));
        Thread worker = new Thread(result);
        cancel.attachThread(worker);
        worker.start();
        try {
            assertTrue(stepStarted.await(5, TimeUnit.SECONDS));
            cancel.cancel();
            assertNull(result.get(5, TimeUnit.SECONDS));
        } finally {
            cancel.cancel();
            worker.interrupt();
            worker.join(5000);
        }
        assertEquals(Collections.singletonList(DIRECT), attempted);
        assertEquals(1, interrupted.get());
        assertEquals(1, hookRuns.get());
        assertEquals(100, lateResult.portOffset);
        assertEquals(48084, lateResult.httpsPort);
    }

    @Test
    public void cancellationToleratesThrowingHooksAndRunsLateHooksImmediately() {
        CancelHandle cancel = new CancelHandle();
        AtomicInteger cleanups = new AtomicInteger();
        Runnable removed = cancel.registerHook(() -> cleanups.addAndGet(100));
        removed.run();
        removed.run();
        cancel.registerHook(() -> { throw new AssertionError("Hook failure"); });
        cancel.registerHook(cleanups::incrementAndGet);
        cancel.cancel();
        assertEquals(1, cleanups.get());
        cancel.registerHook(cleanups::incrementAndGet).run();
        assertEquals(2, cleanups.get());
        cancel.registerHook(() -> { throw new AssertionError("Late hook failure"); }).run();

        try {
            cancel.attachThread(Thread.currentThread());
            assertTrue(Thread.currentThread().isInterrupted());
        } finally {
            Thread.interrupted();
        }
    }

    @Test
    public void pairedServerInfoReportsItsCallBeforeExecutionAndCleansUpOnCancellation() throws Exception {
        LimelightCryptoProvider identity = PlatformBinding.getCryptoProvider(ApplicationProvider.getApplicationContext());
        NvHTTP http = new NvHTTP(new ComputerDetails.AddressTuple("127.0.0.1", 47989), 47984,
                "test-client", identity.getClientCertificate(), identity);
        AtomicReference<Call> observed = new AtomicReference<>();
        AtomicInteger cleanups = new AtomicInteger();
        CancelHandle cancel = new CancelHandle();
        try {
            http.getPairedRouteDetails(call -> {
                assertFalse(call.isExecuted());
                assertEquals("https", call.request().url().scheme());
                assertEquals("/serverinfo", call.request().url().encodedPath());
                observed.set(call);
                Runnable unregister = cancel.registerHook(call::cancel);
                cancel.cancel();
                return () -> {
                    unregister.run();
                    cleanups.incrementAndGet();
                };
            });
            fail("Cancelled serverinfo call returned a response");
        } catch (IOException expected) {
            assertNotNull(observed.get());
            assertTrue(observed.get().isCanceled());
            assertTrue(observed.get().isExecuted());
            assertEquals(1, cleanups.get());
        }
    }

    private static final class ProbeLog implements StepExecutor, ProgressListener {
        final List<RouteStep> attempted = new ArrayList<>();
        final List<String> progress = new ArrayList<>();
        final Selection success;

        ProbeLog(RouteStep successfulStep) {
            success = new Selection(new ComputerDetails.AddressTuple("127.0.0.1", 47989), successfulStep, 0);
        }

        @Override
        public Selection execute(RouteStep step) {
            attempted.add(step);
            return step == success.step ? success : null;
        }

        @Override
        public void onStepStarted(RouteStep step, RouteStep failedPrevious, int stepIndex, int totalSteps) {
            progress.add(stepIndex + "/" + totalSteps + " " + step + " after " + failedPrevious);
        }
    }

    @Test
    public void onlyCanonicalRfc1918Ipv4CandidatesAreAccepted() {
        for (String address : new String[]{"10.14.9.141", "172.16.0.1", "172.31.255.254", "192.168.1.1"}) {
            assertTrue(address, ApolloRouteSelector.isPrivateIpv4(address));
        }
        for (String address : new String[]{"127.0.0.1", "169.254.1.1", "100.64.0.1", "172.32.0.1",
                "10.256.0.1", "010.14.9.141", "10.14.9.141:80", "10.14.9.141.", "::1", "localhost", ""}) {
            assertFalse(address, ApolloRouteSelector.isPrivateIpv4(address));
        }
        assertFalse(ApolloRouteSelector.isPrivateIpv4(null));
    }

    @Test
    public void signingInputHasExactUtf8NewlineLayout() {
        byte[] actual = ApolloRouteSelector.signatureMessage("1795411200", "AAAAAAAAAAAAAAAAAAAAAA");
        assertArrayEquals("apollo-route-v1\n1795411200\nAAAAAAAAAAAAAAAAAAAAAA".getBytes(StandardCharsets.UTF_8), actual);
    }

    @Test
    public void healthPacketAuthenticatesBothMagicAndNonce() throws Exception {
        byte[] nonce = new byte[16];
        byte[] key = new byte[32];
        Arrays.fill(key, (byte) 0x37);
        byte[] request = ApolloRouteSelector.healthPacket("APQ1", nonce, key);
        byte[] reply = ApolloRouteSelector.healthPacket("APR1", nonce, key);
        assertEquals(52, request.length);
        assertEquals("APQ1", new String(request, 0, 4, StandardCharsets.US_ASCII));
        assertArrayEquals(nonce, Arrays.copyOfRange(request, 4, 20));
        Mac hmac = Mac.getInstance("HmacSHA256");
        hmac.init(new SecretKeySpec(key, "HmacSHA256"));
        assertArrayEquals(hmac.doFinal(Arrays.copyOf(request, 20)), Arrays.copyOfRange(request, 20, 52));
        assertFalse(Arrays.equals(Arrays.copyOfRange(request, 20, 52), Arrays.copyOfRange(reply, 20, 52)));
    }

    @Test
    public void udpKeyMustBeCanonicalUnpaddedBase64UrlWithExactLength() throws Exception {
        byte[] key = new byte[32];
        String canonical = Base64.encodeToString(key, Base64.URL_SAFE | Base64.NO_WRAP | Base64.NO_PADDING);
        assertArrayEquals(key, ApolloRouteSelector.decodeCanonicalBase64(canonical, 32));
        for (String value : new String[]{canonical + "=", canonical.substring(1), "++++", "AAAA\nAAAA"}) {
            try {
                ApolloRouteSelector.decodeCanonicalBase64(value, 32);
                fail("Noncanonical key accepted");
            } catch (IOException expected) {
                // Invalid encodings never become candidate health-check keys.
            }
        }
    }

    @Test
    public void unpairedHostDoesNotEnableConfiguredRouting() {
        assertFalse(ApolloRouteSelector.appliesTo(null));
    }
}
