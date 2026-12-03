package com.limelight.computers;

import android.content.Intent;
import android.content.Context;
import android.content.ServiceConnection;

import com.limelight.AppView;
import com.limelight.binding.PlatformBinding;
import com.limelight.grid.assets.DiskAssetLoader;
import com.limelight.nvstream.ApolloRouteSelector;
import com.limelight.nvstream.ApolloRouteStore;
import com.limelight.nvstream.AuDeskBridgeManager;
import com.limelight.nvstream.http.ComputerDetails;
import com.limelight.nvstream.http.NvHTTP;
import com.limelight.nvstream.http.PairingManager;

import org.junit.After;
import org.junit.Before;
import org.junit.Test;
import org.mockito.MockedConstruction;
import org.mockito.MockedStatic;
import org.junit.runner.RunWith;
import org.robolectric.Robolectric;
import org.robolectric.RobolectricTestRunner;
import org.robolectric.android.controller.ServiceController;
import org.robolectric.annotation.Config;
import org.robolectric.util.ReflectionHelpers;

import java.io.ByteArrayInputStream;
import java.io.File;
import java.io.IOException;
import java.security.cert.X509Certificate;
import java.util.List;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.FutureTask;
import java.util.concurrent.TimeUnit;

import static org.junit.Assert.*;
import static org.mockito.Mockito.*;

@RunWith(RobolectricTestRunner.class)
@Config(sdk = 33)
public class ComputerManagerServiceTest {
    private static final String UUID = "test-pc";
    private static final String CERT = "ab".repeat(32);

    public static class TestService extends ComputerManagerService {
        int httpPolls;
        final List<ComputerDetails.AddressTuple> polledAddresses = new CopyOnWriteArrayList<>();

        // mDNS is an independent service; this test supplies its own server-info responses.
        @Override
        public boolean bindService(Intent intent, ServiceConnection connection, int flags) {
            return false;
        }

        @Override
        ComputerDetails tryPollIp(ComputerDetails seed, ComputerDetails.AddressTuple address) {
            httpPolls++;
            polledAddresses.add(address);
            ComputerDetails details = new ComputerDetails();
            details.uuid = UUID;
            details.name = "Test PC";
            return details;
        }

        void assertPublishedProfile(ComputerDetails details) {
            // Inspect state at the earliest instant a new background poll can run.
            assertEquals(CERT, ApolloRouteStore.findForComputer(details).apolloCertSha256);
            assertTrue(ApolloRouteStore.listPendingPcAdds().isEmpty());
            assertNotNull(AuDeskBridgeManager.getCachedRemoteOnline(CERT, UUID));
            try {
                assertTrue(parallelPollPc(details).details.viaAuDeskBridge);
            } catch (InterruptedException e) {
                throw new AssertionError(e);
            }
        }
    }

    public static class StalePollService extends TestService {
        final CountDownLatch pollStarted = new CountDownLatch(1);
        final CountDownLatch releasePoll = new CountDownLatch(1);
        volatile boolean deliverRemoteResult;

        @Override
        PollResult parallelPollPc(ComputerDetails details) throws InterruptedException {
            if (!deliverRemoteResult) return super.parallelPollPc(details);
            pollStarted.countDown();
            assertTrue(releasePoll.await(5, TimeUnit.SECONDS));
            ComputerDetails remote = new ComputerDetails(details);
            remote.state = ComputerDetails.State.ONLINE;
            remote.viaAuDeskBridge = true;
            return new PollResult(remote, CERT);
        }
    }

    @Test
    public void bridgedAddPublishesProfileAndOnlineStateBeforePolling() {
        ServiceController<TestService> controller = Robolectric.buildService(TestService.class).create();
        TestService service = controller.get();
        try {
            ApolloRouteStore.saveProfile(service, new ApolloRouteStore.Profile("https://audesk.example.com",
                    "0123456789abcdef", "Test PC", CERT, 3478, 3479, "192.0.2.1", "", 1, "", true, false));
            ComputerManagerService.ComputerManagerBinder binder =
                    (ComputerManagerService.ComputerManagerBinder) service.onBind(null);
            List<ComputerDetails> snapshots = new CopyOnWriteArrayList<>();
            ReflectionHelpers.setField(service, "listener", (ComputerManagerListener) details -> {
                service.assertPublishedProfile(details);
                snapshots.add(details);
            });
            ComputerDetails added = binder.addAuDeskComputerBlocking(
                    new ComputerDetails.AddressTuple("127.0.0.1", 47989), true, CERT);
            assertNotNull(added);
            assertEquals(1, snapshots.size());
            assertNull(added.activeAddress);
            assertEquals(1, service.httpPolls);
        } finally {
            AuDeskBridgeManager.invalidateAllOnlineCache();
            controller.destroy();
        }
    }

    @Test
    public void oldNetworkPollCannotRestoreOnlineStateOrCache() throws Exception {
        ServiceController<StalePollService> controller = Robolectric.buildService(StalePollService.class).create();
        StalePollService service = controller.get();
        List<ComputerDetails> snapshots = new CopyOnWriteArrayList<>();
        try {
            ApolloRouteStore.saveProfile(service, new ApolloRouteStore.Profile("https://audesk.example.com",
                    "0123456789abcdef", "Test PC", CERT, 3478, 3479, "", "", 1, "", true, false));
            ComputerManagerService.ComputerManagerBinder binder =
                    (ComputerManagerService.ComputerManagerBinder) service.onBind(null);
            assertNotNull(binder.addAuDeskComputerBlocking(new ComputerDetails.AddressTuple("127.0.0.1", 47989), true, CERT));
            ComputerDetails live = binder.getComputer(UUID);
            long oldGeneration = service.resetNetworkState(ComputerDetails.State.UNKNOWN);
            ReflectionHelpers.setField(service, "listener", (ComputerManagerListener) snapshots::add);

            service.deliverRemoteResult = true;
            FutureTask<Boolean> stalePoll = new FutureTask<>(() -> service.runPoll(live, false, 0, oldGeneration));
            new Thread(stalePoll, "old network poll").start();
            assertTrue(service.pollStarted.await(5, TimeUnit.SECONDS));
            long currentGeneration = service.resetNetworkState(ComputerDetails.State.OFFLINE);
            service.releasePoll.countDown();
            assertFalse(stalePoll.get(5, TimeUnit.SECONDS));

            assertNull(AuDeskBridgeManager.getCachedRemoteOnline(CERT, UUID));
            assertEquals(ComputerDetails.State.OFFLINE, live.state);
            assertEquals(1, snapshots.size());
            assertEquals(ComputerDetails.State.OFFLINE, snapshots.get(0).state);

            assertTrue(service.runPoll(live, false, 0, currentGeneration));
            assertEquals(ComputerDetails.State.ONLINE, live.state);
            assertNotNull(AuDeskBridgeManager.getCachedRemoteOnline(CERT, UUID));
            assertEquals(ComputerDetails.State.ONLINE, snapshots.get(1).state);
            assertEquals(ComputerDetails.State.OFFLINE, snapshots.get(0).state);
        } finally {
            service.releasePoll.countDown();
            AuDeskBridgeManager.invalidateAllOnlineCache();
            controller.destroy();
        }
    }

    private static final ComputerDetails.AddressTuple LOOPBACK =
            new ComputerDetails.AddressTuple("127.0.0.1", 47989);
    private static final ComputerDetails.AddressTuple LAN =
            new ComputerDetails.AddressTuple("192.0.2.2", 47989);
    private static final String APP_LIST =
            "<root status_code='200'><App><AppTitle>Desktop</AppTitle><ID>1</ID></App></root>";

    private ServiceController<TestService> controller;
    private TestService service;
    private ComputerManagerService.ComputerManagerBinder binder;

    @Before
    public void startService() {
        controller = Robolectric.buildService(TestService.class).create();
        service = controller.get();
        binder = (ComputerManagerService.ComputerManagerBinder) service.onBind(null);
        ApolloRouteStore.init(service);
        ApolloRouteStore.clearCacheForTest();
    }

    @After
    public void stopService() {
        AuDeskBridgeManager.invalidateAllOnlineCache();
        controller.destroy();
    }

    private ApolloRouteStore.Profile bindHost(String cert, String uuid, String name) {
        ApolloRouteStore.Profile profile = new ApolloRouteStore.Profile("https://audesk.example.com",
                "0123456789abcdef", name, cert, 3478, 3479, "", "", 1, uuid, true, false);
        ApolloRouteStore.saveProfile(service, profile);
        return profile;
    }

    @Test
    public void deleteUnbindsMatchingUuidAndClearsCacheWithoutAffectingOtherProfiles() {
        ApolloRouteStore.Profile profile = bindHost(CERT, UUID, "Test PC");
        ApolloRouteStore.Profile other = bindHost("cd".repeat(32), "other-pc", "Test PC");
        assertNotNull(binder.addAuDeskComputerBlocking(LOOPBACK, true, CERT));
        assertNotNull(AuDeskBridgeManager.getCachedRemoteOnline(CERT, UUID));
        ComputerDetails otherComputer = new ComputerDetails();
        otherComputer.uuid = other.apolloUuid;
        AuDeskBridgeManager.recordRemoteOnline(other.apolloCertSha256, otherComputer);

        try (MockedStatic<ApolloRouteStore> store = mockStatic(ApolloRouteStore.class, CALLS_REAL_METHODS)) {
            store.when(() -> ApolloRouteStore.revokeSelfAsync(any(), any())).thenAnswer(call -> {
                assertNotNull(ApolloRouteStore.findByCertSha256(profile.apolloCertSha256));
                return null;
            });
            binder.removeComputer(new ComputerDetails(binder.getComputer(UUID)));
            store.verify(() -> ApolloRouteStore.revokeSelfAsync(
                    argThat(p -> profile.apolloCertSha256.equals(p.apolloCertSha256)), any()));
        }

        ApolloRouteStore.clearCacheForTest();
        assertNull(binder.getComputer(UUID));
        assertNull(ApolloRouteStore.findByCertSha256(profile.apolloCertSha256));
        assertNull(AuDeskBridgeManager.getCachedRemoteOnline(CERT, UUID));
        assertNotNull(ApolloRouteStore.findByCertSha256(other.apolloCertSha256));
        assertNotNull(AuDeskBridgeManager.getCachedRemoteOnline(other.apolloCertSha256, other.apolloUuid));
        assertNull("An in-flight pending reconciliation cannot restore a deleted host",
                binder.addAuDeskComputerBlocking(LOOPBACK, true, CERT));
        assertNull(binder.getComputer(UUID));
    }

    @Test
    public void deleteCanMatchByPinnedCertAndIgnoresSameNameUnboundPc() throws Exception {
        X509Certificate cert = PlatformBinding.getCryptoProvider(service).getClientCertificate();
        String fingerprint = ApolloRouteStore.certificateSha256(cert);
        bindHost(fingerprint, "", "Test PC");
        assertNotNull(binder.addAuDeskComputerBlocking(LAN, false));
        ComputerDetails pc = binder.getComputer(UUID);

        try (MockedStatic<ApolloRouteStore> store = mockStatic(ApolloRouteStore.class, CALLS_REAL_METHODS)) {
            store.when(() -> ApolloRouteStore.revokeSelfAsync(any(), any())).thenAnswer(call -> null);
            binder.removeComputer(pc);
            store.verify(() -> ApolloRouteStore.revokeSelfAsync(any(), any()), never());
        }
        assertNotNull(ApolloRouteStore.findByCertSha256(fingerprint));

        assertNotNull(binder.addAuDeskComputerBlocking(LAN, false));
        pc = binder.getComputer(UUID);
        pc.serverCert = cert;
        try (MockedStatic<ApolloRouteStore> store = mockStatic(ApolloRouteStore.class, CALLS_REAL_METHODS)) {
            store.when(() -> ApolloRouteStore.revokeSelfAsync(any(), any())).thenAnswer(call -> null);
            binder.removeComputer(pc);
            store.verify(() -> ApolloRouteStore.revokeSelfAsync(any(), any()));
        }
        assertNull(ApolloRouteStore.findByCertSha256(fingerprint));
    }

    @Test
    public void unbindRemovesTheComputerDatabaseRowAssetsAndPreferences() throws Exception {
        ApolloRouteStore.Profile profile = bindHost(CERT, UUID, "Test PC");
        assertNotNull(binder.addAuDeskComputerBlocking(LOOPBACK, true, CERT));
        File cover = new DiskAssetLoader(service).getFile(UUID, 1);
        assertTrue(cover.getParentFile().mkdirs() || cover.getParentFile().isDirectory());
        assertTrue(cover.createNewFile());
        android.content.SharedPreferences hidden =
                service.getSharedPreferences(AppView.HIDDEN_APPS_PREF_FILENAME, Context.MODE_PRIVATE);
        hidden.edit().putString(UUID, "test-app").commit();

        try (MockedStatic<ApolloRouteStore> store = mockStatic(ApolloRouteStore.class, CALLS_REAL_METHODS)) {
            store.when(() -> ApolloRouteStore.revokeSelfAsync(any(), any())).thenAnswer(call -> null);
            binder.removeAuDeskBinding(profile);
            store.verify(() -> ApolloRouteStore.revokeSelfAsync(
                    argThat(p -> profile.hostId.equals(p.hostId) && CERT.equals(p.apolloCertSha256)), any()));
        }
        assertNull(binder.getComputer(UUID));
        assertNull(ApolloRouteStore.findByCertSha256(CERT));
        assertNull(AuDeskBridgeManager.getCachedRemoteOnline(CERT, UUID));
        assertFalse(cover.exists());
        assertFalse(hidden.contains(UUID));
        ComputerDatabaseManager db = new ComputerDatabaseManager(service);
        try {
            assertNull(db.getComputerByUUID(UUID));
        } finally {
            db.close();
        }
    }

    @Test
    public void pairedPollBypassesAnUnsyncedRemoteCacheEntry() throws Exception {
        bindHost(CERT, UUID, "Test PC");
        ComputerDetails seed = new ComputerDetails();
        seed.uuid = UUID;
        seed.localAddress = LAN;
        AuDeskBridgeManager.recordRemoteOnline(CERT, seed);
        assertTrue(service.parallelPollPc(seed).details.viaAuDeskBridge);
        assertEquals(0, service.httpPolls);

        seed.serverCert = PlatformBinding.getCryptoProvider(service).getClientCertificate();
        try (MockedStatic<ApolloRouteSelector> selector = mockStatic(ApolloRouteSelector.class)) {
            selector.when(() -> ApolloRouteSelector.discoverVerifiedLanAddressV2(any(), any(), isNull()))
                    .thenReturn(LAN);
            assertEquals(LAN, service.parallelPollPc(seed).details.activeAddress);
        }
        assertEquals(List.of(LAN), service.polledAddresses);
        assertEquals(1, service.httpPolls);
    }

    @Test
    public void boundPollSkipsStaleAddressesAndEntersRemoteBridge() throws Exception {
        bindHost(CERT, UUID, "Test PC");
        ComputerDetails seed = new ComputerDetails();
        seed.uuid = UUID;
        seed.localAddress = LAN;
        seed.manualAddress = new ComputerDetails.AddressTuple("192.0.2.10", 47989);
        seed.remoteAddress = new ComputerDetails.AddressTuple("198.51.100.10", 47989);
        seed.ipv6Address = new ComputerDetails.AddressTuple("2001:db8::10", 47989);
        AuDeskBridgeManager.Lease lease = mock(AuDeskBridgeManager.Lease.class);
        ReflectionHelpers.setField(lease, "address", LOOPBACK);
        try (MockedStatic<ApolloRouteSelector> selector = mockStatic(ApolloRouteSelector.class);
             MockedStatic<AuDeskBridgeManager> bridge = mockStatic(AuDeskBridgeManager.class, CALLS_REAL_METHODS)) {
            bridge.when(() -> AuDeskBridgeManager.acquireRemote(any(), any(),
                    eq(AuDeskBridgeManager.Priority.BACKGROUND), eq(false), isNull())).thenReturn(lease);
            assertTrue(service.parallelPollPc(seed).details.viaAuDeskBridge);
            selector.verify(() -> ApolloRouteSelector.discoverVerifiedLanAddressV2(any(), any(), isNull()));
            verify(lease).close();
        }
        assertEquals(List.of(LOOPBACK), service.polledAddresses);
    }

    @Test
    public void bridgedAddScrubsPersistedLegacyAddressesAndKeepsKnownLan() {
        bindHost(CERT, UUID, "Test PC");
        ComputerDatabaseManager db = new ComputerDatabaseManager(service);
        try {
            ComputerDetails legacy = new ComputerDetails();
            legacy.uuid = UUID;
            legacy.name = "Test PC";
            legacy.localAddress = LAN;
            legacy.manualAddress = new ComputerDetails.AddressTuple("192.0.2.10", 47989);
            legacy.remoteAddress = new ComputerDetails.AddressTuple("198.51.100.10", 47989);
            assertTrue(db.updateComputer(legacy));
            assertNotNull(binder.addAuDeskComputerBlocking(LOOPBACK, true, CERT));
            ComputerDetails saved = db.getComputerByUUID(UUID);
            assertEquals(LAN, saved.localAddress);
            assertNull(saved.manualAddress);
            assertNull(saved.remoteAddress);
        } finally {
            db.close();
        }
    }

    @Test
    public void pairingCommitsAuthenticatedFieldsAndPostPairCache() throws Exception {
        bindHost(CERT, UUID, "Test PC (Sandbox)");
        assertNotNull(binder.addAuDeskComputerBlocking(LOOPBACK, true, CERT));
        X509Certificate cert = PlatformBinding.getCryptoProvider(service).getClientCertificate();
        NvHTTP pairingHttp = mock(NvHTTP.class);
        when(pairingHttp.getComputerDetails(true)).thenReturn(authenticatedInfo());

        ComputerDatabaseManager db = new ComputerDatabaseManager(service);
        ComputerDetails legacy = db.getComputerByUUID(UUID);
        legacy.manualAddress = new ComputerDetails.AddressTuple("192.0.2.10", 47989);
        legacy.remoteAddress = new ComputerDetails.AddressTuple("198.51.100.10", 47989);
        assertTrue(db.updateComputer(legacy));

        assertTrue(binder.commitPairedComputer(UUID, cert, pairingHttp, LOOPBACK, 47984, true));

        ComputerDetails pc = binder.getComputer(UUID);
        assertEquals(cert, pc.serverCert);
        assertEquals(PairingManager.PairState.PAIRED, pc.pairState);
        assertEquals(17, pc.permission);
        assertEquals(987, pc.runningGameId);
        assertEquals(List.of("Test Command"), pc.serverCommands);
        assertTrue(pc.vDisplaySupported);
        assertTrue(pc.vDisplayDriverReady);
        assertTrue(pc.httpsServerInfoSynced);
        assertNull(pc.activeAddress);
        assertTrue(ApolloRouteStore.findByCertSha256(CERT).apolloPaired);
        assertEquals("Test PC", ApolloRouteStore.findByCertSha256(CERT).hostName);
        assertTrue(AuDeskBridgeManager.getCachedRemoteOnline(CERT, UUID, true).vDisplayDriverReady);

        try {
            ComputerDetails saved = db.getComputerByUUID(UUID);
            assertEquals(cert, saved.serverCert);
            assertFalse(saved.httpsServerInfoSynced);
            assertNull(saved.manualAddress);
            assertNull(saved.remoteAddress);
        } finally {
            db.close();
        }
    }

    @Test
    public void pairingSurvivesServerInfoFailureAndInvalidatesOldCache() throws Exception {
        bindHost(CERT, UUID, "Test PC");
        assertNotNull(binder.addAuDeskComputerBlocking(LOOPBACK, true, CERT));
        assertNotNull(AuDeskBridgeManager.getCachedRemoteOnline(CERT, UUID));
        X509Certificate cert = PlatformBinding.getCryptoProvider(service).getClientCertificate();
        NvHTTP pairingHttp = mock(NvHTTP.class);
        when(pairingHttp.getComputerDetails(true)).thenThrow(new IOException("Test timeout"));

        assertTrue(binder.commitPairedComputer(UUID, cert, pairingHttp, LOOPBACK, 47984, true));

        ComputerDetails pc = binder.getComputer(UUID);
        assertEquals(cert, pc.serverCert);
        assertEquals(PairingManager.PairState.PAIRED, pc.pairState);
        assertFalse(pc.httpsServerInfoSynced);
        assertNull(AuDeskBridgeManager.getCachedRemoteOnline(CERT, UUID));
    }

    @Test
    public void appListPollRefreshesCapabilitiesAndCachesCoversOnItsOpenLease() throws Exception {
        pollBridgedAppList(true);
    }

    @Test
    public void appListPollDoesNotCacheUnsyncedPairedSnapshot() throws Exception {
        pollBridgedAppList(false);
    }

    private void pollBridgedAppList(boolean serverInfoAvailable) throws Exception {
        bindHost(CERT, UUID, "Test PC");
        assertNotNull(binder.addAuDeskComputerBlocking(LOOPBACK, true, CERT));
        ApolloRouteStore.Profile profile = ApolloRouteStore.findByCertSha256(CERT);
        long generation = service.resetNetworkState(ComputerDetails.State.ONLINE);
        ComputerDetails pc = binder.getComputer(UUID);
        pc.serverCert = PlatformBinding.getCryptoProvider(service).getClientCertificate();
        pc.pairState = PairingManager.PairState.PAIRED;
        pc.rawAppList = APP_LIST;
        ComputerDetails staleSeed = new ComputerDetails(pc);
        staleSeed.serverCert = null;
        PollingTuple tuple = ReflectionHelpers.callInstanceMethod(service, "findTuple",
                ReflectionHelpers.ClassParameter.from(String.class, UUID));
        List<ComputerDetails> snapshots = new CopyOnWriteArrayList<>();
        ReflectionHelpers.setField(service, "listener", (ComputerManagerListener) snapshots::add);

        AuDeskBridgeManager.Lease lease = mock(AuDeskBridgeManager.Lease.class);
        ReflectionHelpers.setField(lease, "address", LOOPBACK);
        ReflectionHelpers.setField(lease, "httpsPort", 47984);
        when(lease.isValid()).thenReturn(true);
        when(lease.isBridged()).thenReturn(true);

        try (MockedStatic<AuDeskBridgeManager> bridge = mockStatic(AuDeskBridgeManager.class, CALLS_REAL_METHODS);
             MockedConstruction<NvHTTP> requests = mockConstruction(NvHTTP.class, (http, construction) -> {
                 assertEquals(pc.serverCert, construction.arguments().get(3));
                 when(http.getAppListRaw()).thenReturn(APP_LIST);
                 when(http.getComputerDetails(true)).thenAnswer(call -> {
                     verify(lease, never()).close();
                     return serverInfoAvailable ? authenticatedInfo() : new ComputerDetails();
                 });
                 when(http.getBoxArt(any(), anyLong())).thenAnswer(call -> {
                     verify(lease, never()).close();
                     return new ByteArrayInputStream(new byte[]{1, 2, 3});
                 });
             })) {
            bridge.when(() -> AuDeskBridgeManager.acquire(eq(profile), any(),
                    eq(AuDeskBridgeManager.Priority.INTERACTIVE), eq(false), isNull(), isNull())).thenReturn(lease);
            ComputerManagerService.AppListResult result =
                    binder.createAppListPoller(pc).fetchAppListRaw(staleSeed, tuple, generation);
            assertEquals(APP_LIST, result.raw);
            assertTrue(result.cachedBoxArt);
            assertTrue(new DiskAssetLoader(service).getFile(UUID, 1).isFile());
            assertEquals(serverInfoAvailable, pc.httpsServerInfoSynced);
            assertEquals(serverInfoAvailable, pc.vDisplaySupported);
            assertEquals(1, requests.constructed().size());
            verify(lease).close();
            ComputerDetails cached = AuDeskBridgeManager.getCachedRemoteOnline(CERT, UUID);
            if (serverInfoAvailable) {
                assertEquals(1, snapshots.size());
                assertEquals(APP_LIST, snapshots.get(0).rawAppList);
                assertTrue(snapshots.get(0).vDisplayDriverReady);
                assertTrue(cached.httpsServerInfoSynced);
                assertEquals(pc.serverCert, cached.serverCert);
            } else {
                assertTrue(snapshots.isEmpty());
                assertNull(cached);
            }
        }
    }

    private static ComputerDetails authenticatedInfo() {
        ComputerDetails result = new ComputerDetails();
        result.uuid = UUID;
        result.name = "Test PC";
        result.state = ComputerDetails.State.ONLINE;
        result.pairState = PairingManager.PairState.PAIRED;
        result.httpsServerInfoSynced = true;
        result.vDisplaySupported = true;
        result.vDisplayDriverReady = true;
        result.permission = 17;
        result.runningGameId = 987;
        result.serverCommands = List.of("Test Command");
        return result;
    }

}
