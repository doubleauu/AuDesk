package com.limelight.nvstream;

import android.os.Handler;
import android.os.SystemClock;

import com.limelight.binding.input.cursor.RemoteCursorSource;
import com.limelight.nvstream.http.LimelightCryptoProvider;

import java.io.IOException;
import java.net.InetAddress;
import java.net.InetSocketAddress;
import java.net.StandardProtocolFamily;
import java.nio.ByteBuffer;
import java.nio.channels.DatagramChannel;
import java.nio.channels.SelectionKey;
import java.nio.channels.Selector;
import java.nio.channels.WritableByteChannel;
import java.security.GeneralSecurityException;
import java.security.MessageDigest;
import java.security.SecureRandom;
import java.util.concurrent.locks.LockSupport;

/**
 * Direct LAN UDP cursor source over existing port 49017 (zero new ports/firewall rules).
 * Uses a single non-blocking DatagramChannel + Selector per active session so detach() wakes
 * the UDP worker immediately to send best-effort STOP before closing the socket (no thread race),
 * sleeps cleanly until the next renew/silence deadline (no 250ms polling), filters out-of-order
 * UDP snapshots before UI coalescing, and caps initial startup on silent/legacy hosts at 45s.
 */
public final class AuDeskLanCursorSource implements RemoteCursorSource {
    static final int DEFAULT_HANDSHAKE_TIMEOUT_MS = 400;
    static final long DEFAULT_RENEW_INTERVAL_MS = 2000L;
    static final long DEFAULT_SILENCE_TIMEOUT_MS = 5000L;
    static final long DEFAULT_INITIAL_CAP_MS = 45_000L;
    static final long DEFAULT_KEY_REFRESH_COOLDOWN_MS = 15_000L;
    private static final long CONFIRM_INTERVAL_MS = 350L;
    private static final long CONFIRM_WINDOW_MS = 2500L;
    private static final long[] RETRY_BACKOFF_MS = {500L, 1000L, 2000L, 4000L, 8000L};
    private static final SecureRandom RANDOM = new SecureRandom();

    interface Clock {
        long uptimeMillis();
        long elapsedRealtime();
        void sleep(long millis) throws InterruptedException;
    }

    interface KeyRefresher {
        AuDeskLanCursorHandoff refresh(String expectedIpv4, ApolloRouteSelector.CancelHandle cancelHandle);
    }

    private static final Clock SYSTEM_CLOCK = new Clock() {
        @Override public long uptimeMillis() { return SystemClock.uptimeMillis(); }
        @Override public long elapsedRealtime() { return SystemClock.elapsedRealtime(); }
        @Override public void sleep(long millis) throws InterruptedException {
            if (millis > 0) Thread.sleep(millis);
        }
    };

    private volatile AuDeskLanCursorHandoff latestHandoff;
    private final String targetIpv4;
    private long lastKeyRefreshMs = -1L;
    private final KeyRefresher keyRefresher;
    private final Clock clock;
    private final int handshakeTimeoutMs;
    private final long renewIntervalMs;
    private final long silenceTimeoutMs;
    private final long initialCapMs;
    private final long keyRefreshCooldownMs;

    private final Object stateLock = new Object();
    private final Runnable drain = this::deliver;
    private Handler uiHandler;
    private Listener listener;
    private long sessionToken;

    // Scalar pending snapshot fields avoid per-frame object allocation on the 30Hz receive hot path.
    private boolean hasPendingSnapshot;
    private long pendingGeneration;
    private long pendingSeq;
    private boolean pendingVisible;
    private int pendingShapeId;
    private long pendingReceivedAt;
    private String pendingSourceEpoch;
    private boolean pendingResync;
    private boolean pendingUnavailable;
    private boolean resyncRequested;
    private boolean posted;

    private Thread worker;
    private Selector activeSelector;
    private ApolloRouteSelector.CancelHandle activeCancelHandle;
    private boolean sleepingInBackoff;

    private AuDeskLanCursorSource(AuDeskLanCursorHandoff handoff, String targetIpv4, KeyRefresher keyRefresher, Clock clock,
                                  int handshakeTimeoutMs, long renewIntervalMs, long silenceTimeoutMs,
                                  long initialCapMs, long keyRefreshCooldownMs) {
        this.latestHandoff = handoff;
        this.targetIpv4 = targetIpv4;
        this.keyRefresher = keyRefresher;
        this.clock = clock;
        this.handshakeTimeoutMs = handshakeTimeoutMs;
        this.renewIntervalMs = renewIntervalMs;
        this.silenceTimeoutMs = silenceTimeoutMs;
        this.initialCapMs = initialCapMs;
        this.keyRefreshCooldownMs = keyRefreshCooldownMs;
    }

    public static AuDeskLanCursorSource create(AuDeskLanCursorHandoff handoff, String targetIpv4,
                                               ApolloRouteStore.Profile profile,
                                               LimelightCryptoProvider crypto) {
        if (handoff != null) targetIpv4 = handoff.ipv4;
        if (!ApolloRouteSelector.isPrivateIpv4(targetIpv4) ||
                (handoff == null && (profile == null || crypto == null))) {
            return null;
        }
        KeyRefresher refresher = (profile != null && crypto != null)
                ? (expectedIpv4, cancelHandle) ->
                        ApolloRouteSelector.queryVerifiedLanHandoff(profile, crypto, expectedIpv4, cancelHandle)
                : null;
        return new AuDeskLanCursorSource(handoff, targetIpv4, refresher, SYSTEM_CLOCK,
                DEFAULT_HANDSHAKE_TIMEOUT_MS, DEFAULT_RENEW_INTERVAL_MS,
                DEFAULT_SILENCE_TIMEOUT_MS, DEFAULT_INITIAL_CAP_MS, DEFAULT_KEY_REFRESH_COOLDOWN_MS);
    }

    static AuDeskLanCursorSource createForTest(AuDeskLanCursorHandoff handoff, KeyRefresher refresher,
                                               Clock clock, int handshakeTimeoutMs, long renewIntervalMs,
                                               long silenceTimeoutMs, long initialCapMs, long keyRefreshCooldownMs) {
        return new AuDeskLanCursorSource(handoff, handoff == null ? "127.0.0.1" : handoff.ipv4,
                refresher, clock != null ? clock : SYSTEM_CLOCK,
                handshakeTimeoutMs, renewIntervalMs, silenceTimeoutMs, initialCapMs, keyRefreshCooldownMs);
    }

    @Override
    public void attach(Handler handler, Listener listener) {
        if (handler == null || listener == null) {
            return;
        }
        long token;
        Thread prevWorker;
        Selector prevSelector;
        ApolloRouteSelector.CancelHandle prevCancel;
        boolean prevSleeping;
        ApolloRouteSelector.CancelHandle nextCancel = new ApolloRouteSelector.CancelHandle();
        synchronized (stateLock) {
            prevWorker = worker;
            prevSelector = activeSelector;
            prevCancel = activeCancelHandle;
            prevSleeping = sleepingInBackoff;
            if (uiHandler != null) {
                uiHandler.removeCallbacks(drain);
            }
            sessionToken++;
            token = sessionToken;
            uiHandler = handler;
            this.listener = listener;
            clearPendingLocked();
            resyncRequested = false;
            posted = false;
            worker = null;
            activeSelector = null;
            activeCancelHandle = nextCancel;
            sleepingInBackoff = false;
        }
        wakePreviousWorker(prevCancel, prevSelector, prevWorker, prevSleeping);

        Thread nextWorker = new Thread(() -> runLoop(token, nextCancel), "AuDeskLanCursor");
        nextWorker.setDaemon(true);
        synchronized (stateLock) {
            if (sessionToken != token) {
                return;
            }
            worker = nextWorker;
        }
        nextWorker.start();
    }

    @Override
    public void discardPending() {
        synchronized (stateLock) {
            clearPendingLocked();
            resyncRequested = true;
        }
    }

    @Override
    public void detach() {
        Thread prevWorker;
        Selector prevSelector;
        ApolloRouteSelector.CancelHandle prevCancel;
        boolean prevSleeping;
        synchronized (stateLock) {
            sessionToken++;
            if (uiHandler != null) {
                uiHandler.removeCallbacks(drain);
            }
            uiHandler = null;
            listener = null;
            clearPendingLocked();
            resyncRequested = false;
            posted = false;
            prevWorker = worker;
            prevSelector = activeSelector;
            prevCancel = activeCancelHandle;
            prevSleeping = sleepingInBackoff;
            worker = null;
            activeSelector = null;
            activeCancelHandle = null;
            sleepingInBackoff = false;
        }
        wakePreviousWorker(prevCancel, prevSelector, prevWorker, prevSleeping);
    }

    private void wakePreviousWorker(ApolloRouteSelector.CancelHandle prevCancel,
                                    Selector prevSelector,
                                    Thread prevWorker,
                                    boolean prevSleeping) {
        if (prevCancel != null) {
            prevCancel.cancel();
        }
        if (prevSelector != null) {
            // Wakes selector.select() cleanly WITHOUT closing or interrupting the DatagramChannel,
            // so the UDP worker itself sends best-effort STOP before closing its socket.
            prevSelector.wakeup();
        }
        if (prevWorker != null && prevSleeping) {
            prevWorker.interrupt();
        }
    }

    private void clearPendingLocked() {
        hasPendingSnapshot = false;
        pendingSourceEpoch = null;
        pendingUnavailable = false;
        pendingResync = false;
    }

    private boolean isSessionActive(long token) {
        synchronized (stateLock) {
            return sessionToken == token && listener != null;
        }
    }

    private boolean consumeResyncRequested(long token) {
        synchronized (stateLock) {
            if (sessionToken != token || !resyncRequested) {
                return false;
            }
            resyncRequested = false;
            return true;
        }
    }

    private void postSnapshot(long token, long generation, long seq, boolean visible,
                              int shapeId, long receivedAt, String sourceEpoch, boolean resync) {
        synchronized (stateLock) {
            if (sessionToken != token || listener == null || uiHandler == null) {
                return;
            }
            hasPendingSnapshot = true;
            pendingGeneration = generation;
            pendingSeq = seq;
            pendingVisible = visible;
            pendingShapeId = shapeId;
            pendingReceivedAt = receivedAt;
            pendingSourceEpoch = sourceEpoch;
            pendingResync = pendingResync || resync;
            pendingUnavailable = false;
            if (!posted) {
                posted = uiHandler.post(drain);
            }
        }
    }

    private void postUnavailable(long token) {
        synchronized (stateLock) {
            if (sessionToken != token || listener == null || uiHandler == null) {
                return;
            }
            hasPendingSnapshot = false;
            pendingSourceEpoch = null;
            pendingResync = false;
            pendingUnavailable = true;
            if (!posted) {
                posted = uiHandler.post(drain);
            }
        }
    }

    private void deliver() {
        Listener receiver;
        boolean deliverSnap;
        long gen;
        long seq;
        boolean vis;
        int shapeId;
        long receivedAt;
        String sourceEpoch;
        boolean resync;
        boolean unavailable;
        synchronized (stateLock) {
            receiver = listener;
            deliverSnap = hasPendingSnapshot;
            gen = pendingGeneration;
            seq = pendingSeq;
            vis = pendingVisible;
            shapeId = pendingShapeId;
            receivedAt = pendingReceivedAt;
            sourceEpoch = pendingSourceEpoch;
            resync = pendingResync;
            unavailable = pendingUnavailable;
            clearPendingLocked();
            posted = false;
        }
        if (receiver == null) {
            return;
        }
        if (unavailable) {
            receiver.onUnavailable();
        } else if (deliverSnap) {
            // Direct LAN UDP has <2ms latency, allowing bounded 1.2s hiding like P2P.
            receiver.onSnapshot(gen, seq, vis, shapeId, receivedAt, sourceEpoch, true, resync);
        }
    }

    private boolean initialCapExceeded(boolean hasEverReceivedSnapshot, long initialDeadlineMs, long nowMs) {
        return !hasEverReceivedSnapshot && initialCapMs > 0 && nowMs >= initialDeadlineMs;
    }

    private long capToInitialDeadline(long requestedMs, boolean hasEverReceivedSnapshot,
                                      long initialDeadlineMs, long nowMs) {
        if (hasEverReceivedSnapshot || initialCapMs <= 0) {
            return requestedMs;
        }
        long remaining = initialDeadlineMs - nowMs;
        if (remaining <= 0) {
            return 0L;
        }
        return Math.min(requestedMs, remaining);
    }

    private boolean beginRefresh(long token, boolean leaseLost) {
        synchronized (stateLock) {
            long now = clock.uptimeMillis();
            if (token != sessionToken || (!leaseLost && lastKeyRefreshMs >= 0 &&
                    now - lastKeyRefreshMs < keyRefreshCooldownMs)) return false;
            lastKeyRefreshMs = now;
            return true;
        }
    }

    private void runLoop(long token, ApolloRouteSelector.CancelHandle cancelHandle) {
        long initialDeadlineMs = initialCapMs > 0 ? clock.uptimeMillis() + initialCapMs : Long.MAX_VALUE;
        AuDeskLanCursorHandoff current = latestHandoff;
        if (current == null) {
            if (!isSessionActive(token)) return;
            current = keyRefresher.refresh(targetIpv4, cancelHandle);
            if (current == null || !targetIpv4.equals(current.ipv4) || clock.uptimeMillis() >= initialDeadlineMs) {
                postUnavailable(token);
                return;
            }
            synchronized (stateLock) {
                if (sessionToken != token) return;
                latestHandoff = current;
                lastKeyRefreshMs = clock.uptimeMillis();
            }
        }
        AuDeskLanCursorProtocol.Codec codec;
        try {
            codec = new AuDeskLanCursorProtocol.Codec(
                    AuDeskLanCursorProtocol.deriveKeys(current.copyProbeKey()));
        } catch (GeneralSecurityException e) {
            postUnavailable(token);
            return;
        }

        boolean hasEverReceivedSnapshot = false;
        boolean needResync = false;
        int retryStreak = 0;

        byte[] sendArr = new byte[AuDeskLanCursorProtocol.CONTROL_SIZE];
        ByteBuffer sendBuf = ByteBuffer.wrap(sendArr);
        byte[] recvArr = new byte[AuDeskLanCursorProtocol.CONTROL_SIZE + 8];
        ByteBuffer recvBuf = ByteBuffer.wrap(recvArr);
        AuDeskLanCursorProtocol.DecodedSnapshot decoded = new AuDeskLanCursorProtocol.DecodedSnapshot();

        while (isSessionActive(token)) {
            if (initialCapExceeded(hasEverReceivedSnapshot, initialDeadlineMs, clock.uptimeMillis())) {
                postUnavailable(token);
                return;
            }

            // Directory expiry does not invalidate a working UDP key.
            boolean silenceTimedOut = false;
            try (Selector selector = Selector.open();
                 DatagramChannel channel = DatagramChannel.open(StandardProtocolFamily.INET)) {
                channel.configureBlocking(false);
                channel.connect(new InetSocketAddress(InetAddress.getByName(current.ipv4), current.udpPort));
                channel.register(selector, SelectionKey.OP_READ);

                synchronized (stateLock) {
                    if (sessionToken != token) {
                        return;
                    }
                    activeSelector = selector;
                }

                byte[] leaseId = null;
                long clientSeq = 0L;
                try {
                    leaseId = performHandshake(token, selector, channel, codec, sendArr, sendBuf,
                            recvArr, recvBuf, hasEverReceivedSnapshot, initialDeadlineMs);
                    if (leaseId == null) {
                        if (!isSessionActive(token)) {
                            return;
                        }
                    } else {
                        String sourceEpoch = AuDeskLanCursorProtocol.toHex(leaseId);
                        long lastRenewAtMs = clock.uptimeMillis();
                        long lastHostPacketMs = lastRenewAtMs;
                        boolean hasAcceptedForLease = false;
                        long highestGen = 0L;
                        long highestSeq = 0L;

                        while (isSessionActive(token)) {
                            long now = clock.uptimeMillis();
                            if (initialCapExceeded(hasEverReceivedSnapshot, initialDeadlineMs, now)) {
                                postUnavailable(token);
                                return;
                            }
                            long timeout = hasAcceptedForLease ? silenceTimeoutMs : CONFIRM_WINDOW_MS;
                            long interval = hasAcceptedForLease ? renewIntervalMs : CONFIRM_INTERVAL_MS;
                            if (now - lastHostPacketMs >= timeout) {
                                if (hasAcceptedForLease) {
                                    silenceTimedOut = true;
                                    needResync = true;
                                    postUnavailable(token);
                                }
                                break;
                            }
                            if (now - lastRenewAtMs >= interval) {
                                // Until the first snapshot sendArr still contains the original CONFIRM.
                                if (hasAcceptedForLease) {
                                    codec.encodeLeaseControlInto(
                                            AuDeskLanCursorProtocol.MAGIC_RENEW, leaseId, ++clientSeq, sendArr);
                                }
                                writeControl(channel, sendBuf);
                                lastRenewAtMs = now;
                            }

                            long waitMs = Math.min(lastRenewAtMs + interval, lastHostPacketMs + timeout) - now;
                            waitMs = capToInitialDeadline(waitMs, hasEverReceivedSnapshot, initialDeadlineMs, now);
                            if (waitMs <= 0) {
                                continue;
                            }

                            selector.selectedKeys().clear();
                            selector.select(waitMs);
                            if (!isSessionActive(token)) {
                                break;
                            }

                            while (isSessionActive(token)) {
                                recvBuf.clear();
                                int n = channel.read(recvBuf);
                                if (n <= 0) {
                                    break;
                                }
                                if (!codec.decodeSnapshotForLease(recvArr, n, leaseId, decoded)) {
                                    continue;
                                }
                                long recvNow = clock.uptimeMillis();
                                lastHostPacketMs = recvNow;
                                hasEverReceivedSnapshot = true;
                                retryStreak = 0;

                                boolean resyncFlag = needResync || consumeResyncRequested(token);
                                if (hasAcceptedForLease) {
                                    boolean older = decoded.generation < highestGen ||
                                            (decoded.generation == highestGen && decoded.seq < highestSeq);
                                    if (older) {
                                        continue;
                                    }
                                    boolean same = decoded.generation == highestGen && decoded.seq == highestSeq;
                                    if (same && !resyncFlag) {
                                        // Renew echo / duplicate frame: liveness already refreshed above.
                                        continue;
                                    }
                                }
                                if (!hasAcceptedForLease) lastRenewAtMs = recvNow;
                                hasAcceptedForLease = true;
                                highestGen = decoded.generation;
                                highestSeq = decoded.seq;
                                needResync = false;
                                postSnapshot(token, decoded.generation, decoded.seq, decoded.visible,
                                        decoded.shapeId, recvNow, sourceEpoch, resyncFlag);
                            }
                        }
                    }
                } finally {
                    // Worker owns the socket lifecycle: send best-effort STOP on the still-open
                    // channel right before try-with-resources closes it (zero thread/close race).
                    if (leaseId != null && channel.isOpen()) {
                        sendStopBestEffort(channel, codec, leaseId, clientSeq + 1, sendArr, sendBuf);
                    }
                    synchronized (stateLock) {
                        if (activeSelector == selector) {
                            activeSelector = null;
                        }
                    }
                }

                if (!isSessionActive(token)) {
                    return;
                }

                // Handshake failed or silence timed out: refresh rotated key from /lan if eligible,
                // enforce unified 45s initial-snapshot cap, and back off before retrying.
                if (initialCapExceeded(hasEverReceivedSnapshot, initialDeadlineMs, clock.uptimeMillis())) {
                    postUnavailable(token);
                    return;
                }
                if (keyRefresher != null && (retryStreak >= 1 || silenceTimedOut) &&
                        beginRefresh(token, silenceTimedOut)) {
                    AuDeskLanCursorHandoff refreshed = keyRefresher.refresh(current.ipv4, cancelHandle);
                    if (!isSessionActive(token)) {
                        return;
                    }
                    if (refreshed != null && refreshed.ipv4.equals(current.ipv4) && refreshed.udpPort == current.udpPort) {
                        try {
                            AuDeskLanCursorProtocol.Keys newKeys =
                                    AuDeskLanCursorProtocol.deriveKeys(refreshed.copyProbeKey());
                            synchronized (stateLock) {
                                if (sessionToken != token) return;
                                latestHandoff = current = refreshed;
                            }
                            if (!MessageDigest.isEqual(newKeys.keyId, codec.keys.keyId)) {
                                codec = new AuDeskLanCursorProtocol.Codec(newKeys);
                                retryStreak = 0;
                                continue;
                            }
                        } catch (GeneralSecurityException ignored) {
                        }
                    }
                }
                long nowAfter = clock.uptimeMillis();
                if (initialCapExceeded(hasEverReceivedSnapshot, initialDeadlineMs, nowAfter)) {
                    postUnavailable(token);
                    return;
                }
                long delay = RETRY_BACKOFF_MS[Math.min(retryStreak, RETRY_BACKOFF_MS.length - 1)];
                delay = capToInitialDeadline(delay, hasEverReceivedSnapshot, initialDeadlineMs, nowAfter);
                retryStreak++;
                if (delay <= 0) {
                    postUnavailable(token);
                    return;
                }
                if (!sleepSafely(token, delay)) {
                    return;
                }
            } catch (IOException | GeneralSecurityException e) {
                if (!isSessionActive(token)) {
                    return;
                }
                needResync = true;
                postUnavailable(token);
                long nowErr = clock.uptimeMillis();
                if (initialCapExceeded(hasEverReceivedSnapshot, initialDeadlineMs, nowErr)) {
                    return;
                }
                long delay = RETRY_BACKOFF_MS[Math.min(retryStreak, RETRY_BACKOFF_MS.length - 1)];
                delay = capToInitialDeadline(delay, hasEverReceivedSnapshot, initialDeadlineMs, nowErr);
                retryStreak++;
                if (delay <= 0 || !sleepSafely(token, delay)) {
                    return;
                }
            }
        }
    }

    static void writeControl(WritableByteChannel channel, ByteBuffer packet) throws IOException {
        packet.clear();
        if (channel.write(packet) == 0) {
            LockSupport.parkNanos(1_000_000L);
            channel.write(packet);
        }
    }

    private void sendStopBestEffort(DatagramChannel channel,
                                    AuDeskLanCursorProtocol.Codec codec,
                                    byte[] leaseId,
                                    long stopSeq,
                                    byte[] sendArr,
                                    ByteBuffer sendBuf) {
        boolean interrupted = Thread.interrupted();
        try {
            codec.encodeLeaseControlInto(AuDeskLanCursorProtocol.MAGIC_STOP, leaseId, stopSeq, sendArr);
            writeControl(channel, sendBuf);
        } catch (Exception ignored) {
        } finally {
            if (interrupted) {
                Thread.currentThread().interrupt();
            }
        }
    }

    private byte[] performHandshake(long token,
                                    Selector selector,
                                    DatagramChannel channel,
                                    AuDeskLanCursorProtocol.Codec codec,
                                    byte[] sendArr,
                                    ByteBuffer sendBuf,
                                    byte[] recvArr,
                                    ByteBuffer recvBuf,
                                    boolean hasEverReceivedSnapshot,
                                    long initialDeadlineMs)
            throws IOException, GeneralSecurityException {
        byte[] nonce = new byte[16];
        RANDOM.nextBytes(nonce);

        for (int attempt = 0; attempt < 2 && isSessionActive(token); attempt++) {
            long startMs = clock.uptimeMillis();
            if (initialCapExceeded(hasEverReceivedSnapshot, initialDeadlineMs, startMs)) {
                return null;
            }
            codec.encodeSubInto(nonce, sendArr);
            writeControl(channel, sendBuf);

            long attemptDeadline = startMs + handshakeTimeoutMs;
            if (!hasEverReceivedSnapshot && initialCapMs > 0) {
                attemptDeadline = Math.min(attemptDeadline, initialDeadlineMs);
            }
            while (isSessionActive(token)) {
                long remaining = attemptDeadline - clock.uptimeMillis();
                if (remaining <= 0) {
                    break;
                }
                selector.selectedKeys().clear();
                selector.select(remaining);
                if (!isSessionActive(token)) {
                    return null;
                }
                while (isSessionActive(token)) {
                    recvBuf.clear();
                    int n = channel.read(recvBuf);
                    if (n <= 0) {
                        break;
                    }
                    AuDeskLanCursorProtocol.Challenge ch = codec.decodeChallenge(recvArr, n);
                    if (ch != null && MessageDigest.isEqual(ch.clientNonce, nonce)) {
                        codec.encodeConfirmInto(nonce, ch.leaseId, sendArr);
                        writeControl(channel, sendBuf);
                        return ch.leaseId;
                    }
                }
            }
        }
        return null;
    }

    private boolean sleepSafely(long token, long millis) {
        synchronized (stateLock) {
            if (sessionToken != token || listener == null) {
                return false;
            }
            sleepingInBackoff = true;
        }
        try {
            clock.sleep(millis);
            return isSessionActive(token);
        } catch (InterruptedException e) {
            Thread.interrupted();
            return false;
        } finally {
            synchronized (stateLock) {
                sleepingInBackoff = false;
            }
        }
    }
}
