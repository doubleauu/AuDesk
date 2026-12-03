package com.limelight.nvstream;

import android.util.Base64;

import com.limelight.BuildConfig;
import com.limelight.LimeLog;
import com.limelight.nvstream.http.LimelightCryptoProvider;

import org.json.JSONObject;

import java.io.IOException;
import java.lang.reflect.InvocationTargetException;
import java.lang.reflect.Method;
import java.net.Proxy;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.SecureRandom;
import java.security.Signature;
import java.util.Locale;
import java.util.UUID;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicReference;

import okhttp3.Call;
import okhttp3.ConnectionPool;
import okhttp3.HttpUrl;
import okhttp3.MediaType;
import okhttp3.OkHttpClient;
import okhttp3.Request;
import okhttp3.RequestBody;
import okhttp3.Response;
import okhttp3.ResponseBody;

/** Owns the local, in-process bridge for a single ICE P2P or AuDesk UDP Relay connection. */
public final class ApolloIceRoute implements AutoCloseable {
    public static final String LABEL = "P2P直连";
    public static final String LABEL_RELAY_IPV6 = "公网 IPv6 中转";
    public static final String LABEL_RELAY_IPV4 = "公网 IPv4 中转";
    private static final String MOBILE_CLASS = "com.limelight.ice.mobile.Mobile";
    private static final int BASE64_FLAGS = Base64.URL_SAFE | Base64.NO_WRAP | Base64.NO_PADDING;
    private static final byte[] EMPTY_BODY = new byte[0];
    private static final SecureRandom RANDOM = new SecureRandom();
    private static final ConcurrentHashMap<String, ApolloIceRoute> PENDING = new ConcurrentHashMap<>();
    private static final ScheduledExecutorService EXPIRY = Executors.newSingleThreadScheduledExecutor();
    private static final AtomicInteger ACTIVE_BRIDGES = new AtomicInteger();

    private final Object peer;
    private final Method closeMethod;
    private final Method outerBytesMethod;
    private final String label;
    private final AtomicBoolean closed = new AtomicBoolean();
    private final AtomicReference<Runnable> unclaimedTicket = new AtomicReference<>();
    private volatile Runnable onCloseCallback;

    private ApolloIceRoute(Object peer) throws ReflectiveOperationException {
        this(peer, LABEL);
    }

    private ApolloIceRoute(Object peer, String label) throws ReflectiveOperationException {
        this.peer = peer;
        this.closeMethod = peer.getClass().getMethod("close");
        Method counter = null;
        try {
            counter = peer.getClass().getMethod("outerTotalBytes");
        } catch (NoSuchMethodException ignored) {
            // Older AARs can still connect.
        }
        this.outerBytesMethod = counter;
        this.label = (label == null || label.isEmpty()) ? LABEL : label;
        ACTIVE_BRIDGES.incrementAndGet();
    }

    static ApolloIceRoute createForTest(Object peer, String label) throws ReflectiveOperationException {
        return new ApolloIceRoute(peer, label);
    }

    public String getLabel() {
        return label;
    }

    public boolean isClosed() {
        return closed.get();
    }

    /** Total outer UDP bytes for this stream's bridge, or -1 when unavailable. */
    public long getOuterTotalBytes() {
        if (closed.get() || outerBytesMethod == null) return -1;
        try {
            return (long) outerBytesMethod.invoke(peer);
        } catch (ReflectiveOperationException | ClassCastException | LinkageError ignored) {
            return -1;
        }
    }

    private void trackTicket(HttpUrl url, LimelightCryptoProvider identity) {
        unclaimedTicket.set(() -> ApolloRouteStore.deleteAsync(url, identity));
        if (closed.get()) cancelUnclaimedTicket();
    }

    void markAttached() {
        unclaimedTicket.set(null);
    }

    private void cancelUnclaimedTicket() {
        Runnable cleanup = unclaimedTicket.getAndSet(null);
        if (cleanup != null) cleanup.run();
    }

    public void setOnCloseCallback(Runnable callback) {
        this.onCloseCallback = callback;
        if (closed.get() && callback != null) {
            Runnable cb = this.onCloseCallback;
            this.onCloseCallback = null;
            if (cb != null) cb.run();
        }
    }

    public static boolean hasActiveBridge() {
        return ACTIVE_BRIDGES.get() > 0 || AuDeskBridgeManager.hasActiveSlot();
    }

    /** Connects via AuDesk API v2 direct ICE P2P using a runtime host profile. */
    public static ApolloIceRoute connectIceV2(ApolloRouteStore.Profile profile,
                                              LimelightCryptoProvider identity,
                                              ApolloRouteSelector.CancelHandle cancelHandle) {
        if (profile == null || ApolloRouteSelector.isCancelledOrInterrupted(cancelHandle)) return null;
        HttpUrl sessionsUrl = HttpUrl.parse(profile.serverUrl + "/api/v2/hosts/" + profile.hostId + "/sessions");
        if (sessionsUrl == null || !sessionsUrl.isHttps()) return null;

        ApolloIceRoute bridge = null;
        ConnectionPool signalingPool = new ConnectionPool();
        Runnable unregister = () -> {};
        boolean ready = false;
        try {
            Class<?> bindings = Class.forName(MOBILE_CLASS);
            Method factory = bindings.getMethod("newClient", String.class);
            ApolloRouteSelector.checkCancelled(cancelHandle);
            bridge = new ApolloIceRoute(factory.invoke(null, profile.getStunUrl()), LABEL);
            if (cancelHandle != null) unregister = cancelHandle.registerHook(bridge::close);
            ApolloRouteSelector.checkCancelled(cancelHandle);

            Class<?> peerClass = bridge.peer.getClass();
            String offerJson = (String) peerClass.getMethod("offer", long.class).invoke(bridge.peer, 4500L);
            ApolloRouteSelector.checkCancelled(cancelHandle);

            JSONObject createBody = new JSONObject();
            createBody.put("mode", "ice");
            createBody.put("ice_offer", new JSONObject(offerJson));

            OkHttpClient client = newSignalingClient(signalingPool, 4500);
            JSONObject created = queryV2(client, sessionsUrl, "POST",
                    createBody.toString().getBytes(StandardCharsets.UTF_8), identity, cancelHandle);
            ApolloRouteStore.updateHostName(profile, created);
            String ticket = created.getString("id");
            if (!ticket.matches("[0-9a-f]{32}")) {
                throw new IOException("Invalid ICE session identifier");
            }
            HttpUrl pollUrl = sessionsUrl.newBuilder().addPathSegment(ticket).build();
            bridge.trackTicket(pollUrl, identity);
            JSONObject answer = null;
            for (int attempt = 0; attempt < 4 && answer == null; attempt++) {
                JSONObject status = queryV2(client, pollUrl, "GET", EMPTY_BODY, identity, cancelHandle);
                ApolloRouteStore.updateHostName(profile, status);
                answer = status.optJSONObject("ice_answer");
                String st = status.optString("status", "");
                if ("expired".equals(st) || "busy".equals(st) || "cancelled".equals(st)) {
                    throw new IOException("AuDesk ICE session ended: " + st);
                }
            }
            if (answer == null) {
                throw new IOException("No ICE answer");
            }
            ApolloRouteSelector.checkCancelled(cancelHandle);
            peerClass.getMethod("connect", String.class, long.class)
                    .invoke(bridge.peer, answer.toString(), 8500L);
            ApolloRouteSelector.checkCancelled(cancelHandle);
            LimeLog.info("AuDesk ICE v2 established");
            ready = true;
        } catch (ClassNotFoundException unavailable) {
            return null;
        } catch (Exception | LinkageError failure) {
            if (!ApolloRouteSelector.isCancelledOrInterrupted(cancelHandle)) {
                Throwable cause = failure.getCause();
                LimeLog.info("AuDesk ICE v2 unavailable: " +
                        (cause == null ? failure : cause).getClass().getSimpleName());
            }
        } finally {
            signalingPool.evictAll();
            unregister.run();
            if (!ready || ApolloRouteSelector.isCancelledOrInterrupted(cancelHandle)) {
                if (bridge != null) bridge.close();
                ready = false;
            }
        }
        return ready ? bridge : null;
    }

    /**
     * Connects via AuDesk API v2 single-port encrypted QUIC-over-UDP relay (IPv6 or IPv4),
     * completely replacing WireGuard fallback.
     */
    public static ApolloIceRoute connectRelayV2(ApolloRouteStore.Profile profile,
                                                boolean preferIpv6,
                                                LimelightCryptoProvider identity,
                                                ApolloRouteSelector.CancelHandle cancelHandle) {
        return attemptRelayV2(profile, preferIpv6, identity, cancelHandle).bridge;
    }

    static final class RelayAttempt {
        static final RelayAttempt UNAVAILABLE = new RelayAttempt(null, false);
        static final RelayAttempt PATH_FAILED = new RelayAttempt(null, true);

        final ApolloIceRoute bridge;
        final boolean pathFailed;

        RelayAttempt(ApolloIceRoute bridge, boolean pathFailed) {
            this.bridge = bridge;
            this.pathFailed = pathFailed;
        }
    }

    static RelayAttempt attemptRelayV2(ApolloRouteStore.Profile profile,
                                      boolean preferIpv6,
                                      LimelightCryptoProvider identity,
                                      ApolloRouteSelector.CancelHandle cancelHandle) {
        if (profile == null || ApolloRouteSelector.isCancelledOrInterrupted(cancelHandle)) return RelayAttempt.UNAVAILABLE;
        String fallbackTarget = profile.getRelayTarget(preferIpv6);
        if (fallbackTarget == null) return RelayAttempt.UNAVAILABLE;

        HttpUrl sessionsUrl = HttpUrl.parse(profile.serverUrl + "/api/v2/hosts/" + profile.hostId + "/sessions");
        if (sessionsUrl == null || !sessionsUrl.isHttps()) return RelayAttempt.UNAVAILABLE;

        ApolloIceRoute bridge = null;
        ConnectionPool signalingPool = new ConnectionPool();
        Runnable unregister = () -> {};
        boolean ready = false;
        RelayAttempt failed = RelayAttempt.UNAVAILABLE;
        String routeLabel = preferIpv6 ? LABEL_RELAY_IPV6 : LABEL_RELAY_IPV4;
        try {
            Class<?> bindings = Class.forName(MOBILE_CLASS);
            // Verify embedded AAR implements audesk-relay-v2 (ADR2/ADK2/ADCL) rather than a stale 0.1.0 AAR.
            String wireVer = (String) bindings.getMethod("protocolVersion").invoke(null);
            if (!"audesk-relay-v2".equals(wireVer)) {
                throw new IOException("Incompatible AuDesk transport AAR protocolVersion: " + wireVer);
            }
            Method factory = bindings.getMethod("newRelayClient");
            ApolloRouteSelector.checkCancelled(cancelHandle);
            bridge = new ApolloIceRoute(factory.invoke(null), routeLabel);
            if (cancelHandle != null) unregister = cancelHandle.registerHook(bridge::close);
            ApolloRouteSelector.checkCancelled(cancelHandle);

            Class<?> peerClass = bridge.peer.getClass();
            String clientFingerprint = (String) peerClass.getMethod("fingerprint").invoke(bridge.peer);

            JSONObject relayOffer = new JSONObject();
            relayOffer.put("fingerprint", clientFingerprint);
            relayOffer.put("family", preferIpv6 ? "ipv6" : "ipv4");
            JSONObject createBody = new JSONObject();
            createBody.put("mode", "relay");
            createBody.put("relay_offer", relayOffer);

            OkHttpClient client = newSignalingClient(signalingPool, 4500);
            JSONObject created = queryV2(client, sessionsUrl, "POST",
                    createBody.toString().getBytes(StandardCharsets.UTF_8), identity, cancelHandle);
            ApolloRouteStore.updateHostName(profile, created);
            String ticketId = created.getString("id");
            if (!ticketId.matches("[0-9a-f]{32}")) {
                throw new IOException("Invalid relay session identifier");
            }
            HttpUrl pollUrl = sessionsUrl.newBuilder().addPathSegment(ticketId).build();
            bridge.trackTicket(pollUrl, identity);
            JSONObject relayTicket = created.optJSONObject("relay");
            if (relayTicket == null) {
                throw new IOException("Invalid relay session ticket");
            }
            String relaySessionId = relayTicket.getString("session_id");
            String relayToken = relayTicket.getString("token");
            int relayPort = relayTicket.optInt("port", profile.relayPort);
            String advertisedHost = preferIpv6
                    ? relayTicket.optString("ipv6", "")
                    : relayTicket.optString("ipv4", "");
            String relayTarget = !advertisedHost.isEmpty()
                    ? ApolloRouteStore.formatHostPort(advertisedHost, relayPort)
                    : fallbackTarget;

            JSONObject relayAnswer = null;
            // The host publishes its relay fingerprint before opening UDP.
            for (int attempt = 0; attempt < 2 && relayAnswer == null; attempt++) {
                JSONObject status = queryV2(client, pollUrl, "GET", EMPTY_BODY, identity, cancelHandle);
                ApolloRouteStore.updateHostName(profile, status);
                relayAnswer = status.optJSONObject("relay_answer");
                String st = status.optString("status", "");
                if ("expired".equals(st) || "busy".equals(st) || "cancelled".equals(st)) {
                    throw new IOException("AuDesk relay session ended: " + st);
                }
            }
            if (relayAnswer == null) {
                throw new IOException("No relay answer from host");
            }
            String hostFingerprint = relayAnswer.getString("fingerprint");
            ApolloRouteSelector.checkCancelled(cancelHandle);
            Method connectMethod = peerClass.getMethod(
                    "connect", String.class, String.class, String.class, String.class, long.class);
            try {
                connectMethod.invoke(
                        bridge.peer, relayTarget, relaySessionId, relayToken, hostFingerprint, 6000L);
            } catch (InvocationTargetException nativeFailure) {
                failed = classifyRelayConnectFailure(nativeFailure.getCause());
                throw nativeFailure;
            }
            ApolloRouteSelector.checkCancelled(cancelHandle);
            LimeLog.info("AuDesk UDP Relay v2 established (" + routeLabel + ")");
            ready = true;
        } catch (ClassNotFoundException | NoSuchMethodException unavailable) {
            return RelayAttempt.UNAVAILABLE;
        } catch (Exception | LinkageError failure) {
            if (!ApolloRouteSelector.isCancelledOrInterrupted(cancelHandle)) {
                Throwable cause = failure.getCause();
                LimeLog.info("AuDesk UDP Relay v2 unavailable (" + routeLabel + "): " +
                        (cause == null ? failure : cause).getClass().getSimpleName());
            }
        } finally {
            signalingPool.evictAll();
            unregister.run();
            boolean cancelled = ApolloRouteSelector.isCancelledOrInterrupted(cancelHandle);
            if (!ready || cancelled) {
                if (bridge != null) bridge.close();
                ready = false;
            }
            if (cancelled) failed = RelayAttempt.UNAVAILABLE;
        }
        return ready ? new RelayAttempt(bridge, false) : failed;
    }

    static RelayAttempt classifyRelayConnectFailure(Throwable cause) {
        // gomobile exposes Go errors as messages. These prefixes identify the
        // native relay path and exclude local listener setup and signaling.
        String message = cause == null ? null : cause.getMessage();
        if (message != null && !message.endsWith("context canceled") && (message.startsWith("relay bind failed:") ||
                (message.startsWith("authenticated QUIC handshake:") &&
                        !message.contains("peer QUIC certificate")) ||
                message.equals("UDP datagram echo probe did not return"))) {
            return RelayAttempt.PATH_FAILED;
        }
        return RelayAttempt.UNAVAILABLE;
    }

    /** Legacy v1 build-time ICE signaling fallback (only used if BuildConfig URL is set). */
    public static ApolloIceRoute connect(LimelightCryptoProvider identity) {
        return connect(identity, null);
    }

    public static ApolloIceRoute connect(LimelightCryptoProvider identity,
                                         ApolloRouteSelector.CancelHandle cancelHandle) {
        if (ApolloRouteSelector.isCancelledOrInterrupted(cancelHandle)) return null;
        HttpUrl source = HttpUrl.parse(BuildConfig.APOLLO_ROUTE_DISCOVERY_URL);
        if (source == null || !source.isHttps() || !source.encodedPath().endsWith("/route")) {
            return null;
        }
        ApolloIceRoute bridge = null;
        ConnectionPool signalingPool = new ConnectionPool();
        Runnable unregister = () -> {};
        boolean ready = false;
        try {
            Class<?> bindings = Class.forName(MOBILE_CLASS);
            Method factory = bindings.getMethod("newClient", String.class);
            String stunUrl = BuildConfig.APOLLO_ROUTE_STUN_URL;
            if (stunUrl.isEmpty()) {
                String host = source.host();
                stunUrl = "stun:" + (host.contains(":") ? "[" + host + "]" : host) + ":3478";
            }
            ApolloRouteSelector.checkCancelled(cancelHandle);
            bridge = new ApolloIceRoute(factory.invoke(null, stunUrl), LABEL);
            if (cancelHandle != null) unregister = cancelHandle.registerHook(bridge::close);
            ApolloRouteSelector.checkCancelled(cancelHandle);
            Class<?> peerClass = bridge.peer.getClass();
            String offer = (String) peerClass.getMethod("offer", long.class).invoke(bridge.peer, 4500L);
            ApolloRouteSelector.checkCancelled(cancelHandle);
            HttpUrl endpoint = source.newBuilder()
                    .encodedPath(source.encodedPath().substring(0, source.encodedPath().length() - 6) + "/ice")
                    .build();
            OkHttpClient client = newSignalingClient(signalingPool, 3500);
            String ticket = queryLegacy(client, endpoint, "/ice", "POST",
                    offer.getBytes(StandardCharsets.UTF_8), identity, cancelHandle).getString("id");
            if (!ticket.matches("[0-9a-f]{32}")) {
                throw new IOException("Invalid ICE session identifier");
            }
            String answerPath = "/ice/" + ticket;
            HttpUrl answerUrl = endpoint.newBuilder().addPathSegment(ticket).build();
            JSONObject answer = null;
            for (int attempt = 0; attempt < 3 && answer == null; attempt++) {
                answer = queryLegacy(client, answerUrl, answerPath, "GET", EMPTY_BODY, identity, cancelHandle)
                        .optJSONObject("answer");
            }
            if (answer == null) {
                throw new IOException("No ICE answer");
            }
            ApolloRouteSelector.checkCancelled(cancelHandle);
            String path = (String) peerClass.getMethod("connect", String.class, long.class)
                    .invoke(bridge.peer, answer.toString(), 8500L);
            ApolloRouteSelector.checkCancelled(cancelHandle);
            LimeLog.info("ICE selected UDP path: " + path);
            ready = true;
        } catch (ClassNotFoundException unavailable) {
            return null;
        } catch (Exception | LinkageError failure) {
            if (!ApolloRouteSelector.isCancelledOrInterrupted(cancelHandle)) {
                Throwable cause = failure.getCause();
                LimeLog.info("ICE route unavailable: " +
                        (cause == null ? failure.getClass().getSimpleName() : cause.getMessage()));
            }
        } finally {
            signalingPool.evictAll();
            unregister.run();
            if (!ready || ApolloRouteSelector.isCancelledOrInterrupted(cancelHandle)) {
                if (bridge != null) bridge.close();
                ready = false;
            }
        }
        return ready ? bridge : null;
    }

    private static OkHttpClient newSignalingClient(ConnectionPool pool, long callTimeoutMs) {
        return new OkHttpClient.Builder()
                .proxy(Proxy.NO_PROXY)
                .followRedirects(false)
                .followSslRedirects(false)
                .connectionPool(pool)
                .callTimeout(callTimeoutMs, TimeUnit.MILLISECONDS)
                .build();
    }

    private static JSONObject queryV2(OkHttpClient client, HttpUrl endpoint, String verb,
                                      byte[] data, LimelightCryptoProvider identity,
                                      ApolloRouteSelector.CancelHandle cancelHandle) throws Exception {
        ApolloRouteSelector.checkCancelled(cancelHandle);
        Request request = ApolloRouteStore.buildSignedRequest(endpoint, verb, data, identity, true);
        Call call = client.newCall(request);
        Runnable unregister = cancelHandle == null ? () -> {} : cancelHandle.registerHook(call::cancel);
        try (Response response = call.execute()) {
            ResponseBody body = response.body();
            if (!response.isSuccessful() || body == null) {
                throw new IOException("AuDesk signaling HTTP " + response.code());
            }
            return new JSONObject(response.peekBody(48000).string());
        } finally {
            unregister.run();
        }
    }

    private static JSONObject queryLegacy(OkHttpClient client, HttpUrl endpoint, String path, String verb,
                                          byte[] data, LimelightCryptoProvider identity,
                                          ApolloRouteSelector.CancelHandle cancelHandle) throws Exception {
        ApolloRouteSelector.checkCancelled(cancelHandle);
        String now = Long.toString(System.currentTimeMillis() / 1000);
        byte[] nonce = new byte[16];
        RANDOM.nextBytes(nonce);
        String nonceText = Base64.encodeToString(nonce, BASE64_FLAGS);
        StringBuilder hashText = new StringBuilder();
        for (byte value : MessageDigest.getInstance("SHA-256").digest(data)) {
            hashText.append(String.format(Locale.ROOT, "%02x", value & 0xff));
        }
        Signature signer = Signature.getInstance("SHA256withRSA");
        signer.initSign(identity.getClientPrivateKey());
        signer.update(("apollo-ice-v1\n" + verb + "\n" + path + "\n" + now + "\n" + nonceText + "\n" + hashText)
                .getBytes(StandardCharsets.UTF_8));
        RequestBody requestBody = "POST".equals(verb)
                ? RequestBody.create(data, MediaType.parse("application/json")) : null;
        Request request = new Request.Builder().url(endpoint).method(verb, requestBody)
                .header("X-Apollo-ICE-Time", now)
                .header("X-Apollo-ICE-Nonce", nonceText)
                .header("X-Apollo-ICE-Signature", Base64.encodeToString(signer.sign(), BASE64_FLAGS))
                .build();
        Call call = client.newCall(request);
        Runnable unregister = cancelHandle == null ? () -> {} : cancelHandle.registerHook(call::cancel);
        try (Response response = call.execute()) {
            ResponseBody body = response.body();
            if (!response.isSuccessful() || body == null) {
                throw new IOException("ICE signaling HTTP " + response.code());
            }
            return new JSONObject(response.peekBody(48000).string());
        } finally {
            unregister.run();
        }
    }

    public String park() {
        String ticket = UUID.randomUUID().toString();
        PENDING.put(ticket, this);
        EXPIRY.schedule(() -> {
            if (PENDING.remove(ticket, this)) close();
        }, 45, TimeUnit.SECONDS);
        return ticket;
    }

    public static ApolloIceRoute take(String ticket) {
        return ticket == null ? null : PENDING.remove(ticket);
    }

    @Override
    public void close() {
        if (!closed.compareAndSet(false, true)) return;
        ACTIVE_BRIDGES.decrementAndGet();
        try {
            closeMethod.invoke(peer);
        } catch (ReflectiveOperationException error) {
            LimeLog.warning("AuDesk bridge cleanup failed");
        } finally {
            cancelUnclaimedTicket();
            Runnable cb = onCloseCallback;
            onCloseCallback = null;
            if (cb != null) {
                try {
                    cb.run();
                } catch (Throwable ignored) {
                }
            }
        }
    }
}
