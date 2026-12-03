package com.limelight.nvstream;

import android.util.Base64;

import com.limelight.BuildConfig;
import com.limelight.LimeLog;
import com.limelight.nvstream.http.ComputerDetails;
import com.limelight.nvstream.http.LimelightCryptoProvider;
import com.limelight.nvstream.http.NvHTTP;
import com.limelight.nvstream.http.PairingManager;

import org.json.JSONObject;

import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.InterruptedIOException;
import java.net.DatagramPacket;
import java.net.DatagramSocket;
import java.net.InetAddress;
import java.net.Proxy;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.SecureRandom;
import java.security.Signature;
import java.security.cert.X509Certificate;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Collections;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Locale;
import java.util.Set;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;

import javax.crypto.Mac;
import javax.crypto.spec.SecretKeySpec;

import okhttp3.Call;
import okhttp3.ConnectionPool;
import okhttp3.HttpUrl;
import okhttp3.OkHttpClient;
import okhttp3.Request;
import okhttp3.Response;
import okhttp3.ResponseBody;

/** Selects an optimal route (P2P -> LAN Direct -> Docker IPv6 Relay -> Docker IPv4 Relay) before launching an app. */
public final class ApolloRouteSelector {
    private static final String RELAY_IPV6 = BuildConfig.APOLLO_ROUTE_RELAY_IPV6;
    private static final String RELAY_IPV4 = BuildConfig.APOLLO_ROUTE_RELAY_IPV4;
    private static final int HTTP_PORT = 47989;
    private static final int HTTPS_PORT = 47984;
    private static final int HEALTH_PORT = 49017;
    private static final int BASE64_FLAGS = Base64.URL_SAFE | Base64.NO_WRAP | Base64.NO_PADDING;
    private static final int MAX_RESPONSE_BYTES = 16384;

    public enum RouteMode {
        AUTO("auto"),
        P2P("p2p"),
        DIRECT("direct"),
        RELAY_IPV6("relay_v6"),
        RELAY_IPV4("relay_v4");

        public final String prefValue;

        RouteMode(String prefValue) {
            this.prefValue = prefValue;
        }

        public static RouteMode fromPreference(String value) {
            for (RouteMode mode : values()) {
                if (mode.prefValue.equals(value)) return mode;
            }
            return AUTO;
        }
    }

    public enum RouteStep {
        P2P(ApolloIceRoute.LABEL),
        DIRECT("校园网直连"),
        RELAY_IPV6("公网 IPv6 中转"),
        RELAY_IPV4("公网 IPv4 中转");

        public final String defaultDescription;

        RouteStep(String defaultDescription) {
            this.defaultDescription = defaultDescription;
        }
    }

    private static final List<RouteStep> DEFAULT_ORDER = Collections.unmodifiableList(Arrays.asList(
            RouteStep.P2P, RouteStep.DIRECT, RouteStep.RELAY_IPV6, RouteStep.RELAY_IPV4));

    public static List<RouteStep> planSteps(RouteMode mode, boolean fallback) {
        if (mode == null || mode == RouteMode.AUTO) return DEFAULT_ORDER;
        RouteStep primary = RouteStep.valueOf(mode.name());
        if (!fallback) return Collections.singletonList(primary);

        List<RouteStep> steps = new ArrayList<>(DEFAULT_ORDER);
        steps.remove(primary);
        steps.add(0, primary);
        return steps;
    }

    public interface ProgressListener {
        void onStepStarted(RouteStep step, RouteStep failedPrevious, int stepIndex, int totalSteps);
    }

    public static final class CancelHandle {
        private final AtomicBoolean cancelled = new AtomicBoolean();
        private final Set<Runnable> hooks = new LinkedHashSet<>();
        private volatile Thread workerThread;

        public boolean isCancelled() {
            return cancelled.get();
        }

        boolean isCancelledOrInterrupted() {
            return isCancelled() || Thread.currentThread().isInterrupted();
        }

        public void attachThread(Thread thread) {
            workerThread = thread;
            if (isCancelled()) thread.interrupt();
        }

        public Runnable registerHook(Runnable onCancel) {
            Runnable hook = onCancel::run;
            synchronized (hooks) {
                if (!isCancelled()) {
                    hooks.add(hook);
                    return () -> {
                        synchronized (hooks) {
                            hooks.remove(hook);
                        }
                    };
                }
            }
            runHook(hook);
            return () -> {};
        }

        public void cancel() {
            List<Runnable> snapshot;
            synchronized (hooks) {
                if (!cancelled.compareAndSet(false, true)) return;
                snapshot = new ArrayList<>(hooks);
                hooks.clear();
            }
            for (int index = snapshot.size() - 1; index >= 0; index--) {
                runHook(snapshot.get(index));
            }
            Thread thread = workerThread;
            if (thread != null) thread.interrupt();
        }

        private static void runHook(Runnable hook) {
            try {
                hook.run();
            } catch (Throwable error) {
                LimeLog.warning("Apollo route cancellation cleanup failed: " + error.getClass().getSimpleName());
            }
        }
    }

    public static final class Selection {
        public final ComputerDetails.AddressTuple address;
        public final int httpsPort;
        public final RouteStep step;
        public final String description;
        public final ApolloIceRoute bridge;

        Selection(ComputerDetails.AddressTuple address, RouteStep step, ApolloIceRoute bridge) {
            this.address = address;
            this.httpsPort = HTTPS_PORT;
            this.step = step;
            this.description = step.defaultDescription;
            this.bridge = bridge;
        }
    }

    private ApolloRouteSelector() {}

    public static ComputerDetails.AddressTuple relayAddress(boolean ipv6) {
        String address = ipv6 ? RELAY_IPV6 : RELAY_IPV4;
        return address.isEmpty() ? null : new ComputerDetails.AddressTuple(address, HTTP_PORT);
    }

    private static boolean hasLegacyBuildConfig() {
        return !BuildConfig.APOLLO_ROUTE_DISCOVERY_URL.isEmpty() &&
                !BuildConfig.APOLLO_ROUTE_HOST_CERT_SHA256.isEmpty();
    }

    public static boolean isConfigured() {
        return ApolloRouteStore.hasAnyProfile() || hasLegacyBuildConfig();
    }

    public static boolean appliesTo(X509Certificate serverCertificate) {
        if (serverCertificate == null) return false;
        if (ApolloRouteStore.findByCert(serverCertificate) != null) return true;
        if (!hasLegacyBuildConfig()) return false;
        try {
            return certificateFingerprint(serverCertificate).equalsIgnoreCase(
                    BuildConfig.APOLLO_ROUTE_HOST_CERT_SHA256.replace(":", ""));
        } catch (Exception ignored) {
            return false;
        }
    }

    /** Discovers a live LAN IPv4 address for an AuDesk v2 host profile (used for polling & direct connect). */
    public static ComputerDetails.AddressTuple discoverVerifiedLanAddressV2(
            ApolloRouteStore.Profile profile, LimelightCryptoProvider identity, CancelHandle cancelHandle) {
        if (profile == null) return null;
        try {
            JSONObject lan = queryLanV2(profile, identity, cancelHandle);
            if (!lan.optBoolean("available", false)) return null;
            String ipv4 = lan.optString("ipv4", "");
            int udpPort = lan.optInt("udp_port", HEALTH_PORT);
            String probeKey = lan.optString("probe_key", "");
            if (!isPrivateIpv4(ipv4) || udpPort < 1024 || udpPort > 65535 || probeKey.isEmpty()) {
                return null;
            }
            byte[] keyBytes = decodeCanonicalBase64(probeKey, 32);
            verifyUdp(ipv4, udpPort, keyBytes, cancelHandle);
            return new ComputerDetails.AddressTuple(ipv4, HTTP_PORT);
        } catch (Exception ignored) {
            return null;
        }
    }

    public static Selection select(LimelightCryptoProvider identity, X509Certificate serverCertificate,
                                   String clientId, String hostUuid) {
        return select(identity, serverCertificate, clientId, hostUuid, RouteMode.AUTO, true, null, null);
    }

    public static Selection select(LimelightCryptoProvider identity, X509Certificate serverCertificate,
                                   String clientId, String hostUuid, RouteMode mode, boolean fallback,
                                   ProgressListener progressListener, CancelHandle cancelHandle) {
        if (isCancelledOrInterrupted(cancelHandle) || !appliesTo(serverCertificate) ||
                hostUuid == null || hostUuid.isEmpty()) return null;

        ApolloRouteStore.Profile profile = ApolloRouteStore.findByCert(serverCertificate);
        if (profile != null) {
            return selectV2(profile, identity, serverCertificate, clientId, hostUuid,
                    mode, fallback, progressListener, cancelHandle);
        }

        // Legacy v1 BuildConfig path
        List<RouteStep> steps = configuredSteps(mode, fallback, !RELAY_IPV6.isEmpty(), !RELAY_IPV4.isEmpty());
        return selectWithExecutor(steps, step -> {
            try {
                switch (step) {
                    case P2P:
                        return verifyIceLegacy(identity, serverCertificate, clientId, hostUuid, cancelHandle);
                    case DIRECT:
                        return verifyDirectLegacy(identity, serverCertificate, clientId, hostUuid, cancelHandle);
                    case RELAY_IPV6:
                    case RELAY_IPV4:
                        String address = step == RouteStep.RELAY_IPV6 ? RELAY_IPV6 : RELAY_IPV4;
                        return address.isEmpty() ? null : verifyHost(address, step,
                                identity, serverCertificate, clientId, hostUuid, cancelHandle);
                    default:
                        throw new AssertionError(step);
                }
            } catch (Exception error) {
                if (!isCancelledOrInterrupted(cancelHandle)) {
                    LimeLog.info("Apollo " + step + " route unavailable: " + error.getClass().getSimpleName());
                }
                return null;
            }
        }, progressListener, cancelHandle);
    }

    private static Selection selectV2(ApolloRouteStore.Profile profile, LimelightCryptoProvider identity,
                                      X509Certificate serverCertificate, String clientId, String hostUuid,
                                      RouteMode mode, boolean fallback, ProgressListener progressListener,
                                      CancelHandle cancelHandle) {
        List<RouteStep> steps = configuredSteps(profile, mode, fallback);
        return selectWithExecutor(steps, step -> {
            AuDeskBridgeManager.Slot streamSlot = null;
            Selection result = null;
            try {
                switch (step) {
                    case P2P:
                        streamSlot = AuDeskBridgeManager.acquireStreamSlot(profile.apolloCertSha256, cancelHandle);
                        if (streamSlot == null) return null;
                        result = verifyBridgedRoute(
                                ApolloIceRoute.connectIceV2(profile, identity, streamSlot.cancelHandle()),
                                RouteStep.P2P, identity, serverCertificate, clientId, hostUuid, streamSlot.cancelHandle());
                        if (result != null && result.bridge != null) {
                            if (!AuDeskBridgeManager.attachBridge(streamSlot, result.bridge)) {
                                result.bridge.close();
                                return null;
                            }
                            streamSlot = null; // Owned by result.bridge until Game closes it (#14).
                        }
                        return result;
                    case DIRECT:
                        return verifyDirectV2(profile, identity, serverCertificate, clientId, hostUuid, cancelHandle);
                    case RELAY_IPV6:
                        streamSlot = AuDeskBridgeManager.acquireStreamSlot(profile.apolloCertSha256, cancelHandle);
                        if (streamSlot == null) return null;
                        result = verifyBridgedRoute(
                                AuDeskBridgeManager.connectRelayIpv6(profile, identity, streamSlot.cancelHandle()),
                                RouteStep.RELAY_IPV6, identity, serverCertificate, clientId, hostUuid, streamSlot.cancelHandle());
                        if (result != null && result.bridge != null) {
                            if (!AuDeskBridgeManager.attachBridge(streamSlot, result.bridge)) {
                                result.bridge.close();
                                return null;
                            }
                            streamSlot = null;
                        }
                        return result;
                    case RELAY_IPV4:
                        streamSlot = AuDeskBridgeManager.acquireStreamSlot(profile.apolloCertSha256, cancelHandle);
                        if (streamSlot == null) return null;
                        result = verifyBridgedRoute(
                                ApolloIceRoute.connectRelayV2(profile, false, identity, streamSlot.cancelHandle()),
                                RouteStep.RELAY_IPV4, identity, serverCertificate, clientId, hostUuid, streamSlot.cancelHandle());
                        if (result != null && result.bridge != null) {
                            if (!AuDeskBridgeManager.attachBridge(streamSlot, result.bridge)) {
                                result.bridge.close();
                                return null;
                            }
                            streamSlot = null;
                        }
                        return result;
                    default:
                        throw new AssertionError(step);
                }
            } catch (Exception error) {
                if (!isCancelledOrInterrupted(cancelHandle)) {
                    LimeLog.info("AuDesk " + step + " route unavailable: " + error.getClass().getSimpleName());
                }
                return null;
            } finally {
                if (streamSlot != null) {
                    AuDeskBridgeManager.releaseSlot(streamSlot);
                }
            }
        }, progressListener, cancelHandle);
    }

    static List<RouteStep> configuredSteps(ApolloRouteStore.Profile profile, RouteMode mode, boolean fallback) {
        return configuredSteps(mode, fallback, AuDeskBridgeManager.shouldTryRelayIpv6(profile), profile.hasRelay(false));
    }

    static List<RouteStep> configuredSteps(RouteMode mode, boolean fallback, boolean ipv6, boolean ipv4) {
        List<RouteStep> steps = new ArrayList<>(planSteps(mode, fallback));
        if (!ipv6 && mode != RouteMode.RELAY_IPV6) steps.remove(RouteStep.RELAY_IPV6);
        if (!ipv4 && mode != RouteMode.RELAY_IPV4) steps.remove(RouteStep.RELAY_IPV4);
        return steps;
    }

    interface StepExecutor {
        Selection execute(RouteStep step);
    }

    static Selection selectWithExecutor(List<RouteStep> steps, StepExecutor executor,
                                        ProgressListener listener, CancelHandle cancelHandle) {
        RouteStep failedPrevious = null;
        for (int index = 0; index < steps.size(); index++) {
            if (isCancelledOrInterrupted(cancelHandle)) return null;
            RouteStep step = steps.get(index);
            if (listener != null) listener.onStepStarted(step, failedPrevious, index + 1, steps.size());
            if (isCancelledOrInterrupted(cancelHandle)) return null;

            Selection selection = executor.execute(step);
            if (isCancelledOrInterrupted(cancelHandle)) {
                if (selection != null && selection.bridge != null) selection.bridge.close();
                return null;
            }
            if (selection != null) return selection;
            failedPrevious = step;
        }
        return null;
    }

    static boolean isCancelledOrInterrupted(CancelHandle cancelHandle) {
        return cancelHandle == null ? Thread.currentThread().isInterrupted() : cancelHandle.isCancelledOrInterrupted();
    }

    static void checkCancelled(CancelHandle cancelHandle) throws InterruptedIOException {
        if (isCancelledOrInterrupted(cancelHandle)) throw new InterruptedIOException("Apollo route cancelled");
    }

    private static Selection verifyBridgedRoute(ApolloIceRoute bridge, RouteStep step,
                                                LimelightCryptoProvider identity, X509Certificate serverCertificate,
                                                String clientId, String hostUuid, CancelHandle cancelHandle)
            throws Exception {
        if (bridge == null) return null;

        Runnable unregister = cancelHandle == null ? () -> {} : cancelHandle.registerHook(bridge::close);
        Selection selection = null;
        try {
            Selection route = verifyHost("127.0.0.1", step, identity,
                    serverCertificate, clientId, hostUuid, cancelHandle);
            selection = new Selection(route.address, route.step, bridge);
        } finally {
            unregister.run();
            if (selection == null || isCancelledOrInterrupted(cancelHandle)) {
                bridge.close();
                selection = null;
            }
        }
        return selection;
    }

    private static Selection verifyDirectV2(ApolloRouteStore.Profile profile, LimelightCryptoProvider identity,
                                            X509Certificate serverCertificate, String clientId, String hostUuid,
                                            CancelHandle cancelHandle) throws Exception {
        JSONObject lan = queryLanV2(profile, identity, cancelHandle);
        if (!lan.optBoolean("available", false)) {
            throw new IOException("主机当前未上报局域网直连地址");
        }
        String address = lan.getString("ipv4");
        int udpPort = lan.optInt("udp_port", HEALTH_PORT);
        int expiresIn = lan.optInt("expires_in", 0);
        if (!isPrivateIpv4(address) || udpPort < 1024 || udpPort > 65535 || expiresIn <= 0 || expiresIn > 120) {
            throw new IOException("直连候选已失效或地址无效");
        }
        byte[] udpKey = decodeCanonicalBase64(lan.getString("probe_key"), 32);
        verifyUdp(address, udpPort, udpKey, cancelHandle);
        return verifyHost(address, RouteStep.DIRECT, identity,
                serverCertificate, clientId, hostUuid, cancelHandle);
    }

    private static JSONObject queryLanV2(ApolloRouteStore.Profile profile, LimelightCryptoProvider identity,
                                         CancelHandle cancelHandle) throws Exception {
        checkCancelled(cancelHandle);
        HttpUrl endpoint = HttpUrl.parse(profile.serverUrl + "/api/v2/hosts/" + profile.hostId + "/lan");
        if (endpoint == null || !endpoint.isHttps()) {
            throw new IOException("无效的 AuDesk 发现地址");
        }
        Request request = ApolloRouteStore.buildSignedRequest(endpoint, "GET", new byte[0], identity, true);
        Call call = httpClient().build().newCall(request);
        Runnable unregister = cancelHandle == null ? () -> {} : cancelHandle.registerHook(call::cancel);
        try (Response response = call.execute()) {
            JSONObject obj = new JSONObject(readResponse(response));
            ApolloRouteStore.updateHostName(profile, obj);
            // Keep cached relay/STUN endpoints fresh whenever VPS responds.
            ApolloRouteStore.updateRelayEndpoints(
                    profile.apolloCertSha256,
                    obj.optInt("stun_port", 0),
                    obj.optInt("relay_port", 0),
                    obj.optString("relay_ipv4", ""),
                    obj.optString("relay_ipv6", "")
            );
            return obj;
        } finally {
            unregister.run();
        }
    }

    private static Selection verifyIceLegacy(LimelightCryptoProvider identity, X509Certificate serverCertificate,
                                             String clientId, String hostUuid, CancelHandle cancelHandle)
            throws Exception {
        // Coordinate legacy ICE stream bridge through AuDeskBridgeManager too (#14).
        AuDeskBridgeManager.Slot streamSlot = AuDeskBridgeManager.acquireStreamSlot("legacy-ice", cancelHandle);
        if (streamSlot == null) return null;
        try {
            Selection result = verifyBridgedRoute(ApolloIceRoute.connect(identity, streamSlot.cancelHandle()),
                    RouteStep.P2P, identity, serverCertificate, clientId, hostUuid, streamSlot.cancelHandle());
            if (result != null && result.bridge != null) {
                if (!AuDeskBridgeManager.attachBridge(streamSlot, result.bridge)) {
                    result.bridge.close();
                    return null;
                }
                streamSlot = null;
            }
            return result;
        } finally {
            if (streamSlot != null) {
                AuDeskBridgeManager.releaseSlot(streamSlot);
            }
        }
    }

    private static Selection verifyDirectLegacy(LimelightCryptoProvider identity, X509Certificate serverCertificate,
                                                String clientId, String hostUuid, CancelHandle cancelHandle)
            throws Exception {
        JSONObject route = discoverLegacy(identity, cancelHandle);
        String address = route.getString("address");
        long expiresAt = route.getLong("expiresAt");
        long now = System.currentTimeMillis() / 1000;
        if (!isPrivateIpv4(address) || route.getInt("udpPort") != HEALTH_PORT ||
                expiresAt <= now || expiresAt > now + 90) {
            throw new IOException("直连候选已失效或地址无效");
        }
        byte[] udpKey = decodeCanonicalBase64(route.getString("udpKey"), 32);
        verifyUdp(address, HEALTH_PORT, udpKey, cancelHandle);
        return verifyHost(address, RouteStep.DIRECT, identity,
                serverCertificate, clientId, hostUuid, cancelHandle);
    }

    private static JSONObject discoverLegacy(LimelightCryptoProvider identity, CancelHandle cancelHandle) throws Exception {
        checkCancelled(cancelHandle);
        HttpUrl endpoint = HttpUrl.parse(BuildConfig.APOLLO_ROUTE_DISCOVERY_URL);
        if (endpoint == null || !endpoint.isHttps() || endpoint.query() != null || endpoint.fragment() != null) {
            throw new IOException("发现地址必须为无查询参数的 HTTPS URL");
        }
        String timestamp = Long.toString(System.currentTimeMillis() / 1000);
        byte[] nonce = new byte[16];
        new SecureRandom().nextBytes(nonce);
        String nonceText = Base64.encodeToString(nonce, BASE64_FLAGS);
        Signature signer = Signature.getInstance("SHA256withRSA");
        signer.initSign(identity.getClientPrivateKey());
        signer.update(signatureMessage(timestamp, nonceText));
        String signature = Base64.encodeToString(signer.sign(), BASE64_FLAGS);
        Request request = new Request.Builder().url(endpoint)
                .header("X-Apollo-Route-Time", timestamp)
                .header("X-Apollo-Route-Nonce", nonceText)
                .header("X-Apollo-Route-Signature", signature)
                .get().build();
        Call call = httpClient().build().newCall(request);
        Runnable unregister = cancelHandle == null ? () -> {} : cancelHandle.registerHook(call::cancel);
        try (Response response = call.execute()) {
            return new JSONObject(readResponse(response));
        } finally {
            unregister.run();
        }
    }

    static byte[] signatureMessage(String timestamp, String nonce) {
        return ("apollo-route-v1\n" + timestamp + "\n" + nonce).getBytes(StandardCharsets.UTF_8);
    }

    static boolean isPrivateIpv4(String value) {
        if (value == null) return false;
        String[] parts = value.split("\\.", -1);
        if (parts.length != 4) return false;
        int[] octets = new int[4];
        for (int index = 0; index < 4; index++) {
            if (!parts[index].matches("0|[1-9][0-9]{0,2}")) return false;
            octets[index] = Integer.parseInt(parts[index]);
            if (octets[index] > 255) return false;
        }
        return octets[0] == 10 || (octets[0] == 172 && octets[1] >= 16 && octets[1] <= 31) ||
                (octets[0] == 192 && octets[1] == 168);
    }

    static byte[] decodeCanonicalBase64(String encoded, int expectedBytes) throws IOException {
        if (!encoded.matches("[A-Za-z0-9_-]+")) throw new IOException("无效的健康检查密钥");
        try {
            byte[] decoded = Base64.decode(encoded, BASE64_FLAGS);
            if (decoded.length != expectedBytes || !Base64.encodeToString(decoded, BASE64_FLAGS).equals(encoded)) {
                throw new IOException("健康检查密钥长度或编码无效");
            }
            return decoded;
        } catch (IllegalArgumentException error) {
            throw new IOException("健康检查密钥编码无效", error);
        }
    }

    static byte[] healthPacket(String magic, byte[] nonce, byte[] key) throws Exception {
        if (magic.length() != 4 || nonce.length != 16 || key.length != 32) {
            throw new IllegalArgumentException("Invalid health packet parameters");
        }
        byte[] packet = new byte[52];
        System.arraycopy(magic.getBytes(StandardCharsets.US_ASCII), 0, packet, 0, 4);
        System.arraycopy(nonce, 0, packet, 4, 16);
        Mac hmac = Mac.getInstance("HmacSHA256");
        hmac.init(new SecretKeySpec(key, "HmacSHA256"));
        System.arraycopy(hmac.doFinal(Arrays.copyOf(packet, 20)), 0, packet, 20, 32);
        return packet;
    }

    static void verifyUdp(String address, int udpPort, byte[] key, CancelHandle cancelHandle) throws Exception {
        checkCancelled(cancelHandle);
        byte[] nonce = new byte[16];
        new SecureRandom().nextBytes(nonce);
        byte[] request = healthPacket("APQ1", nonce, key);
        byte[] expected = healthPacket("APR1", nonce, key);
        try (DatagramSocket socket = new DatagramSocket()) {
            Runnable unregister = cancelHandle == null ? () -> {} : cancelHandle.registerHook(socket::close);
            try {
                socket.connect(InetAddress.getByName(address), udpPort);
                socket.setSoTimeout(300);
                for (int attempt = 0; attempt < 2; attempt++) {
                    checkCancelled(cancelHandle);
                    socket.send(new DatagramPacket(request, request.length));
                    byte[] buffer = new byte[53];
                    DatagramPacket reply = new DatagramPacket(buffer, buffer.length);
                    try {
                        socket.receive(reply);
                        if (reply.getLength() == expected.length &&
                                MessageDigest.isEqual(expected, Arrays.copyOf(buffer, reply.getLength()))) return;
                    } catch (java.net.SocketTimeoutException ignored) {
                    }
                }
            } finally {
                unregister.run();
            }
        }
        throw new IOException("直连 UDP 健康检查失败");
    }

    private static Selection verifyHost(String address, RouteStep step, LimelightCryptoProvider identity,
                                        X509Certificate serverCertificate, String clientId, String hostUuid,
                                        CancelHandle cancelHandle)
            throws Exception {
        checkCancelled(cancelHandle);
        ComputerDetails.AddressTuple candidate = new ComputerDetails.AddressTuple(address, HTTP_PORT);
        NvHTTP appHttp = new NvHTTP(candidate, HTTPS_PORT, clientId, serverCertificate, identity);
        ComputerDetails details = appHttp.getPairedRouteDetails(
                cancelHandle == null ? null : call -> cancelHandle.registerHook(call::cancel));
        if (details.pairState != PairingManager.PairState.PAIRED || !hostUuid.equalsIgnoreCase(details.uuid)) {
            throw new IOException("此线路未通过已配对主机验证");
        }
        return new Selection(candidate, step, null);
    }

    private static String readResponse(Response response) throws IOException {
        ResponseBody body = response.body();
        if (!response.isSuccessful() || body == null) throw new IOException("线路探测请求失败");
        if (body.contentLength() > MAX_RESPONSE_BYTES) throw new IOException("线路探测响应过大");
        ByteArrayOutputStream data = new ByteArrayOutputStream();
        try (InputStream input = body.byteStream()) {
            byte[] buffer = new byte[2048];
            int count;
            while ((count = input.read(buffer)) != -1) {
                if (data.size() + count > MAX_RESPONSE_BYTES) throw new IOException("线路探测响应过大");
                data.write(buffer, 0, count);
            }
        }
        return new String(data.toByteArray(), StandardCharsets.UTF_8);
    }

    private static OkHttpClient.Builder httpClient() {
        return new OkHttpClient.Builder().proxy(Proxy.NO_PROXY).followRedirects(false).followSslRedirects(false)
                .connectionPool(new ConnectionPool(0, 1, TimeUnit.MILLISECONDS))
                .connectTimeout(1500, TimeUnit.MILLISECONDS).readTimeout(2000, TimeUnit.MILLISECONDS)
                .callTimeout(3500, TimeUnit.MILLISECONDS);
    }

    private static String certificateFingerprint(X509Certificate certificate) throws Exception {
        byte[] digest = MessageDigest.getInstance("SHA-256").digest(certificate.getEncoded());
        StringBuilder result = new StringBuilder();
        for (byte value : digest) result.append(String.format(Locale.ROOT, "%02x", value & 0xff));
        return result.toString();
    }
}
