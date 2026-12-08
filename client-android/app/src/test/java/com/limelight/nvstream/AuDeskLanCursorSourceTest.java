package com.limelight.nvstream;

import android.content.Intent;
import android.os.Handler;
import android.os.Looper;

import com.limelight.Game;
import com.limelight.binding.input.cursor.RemoteCursorSource;
import com.limelight.binding.input.cursor.RemoteCursorStateTracker;
import com.limelight.binding.input.cursor.SoftCursorShape;
import com.limelight.utils.ExternalDisplayControlActivity;
import com.limelight.utils.ServerHelper;

import org.junit.Test;
import org.junit.runner.RunWith;
import org.robolectric.RobolectricTestRunner;
import org.robolectric.annotation.Config;
import org.robolectric.annotation.ConscryptMode;

import java.net.DatagramPacket;
import java.net.DatagramSocket;
import java.net.InetAddress;
import java.net.SocketTimeoutException;
import java.nio.ByteBuffer;
import java.nio.ByteOrder;
import java.util.Arrays;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicLong;
import java.util.concurrent.atomic.AtomicReference;

import static org.junit.Assert.*;
import static org.robolectric.Shadows.shadowOf;

@RunWith(RobolectricTestRunner.class)
@Config(sdk = 33)
@ConscryptMode(ConscryptMode.Mode.OFF)
public class AuDeskLanCursorSourceTest {

    private final AuDeskLanCursorSource.Clock realClock = new AuDeskLanCursorSource.Clock() {
        @Override public long uptimeMillis() { return System.nanoTime() / 1_000_000L; }
        @Override public long elapsedRealtime() { return System.nanoTime() / 1_000_000L; }
        @Override public void sleep(long millis) throws InterruptedException {
            if (millis > 0) Thread.sleep(millis);
        }
    };

    @Test
    public void matchesGoProtocolGoldenVectorsByteForByte() throws Exception {
        byte[] probeKey = new byte[32];
        for (int i = 0; i < 32; i++) probeKey[i] = (byte) (i + 1);
        AuDeskLanCursorProtocol.Keys keys = AuDeskLanCursorProtocol.deriveKeys(probeKey);

        assertEquals("3adb8a7ea085d58d", AuDeskLanCursorProtocol.toHex(keys.keyId));
        assertEquals("362a5f8e2231f53ead9d4826ec9ccb34575ce4008549efb0f6207e35d1c56fa8",
                AuDeskLanCursorProtocol.toHex(keys.c2h));
        assertEquals("47d8bc11f3e261df0028912ffe0535346e0d0d8d888aeaa87d6396a61e117428",
                AuDeskLanCursorProtocol.toHex(keys.h2c));

        byte[] nonce = new byte[16];
        for (int i = 0; i < 16; i++) nonce[i] = (byte) (0xa0 + i);
        byte[] sub = AuDeskLanCursorProtocol.encodeSub(keys, nonce);
        assertEquals(
                "4c435331013adb8a7ea085d58da0a1a2a3a4a5a6a7a8a9aaabacadaeaf0000000000000000e569004146a66dab163eb70bb3d02db360d21d564a988b310beafd0b332e3017",
                AuDeskLanCursorProtocol.toHex(sub));

        byte[] leaseId = new byte[8];
        for (int i = 0; i < 8; i++) leaseId[i] = (byte) (0x10 + i);
        byte[] snapWire = AuDeskLanCursorProtocol.encodeSnapshotForTest(keys, leaseId, 3L, 99L, true, 32649);
        assertEquals(
                "4c43553101101112131415161700000000000000030000000000000063017f89f454e2cc553db198cc57224e05625e9574e209e1dd7069088d3806b7bd37bc77",
                AuDeskLanCursorProtocol.toHex(snapWire));

        AuDeskLanCursorProtocol.Snapshot decoded =
                AuDeskLanCursorProtocol.decodeSnapshot(snapWire, snapWire.length, keys);
        assertNotNull(decoded);
        assertArrayEquals(leaseId, decoded.leaseId);
        assertEquals(3L, decoded.generation);
        assertEquals(99L, decoded.seq);
        assertTrue(decoded.visible);
        assertEquals(32649, decoded.shapeId);

        // Tampered MAC rejected
        byte[] tampered = Arrays.copyOf(snapWire, snapWire.length);
        tampered[63] ^= 1;
        assertNull(AuDeskLanCursorProtocol.decodeSnapshot(tampered, tampered.length, keys));

        // Unknown hidden rejected even with valid MAC
        byte[] badUnknownHidden = AuDeskLanCursorProtocol.encodeSnapshotForTest(keys, leaseId, 1L, 1L, false, 0);
        assertNull(AuDeskLanCursorProtocol.decodeSnapshot(badUnknownHidden, badUnknownHidden.length, keys));

        // Non-standard shape rejected even with valid MAC
        byte[] badShape = AuDeskLanCursorProtocol.encodeSnapshotForTest(keys, leaseId, 1L, 1L, true, 32647);
        assertNull(AuDeskLanCursorProtocol.decodeSnapshot(badShape, badShape.length, keys));
    }

    @Test
    public void handoffIsOneShotAndDefensivelyCopiesProbeKey() {
        byte[] key = new byte[32];
        Arrays.fill(key, (byte) 0x55);
        AuDeskLanCursorHandoff handoff = new AuDeskLanCursorHandoff("192.168.1.20", 49017, key, 100_000L);
        key[0] = 0x00;
        assertEquals((byte) 0x55, handoff.copyProbeKey()[0]);

        String ticket = handoff.park();
        assertSame(handoff, AuDeskLanCursorHandoff.take(ticket));
        assertNull(AuDeskLanCursorHandoff.take(ticket));
    }

    @Test
    public void zeroWriteRetriesSameControlPacketOnlyOnce() throws Exception {
        java.nio.channels.WritableByteChannel channel = org.mockito.Mockito.mock(java.nio.channels.WritableByteChannel.class);
        ByteBuffer packet = ByteBuffer.allocate(AuDeskLanCursorProtocol.CONTROL_SIZE);
        org.mockito.Mockito.when(channel.write(packet)).thenReturn(0);
        AuDeskLanCursorSource.writeControl(channel, packet);
        org.mockito.Mockito.verify(channel, org.mockito.Mockito.times(2)).write(packet);
    }

    @Test
    public void loopbackUdpHandshakeSnapshotRenewAndStop() throws Exception {
        exerciseLease(false);
    }

    @Test
    public void missingTicketAndLostConfirmsRecoverOnSameLease() throws Exception {
        exerciseLease(true);
    }

    private void exerciseLease(boolean missingTicket) throws Exception {
        AtomicInteger refreshes = new AtomicInteger();
        AtomicInteger confirms = new AtomicInteger();
        AtomicReference<byte[]> firstConfirm = new AtomicReference<>();
        byte[] probeKey = new byte[32];
        for (int i = 0; i < 32; i++) probeKey[i] = (byte) (i + 3);
        AuDeskLanCursorProtocol.Keys keys = AuDeskLanCursorProtocol.deriveKeys(probeKey);
        byte[] leaseId = new byte[]{1, 2, 3, 4, 5, 6, 7, 8};

        CountDownLatch gotRenew = new CountDownLatch(1);
        CountDownLatch gotStop = new CountDownLatch(1);
        CountDownLatch gotHand = new CountDownLatch(1);

        try (DatagramSocket hostSock = new DatagramSocket(0, InetAddress.getByName("127.0.0.1"))) {
            hostSock.setSoTimeout(300);
            Thread hostThread = new Thread(() -> {
                byte[] buf = new byte[128];
                DatagramPacket pkt = new DatagramPacket(buf, buf.length);
                while (!hostSock.isClosed()) {
                    try {
                        pkt.setLength(buf.length);
                        hostSock.receive(pkt);
                        if (pkt.getLength() != AuDeskLanCursorProtocol.CONTROL_SIZE) continue;
                        String magic = new String(buf, 0, 4);
                        if ("LCS1".equals(magic)) {
                            byte[] nonce = Arrays.copyOfRange(buf, 13, 29);
                            byte[] ch = buildChallenge(keys, nonce, leaseId);
                            hostSock.send(new DatagramPacket(ch, ch.length, pkt.getAddress(), pkt.getPort()));
                        } else if ("LCK1".equals(magic)) {
                            byte[] confirm = Arrays.copyOf(buf, pkt.getLength());
                            firstConfirm.compareAndSet(null, confirm);
                            if (!Arrays.equals(firstConfirm.get(), confirm)) break;
                            if (missingTicket && confirms.incrementAndGet() < 4) continue;
                            byte[] s1 = AuDeskLanCursorProtocol.encodeSnapshotForTest(keys, leaseId, 1L, 1L, true, 32513);
                            hostSock.send(new DatagramPacket(s1, s1.length, pkt.getAddress(), pkt.getPort()));
                            byte[] s2 = AuDeskLanCursorProtocol.encodeSnapshotForTest(keys, leaseId, 1L, 2L, true, 32649);
                            hostSock.send(new DatagramPacket(s2, s2.length, pkt.getAddress(), pkt.getPort()));
                        } else if ("LCR1".equals(magic)) {
                            long seq = ByteBuffer.wrap(buf, 21, 8).order(ByteOrder.BIG_ENDIAN).getLong();
                            if (seq >= 1) {
                                gotRenew.countDown();
                                byte[] s2 = AuDeskLanCursorProtocol.encodeSnapshotForTest(keys, leaseId, 1L, 2L, true, 32649);
                                hostSock.send(new DatagramPacket(s2, s2.length, pkt.getAddress(), pkt.getPort()));
                            }
                        } else if ("LCX1".equals(magic)) {
                            gotStop.countDown();
                        }
                    } catch (SocketTimeoutException ignored) {
                    } catch (Exception ignored) {
                        break;
                    }
                }
            }, "test-lan-host");
            hostThread.setDaemon(true);
            hostThread.start();

            AuDeskLanCursorHandoff handoff = new AuDeskLanCursorHandoff(
                    "127.0.0.1", hostSock.getLocalPort(), probeKey, 0L);
            AuDeskLanCursorSource source = AuDeskLanCursorSource.createForTest(
                    missingTicket ? null : handoff, (ip, cancel) -> {
                        refreshes.incrementAndGet();
                        return handoff;
                    }, realClock, 250, 120L, 4000L, 10_000L, 5000L);

            RemoteCursorStateTracker tracker = new RemoteCursorStateTracker();
            source.attach(new Handler(Looper.getMainLooper()), new RemoteCursorSource.Listener() {
                @Override
                public void onSnapshot(long g, long s, boolean v, int id, long r, String e, boolean allowHide, boolean resync) {
                    assertTrue("Direct LAN allows bounded hiding", allowHide);
                    tracker.accept(e, g, s, v, id, r, r, allowHide, resync);
                    if (id == 32649) {
                        gotHand.countDown();
                    }
                }

                @Override
                public void onUnavailable() {
                    tracker.reset();
                }
            });

            long deadline = System.currentTimeMillis() + 3000;
            while (System.currentTimeMillis() < deadline &&
                    (gotHand.getCount() > 0 || gotRenew.getCount() > 0)) {
                shadowOf(Looper.getMainLooper()).idle();
                Thread.sleep(15);
            }
            assertEquals(missingTicket ? 1 : 0, refreshes.get());
            if (missingTicket) assertEquals(4, confirms.get());
            assertEquals("HAND cursor must be delivered over UDP", 0, gotHand.getCount());
            assertEquals(SoftCursorShape.HAND, tracker.getShape());
            assertEquals("RENEW must be sent periodically", 0, gotRenew.getCount());

            source.detach();
            assertTrue("detach must send best-effort STOP", gotStop.await(2, TimeUnit.SECONDS));
        }
    }

    @Test
    public void rotatedHostKeyRefreshesViaLanDirectoryAndRecovers() throws Exception {
        byte[] oldKey = new byte[32];
        byte[] newKey = new byte[32];
        Arrays.fill(oldKey, (byte) 0x11);
        Arrays.fill(newKey, (byte) 0x22);
        AuDeskLanCursorProtocol.Keys newKeys = AuDeskLanCursorProtocol.deriveKeys(newKey);
        byte[] leaseId = new byte[]{9, 8, 7, 6, 5, 4, 3, 2};
        CountDownLatch gotIBeam = new CountDownLatch(1);
        AtomicInteger refreshCalls = new AtomicInteger();

        try (DatagramSocket hostSock = new DatagramSocket(0, InetAddress.getByName("127.0.0.1"))) {
            hostSock.setSoTimeout(200);
            Thread hostThread = new Thread(() -> {
                byte[] buf = new byte[128];
                DatagramPacket pkt = new DatagramPacket(buf, buf.length);
                while (!hostSock.isClosed()) {
                    try {
                        pkt.setLength(buf.length);
                        hostSock.receive(pkt);
                        if (pkt.getLength() != AuDeskLanCursorProtocol.CONTROL_SIZE) continue;
                        // Host only accepts newKeys.keyId!
                        if (!Arrays.equals(Arrays.copyOfRange(buf, 5, 13), newKeys.keyId)) continue;
                        String magic = new String(buf, 0, 4);
                        if ("LCS1".equals(magic)) {
                            byte[] nonce = Arrays.copyOfRange(buf, 13, 29);
                            byte[] ch = buildChallenge(newKeys, nonce, leaseId);
                            hostSock.send(new DatagramPacket(ch, ch.length, pkt.getAddress(), pkt.getPort()));
                        } else if ("LCK1".equals(magic)) {
                            byte[] s1 = AuDeskLanCursorProtocol.encodeSnapshotForTest(newKeys, leaseId, 1L, 1L, true, 32513);
                            hostSock.send(new DatagramPacket(s1, s1.length, pkt.getAddress(), pkt.getPort()));
                        }
                    } catch (SocketTimeoutException ignored) {
                    } catch (Exception ignored) {
                        break;
                    }
                }
            }, "test-lan-rotate");
            hostThread.setDaemon(true);
            hostThread.start();

            // Failed UDP handshakes trigger refresh even when the directory entry expired.
            AuDeskLanCursorHandoff expiredHandoff = new AuDeskLanCursorHandoff(
                    "127.0.0.1", hostSock.getLocalPort(), oldKey, 0L);
            AuDeskLanCursorSource.KeyRefresher refresher = (ip, cancel) -> {
                refreshCalls.incrementAndGet();
                return new AuDeskLanCursorHandoff(ip, hostSock.getLocalPort(), newKey, 9_999_999L);
            };
            AuDeskLanCursorSource source = AuDeskLanCursorSource.createForTest(
                    expiredHandoff, refresher, realClock, 150, 2000L, 4000L, 10_000L, 5000L);

            AtomicReference<SoftCursorShape> seen = new AtomicReference<>(SoftCursorShape.ARROW);
            source.attach(new Handler(Looper.getMainLooper()), new RemoteCursorSource.Listener() {
                @Override
                public void onSnapshot(long g, long s, boolean v, int id, long r, String e, boolean a, boolean rs) {
                    seen.set(SoftCursorShape.fromWindowsCursorId(id));
                    gotIBeam.countDown();
                }

                @Override
                public void onUnavailable() {}
            });

            long deadline = System.currentTimeMillis() + 3000;
            while (System.currentTimeMillis() < deadline && gotIBeam.getCount() > 0) {
                shadowOf(Looper.getMainLooper()).idle();
                Thread.sleep(15);
            }
            source.detach();
            assertEquals("refresher should be called once", 1, refreshCalls.get());
            assertEquals(SoftCursorShape.IBEAM, seen.get());

            // Re-attach after detach MUST reuse the retained refreshed key without calling refresher again!
            CountDownLatch gotIBeamAgain = new CountDownLatch(1);
            source.attach(new Handler(Looper.getMainLooper()), new RemoteCursorSource.Listener() {
                @Override
                public void onSnapshot(long g, long s, boolean v, int id, long r, String e, boolean a, boolean rs) {
                    if (id == 32513) {
                        gotIBeamAgain.countDown();
                    }
                }

                @Override
                public void onUnavailable() {}
            });
            deadline = System.currentTimeMillis() + 3000;
            while (System.currentTimeMillis() < deadline && gotIBeamAgain.getCount() > 0) {
                shadowOf(Looper.getMainLooper()).idle();
                Thread.sleep(15);
            }
            source.detach();
            assertEquals("re-attach must reuse refreshed key", 0, gotIBeamAgain.getCount());
            assertEquals("re-attach must not re-call refresher", 1, refreshCalls.get());
        }
    }

    @Test
    public void outOfOrderOlderHiddenSnapshotDoesNotOverwriteNewerVisibleAndRenewEchoIsLivenessOnly() throws Exception {
        byte[] probeKey = new byte[32];
        for (int i = 0; i < 32; i++) probeKey[i] = (byte) (i + 17);
        AuDeskLanCursorProtocol.Keys keys = AuDeskLanCursorProtocol.deriveKeys(probeKey);
        byte[] leaseId = new byte[]{7, 6, 5, 4, 3, 2, 1, 0};

        CountDownLatch hostSentBurst = new CountDownLatch(1);
        CountDownLatch hostAnsweredRenew = new CountDownLatch(1);

        try (DatagramSocket hostSock = new DatagramSocket(0, InetAddress.getByName("127.0.0.1"))) {
            hostSock.setSoTimeout(200);
            Thread hostThread = new Thread(() -> {
                byte[] buf = new byte[128];
                DatagramPacket pkt = new DatagramPacket(buf, buf.length);
                while (!hostSock.isClosed()) {
                    try {
                        pkt.setLength(buf.length);
                        hostSock.receive(pkt);
                        if (pkt.getLength() != AuDeskLanCursorProtocol.CONTROL_SIZE) continue;
                        String magic = new String(buf, 0, 4);
                        if ("LCS1".equals(magic)) {
                            byte[] nonce = Arrays.copyOfRange(buf, 13, 29);
                            byte[] ch = buildChallenge(keys, nonce, leaseId);
                            hostSock.send(new DatagramPacket(ch, ch.length, pkt.getAddress(), pkt.getPort()));
                        } else if ("LCK1".equals(magic)) {
                            // Newer visible HAND arrives first, followed immediately by an out-of-order older HIDDEN frame!
                            byte[] newerVisible = AuDeskLanCursorProtocol.encodeSnapshotForTest(keys, leaseId, 1L, 10L, true, 32649);
                            byte[] olderHidden = AuDeskLanCursorProtocol.encodeSnapshotForTest(keys, leaseId, 1L, 9L, false, 32512);
                            hostSock.send(new DatagramPacket(newerVisible, newerVisible.length, pkt.getAddress(), pkt.getPort()));
                            hostSock.send(new DatagramPacket(olderHidden, olderHidden.length, pkt.getAddress(), pkt.getPort()));
                            hostSentBurst.countDown();
                        } else if ("LCR1".equals(magic)) {
                            // Renew echoes exact same (gen=1, seq=10) -> must keep link alive without re-delivering UI!
                            byte[] echo = AuDeskLanCursorProtocol.encodeSnapshotForTest(keys, leaseId, 1L, 10L, true, 32649);
                            hostSock.send(new DatagramPacket(echo, echo.length, pkt.getAddress(), pkt.getPort()));
                            hostAnsweredRenew.countDown();
                        }
                    } catch (SocketTimeoutException ignored) {
                    } catch (Exception ignored) {
                        break;
                    }
                }
            }, "test-lan-reorder");
            hostThread.setDaemon(true);
            hostThread.start();

            AuDeskLanCursorHandoff handoff = new AuDeskLanCursorHandoff(
                    "127.0.0.1", hostSock.getLocalPort(), probeKey, realClock.elapsedRealtime() + 60_000L);
            AuDeskLanCursorSource source = AuDeskLanCursorSource.createForTest(
                    handoff, null, realClock, 250, 120L, 4000L, 10_000L, 5000L);

            RemoteCursorStateTracker tracker = new RemoteCursorStateTracker();
            AtomicInteger deliveries = new AtomicInteger();
            source.attach(new Handler(Looper.getMainLooper()), new RemoteCursorSource.Listener() {
                @Override
                public void onSnapshot(long g, long s, boolean v, int id, long r, String e, boolean allowHide, boolean resync) {
                    deliveries.incrementAndGet();
                    tracker.accept(e, g, s, v, id, r, r, allowHide, resync);
                }

                @Override
                public void onUnavailable() {
                    tracker.reset();
                }
            });

            // Wait for host to send BOTH packets BEFORE draining the UI looper so coalescing happens under contention!
            assertTrue(hostSentBurst.await(2, TimeUnit.SECONDS));
            Thread.sleep(60);
            shadowOf(Looper.getMainLooper()).idle();

            assertEquals("newer visible HAND must survive out-of-order older hidden packet", SoftCursorShape.HAND, tracker.getShape());
            assertTrue("cursor must remain visible", tracker.isVisible());
            assertEquals("only the newer frame should be delivered", 1, deliveries.get());

            // Wait for RENEW echo and verify it does NOT cause redundant UI delivery!
            assertTrue(hostAnsweredRenew.await(2, TimeUnit.SECONDS));
            Thread.sleep(60);
            shadowOf(Looper.getMainLooper()).idle();
            assertEquals("identical renew echo must be liveness-only", 1, deliveries.get());
            source.detach();
        }
    }

    @Test
    public void challengeWithoutSnapshotExitsAtInitialCap() throws Exception {
        byte[] key = new byte[32];
        Arrays.fill(key, (byte) 0x44);
        AuDeskLanCursorProtocol.Keys keys = AuDeskLanCursorProtocol.deriveKeys(key);
        byte[] leaseId = new byte[]{1, 1, 2, 2, 3, 3, 4, 4};

        AtomicLong uptime = new AtomicLong(1000L);
        CountDownLatch gaveUp = new CountDownLatch(1);
        CountDownLatch challengeSent = new CountDownLatch(1);
        AuDeskLanCursorSource.Clock fakeClock = new AuDeskLanCursorSource.Clock() {
            @Override public long uptimeMillis() { return uptime.addAndGet(150L); }
            @Override public long elapsedRealtime() { return 1000L; }
            @Override public void sleep(long millis) { uptime.addAndGet(millis); }
        };

        try (DatagramSocket hostSock = new DatagramSocket(0, InetAddress.getByName("127.0.0.1"))) {
            hostSock.setSoTimeout(150);
            Thread hostThread = new Thread(() -> {
                byte[] buf = new byte[128];
                DatagramPacket pkt = new DatagramPacket(buf, buf.length);
                while (!hostSock.isClosed()) {
                    try {
                        pkt.setLength(buf.length);
                        hostSock.receive(pkt);
                        if (pkt.getLength() == AuDeskLanCursorProtocol.CONTROL_SIZE &&
                                "LCS1".equals(new String(buf, 0, 4))) {
                            byte[] nonce = Arrays.copyOfRange(buf, 13, 29);
                            byte[] ch = buildChallenge(keys, nonce, leaseId);
                            hostSock.send(new DatagramPacket(ch, ch.length, pkt.getAddress(), pkt.getPort()));
                            challengeSent.countDown();
                        }
                        // Intentionally ignore LCK1 (simulating idle host or rejected lease) -> never sends SNAPSHOT!
                    } catch (SocketTimeoutException ignored) {
                    } catch (Exception ignored) {
                        break;
                    }
                }
            }, "test-lan-challenge-only");
            hostThread.setDaemon(true);
            hostThread.start();

            AuDeskLanCursorHandoff handoff = new AuDeskLanCursorHandoff(
                    "127.0.0.1", hostSock.getLocalPort(), key, 9_999_999L);
            AuDeskLanCursorSource source = AuDeskLanCursorSource.createForTest(
                    handoff, null, fakeClock, 80, 200L, 400L, 900L, 5000L);
            source.attach(new Handler(Looper.getMainLooper()), new RemoteCursorSource.Listener() {
                @Override public void onSnapshot(long g, long s, boolean v, int id, long r, String e, boolean a, boolean rs) {
                    fail("challenge-only host never sends snapshots");
                }
                @Override public void onUnavailable() {
                    gaveUp.countDown();
                }
            });
            long deadline = System.currentTimeMillis() + 3000;
            while (System.currentTimeMillis() < deadline && gaveUp.getCount() > 0) {
                shadowOf(Looper.getMainLooper()).idle();
                Thread.sleep(15);
            }
            assertEquals("host must have replied with CHALLENGE", 0, challengeSent.getCount());
            assertEquals("client must terminate at initialCap even when CHALLENGE succeeds without SNAPSHOT", 0, gaveUp.getCount());
            source.detach();
        }
    }

    @Test
    public void establishedSilenceBypassesCooldownAndSameKeyRenewsDirectoryEntry() throws Exception {
        byte[] key = new byte[32];
        byte[] lease = {1, 2, 3, 4, 5, 6, 7, 8};
        AuDeskLanCursorProtocol.Keys keys = AuDeskLanCursorProtocol.deriveKeys(key);
        AtomicInteger queries = new AtomicInteger();
        try (DatagramSocket host = new DatagramSocket(0, InetAddress.getByName("127.0.0.1"))) {
            host.setSoTimeout(2000);
            AuDeskLanCursorHandoff renewed = new AuDeskLanCursorHandoff(
                    "127.0.0.1", host.getLocalPort(), key, realClock.elapsedRealtime() + 60_000L);
            AuDeskLanCursorSource source = AuDeskLanCursorSource.createForTest(null,
                    (ip, cancel) -> queries.incrementAndGet() == 1
                            ? new AuDeskLanCursorHandoff(ip, host.getLocalPort(), key, 0L) : renewed,
                    realClock, 100, 2000L, 180L, 5000L, 15000L);
            Handler handler = new Handler(Looper.getMainLooper());
            RemoteCursorSource.Listener listener = org.mockito.Mockito.mock(RemoteCursorSource.Listener.class);
            try {
                source.attach(handler, listener);
                byte[] buf = new byte[128];
                DatagramPacket packet = new DatagramPacket(buf, buf.length);
                host.receive(packet);
                byte[] challenge = buildChallenge(keys, Arrays.copyOfRange(buf, 13, 29), lease);
                host.send(new DatagramPacket(challenge, challenge.length, packet.getSocketAddress()));
                host.receive(packet);
                assertEquals("LCK1", new String(buf, 0, 4));
                byte[] snapshot = AuDeskLanCursorProtocol.encodeSnapshotForTest(keys, lease, 1, 1, true, 32513);
                host.send(new DatagramPacket(snapshot, snapshot.length, packet.getSocketAddress()));
                // After STOP and backoff, the next SUB means the refresh has been applied.
                do {
                    host.receive(packet);
                } while (!"LCS1".equals(new String(buf, 0, 4)));
                assertSame(renewed, org.robolectric.util.ReflectionHelpers.getField(source, "latestHandoff"));
                source.detach();
                source.attach(handler, listener);
                // Two failed handshakes on reattach must respect the existing cooldown.
                for (int i = 0; i < 5; i++) host.receive(packet);
                assertEquals(2, queries.get());
            } finally {
                source.detach();
            }
        }
    }

    @Test
    public void detachCancelsInFlightKeyRefreshViaCancelHandle() throws Exception {
        CountDownLatch enteredRefresh = new CountDownLatch(1);
        CountDownLatch cancelObserved = new CountDownLatch(1);

        AuDeskLanCursorSource.KeyRefresher blockingRefresher = (ip, cancel) -> {
            cancel.registerHook(cancelObserved::countDown);
            enteredRefresh.countDown();
            try {
                cancelObserved.await(2, TimeUnit.SECONDS);
            } catch (InterruptedException ignored) {
            }
            return null;
        };
        AuDeskLanCursorSource source = AuDeskLanCursorSource.createForTest(
                null, blockingRefresher, null, 100, 2000L, 4000L, 10_000L, 5000L);
        source.attach(new Handler(Looper.getMainLooper()), new RemoteCursorSource.Listener() {
            @Override public void onSnapshot(long g, long s, boolean v, int id, long r, String e, boolean a, boolean rs) {}
            @Override public void onUnavailable() {}
        });
        assertTrue(enteredRefresh.await(2, TimeUnit.SECONDS));
        source.detach();
        assertTrue("detach must trigger CancelHandle for in-flight /lan refresh",
                cancelObserved.await(2, TimeUnit.SECONDS));
    }

    @Test
    public void serverHelperLanTicketRespectsDefaultOffAndExternalDisplayWrapper() {
        byte[] key = new byte[32];
        Arrays.fill(key, (byte) 0x77);
        AuDeskLanCursorHandoff handoff = new AuDeskLanCursorHandoff("192.168.1.20", 49017, key, 9_999_999L);

        // Default-OFF: never parks, never writes extra.
        Intent offIntent = new Intent();
        assertNull(ServerHelper.attachLanTicketIfEnabled(offIntent, handoff, false));
        assertNull(offIntent.getStringExtra(Game.EXTRA_AUDESK_LAN_TICKET));

        // Normal Game launch with experimentalVirtualCursor enabled: attaches ticket directly.
        Intent directIntent = new Intent();
        String directTicket = ServerHelper.attachLanTicketIfEnabled(directIntent, handoff, true);
        assertNotNull(directTicket);
        assertEquals(directTicket, directIntent.getStringExtra(Game.EXTRA_AUDESK_LAN_TICKET));
        assertSame(handoff, AuDeskLanCursorHandoff.take(directTicket));

        // ExternalDisplayControlActivity wrapper: attaches ticket onto inner EXTRA_LAUNCH_INTENT!
        Intent innerGameIntent = new Intent();
        Intent outerWrapper = new Intent();
        outerWrapper.putExtra(ExternalDisplayControlActivity.EXTRA_LAUNCH_INTENT, innerGameIntent);
        ServerHelper.attachGameTicket(outerWrapper, Game.EXTRA_AUDESK_P2P_TICKET, "bridge");
        assertFalse(outerWrapper.hasExtra(Game.EXTRA_AUDESK_P2P_TICKET));
        String wrappedTicket = ServerHelper.attachLanTicketIfEnabled(outerWrapper, handoff, true);
        assertNotNull(wrappedTicket);
        assertNull("outer wrapper should not hold LAN ticket", outerWrapper.getStringExtra(Game.EXTRA_AUDESK_LAN_TICKET));
        Intent forwarded = outerWrapper.getParcelableExtra(ExternalDisplayControlActivity.EXTRA_LAUNCH_INTENT);
        assertNotNull(forwarded);
        assertEquals("bridge", forwarded.getStringExtra(Game.EXTRA_AUDESK_P2P_TICKET));
        assertEquals("inner Game intent must receive LAN ticket",
                wrappedTicket, forwarded.getStringExtra(Game.EXTRA_AUDESK_LAN_TICKET));
        assertSame(handoff, AuDeskLanCursorHandoff.take(wrappedTicket));
    }

    @Test
    public void silentLegacyHostStopsAfterInitialCap() throws Exception {
        byte[] key = new byte[32];
        Arrays.fill(key, (byte) 0x33);
        AtomicLong uptime = new AtomicLong(1000L);
        CountDownLatch gaveUp = new CountDownLatch(1);
        AuDeskLanCursorSource.Clock fakeClock = new AuDeskLanCursorSource.Clock() {
            @Override public long uptimeMillis() { return uptime.addAndGet(200L); }
            @Override public long elapsedRealtime() { return 1000L; }
            @Override public void sleep(long millis) { uptime.addAndGet(millis); }
        };

        try (DatagramSocket silentHost = new DatagramSocket(0, InetAddress.getByName("127.0.0.1"))) {
            AuDeskLanCursorHandoff handoff = new AuDeskLanCursorHandoff(
                    "127.0.0.1", silentHost.getLocalPort(), key, 9_999_999L);
            AuDeskLanCursorSource source = AuDeskLanCursorSource.createForTest(
                    handoff, null, fakeClock, 50, 2000L, 5000L, 600L, 5000L);
            source.attach(new Handler(Looper.getMainLooper()), new RemoteCursorSource.Listener() {
                @Override public void onSnapshot(long g, long s, boolean v, int id, long r, String e, boolean a, boolean rs) {
                    fail("silent host cannot deliver snapshot");
                }
                @Override public void onUnavailable() {
                    gaveUp.countDown();
                }
            });
            long deadline = System.currentTimeMillis() + 3000;
            while (System.currentTimeMillis() < deadline && gaveUp.getCount() > 0) {
                shadowOf(Looper.getMainLooper()).idle();
                Thread.sleep(15);
            }
            assertEquals(0, gaveUp.getCount());
            source.detach();
        }
    }

    private static byte[] buildChallenge(AuDeskLanCursorProtocol.Keys keys, byte[] nonce, byte[] leaseId) throws Exception {
        byte[] pkt = new byte[AuDeskLanCursorProtocol.CONTROL_SIZE];
        System.arraycopy(AuDeskLanCursorProtocol.MAGIC_CHALLENGE, 0, pkt, 0, 4);
        pkt[4] = AuDeskLanCursorProtocol.VERSION;
        System.arraycopy(keys.keyId, 0, pkt, 5, 8);
        System.arraycopy(nonce, 0, pkt, 13, 16);
        System.arraycopy(leaseId, 0, pkt, 29, 8);
        javax.crypto.Mac mac = javax.crypto.Mac.getInstance("HmacSHA256");
        mac.init(new javax.crypto.spec.SecretKeySpec(keys.h2c, "HmacSHA256"));
        mac.update(pkt, 0, 37);
        System.arraycopy(mac.doFinal(), 0, pkt, 37, 32);
        return pkt;
    }
}
