package com.limelight.nvstream;

import android.app.Activity;
import android.content.Context;

import androidx.test.core.app.ApplicationProvider;

import com.limelight.nvstream.ApolloRouteStore.Profile;
import com.limelight.nvstream.ApolloIceRoute.RelayAttempt;
import com.limelight.nvstream.AuDeskBridgeManager.Lease;
import com.limelight.nvstream.AuDeskBridgeManager.Priority;
import com.limelight.nvstream.AuDeskBridgeManager.Slot;
import com.limelight.nvstream.http.ComputerDetails;
import com.limelight.nvstream.http.LimelightCryptoProvider;
import com.limelight.nvstream.http.NvApp;
import com.limelight.nvstream.http.PairingManager;
import com.limelight.computers.ComputerManagerService.ComputerManagerBinder;
import com.limelight.utils.ServerHelper;

import org.junit.After;
import org.junit.Before;
import org.junit.Test;
import org.junit.runner.RunWith;
import org.robolectric.Robolectric;
import org.robolectric.RobolectricTestRunner;
import org.robolectric.annotation.Config;

import org.robolectric.shadows.ShadowSystemClock;

import java.io.IOException;
import java.time.Duration;
import java.util.ArrayList;
import java.util.List;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;

import static org.junit.Assert.*;
import static org.mockito.Mockito.mock;

@RunWith(RobolectricTestRunner.class)
@Config(sdk = 33, shadows = {com.limelight.shadows.ShadowMoonBridge.class,
        com.limelight.shadows.ShadowGameManager.class})
public class AuDeskBridgeManagerTest {
    private Context context;
    private Profile testProfile;

    public static final class FakePeer {
        final AtomicBoolean closed = new AtomicBoolean(false);
        public void close() {
            closed.set(true);
        }
        public long outerTotalBytes() {
            return 4096;
        }
    }

    public static final class LegacyPeer {
        public void close() {}
    }

    @Before
    public void setUp() {
        context = ApplicationProvider.getApplicationContext();
        context.getSharedPreferences("audesk_route_profiles_v2", Context.MODE_PRIVATE).edit().clear().commit();
        ApolloRouteStore.clearCacheForTest();
        ApolloRouteStore.init(context);
        AuDeskBridgeManager.setTransportForTest(null, 30_000L);
        AuDeskBridgeManager.setLocalIpv6AvailableForTest(() -> true);
        testProfile = new Profile(
                "https://audesk.example.com",
                "0123456789abcdef",
                "Gaming-PC",
                repeatHex("ab", 32),
                3478,
                3479,
                "203.0.113.10",
                "2001:db8::10",
                1700000000L,
                "uuid-gaming-pc",
                false,
                false
        );
    }

    @After
    public void tearDown() {
        AuDeskBridgeManager.setLocalIpv6AvailableForTest(null);
        AuDeskBridgeManager.setTransportForTest(null, 30_000L);
        context.getSharedPreferences("audesk_route_profiles_v2", Context.MODE_PRIVATE).edit().clear().commit();
        ApolloRouteStore.clearCacheForTest();
    }

    @Test
    public void backgroundLeaseSkipsWhenInteractiveOrStreamHoldsSlot() throws Exception {
        FakePeer peer = new FakePeer();
        AuDeskBridgeManager.setTransportForTest(new AuDeskBridgeManager.Transport() {
            @Override
            public ComputerDetails.AddressTuple discoverLan(Profile p, LimelightCryptoProvider c, ApolloRouteSelector.CancelHandle ch) {
                return null;
            }
            @Override
            public ApolloIceRoute connectIce(Profile p, LimelightCryptoProvider c, ApolloRouteSelector.CancelHandle ch) {
                try {
                    return ApolloIceRoute.createForTest(peer, ApolloIceRoute.LABEL);
                } catch (Exception e) {
                    throw new RuntimeException(e);
                }
            }
            @Override
            public RelayAttempt connectRelay(Profile p, boolean ipv6, LimelightCryptoProvider c, ApolloRouteSelector.CancelHandle ch) {
                return RelayAttempt.UNAVAILABLE;
            }
        }, 30_000L);

        try (Lease interactive = AuDeskBridgeManager.acquire(testProfile, null, Priority.INTERACTIVE, true, null)) {
            assertNotNull(interactive);
            assertTrue(interactive.isBridged());
            assertTrue(AuDeskBridgeManager.hasActiveSlot());

            // Background probe MUST skip immediately while INTERACTIVE holds the loopback bridge (#14).
            Lease bg = AuDeskBridgeManager.acquire(testProfile, null, Priority.BACKGROUND, true, null);
            assertNull(bg);
            assertFalse(peer.closed.get());
        }
        assertTrue(peer.closed.get());
        assertFalse(AuDeskBridgeManager.hasActiveSlot());
    }

    @Test
    public void interactivePreemptsBackgroundLeaseAndClosesOldBridge() throws Exception {
        FakePeer bgPeer = new FakePeer();
        FakePeer interactivePeer = new FakePeer();
        AtomicInteger calls = new AtomicInteger();

        AuDeskBridgeManager.setTransportForTest(new AuDeskBridgeManager.Transport() {
            @Override
            public ComputerDetails.AddressTuple discoverLan(Profile p, LimelightCryptoProvider c, ApolloRouteSelector.CancelHandle ch) {
                return null;
            }
            @Override
            public ApolloIceRoute connectIce(Profile p, LimelightCryptoProvider c, ApolloRouteSelector.CancelHandle ch) {
                try {
                    int n = calls.incrementAndGet();
                    return ApolloIceRoute.createForTest(n == 1 ? bgPeer : interactivePeer, ApolloIceRoute.LABEL);
                } catch (Exception e) {
                    throw new RuntimeException(e);
                }
            }
            @Override
            public RelayAttempt connectRelay(Profile p, boolean ipv6, LimelightCryptoProvider c, ApolloRouteSelector.CancelHandle ch) {
                return RelayAttempt.UNAVAILABLE;
            }
        }, 30_000L);

        Lease bg = AuDeskBridgeManager.acquire(testProfile, null, Priority.BACKGROUND, true, null);
        assertNotNull(bg);
        assertFalse(bgPeer.closed.get());

        // Interactive pairing/app-list MUST preempt active background lease and close old bridge (#14).
        try (Lease interactive = AuDeskBridgeManager.acquire(testProfile, null, Priority.INTERACTIVE, true, null)) {
            assertNotNull(interactive);
            assertTrue("Background bridge must be closed on preemption", bgPeer.closed.get());
            assertFalse(interactivePeer.closed.get());
        }
        bg.close();
        assertTrue(interactivePeer.closed.get());
        assertFalse(AuDeskBridgeManager.hasActiveSlot());
    }

    @Test
    public void streamSlotPreemptsInteractiveAndReleasesWhenBridgeCloses() throws Exception {
        FakePeer interactivePeer = new FakePeer();
        FakePeer streamPeer = new FakePeer();
        AuDeskBridgeManager.setTransportForTest(new AuDeskBridgeManager.Transport() {
            @Override
            public ComputerDetails.AddressTuple discoverLan(Profile p, LimelightCryptoProvider c, ApolloRouteSelector.CancelHandle ch) {
                return null;
            }
            @Override
            public ApolloIceRoute connectIce(Profile p, LimelightCryptoProvider c, ApolloRouteSelector.CancelHandle ch) {
                try {
                    return ApolloIceRoute.createForTest(interactivePeer, ApolloIceRoute.LABEL);
                } catch (Exception e) {
                    throw new RuntimeException(e);
                }
            }
            @Override
            public RelayAttempt connectRelay(Profile p, boolean ipv6, LimelightCryptoProvider c, ApolloRouteSelector.CancelHandle ch) {
                return RelayAttempt.UNAVAILABLE;
            }
        }, 30_000L);

        Lease interactive = AuDeskBridgeManager.acquire(testProfile, null, Priority.INTERACTIVE, true, null);
        assertNotNull(interactive);

        Slot streamSlot = AuDeskBridgeManager.acquireStreamSlot(testProfile.apolloCertSha256, null);
        assertNotNull(streamSlot);
        assertTrue("Interactive bridge must be closed when STREAM preempts it", interactivePeer.closed.get());

        ApolloIceRoute streamBridge = ApolloIceRoute.createForTest(streamPeer, ApolloIceRoute.LABEL_RELAY_IPV4);
        assertTrue(AuDeskBridgeManager.attachBridge(streamSlot, streamBridge));
        assertTrue(AuDeskBridgeManager.hasActiveSlot());
        assertFalse("Preempted interactive lease must report isValid=false (#14)", interactive.isValid());

        // INTERACTIVE must NOT preempt an active STREAM!
        assertNull(AuDeskBridgeManager.acquire(testProfile, null, Priority.INTERACTIVE, true, null));
        assertFalse(streamPeer.closed.get());

        // Closing the stream bridge (e.g. Game.onDestroy) automatically frees the slot.
        streamBridge.close();
        assertTrue(streamPeer.closed.get());
        assertFalse(AuDeskBridgeManager.hasActiveSlot());
        interactive.close();
    }

    @Test
    public void acquireOrderTriesLanThenIceThenRelayV6ThenRelayV4() throws Exception {
        List<String> order = new ArrayList<>();
        FakePeer v4Peer = new FakePeer();
        AuDeskBridgeManager.setTransportForTest(new AuDeskBridgeManager.Transport() {
            @Override
            public ComputerDetails.AddressTuple discoverLan(Profile p, LimelightCryptoProvider c, ApolloRouteSelector.CancelHandle ch) {
                order.add("LAN");
                return null;
            }
            @Override
            public ApolloIceRoute connectIce(Profile p, LimelightCryptoProvider c, ApolloRouteSelector.CancelHandle ch) {
                order.add("ICE");
                return null;
            }
            @Override
            public RelayAttempt connectRelay(Profile p, boolean ipv6, LimelightCryptoProvider c, ApolloRouteSelector.CancelHandle ch) {
                order.add(ipv6 ? "RELAY_V6" : "RELAY_V4");
                if (!ipv6) {
                    try {
                        return new RelayAttempt(ApolloIceRoute.createForTest(v4Peer, ApolloIceRoute.LABEL_RELAY_IPV4), false);
                    } catch (Exception e) {
                        throw new RuntimeException(e);
                    }
                }
                return RelayAttempt.UNAVAILABLE;
            }
        }, 30_000L);

        try (Lease lease = AuDeskBridgeManager.acquire(testProfile, null, Priority.INTERACTIVE, true, null)) {
            assertNotNull(lease);
            assertEquals("127.0.0.1", lease.address.address);
            assertEquals(ApolloIceRoute.LABEL_RELAY_IPV4, lease.routeLabel);
        }
        assertEquals(List.of("LAN", "ICE", "RELAY_V6", "RELAY_V4"), order);
    }

    @Test
    public void controlAndStreamShareIpv6CooldownUntilExpiryOrNetworkChange() {
        Profile hostnameFallback = testProfile.withEndpoints(3478, 3479, "", testProfile.relayIpv6);
        AtomicBoolean relayPathFails = new AtomicBoolean(true);
        List<String> attempts = new ArrayList<>();
        AuDeskBridgeManager.setTransportForTest(new AuDeskBridgeManager.Transport() {
            public ComputerDetails.AddressTuple discoverLan(Profile p, LimelightCryptoProvider c, ApolloRouteSelector.CancelHandle ch) {
                attempts.add("LAN");
                return null;
            }
            public ApolloIceRoute connectIce(Profile p, LimelightCryptoProvider c, ApolloRouteSelector.CancelHandle ch) {
                attempts.add("ICE");
                return null;
            }
            public RelayAttempt connectRelay(Profile p, boolean ipv6, LimelightCryptoProvider c, ApolloRouteSelector.CancelHandle ch) {
                attempts.add(ipv6 ? "IPv6" : "IPv4");
                if (ipv6) {
                    return relayPathFails.get() ? RelayAttempt.PATH_FAILED :
                            ApolloIceRoute.classifyRelayConnectFailure(new IOException("AuDesk relay session ended: busy"));
                }
                try {
                    return new RelayAttempt(ApolloIceRoute.createForTest(new FakePeer(), ApolloIceRoute.LABEL_RELAY_IPV4), false);
                } catch (Exception e) {
                    throw new AssertionError(e);
                }
            }
        }, 30_000L);
        assertEquals("audesk.example.com:3479", hostnameFallback.getRelayTarget(false));
        try (Lease first = AuDeskBridgeManager.acquire(hostnameFallback, null, Priority.INTERACTIVE, false, null)) {
            assertNotNull(first);
        }
        assertEquals(List.of("LAN", "IPv6", "IPv4"), attempts);
        assertEquals(List.of(ApolloRouteSelector.RouteStep.P2P, ApolloRouteSelector.RouteStep.DIRECT,
                        ApolloRouteSelector.RouteStep.RELAY_IPV4),
                ApolloRouteSelector.configuredSteps(hostnameFallback, ApolloRouteSelector.RouteMode.AUTO, true));
        assertEquals(List.of(),
                ApolloRouteSelector.configuredSteps(hostnameFallback, ApolloRouteSelector.RouteMode.RELAY_IPV6, false));

        ShadowSystemClock.advanceBy(Duration.ofMillis(299_999));
        attempts.clear();
        // Polling already did LAN discovery; only the remote leg remains.
        try (Lease poll = AuDeskBridgeManager.acquireRemote(hostnameFallback, null, Priority.BACKGROUND, false, null)) {
            assertNotNull(poll);
        }
        assertEquals(List.of("IPv4"), attempts);
        ShadowSystemClock.advanceBy(Duration.ofMillis(1));
        assertTrue(AuDeskBridgeManager.shouldTryRelayIpv6(hostnameFallback));
        AuDeskBridgeManager.connectRelayIpv6(hostnameFallback, null, null);
        assertFalse(AuDeskBridgeManager.shouldTryRelayIpv6(hostnameFallback));
        AuDeskBridgeManager.invalidateAllOnlineCache();
        assertTrue(AuDeskBridgeManager.shouldTryRelayIpv6(hostnameFallback));

        // A busy signaling attempt produces UNAVAILABLE and leaves IPv6 in the stream plan.
        relayPathFails.set(false);
        attempts.clear();
        try (Lease afterBusy = AuDeskBridgeManager.acquire(hostnameFallback, null, Priority.INTERACTIVE, false, null)) {
            assertNotNull(afterBusy);
        }
        assertEquals(List.of("LAN", "IPv6", "IPv4"), attempts);
        assertTrue(ApolloRouteSelector.configuredSteps(hostnameFallback, ApolloRouteSelector.RouteMode.AUTO, true)
                .contains(ApolloRouteSelector.RouteStep.RELAY_IPV6));
    }

    @Test
    public void noGlobalIpv6SkipsTheRelayAttemptAndKeepsP2pInThePlan() {
        AuDeskBridgeManager.setLocalIpv6AvailableForTest(() -> false);
        List<Boolean> relayFamilies = new ArrayList<>();
        AuDeskBridgeManager.setTransportForTest(new AuDeskBridgeManager.Transport() {
            public ComputerDetails.AddressTuple discoverLan(Profile p, LimelightCryptoProvider c,
                                                           ApolloRouteSelector.CancelHandle ch) {
                throw new AssertionError("Remote-only acquisition attempted LAN discovery");
            }

            public ApolloIceRoute connectIce(Profile p, LimelightCryptoProvider c, ApolloRouteSelector.CancelHandle ch) {
                throw new AssertionError("ICE was disabled for this remote lease");
            }

            public RelayAttempt connectRelay(Profile p, boolean ipv6, LimelightCryptoProvider c,
                                             ApolloRouteSelector.CancelHandle ch) {
                relayFamilies.add(ipv6);
                return RelayAttempt.UNAVAILABLE;
            }
        }, 30_000L);
        assertNull(AuDeskBridgeManager.acquireRemote(testProfile, null, Priority.BACKGROUND, false, null));
        assertEquals(List.of(false), relayFamilies);
        assertEquals(List.of(ApolloRouteSelector.RouteStep.P2P, ApolloRouteSelector.RouteStep.DIRECT,
                        ApolloRouteSelector.RouteStep.RELAY_IPV4),
                ApolloRouteSelector.configuredSteps(testProfile, ApolloRouteSelector.RouteMode.AUTO, true));
        assertEquals(List.of(ApolloRouteSelector.RouteStep.P2P),
                ApolloRouteSelector.configuredSteps(testProfile, ApolloRouteSelector.RouteMode.P2P, false));
    }

    @Test
    public void onlyGlobalUnicastIpv6Qualifies() throws Exception {
        assertTrue(AuDeskBridgeManager.isGlobalIpv6Address(java.net.InetAddress.getByName("2001:db8::1")));
        for (String address : List.of("::", "::1", "::ffff:192.0.2.10", "fe80::1", "fec0::1",
                "fc00::1", "fd00::1", "ff02::1", "192.0.2.10")) {
            assertFalse(address, AuDeskBridgeManager.isGlobalIpv6Address(java.net.InetAddress.getByName(address)));
        }
    }

    @Test
    public void streamBridgeReadsOuterCounterAndHandlesOldBindings() throws Exception {
        ApolloIceRoute route = ApolloIceRoute.createForTest(new FakePeer(), ApolloIceRoute.LABEL);
        try (ApolloIceRoute legacy = ApolloIceRoute.createForTest(new LegacyPeer(), ApolloIceRoute.LABEL)) {
            assertEquals(-1, legacy.getOuterTotalBytes());
            assertEquals(4096, route.getOuterTotalBytes());
        } finally {
            route.close();
        }
        assertEquals(-1, route.getOuterTotalBytes());
    }

    @Test
    public void fastControlUsesHostnameRelayAndSkipsOnlyTheFailedLanAddress() {
        List<String> attempts = new ArrayList<>();
        ComputerDetails.AddressTuple discovered = new ComputerDetails.AddressTuple("192.0.2.1", 47989);
        AuDeskBridgeManager.setTransportForTest(new AuDeskBridgeManager.Transport() {
            public ComputerDetails.AddressTuple discoverLan(Profile p, LimelightCryptoProvider c, ApolloRouteSelector.CancelHandle ch) {
                attempts.add("LAN");
                return discovered;
            }
            public ApolloIceRoute connectIce(Profile p, LimelightCryptoProvider c, ApolloRouteSelector.CancelHandle ch) {
                attempts.add("ICE");
                return null;
            }
            public RelayAttempt connectRelay(Profile p, boolean ipv6, LimelightCryptoProvider c, ApolloRouteSelector.CancelHandle ch) {
                attempts.add(p.getRelayTarget(ipv6));
                try {
                    return new RelayAttempt(ApolloIceRoute.createForTest(new FakePeer(), ApolloIceRoute.LABEL_RELAY_IPV4), false);
                } catch (Exception e) {
                    throw new AssertionError(e);
                }
            }
        }, 30_000L);
        Profile hostnameOnly = testProfile.withEndpoints(3478, 3479, "", "");
        try (Lease lease = AuDeskBridgeManager.acquire(hostnameOnly, null, Priority.INTERACTIVE, false, null,
                new ComputerDetails.AddressTuple(discovered.address, discovered.port))) {
            assertNotNull(lease);
            assertTrue(lease.isBridged());
        }
        assertEquals(List.of("LAN", "audesk.example.com:3479"), attempts);
        attempts.clear();
        try (Lease lease = AuDeskBridgeManager.acquire(hostnameOnly, null, Priority.INTERACTIVE, false, null,
                new ComputerDetails.AddressTuple(discovered.address, discovered.port + 1))) {
            assertNotNull(lease);
            assertEquals(discovered, lease.address);
            assertFalse(lease.isBridged());
        }
        assertEquals(List.of("LAN"), attempts);
    }

    @Test
    public void quitAppUsesLanThenRelayWithoutTryingIce() throws Exception {
        Profile hostnameOnly = testProfile.withEndpoints(3478, 3479, "", "");
        ApolloRouteStore.saveProfile(context, hostnameOnly);
        List<String> attempts = new ArrayList<>();
        AuDeskBridgeManager.setTransportForTest(new AuDeskBridgeManager.Transport() {
            public ComputerDetails.AddressTuple discoverLan(Profile p, LimelightCryptoProvider c, ApolloRouteSelector.CancelHandle ch) {
                attempts.add("LAN");
                return null;
            }
            public ApolloIceRoute connectIce(Profile p, LimelightCryptoProvider c, ApolloRouteSelector.CancelHandle ch) {
                attempts.add("ICE");
                return null;
            }
            public RelayAttempt connectRelay(Profile p, boolean ipv6, LimelightCryptoProvider c, ApolloRouteSelector.CancelHandle ch) {
                attempts.add(p.getRelayTarget(ipv6));
                return RelayAttempt.UNAVAILABLE;
            }
        }, 30_000L);
        ComputerDetails computer = new ComputerDetails();
        computer.uuid = hostnameOnly.apolloUuid;
        computer.name = hostnameOnly.hostName;
        CountDownLatch complete = new CountDownLatch(1);
        try (var controller = Robolectric.buildActivity(Activity.class).setup()) {
            ServerHelper.doQuit(controller.get(), computer, new NvApp("Test app"),
                    mock(ComputerManagerBinder.class), complete::countDown);
            assertTrue(complete.await(5, TimeUnit.SECONDS));
        }
        assertEquals(List.of("LAN", "audesk.example.com:3479"), attempts);
    }

    @Test
    public void remoteOnlineCacheNeverStoresLoopbackActiveAddressAndInvalidates() {
        ComputerDetails details = new ComputerDetails();
        details.uuid = "uuid-gaming-pc";
        details.name = "Gaming-PC";
        details.state = ComputerDetails.State.ONLINE;
        details.pairState = PairingManager.PairState.PAIRED;
        details.httpsServerInfoSynced = true;
        details.activeAddress = new ComputerDetails.AddressTuple("127.0.0.1", 47989);

        AuDeskBridgeManager.recordRemoteOnline(testProfile.apolloCertSha256, details);
        ComputerDetails cached = AuDeskBridgeManager.getCachedRemoteOnline(testProfile.apolloCertSha256, "uuid-gaming-pc");
        assertNotNull(cached);
        assertTrue(cached.viaAuDeskBridge);
        assertNull("Loopback address must NEVER be exposed as reusable activeAddress (#02)", cached.activeAddress);

        // Updating a computer that previously had a stale LAN IP clears stale activeAddress when viaAuDeskBridge=true.
        ComputerDetails existing = new ComputerDetails();
        existing.uuid = "uuid-gaming-pc";
        existing.activeAddress = new ComputerDetails.AddressTuple("192.168.1.50", 47989);
        existing.update(cached);
        assertTrue(existing.viaAuDeskBridge);
        assertNull(existing.activeAddress);

        AuDeskBridgeManager.invalidateOnlineCache(testProfile.apolloCertSha256);
        assertNull(AuDeskBridgeManager.getCachedRemoteOnline(testProfile.apolloCertSha256, "uuid-gaming-pc"));
    }

    @Test
    public void profileLifecycleResolvesUnpairedHostWithoutServerCert() {
        Profile p = new Profile(
                "https://audesk.example.com",
                "0123456789abcdef",
                "LivingRoom-PC",
                repeatHex("cc", 32),
                3478,
                3479,
                "203.0.113.10",
                "",
                1700000000L,
                "",
                true,
                false
        );
        ApolloRouteStore.saveProfile(context, p);
        assertEquals(1, ApolloRouteStore.listPendingPcAdds().size());

        // Mark PC added with its Apollo UUID (before PIN pairing, serverCert is still null).
        ApolloRouteStore.markPcAdded(context, p.apolloCertSha256, "apollo-uuid-1234");
        ApolloRouteStore.clearCacheForTest();
        assertTrue(ApolloRouteStore.listPendingPcAdds().isEmpty());

        ComputerDetails unpaired = new ComputerDetails();
        unpaired.uuid = "apollo-uuid-1234";
        unpaired.name = "LivingRoom-PC";
        unpaired.serverCert = null;

        Profile resolved = ApolloRouteStore.findForComputer(unpaired);
        assertNotNull("Must find AuDesk profile by apolloUuid before serverCert is pinned (#01)", resolved);
        assertEquals(p.apolloCertSha256, resolved.apolloCertSha256);
        assertFalse(resolved.apolloPaired);

        ApolloRouteStore.markApolloPaired(context, p.apolloCertSha256, "apollo-uuid-1234");
        ApolloRouteStore.clearCacheForTest();
        Profile afterPair = ApolloRouteStore.findByCertSha256(p.apolloCertSha256);
        assertNotNull(afterPair);
        assertTrue(afterPair.apolloPaired);
    }

    private static String repeatHex(String pair, int count) {
        StringBuilder sb = new StringBuilder(pair.length() * count);
        for (int i = 0; i < count; i++) sb.append(pair);
        return sb.toString();
    }
}
