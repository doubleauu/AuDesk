package com.limelight.computers;

import android.content.Intent;
import android.content.ServiceConnection;

import com.limelight.nvstream.ApolloRouteStore;
import com.limelight.nvstream.AuDeskBridgeManager;
import com.limelight.nvstream.http.ComputerDetails;

import org.junit.Test;
import org.junit.runner.RunWith;
import org.robolectric.Robolectric;
import org.robolectric.RobolectricTestRunner;
import org.robolectric.android.controller.ServiceController;
import org.robolectric.annotation.Config;
import org.robolectric.util.ReflectionHelpers;

import java.util.List;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.FutureTask;
import java.util.concurrent.TimeUnit;

import static org.junit.Assert.*;

@RunWith(RobolectricTestRunner.class)
@Config(sdk = 33)
public class ComputerManagerServiceTest {
    private static final String UUID = "test-pc";
    private static final String CERT = "ab".repeat(32);

    public static class TestService extends ComputerManagerService {
        int httpPolls;

        // mDNS is an independent service; this test supplies its own server-info responses.
        @Override
        public boolean bindService(Intent intent, ServiceConnection connection, int flags) {
            return false;
        }

        @Override
        ComputerDetails tryPollIp(ComputerDetails seed, ComputerDetails.AddressTuple address) {
            httpPolls++;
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
}
