package com.limelight.nvstream;

import android.content.Context;
import android.graphics.Bitmap;

import androidx.test.core.app.ApplicationProvider;

import com.limelight.grid.assets.CachedAppAssetLoader;
import com.limelight.grid.assets.CachedAppAssetLoader.LoaderTuple;
import com.limelight.grid.assets.DiskAssetLoader;
import com.limelight.grid.assets.MemoryAssetLoader;
import com.limelight.grid.assets.NetworkAssetLoader;
import com.limelight.grid.assets.ScaledBitmap;
import com.limelight.nvstream.http.ComputerDetails;
import com.limelight.nvstream.http.NvApp;
import com.limelight.nvstream.http.NvHTTP;

import org.junit.After;
import org.junit.Before;
import org.junit.Test;
import org.junit.runner.RunWith;
import org.mockito.MockedConstruction;
import org.robolectric.RobolectricTestRunner;
import org.robolectric.annotation.Config;
import org.robolectric.util.ReflectionHelpers;

import java.io.ByteArrayInputStream;
import java.io.IOException;
import java.io.InputStream;
import java.util.List;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;

import static org.junit.Assert.*;
import static org.mockito.Mockito.*;

@RunWith(RobolectricTestRunner.class)
@Config(sdk = 33)
public class BridgedBoxArtTest {
    private static final int FIVE_MB = 5 * 1024 * 1024;
    private static final byte[] ART = {1, 2, 3, 4};

    private final AtomicInteger handshakes = new AtomicInteger();
    private ApolloRouteStore.Profile profile;
    private ComputerDetails pc;
    private DiskAssetLoader disk;
    private NetworkAssetLoader network;

    @Before
    public void setUp() throws Exception {
        Context context = ApplicationProvider.getApplicationContext();
        pc = new ComputerDetails();
        pc.uuid = "bridged-cover-test";
        pc.viaAuDeskBridge = true;
        profile = new ApolloRouteStore.Profile("https://audesk.example.com", "0123456789abcdef",
                "Test PC", "ab".repeat(32), 3478, 3479, "192.0.2.1", "", 1, pc.uuid, false, true);
        ApolloRouteStore.clearCacheForTest();
        ApolloRouteStore.saveProfile(context, profile);
        disk = new DiskAssetLoader(context);
        network = new NetworkAssetLoader(context, "test-client");

        AuDeskBridgeManager.Transport transport = mock(AuDeskBridgeManager.Transport.class);
        when(transport.connectRelay(eq(profile), eq(false), any(), any())).thenAnswer(call -> {
            handshakes.incrementAndGet();
            return new ApolloIceRoute.RelayAttempt(ApolloIceRoute.createForTest(
                    new AuDeskBridgeManagerTest.FakePeer(), ApolloIceRoute.LABEL_RELAY_IPV4), false);
        });
        when(transport.connectIce(any(), any(), any())).thenThrow(new AssertionError("Box art must use the relay"));
        AuDeskBridgeManager.setTransportForTest(transport, 30_000);
    }

    @After
    public void tearDown() {
        AuDeskBridgeManager.setTransportForTest(null, 30_000);
    }

    @Test
    public void concurrentLoadsShareTheDiskResultAndReleaseTheLeaseBeforeReturning() throws Exception {
        LoaderTuple tuple = cover(1);
        CountDownLatch reading = new CountDownLatch(1);
        CountDownLatch waiting = new CountDownLatch(2);
        CountDownLatch releaseRequest = new CountDownLatch(1);
        ExecutorService threads = Executors.newFixedThreadPool(3);
        try {
            Future<byte[]> first = threads.submit(() -> {
                try (MockedConstruction<NvHTTP> http = mockConstruction(NvHTTP.class, (mock, construction) ->
                        when(mock.getBoxArt(eq(tuple.app), anyLong())).thenAnswer(call -> {
                            assertTrue(AuDeskBridgeManager.hasActiveSlot());
                            reading.countDown();
                            assertTrue(releaseRequest.await(5, TimeUnit.SECONDS));
                            return new ByteArrayInputStream(ART);
                        }))) {
                    return readCover(tuple);
                }
            });
            assertTrue(reading.await(5, TimeUnit.SECONDS));
            Future<byte[]> second = threads.submit(() -> {
                waiting.countDown();
                return readCover(tuple);
            });
            Future<byte[]> third = threads.submit(() -> {
                waiting.countDown();
                return readCover(tuple);
            });
            assertTrue(waiting.await(5, TimeUnit.SECONDS));
            releaseRequest.countDown();

            assertArrayEquals(ART, first.get(5, TimeUnit.SECONDS));
            assertArrayEquals(ART, second.get(5, TimeUnit.SECONDS));
            assertArrayEquals(ART, third.get(5, TimeUnit.SECONDS));
            assertEquals(1, handshakes.get());
            assertTrue(disk.checkCacheExists(tuple));
        } finally {
            releaseRequest.countDown();
            threads.shutdownNow();
        }
    }

    @Test
    public void httpFailureAndOversizeBodyReleaseTheirLeasesAndLeaveNoCacheFile() throws Exception {
        AtomicBoolean streamClosed = new AtomicBoolean();
        LoaderTuple failed = cover(1);
        LoaderTuple oversized = cover(2);
        LoaderTuple allowed = cover(3);
        try (MockedConstruction<NvHTTP> http = mockConstruction(NvHTTP.class, (mock, construction) -> {
            when(mock.getBoxArt(eq(failed.app), anyLong())).thenThrow(new IOException("Test error"));
            when(mock.getBoxArt(eq(oversized.app), anyLong())).thenReturn(new ByteArrayInputStream(new byte[FIVE_MB + 1]) {
                @Override
                public void close() {
                    streamClosed.set(true);
                }
            });
            when(mock.getBoxArt(eq(allowed.app), anyLong())).thenReturn(new ByteArrayInputStream(new byte[FIVE_MB]));
        })) {
            assertNull(network.getBitmapStream(failed));
            assertFalse(AuDeskBridgeManager.hasActiveSlot());
            assertFalse(disk.checkCacheExists(failed));

            assertNull(network.getBitmapStream(oversized));
            assertTrue(streamClosed.get());
            assertFalse(AuDeskBridgeManager.hasActiveSlot());
            assertFalse(disk.checkCacheExists(oversized));

            assertEquals(FIVE_MB, readCover(allowed).length);
            assertEquals(FIVE_MB, disk.getFile(pc.uuid, allowed.app.getAppId()).length());
        }
    }

    @Test
    public void backgroundCoverCannotPreemptInteractiveLease() {
        try (AuDeskBridgeManager.Lease interactive = AuDeskBridgeManager.acquire(
                profile, null, AuDeskBridgeManager.Priority.INTERACTIVE, false, null)) {
            assertNotNull(interactive);
            assertNull(network.getBitmapStream(cover(1)));
            assertTrue(interactive.isValid());
            assertEquals(1, handshakes.get());
        }
    }

    @Test
    public void prefetchSkipsExistingAndFailedCoversAndStopsWhenLeaseIsClosed() throws Exception {
        LoaderTuple cached = cover(1);
        LoaderTuple failed = cover(2);
        LoaderTuple loaded = cover(3);
        LoaderTuple preempted = cover(4);
        LoaderTuple skipped = cover(5);
        assertTrue(disk.populateCacheWithStream(cached, new ByteArrayInputStream(ART)));

        NvHTTP http = mock(NvHTTP.class);
        try (AuDeskBridgeManager.Lease lease = AuDeskBridgeManager.acquire(
                profile, null, AuDeskBridgeManager.Priority.INTERACTIVE, false, null)) {
            assertNotNull(lease);
            when(http.getBoxArt(eq(failed.app), anyLong())).thenThrow(new IOException("Test error"));
            when(http.getBoxArt(eq(loaded.app), anyLong())).thenReturn(new ByteArrayInputStream(ART));
            when(http.getBoxArt(eq(preempted.app), anyLong())).thenAnswer(call -> {
                lease.close();
                return new ByteArrayInputStream(ART);
            });

            assertTrue(NetworkAssetLoader.prefetchBoxArt(disk, pc,
                    List.of(cached.app, failed.app, loaded.app, preempted.app, skipped.app), http, lease));
            verify(http, never()).getBoxArt(eq(cached.app), anyLong());
            assertFalse(disk.checkCacheExists(failed));
            assertTrue(disk.checkCacheExists(loaded));
            assertFalse(disk.checkCacheExists(preempted));
            verify(http, never()).getBoxArt(eq(skipped.app), anyLong());
            assertEquals(1, handshakes.get());
        }
    }

    @Test
    public void networkRetryUsesCoverAddedToDiskDuringFirstAttempt() {
        LoaderTuple tuple = cover(1);
        DiskAssetLoader cache = mock(DiskAssetLoader.class);
        NetworkAssetLoader loader = mock(NetworkAssetLoader.class);
        Bitmap bitmap = Bitmap.createBitmap(1, 1, Bitmap.Config.ARGB_8888);
        ScaledBitmap prefetched = new ScaledBitmap(1, 1, bitmap);
        when(cache.loadBitmapFromCache(tuple, 1)).thenReturn(null, prefetched);
        CachedAppAssetLoader cached = new CachedAppAssetLoader(pc, 1, loader, new MemoryAssetLoader(),
                cache, bitmap);

        Class<?> taskType = ReflectionHelpers.loadClass(getClass().getClassLoader(),
                CachedAppAssetLoader.class.getName() + "$LoaderTask");
        ScaledBitmap actual = ReflectionHelpers.callInstanceMethod(cached, "doNetworkAssetLoad",
                ReflectionHelpers.ClassParameter.from(LoaderTuple.class, tuple),
                ReflectionHelpers.ClassParameter.from(taskType, null));

        assertSame(prefetched, actual);
        verify(loader).getBitmapStream(tuple);
        verify(cache, times(2)).loadBitmapFromCache(tuple, 1);
    }

    private LoaderTuple cover(int id) {
        return new LoaderTuple(pc, new NvApp("Test app " + id, "", id, false));
    }

    private byte[] readCover(LoaderTuple tuple) throws IOException {
        try (InputStream stream = network.getBitmapStream(tuple)) {
            assertNotNull(stream);
            assertFalse(AuDeskBridgeManager.hasActiveSlot());
            return stream.readAllBytes();
        }
    }
}
