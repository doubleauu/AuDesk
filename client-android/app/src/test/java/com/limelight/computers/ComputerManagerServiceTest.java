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

import static org.junit.Assert.*;

@RunWith(RobolectricTestRunner.class)
@Config(sdk = 33)
public class ComputerManagerServiceTest {
    private static final String UUID = "test-pc";
    private static final String CERT = "ab".repeat(32);

    public static class TestService extends ComputerManagerService {
        int httpPolls;
        boolean added;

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

        @Override
        void addTuple(ComputerDetails details) {
            // Inspect state at the earliest instant a new background poll can run.
            assertEquals(CERT, ApolloRouteStore.findForComputer(details).apolloCertSha256);
            assertTrue(ApolloRouteStore.listPendingPcAdds().isEmpty());
            assertNotNull(AuDeskBridgeManager.getCachedRemoteOnline(CERT, UUID));
            try {
                assertTrue(parallelPollPc(details).viaAuDeskBridge);
            } catch (InterruptedException e) {
                throw new AssertionError(e);
            }
            super.addTuple(details);
            added = true;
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
            ComputerDetails added = binder.addAuDeskComputerBlocking(
                    new ComputerDetails.AddressTuple("127.0.0.1", 47989), true, CERT);
            assertNotNull(added);
            assertTrue(service.added);
            assertNull(added.activeAddress);
            assertEquals(1, service.httpPolls);
        } finally {
            AuDeskBridgeManager.invalidateAllOnlineCache();
            controller.destroy();
        }
    }
}
