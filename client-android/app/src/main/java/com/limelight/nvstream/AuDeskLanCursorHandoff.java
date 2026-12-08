package com.limelight.nvstream;

import java.util.Arrays;
import java.util.UUID;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.TimeUnit;

/**
 * One-shot in-memory handoff for verified LAN cursor parameters from
 * ApolloRouteSelector -> ServerHelper -> Game, keeping probe_key out of Intent extras.
 */
public final class AuDeskLanCursorHandoff {
    private static final class TimerHolder {
        static final ScheduledExecutorService INSTANCE = Executors.newSingleThreadScheduledExecutor(task -> {
            Thread t = new Thread(task, "AuDeskLanHandoffGC");
            t.setDaemon(true);
            return t;
        });
    }
    private static final ConcurrentHashMap<String, AuDeskLanCursorHandoff> HANDOFF = new ConcurrentHashMap<>();

    public final String ipv4;
    public final int udpPort;
    private final byte[] probeKey;
    public final long expiresAtElapsedMs;

    public AuDeskLanCursorHandoff(String ipv4, int udpPort, byte[] probeKey, long expiresAtElapsedMs) {
        if (ipv4 == null || ipv4.isEmpty() || udpPort <= 0 || udpPort > 65535 ||
                probeKey == null || probeKey.length != 32) {
            throw new IllegalArgumentException("invalid LAN cursor handoff parameters");
        }
        this.ipv4 = ipv4;
        this.udpPort = udpPort;
        this.probeKey = Arrays.copyOf(probeKey, probeKey.length);
        this.expiresAtElapsedMs = expiresAtElapsedMs;
    }

    public byte[] copyProbeKey() {
        return Arrays.copyOf(probeKey, probeKey.length);
    }

    public String park() {
        String ticket = UUID.randomUUID().toString();
        HANDOFF.put(ticket, this);
        TimerHolder.INSTANCE.schedule(() -> HANDOFF.remove(ticket, this), 10, TimeUnit.SECONDS);
        return ticket;
    }

    public static AuDeskLanCursorHandoff take(String ticket) {
        return ticket == null ? null : HANDOFF.remove(ticket);
    }
}
