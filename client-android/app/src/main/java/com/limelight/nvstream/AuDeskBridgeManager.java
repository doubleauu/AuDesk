package com.limelight.nvstream;

import android.os.SystemClock;

import com.limelight.LimeLog;
import com.limelight.nvstream.http.ComputerDetails;
import com.limelight.nvstream.http.LimelightCryptoProvider;
import com.limelight.nvstream.http.NvHTTP;
import com.limelight.nvstream.http.PairingManager;

import java.net.Inet6Address;
import java.net.InetAddress;
import java.net.NetworkInterface;
import java.net.SocketException;
import java.util.Enumeration;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicLong;
import java.util.function.BooleanSupplier;

/**
 * Exclusive coordinator for the fixed 127.0.0.1 6-port AuDesk loopback bridge (#01, #02, #14, #24).
 *
 * Priorities:
 * - BACKGROUND (1): periodic online polling; never preempts anything, skips when busy,
 *   and uses a 30s online cache to avoid 1.5s tunnel churn.
 * - INTERACTIVE (2): user-initiated add host, Apollo PIN pairing, app list refresh, quit/unpair;
 *   immediately preempts BACKGROUND leases and holds the bridge open for the full HTTP lifecycle.
 * - STREAM (3): active Game launch & streaming; immediately preempts BACKGROUND and INTERACTIVE
 *   leases and retains ownership until the stream's ApolloIceRoute is closed.
 */
public final class AuDeskBridgeManager {
    public enum Priority {
        BACKGROUND(1),
        INTERACTIVE(2),
        STREAM(3);

        public final int rank;

        Priority(int rank) {
            this.rank = rank;
        }
    }

    /** Injectable transport backend for deterministic unit testing. */
    interface Transport {
        ComputerDetails.AddressTuple discoverLan(ApolloRouteStore.Profile profile,
                                                 LimelightCryptoProvider crypto,
                                                 ApolloRouteSelector.CancelHandle cancelHandle);

        ApolloIceRoute connectIce(ApolloRouteStore.Profile profile,
                                  LimelightCryptoProvider crypto,
                                  ApolloRouteSelector.CancelHandle cancelHandle);

        ApolloIceRoute.RelayAttempt connectRelay(ApolloRouteStore.Profile profile,
                                    boolean ipv6,
                                    LimelightCryptoProvider crypto,
                                    ApolloRouteSelector.CancelHandle cancelHandle);
    }

    private static final Transport DEFAULT_TRANSPORT = new Transport() {
        @Override
        public ComputerDetails.AddressTuple discoverLan(ApolloRouteStore.Profile profile,
                                                        LimelightCryptoProvider crypto,
                                                        ApolloRouteSelector.CancelHandle cancelHandle) {
            return ApolloRouteSelector.discoverVerifiedLanAddressV2(profile, crypto, cancelHandle);
        }

        @Override
        public ApolloIceRoute connectIce(ApolloRouteStore.Profile profile,
                                         LimelightCryptoProvider crypto,
                                         ApolloRouteSelector.CancelHandle cancelHandle) {
            return ApolloIceRoute.connectIceV2(profile, crypto, cancelHandle);
        }

        @Override
        public ApolloIceRoute.RelayAttempt connectRelay(ApolloRouteStore.Profile profile,
                                           boolean ipv6,
                                           LimelightCryptoProvider crypto,
                                           ApolloRouteSelector.CancelHandle cancelHandle) {
            return ApolloIceRoute.attemptRelayV2(profile, ipv6, crypto, cancelHandle);
        }
    };

    private static final int DEFAULT_HTTPS_PORT = 47984;
    private static volatile Transport transport = DEFAULT_TRANSPORT;
    private static volatile long remoteOnlineTtlMs = 30_000L;
    private static final long PREEMPT_WAIT_MS = 3_000L;
    private static final long SAME_PRIORITY_WAIT_MS = 4_000L;

    private static final Object LOCK = new Object();
    private static final AtomicLong NEXT_SLOT_ID = new AtomicLong(1);
    private static Slot activeSlot;

    private static final class CachedOnline {
        final ComputerDetails snapshot;
        final long expiresAtMs;

        CachedOnline(ComputerDetails snapshot, long expiresAtMs) {
            this.snapshot = snapshot;
            this.expiresAtMs = expiresAtMs;
        }
    }

    private static final ConcurrentHashMap<String, CachedOnline> ONLINE_CACHE = new ConcurrentHashMap<>();

    private static final long IPV6_RETRY_MS = 300_000L;
    private static volatile BooleanSupplier localIpv6Available = AuDeskBridgeManager::hasGlobalIpv6Address;
    // Swap maps on network changes so an old in-flight attempt cannot cool down the new network.
    private static volatile ConcurrentHashMap<String, Long> ipv6RetryAfter = new ConcurrentHashMap<>();

    static boolean shouldTryRelayIpv6(ApolloRouteStore.Profile profile) {
        if (!profile.hasRelay(true)) return false;
        if (!profile.hasRelay(false)) return true;
        if (!localIpv6Available.getAsBoolean()) return false;
        String target = profile.getRelayTarget(true);
        ConcurrentHashMap<String, Long> retries = ipv6RetryAfter;
        Long retryAt = retries.get(target);
        if (retryAt == null) return true;
        if (SystemClock.elapsedRealtime() < retryAt) return false;
        retries.remove(target, retryAt);
        return true;
    }

    private static boolean hasGlobalIpv6Address() {
        try {
            Enumeration<NetworkInterface> interfaces = NetworkInterface.getNetworkInterfaces();
            while (interfaces != null && interfaces.hasMoreElements()) {
                NetworkInterface iface = interfaces.nextElement();
                if (!iface.isUp() || iface.isLoopback()) continue;
                Enumeration<InetAddress> addresses = iface.getInetAddresses();
                while (addresses.hasMoreElements()) {
                    if (isGlobalIpv6Address(addresses.nextElement())) return true;
                }
            }
        } catch (SocketException | SecurityException ignored) {
            // An unavailable inventory cannot establish that IPv6 is usable.
        }
        return false;
    }

    static boolean isGlobalIpv6Address(InetAddress address) {
        // The global unicast range is 2000::/3. This also excludes mapped IPv4,
        // link-local, site-local, unique-local, multicast and loopback addresses.
        return address instanceof Inet6Address && (address.getAddress()[0] & 0xe0) == 0x20;
    }

    static void setLocalIpv6AvailableForTest(BooleanSupplier check) {
        localIpv6Available = check == null ? AuDeskBridgeManager::hasGlobalIpv6Address : check;
    }

    static ApolloIceRoute connectRelayIpv6(ApolloRouteStore.Profile profile, LimelightCryptoProvider crypto,
                                           ApolloRouteSelector.CancelHandle cancelHandle) {
        ConcurrentHashMap<String, Long> retries = ipv6RetryAfter;
        ApolloIceRoute.RelayAttempt attempt = transport.connectRelay(profile, true, crypto, cancelHandle);
        String target = profile.getRelayTarget(true);
        if (target != null && !ApolloRouteSelector.isCancelledOrInterrupted(cancelHandle)) {
            if (attempt.bridge != null) {
                retries.remove(target);
            } else if (attempt.pathFailed && profile.hasRelay(false)) {
                retries.put(target, SystemClock.elapsedRealtime() + IPV6_RETRY_MS);
            }
        }
        return attempt.bridge;
    }

    public static final class Slot {
        final long id;
        final Priority priority;
        final String hostKey;
        final ApolloRouteSelector.CancelHandle cancelHandle = new ApolloRouteSelector.CancelHandle();
        final Runnable unlinkExternalCancel;
        volatile ApolloIceRoute bridge;
        volatile boolean preempted;
        volatile boolean released;

        Slot(long id, Priority priority, String hostKey, ApolloRouteSelector.CancelHandle externalCancel) {
            this.id = id;
            this.priority = priority;
            this.hostKey = hostKey;
            this.unlinkExternalCancel = externalCancel == null
                    ? () -> {}
                    : externalCancel.registerHook(this.cancelHandle::cancel);
        }

        public ApolloRouteSelector.CancelHandle cancelHandle() {
            return cancelHandle;
        }
    }

    public static final class Lease implements AutoCloseable {
        public final ComputerDetails.AddressTuple address;
        public final int httpsPort;
        public final ApolloIceRoute bridge;
        public final String routeLabel;
        private final Slot slot;
        private final AtomicBoolean closed = new AtomicBoolean(false);

        Lease(ComputerDetails.AddressTuple address, int httpsPort, ApolloIceRoute bridge,
              String routeLabel, Slot slot) {
            this.address = address;
            this.httpsPort = httpsPort;
            this.bridge = bridge;
            this.routeLabel = routeLabel;
            this.slot = slot;
        }

        public boolean isBridged() {
            return bridge != null;
        }

        /** Returns false if this lease was closed or preempted by a higher-priority caller (#14). */
        public boolean isValid() {
            if (closed.get()) return false;
            if (slot != null) {
                if (slot.preempted || slot.released) return false;
                if (bridge != null && bridge.isClosed()) return false;
            }
            return true;
        }

        @Override
        public void close() {
            if (!closed.compareAndSet(false, true)) return;
            try {
                if (bridge != null) {
                    bridge.close();
                }
            } finally {
                if (slot != null) {
                    releaseSlot(slot);
                }
            }
        }
    }

    private AuDeskBridgeManager() {}

    static void setTransportForTest(Transport custom, long cacheTtlMs) {
        transport = custom == null ? DEFAULT_TRANSPORT : custom;
        remoteOnlineTtlMs = cacheTtlMs > 0 ? cacheTtlMs : 30_000L;
        resetForTest();
    }

    static void resetForTest() {
        Slot cur;
        synchronized (LOCK) {
            cur = activeSlot;
            activeSlot = null;
            LOCK.notifyAll();
        }
        if (cur != null) {
            cur.cancelHandle.cancel();
            ApolloIceRoute b = cur.bridge;
            if (b != null) b.close();
            cur.unlinkExternalCancel.run();
        }
        invalidateAllOnlineCache();
    }

    public static boolean hasActiveSlot() {
        synchronized (LOCK) {
            return activeSlot != null;
        }
    }

    public static boolean isLoopbackAddress(ComputerDetails.AddressTuple addr) {
        if (addr == null || addr.address == null) return false;
        String host = addr.address.trim();
        return host.startsWith("127.") || "::1".equals(host) || "localhost".equalsIgnoreCase(host);
    }

    /**
     * Acquires a usable route (verified LAN direct, or exclusive ICE/Relay loopback lease)
     * for the given AuDesk v2 host profile. Callers MUST close the returned Lease only after
     * completing all HTTP operations on Lease.address.
     */
    public static Lease acquire(ApolloRouteStore.Profile profile,
                                LimelightCryptoProvider crypto,
                                Priority priority,
                                boolean allowIce,
                                ApolloRouteSelector.CancelHandle cancelHandle) {
        return acquire(profile, crypto, priority, allowIce, cancelHandle, null);
    }

    public static Lease acquire(ApolloRouteStore.Profile profile,
                                LimelightCryptoProvider crypto,
                                Priority priority,
                                boolean allowIce,
                                ApolloRouteSelector.CancelHandle cancelHandle,
                                ComputerDetails.AddressTuple skipLanAddress) {
        if (profile == null || ApolloRouteSelector.isCancelledOrInterrupted(cancelHandle)) {
            return null;
        }
        // 1. Prefer verified LAN direct first (zero loopback port contention).
        ComputerDetails.AddressTuple lanAddr = transport.discoverLan(profile, crypto, cancelHandle);
        if (lanAddr != null && !lanAddr.equals(skipLanAddress) &&
                !ApolloRouteSelector.isCancelledOrInterrupted(cancelHandle)) {
            return new Lease(lanAddr, DEFAULT_HTTPS_PORT, null, "直连", null);
        }

        return acquireRemote(profile, crypto, priority, allowIce, cancelHandle);
    }

    /** Acquires a tunnel when the caller has already checked the verified LAN address. */
    public static Lease acquireRemote(ApolloRouteStore.Profile profile,
                                      LimelightCryptoProvider crypto,
                                      Priority priority,
                                      boolean allowIce,
                                      ApolloRouteSelector.CancelHandle cancelHandle) {
        if (profile == null) return null;
        // 2. Acquire exclusive loopback slot according to priority & preemption policy (#14).
        Slot slot = acquireSlot(priority, profile.apolloCertSha256, cancelHandle);
        if (slot == null) {
            return null;
        }

        ApolloIceRoute bridge = null;
        try {
            ApolloRouteSelector.CancelHandle sc = slot.cancelHandle;
            // 3. Try ICE P2P first when allowed (#24), then Relay IPv6, then Relay IPv4.
            boolean iceOnly = !profile.hasRelay(true) && !profile.hasRelay(false);
            if ((allowIce || iceOnly) && !ApolloRouteSelector.isCancelledOrInterrupted(sc)) {
                bridge = transport.connectIce(profile, crypto, sc);
            }
            if (bridge == null && shouldTryRelayIpv6(profile) && !ApolloRouteSelector.isCancelledOrInterrupted(sc)) {
                bridge = connectRelayIpv6(profile, crypto, sc);
            }
            if (bridge == null && profile.hasRelay(false) && !ApolloRouteSelector.isCancelledOrInterrupted(sc)) {
                bridge = transport.connectRelay(profile, false, crypto, sc).bridge;
            }
            if (bridge == null || slot.preempted || ApolloRouteSelector.isCancelledOrInterrupted(sc)) {
                if (bridge != null) bridge.close();
                releaseSlot(slot);
                return null;
            }
            if (!attachBridge(slot, bridge)) {
                bridge.close();
                releaseSlot(slot);
                return null;
            }
            return new Lease(
                    new ComputerDetails.AddressTuple("127.0.0.1", NvHTTP.DEFAULT_HTTP_PORT),
                    DEFAULT_HTTPS_PORT,
                    bridge,
                    bridge.getLabel(),
                    slot
            );
        } catch (Throwable err) {
            LimeLog.info("AuDesk bridge acquire failed (" + priority + "): " + err.getClass().getSimpleName());
            if (bridge != null) bridge.close();
            releaseSlot(slot);
            return null;
        }
    }

    /** Reserves the exclusive loopback slot with STREAM priority (preempting lower-priority leases). */
    public static Slot acquireStreamSlot(String hostKey, ApolloRouteSelector.CancelHandle externalCancel) {
        return acquireSlot(Priority.STREAM, hostKey, externalCancel);
    }

    /**
     * Binds an established ApolloIceRoute to its reserved Slot so closing the route releases the slot.
     * Returns false (and closes bridge) if the slot was already preempted or released (#14).
     */
    public static boolean attachBridge(Slot slot, ApolloIceRoute bridge) {
        if (slot == null || bridge == null) return false;
        boolean shouldCloseNow;
        synchronized (LOCK) {
            shouldCloseNow = slot.released || slot.preempted || activeSlot != slot || bridge.isClosed();
            if (!shouldCloseNow) {
                slot.bridge = bridge;
                bridge.markAttached();
            }
        }
        if (shouldCloseNow) {
            bridge.close();
            return false;
        }
        bridge.setOnCloseCallback(() -> releaseSlot(slot));
        return true;
    }

    public static void releaseSlot(Slot slot) {
        if (slot == null) return;
        synchronized (LOCK) {
            if (slot.released) return;
            slot.released = true;
            if (activeSlot == slot) {
                activeSlot = null;
                LOCK.notifyAll();
            }
        }
        slot.unlinkExternalCancel.run();
    }

    static Slot acquireSlot(Priority priority, String hostKey, ApolloRouteSelector.CancelHandle externalCancel) {
        long waitBudgetMs = (priority == Priority.BACKGROUND) ? 0L : SAME_PRIORITY_WAIT_MS;
        long deadlineMs = System.currentTimeMillis() + waitBudgetMs;

        while (true) {
            Slot toPreempt = null;
            synchronized (LOCK) {
                if (ApolloRouteSelector.isCancelledOrInterrupted(externalCancel)) {
                    return null;
                }
                if (activeSlot == null) {
                    Slot created = new Slot(NEXT_SLOT_ID.getAndIncrement(), priority, hostKey, externalCancel);
                    activeSlot = created;
                    return created;
                }
                if (priority == Priority.BACKGROUND) {
                    // Background polls never disturb or wait on interactive/streaming/other polls.
                    return null;
                }
                if (activeSlot.priority.rank < priority.rank) {
                    toPreempt = activeSlot;
                    toPreempt.preempted = true;
                } else if (activeSlot.priority.rank > priority.rank) {
                    // Never disturb a higher-priority active STREAM lease.
                    return null;
                } else {
                    long remaining = deadlineMs - System.currentTimeMillis();
                    if (remaining <= 0) {
                        return null;
                    }
                    try {
                        LOCK.wait(Math.min(remaining, 150L));
                    } catch (InterruptedException e) {
                        Thread.currentThread().interrupt();
                        return null;
                    }
                    continue;
                }
            }

            // Preempt outside LOCK to guarantee deadlock freedom.
            if (toPreempt != null) {
                LimeLog.info("AuDeskBridgeManager: " + priority + " preempting " + toPreempt.priority + " slot #" + toPreempt.id);
                toPreempt.cancelHandle.cancel();
                ApolloIceRoute preemptedBridge = toPreempt.bridge;
                if (preemptedBridge != null) {
                    preemptedBridge.close();
                }
                long preemptDeadline = System.currentTimeMillis() + PREEMPT_WAIT_MS;
                synchronized (LOCK) {
                    while (activeSlot == toPreempt) {
                        if (ApolloRouteSelector.isCancelledOrInterrupted(externalCancel)) {
                            return null;
                        }
                        long rem = preemptDeadline - System.currentTimeMillis();
                        if (rem <= 0) {
                            // Never hand out fixed 127.0.0.1 ports while the previous owner has not finished closing (#14).
                            LimeLog.warning("AuDeskBridgeManager: timed out waiting for preempted slot #" + toPreempt.id + " to release");
                            return null;
                        }
                        try {
                            LOCK.wait(Math.min(rem, 100L));
                        } catch (InterruptedException e) {
                            Thread.currentThread().interrupt();
                            return null;
                        }
                    }
                }
            }
        }
    }

    /** Returns a fresh cached remote-online snapshot for BACKGROUND polling (avoids 1.5s relay churn). */
    public static ComputerDetails getCachedRemoteOnline(String certSha256, String expectedUuid) {
        return getCachedRemoteOnline(certSha256, expectedUuid, false);
    }

    public static ComputerDetails getCachedRemoteOnline(String certSha256, String expectedUuid,
                                                         boolean requireAuthenticatedServerInfo) {
        if (certSha256 == null || certSha256.isEmpty()) return null;
        CachedOnline entry = ONLINE_CACHE.get(certSha256);
        if (entry == null) return null;
        if (System.currentTimeMillis() > entry.expiresAtMs) {
            ONLINE_CACHE.remove(certSha256, entry);
            return null;
        }
        if (expectedUuid != null && !expectedUuid.isEmpty() &&
                entry.snapshot.uuid != null && !expectedUuid.equalsIgnoreCase(entry.snapshot.uuid)) {
            return null;
        }
        if (requireAuthenticatedServerInfo && !entry.snapshot.httpsServerInfoSynced) return null;
        ComputerDetails copy = new ComputerDetails(entry.snapshot);
        copy.viaAuDeskBridge = true;
        copy.activeAddress = null;
        copy.localAddress = null;
        copy.remoteAddress = null;
        return copy;
    }

    public static void recordRemoteOnline(String certSha256, ComputerDetails details) {
        if (certSha256 == null || certSha256.isEmpty() || details == null) return;
        if (!details.httpsServerInfoSynced && (details.serverCert != null ||
                details.pairState == PairingManager.PairState.PAIRED)) return;
        ComputerDetails copy = new ComputerDetails(details);
        copy.state = ComputerDetails.State.ONLINE;
        copy.viaAuDeskBridge = true;
        copy.activeAddress = null;
        copy.localAddress = null;
        copy.remoteAddress = null;
        long now = System.currentTimeMillis();
        ONLINE_CACHE.compute(certSha256, (key, existing) ->
                !copy.httpsServerInfoSynced && existing != null && existing.snapshot.httpsServerInfoSynced &&
                        existing.expiresAtMs >= now ? existing : new CachedOnline(copy, now + remoteOnlineTtlMs));
    }

    public static void invalidateOnlineCache(String certSha256) {
        if (certSha256 != null) {
            ONLINE_CACHE.remove(certSha256);
        }
    }

    public static void invalidateAllOnlineCache() {
        ONLINE_CACHE.clear();
        ipv6RetryAfter = new ConcurrentHashMap<>();
    }
}
