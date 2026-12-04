package com.limelight.nvstream;

import android.content.Context;
import android.content.SharedPreferences;
import android.net.Uri;
import android.util.Base64;

import com.limelight.LimeLog;
import com.limelight.nvstream.http.ComputerDetails;
import com.limelight.nvstream.http.NvHTTP;
import com.limelight.nvstream.http.LimelightCryptoProvider;

import org.json.JSONArray;
import org.json.JSONObject;

import java.io.IOException;
import java.net.Proxy;
import java.net.URI;
import java.net.URISyntaxException;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.SecureRandom;
import java.security.Signature;
import java.security.cert.X509Certificate;
import java.util.ArrayList;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.concurrent.TimeUnit;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

import okhttp3.ConnectionPool;
import okhttp3.HttpUrl;
import okhttp3.MediaType;
import okhttp3.OkHttpClient;
import okhttp3.Request;
import okhttp3.RequestBody;
import okhttp3.Response;
import okhttp3.ResponseBody;

/**
 * Runtime multi-host AuDesk v2 route store, QR pair URI parser, and audesk-v2
 * request signer. Replaces compile-time BuildConfig secrets so a single generic
 * APK works across arbitrary VPS deployments and multiple Windows hosts.
 */
public final class ApolloRouteStore {
    private static final String PREFS_NAME = "audesk_route_profiles_v2";
    private static final String KEY_PROFILES = "profiles_json";
    private static final String SIGNATURE_DOMAIN = "audesk-v2";
    private static final Pattern ORIGIN_AUTHORITY = Pattern.compile("(\\[[0-9a-fA-F:.]+\\]|[a-zA-Z0-9.-]+)(?::[0-9]+)?");
    private static final Pattern DNS_LABEL = Pattern.compile("[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?");
    public static final String HEADER_CLIENT = "X-Audesk-Client";
    public static final String HEADER_TIME = "X-Audesk-Time";
    public static final String HEADER_NONCE = "X-Audesk-Nonce";
    public static final String HEADER_SIGNATURE = "X-Audesk-Signature";
    private static final int BASE64_URL_FLAGS = Base64.URL_SAFE | Base64.NO_WRAP | Base64.NO_PADDING;
    private static final SecureRandom RANDOM = new SecureRandom();
    private static final MediaType JSON_MEDIA = MediaType.parse("application/json; charset=utf-8");
    private static volatile Context appContext;
    private static final Object LOCK = new Object();
    private static Map<String, Profile> cache;

    private ApolloRouteStore() {}

    private static final class DeleteClient {
        private static final OkHttpClient INSTANCE = new OkHttpClient.Builder()
                .proxy(Proxy.NO_PROXY)
                .followRedirects(false)
                .followSslRedirects(false)
                .retryOnConnectionFailure(false)
                .callTimeout(3, TimeUnit.SECONDS)
                .build();
    }

    public static void revokeSelfAsync(Profile profile, LimelightCryptoProvider crypto) {
        if (profile == null) return;
        deleteAsync(HttpUrl.parse(profile.serverUrl + "/api/v2/hosts/" + profile.hostId + "/clients/self"), crypto);
    }

    static void deleteAsync(HttpUrl endpoint, LimelightCryptoProvider crypto) {
        if (endpoint == null || !endpoint.isHttps() || crypto == null) return;
        new Thread(() -> {
            try (Response ignored = DeleteClient.INSTANCE.newCall(
                    buildSignedRequest(endpoint, "DELETE", null, crypto, true)).execute()) {
                // Older servers and already-removed authorizations are safe to ignore.
            } catch (Exception ignored) {
                // Local cleanup is independent of signaling.
            }
        }, "AuDeskSignalingDelete").start();
    }

    public static final class Profile {
        public final String serverUrl;
        public final String hostId;
        public final String hostName;
        public final String apolloCertSha256;
        public final int apolloHttpPort;
        public final int relayPortOffset;
        public final String relayIpv4;
        public final String relayIpv6;
        public final long pairedAt;
        public final String apolloUuid;
        public final boolean pendingPcAdd;
        public final boolean apolloPaired;

        public Profile(String serverUrl, String hostId, String hostName, String apolloCertSha256,
                       int apolloHttpPort, int relayPortOffset, String relayIpv4, String relayIpv6, long pairedAt) {
            this(serverUrl, hostId, hostName, apolloCertSha256, apolloHttpPort, relayPortOffset,
                    relayIpv4, relayIpv6, pairedAt, "", false, false);
        }

        public Profile(String serverUrl, String hostId, String hostName, String apolloCertSha256,
                       int apolloHttpPort, int relayPortOffset, String relayIpv4, String relayIpv6, long pairedAt,
                       String apolloUuid, boolean pendingPcAdd, boolean apolloPaired) {
            this.serverUrl = trimTrailingSlash(serverUrl);
            this.hostId = hostId == null ? "" : hostId.toLowerCase(Locale.ROOT);
            this.hostName = hostName == null ? "" : hostName.trim();
            this.apolloCertSha256 = normalizeFingerprint(apolloCertSha256);
            this.apolloHttpPort = apolloHttpPort;
            this.relayPortOffset = relayPortOffset;
            if (!validApolloPorts(apolloHttpPort, relayPortOffset)) {
                throw new IllegalArgumentException("Invalid Apollo relay port assignment");
            }
            this.relayIpv4 = relayIpv4 == null ? "" : relayIpv4.trim();
            this.relayIpv6 = relayIpv6 == null ? "" : relayIpv6.trim();
            this.pairedAt = pairedAt;
            this.apolloUuid = apolloUuid == null ? "" : apolloUuid.trim();
            this.pendingPcAdd = pendingPcAdd;
            this.apolloPaired = apolloPaired;
        }

        public Profile withHostName(String name) {
            String next = name == null ? "" : name.trim();
            if (next.isEmpty() || next.equals(hostName)) return this;
            return new Profile(serverUrl, hostId, next, apolloCertSha256, apolloHttpPort, relayPortOffset,
                    relayIpv4, relayIpv6, pairedAt, apolloUuid, pendingPcAdd, apolloPaired);
        }

        public Profile withEndpoints(int nextHttp, int nextOffset, String nextV4, String nextV6) {
            return new Profile(serverUrl, hostId, hostName, apolloCertSha256,
                    nextHttp, nextOffset, nextV4, nextV6, pairedAt, apolloUuid, pendingPcAdd, apolloPaired);
        }

        public Profile withLifecycle(String nextUuid, boolean nextPendingAdd, boolean nextApolloPaired) {
            String uuidVal = (nextUuid != null && !nextUuid.trim().isEmpty()) ? nextUuid.trim() : this.apolloUuid;
            return new Profile(serverUrl, hostId, hostName, apolloCertSha256,
                    apolloHttpPort, relayPortOffset, relayIpv4, relayIpv6, pairedAt, uuidVal, nextPendingAdd, nextApolloPaired);
        }

        public ComputerDetails.AddressTuple getRelayAddress(boolean ipv6) {
            String address = ipv6 ? relayIpv6 : relayIpv4;
            return address.isEmpty() ? null :
                    new ComputerDetails.AddressTuple(address, apolloHttpPort + relayPortOffset);
        }

        public int getRelayPortOffset() {
            return relayPortOffset;
        }

        public JSONObject toJson() throws Exception {
            JSONObject o = new JSONObject();
            o.put("server_url", serverUrl);
            o.put("host_id", hostId);
            o.put("host_name", hostName);
            o.put("apollo_cert_sha256", apolloCertSha256);
            o.put("apollo_http_port", apolloHttpPort);
            o.put("relay_port_offset", relayPortOffset);
            o.put("relay_ipv4", relayIpv4);
            o.put("relay_ipv6", relayIpv6);
            o.put("paired_at", pairedAt);
            o.put("apollo_uuid", apolloUuid);
            o.put("pending_pc_add", pendingPcAdd);
            o.put("apollo_paired", apolloPaired);
            return o;
        }

        public static Profile fromJson(JSONObject o) {
            if (o == null) return null;
            String serverUrl = o.optString("server_url", "");
            String hostId = o.optString("host_id", "");
            String cert = normalizeFingerprint(o.optString("apollo_cert_sha256", ""));
            if (!isValidServerOrigin(serverUrl) || !hostId.matches("[0-9a-f]{16}") || cert == null) {
                return null;
            }
            String uuid = o.optString("apollo_uuid", "");
            boolean paired = o.optBoolean("apollo_paired", false);
            // Upgraded legacy profiles without apollo_uuid and not yet paired default to pendingPcAdd=true (#13).
            boolean defaultPending = uuid.trim().isEmpty() && !paired;
            boolean pendingAdd = o.has("pending_pc_add")
                    ? o.optBoolean("pending_pc_add", defaultPending)
                    : defaultPending;
            boolean nativeRelay = o.has("relay_port_offset");
            int httpPort = o.optInt("apollo_http_port", NvHTTP.DEFAULT_HTTP_PORT);
            int offset = o.optInt("relay_port_offset", 0);
            if (!validApolloPorts(httpPort, offset)) return null;
            return new Profile(
                    serverUrl,
                    hostId,
                    o.optString("host_name", ""),
                    cert,
                    httpPort,
                    offset,
                    nativeRelay ? o.optString("relay_ipv4", "") : "",
                    nativeRelay ? o.optString("relay_ipv6", "") : "",
                    o.optLong("paired_at", 0L),
                    uuid,
                    pendingAdd,
                    paired
            );
        }
    }

    public static final class PairInvite {
        public final String serverUrl;
        public final String hostId;
        public final String hostName;
        public final String apolloCertSha256;
        public final String pairCode;

        public PairInvite(String serverUrl, String hostId, String hostName,
                          String apolloCertSha256, String pairCode) {
            this.serverUrl = serverUrl;
            this.hostId = hostId;
            this.hostName = hostName;
            this.apolloCertSha256 = apolloCertSha256;
            this.pairCode = pairCode;
        }
    }

    public static void init(Context context) {
        if (context == null) return;
        appContext = context.getApplicationContext();
    }

    public static void clearCacheForTest() {
        synchronized (LOCK) {
            cache = null;
        }
    }

    public static boolean hasAnyProfile() {
        return !listProfiles().isEmpty();
    }

    public static boolean hasAnyProfile(Context context) {
        init(context);
        return hasAnyProfile();
    }

    public static List<Profile> listProfiles() {
        synchronized (LOCK) {
            Map<String, Profile> map = loadLocked();
            return new ArrayList<>(map.values());
        }
    }

    public static List<Profile> listProfiles(Context context) {
        init(context);
        return listProfiles();
    }

    public static Profile findByCertSha256(String certSha256) {
        String clean = normalizeFingerprint(certSha256);
        if (clean == null) return null;
        synchronized (LOCK) {
            return loadLocked().get(clean);
        }
    }

    public static Profile findByCert(X509Certificate cert) {
        if (cert == null) return null;
        try {
            return findByCertSha256(certificateSha256(cert));
        } catch (Exception ignored) {
            return null;
        }
    }

    /**
     * Resolves an AuDesk profile for a ComputerDetails object, including newly added
     * unpaired hosts whose serverCert has not yet been pinned via Apollo PIN pairing (#01).
     */
    public static Profile findForComputer(ComputerDetails details) {
        return findForComputer(details, true);
    }

    public static Profile findForComputer(ComputerDetails details, boolean allowNameMatch) {
        if (details == null) return null;
        if (details.serverCert != null) {
            Profile byCert = findByCert(details.serverCert);
            if (byCert != null) return byCert;
        }
        synchronized (LOCK) {
            Map<String, Profile> map = loadLocked();
            if (details.uuid != null && !details.uuid.trim().isEmpty()) {
                for (Profile p : map.values()) {
                    if (!p.apolloUuid.isEmpty() && p.apolloUuid.equalsIgnoreCase(details.uuid.trim())) {
                        return p;
                    }
                }
            }
            if (allowNameMatch && details.serverCert == null && details.name != null && !details.name.trim().isEmpty()) {
                Profile uniqueMatch = null;
                int count = 0;
                for (Profile p : map.values()) {
                    if (!p.apolloPaired && p.hostName.equalsIgnoreCase(details.name.trim())) {
                        uniqueMatch = p;
                        count++;
                    }
                }
                if (count == 1) {
                    return uniqueMatch;
                }
            }
        }
        return null;
    }

    public static List<Profile> listPendingPcAdds() {
        List<Profile> pending = new ArrayList<>();
        synchronized (LOCK) {
            for (Profile p : loadLocked().values()) {
                if (p.pendingPcAdd) {
                    pending.add(p);
                }
            }
        }
        return pending;
    }

    public static void markPcAdded(Context context, String certSha256, String apolloUuid) {
        init(context);
        String clean = normalizeFingerprint(certSha256);
        if (clean == null) return;
        synchronized (LOCK) {
            Map<String, Profile> map = loadLocked();
            Profile cur = map.get(clean);
            if (cur == null) return;
            map.put(clean, cur.withLifecycle(apolloUuid, false, cur.apolloPaired));
            persistLocked(map);
        }
    }

    public static void markApolloPaired(Context context, String certSha256, String apolloUuid) {
        init(context);
        String clean = normalizeFingerprint(certSha256);
        if (clean == null) return;
        synchronized (LOCK) {
            Map<String, Profile> map = loadLocked();
            Profile cur = map.get(clean);
            if (cur == null) return;
            map.put(clean, cur.withLifecycle(apolloUuid, false, true));
            persistLocked(map);
        }
    }

    public static void clearApolloPaired(Context context, String certSha256) {
        init(context);
        String clean = normalizeFingerprint(certSha256);
        if (clean == null) return;
        synchronized (LOCK) {
            Map<String, Profile> map = loadLocked();
            Profile cur = map.get(clean);
            if (cur == null) return;
            map.put(clean, cur.withLifecycle(cur.apolloUuid, cur.pendingPcAdd, false));
            persistLocked(map);
        }
    }

    public static void saveProfile(Context context, Profile profile) {
        init(context);
        if (profile == null || profile.apolloCertSha256 == null) return;
        synchronized (LOCK) {
            Map<String, Profile> map = loadLocked();
            map.put(profile.apolloCertSha256, profile);
            persistLocked(map);
        }
    }

    public static boolean removeProfile(Context context, String certSha256) {
        init(context);
        String clean = normalizeFingerprint(certSha256);
        if (clean == null) return false;
        synchronized (LOCK) {
            Map<String, Profile> map = loadLocked();
            Profile removed = map.remove(clean);
            if (removed != null) {
                persistLocked(map);
                return true;
            }
            return false;
        }
    }

    static void updateHostName(Profile profile, JSONObject response) {
        Object name = response.opt("host_name");
        if (name instanceof String) updateHostName(profile, (String) name, false);
    }

    // Older VPS responses omit host_name. A pinned Apollo response can confirm a sandbox migration.
    public static void refreshSandboxHostName(Profile profile, ComputerDetails details) {
        if (profile != null && details.httpsServerInfoSynced && details.name != null &&
                !"UNKNOWN".equals(details.name)) {
            updateHostName(profile, details.name, true);
        }
    }

    private static void updateHostName(Profile profile, String name, boolean sandboxMigration) {
        synchronized (LOCK) {
            Map<String, Profile> map = loadLocked();
            Profile current = map.get(profile.apolloCertSha256);
            if (current == null || !current.hostId.equals(profile.hostId) ||
                    !current.serverUrl.equals(profile.serverUrl)) return;
            if (sandboxMigration && !current.hostName.equalsIgnoreCase(name.trim() + " (Sandbox)")) return;
            Profile updated = current.withHostName(name);
            if (updated == current) return;
            map.put(current.apolloCertSha256, updated);
            persistLocked(map);
        }
    }

    static boolean validApolloPorts(int httpPort, int offset) {
        if (httpPort < 6 || httpPort > 64979 || offset < 0 || offset % 100 != 0 ||
                (long) httpPort + offset + 21 > 65000) return false;
        for (int delta : new int[]{-5, 0, 21, 9, 10, 11}) {
            if (httpPort + delta == 47990 || httpPort + offset + delta == 47990 ||
                    offset + delta == 1) return false;
        }
        return true;
    }

    static Profile updateRelayEndpoints(Profile profile, JSONObject response) {
        synchronized (LOCK) {
            Map<String, Profile> map = loadLocked();
            Profile current = map.get(profile.apolloCertSha256);
            if (current == null || !current.hostId.equals(profile.hostId) ||
                    !current.serverUrl.equals(profile.serverUrl)) return profile;
            int port = response.optInt("apollo_http_port", current.apolloHttpPort);
            int offset = response.optInt("relay_port_offset", current.relayPortOffset);
            if (!validApolloPorts(port, offset)) return current;
            String v4 = response.has("relay_port_offset") ? response.optString("relay_ipv4", "") : current.relayIpv4;
            String v6 = response.has("relay_port_offset") ? response.optString("relay_ipv6", "") : current.relayIpv6;
            if (port == current.apolloHttpPort && offset == current.relayPortOffset &&
                    v4.equals(current.relayIpv4) && v6.equals(current.relayIpv6)) return current;
            Profile updated = current.withEndpoints(port, offset, v4, v6);
            map.put(current.apolloCertSha256, updated);
            persistLocked(map);
            return updated;
        }
    }

    /** Parses and strictly validates an audesk://pair?v=2... QR/clipboard URI. */
    public static PairInvite parsePairUri(String raw) throws IOException {
        if (raw == null || raw.trim().isEmpty()) {
            throw new IOException("绑定链接为空");
        }
        Uri uri = Uri.parse(raw.trim());
        if (!"audesk".equalsIgnoreCase(uri.getScheme()) || !"pair".equalsIgnoreCase(uri.getHost())) {
            throw new IOException("不是有效的 audesk://pair 绑定链接");
        }
        if (!"2".equals(uri.getQueryParameter("v"))) {
            throw new IOException("不支持的 AuDesk 绑定协议版本");
        }
        String server = uri.getQueryParameter("server");
        if (!isValidServerOrigin(server)) {
            throw new IOException("服务器地址必须是合法的 HTTPS URL");
        }
        String hostId = uri.getQueryParameter("host");
        if (hostId == null || !hostId.matches("[0-9a-f]{16}")) {
            throw new IOException("无效的主机 ID");
        }
        String cert = normalizeFingerprint(uri.getQueryParameter("cert"));
        if (cert == null) {
            throw new IOException("无效的主机证书 SHA-256 指纹");
        }
        String code = uri.getQueryParameter("code");
        if (code == null || !code.matches("[A-Za-z0-9_-]{32,64}")) {
            throw new IOException("无效的一次性配对码");
        }
        String name = uri.getQueryParameter("name");
        if (name == null || name.trim().isEmpty()) {
            name = "AuDesk-" + hostId.substring(0, 6);
        } else {
            name = name.trim();
            if (name.length() > 64) name = name.substring(0, 64);
        }
        return new PairInvite(trimTrailingSlash(server), hostId, name, cert, code);
    }

    /**
     * Claims a one-time pair URI with the AuDesk server using RSA Proof-of-Possession
     * and persists the resulting host profile locally.
     */
    public static Profile claimPairUri(Context context, String rawUri, String deviceName,
                                       LimelightCryptoProvider identity) throws Exception {
        return claimPairUri(context, rawUri, deviceName, identity, null);
    }

    static Profile claimPairUri(Context context, String rawUri, String deviceName,
                                LimelightCryptoProvider identity, String overrideBaseUrlForTest) throws Exception {
        init(context);
        PairInvite invite = parsePairUri(rawUri);
        String baseUrl = overrideBaseUrlForTest != null ? trimTrailingSlash(overrideBaseUrlForTest) : invite.serverUrl;
        HttpUrl endpoint = HttpUrl.parse(baseUrl + "/api/v2/pair/claim");
        if (endpoint == null) {
            throw new IOException("无效的服务器配对地址");
        }
        if (overrideBaseUrlForTest == null && !endpoint.isHttps()) {
            throw new IOException("配对接口必须使用 HTTPS");
        }

        X509Certificate clientCert = identity.getClientCertificate();
        if (clientCert == null) {
            throw new IOException("客户端证书尚未就绪");
        }
        String cleanDevice = (deviceName == null || deviceName.trim().isEmpty()) ? "Artemis-Android" : deviceName.trim();
        if (cleanDevice.length() > 64) cleanDevice = cleanDevice.substring(0, 64);

        JSONObject bodyJson = new JSONObject();
        bodyJson.put("pair_code", invite.pairCode);
        bodyJson.put("device_name", cleanDevice);
        bodyJson.put("client_cert_pem", certificateToPem(clientCert));
        byte[] bodyBytes = bodyJson.toString().getBytes(StandardCharsets.UTF_8);

        Request request = buildSignedRequest(endpoint, "POST", bodyBytes, identity, false);
        OkHttpClient client = new OkHttpClient.Builder()
                .proxy(Proxy.NO_PROXY)
                .followRedirects(false)
                .followSslRedirects(false)
                .connectionPool(new ConnectionPool(0, 1, TimeUnit.MILLISECONDS))
                .connectTimeout(6, TimeUnit.SECONDS)
                .readTimeout(8, TimeUnit.SECONDS)
                .callTimeout(12, TimeUnit.SECONDS)
                .build();

        try (Response response = client.newCall(request).execute()) {
            ResponseBody rb = response.body();
            String respText = rb == null ? "" : rb.string();
            if (!response.isSuccessful()) {
                String serverErr = "";
                try {
                    serverErr = new JSONObject(respText).optString("error", "");
                } catch (Exception ignored) {}
                throw new IOException(serverErr.isEmpty()
                        ? ("服务器拒绝配对 (HTTP " + response.code() + ")")
                        : ("配对失败：" + serverErr));
            }
            JSONObject resp = new JSONObject(respText);
            String hostId = resp.getString("host_id");
            Object name = resp.opt("host_name");
            String hostName = name instanceof String ? ((String) name).trim() : "";
            String serverCert = normalizeFingerprint(resp.getString("apollo_cert_sha256"));
            if (!invite.hostId.equals(hostId) || !invite.apolloCertSha256.equals(serverCert)) {
                throw new IOException("服务器返回的主机证书指纹与二维码不匹配");
            }
            Profile existing = findByCertSha256(serverCert);
            if (hostName.isEmpty()) {
                hostName = existing != null && existing.hostId.equals(hostId) && !existing.hostName.isEmpty()
                        ? existing.hostName : invite.hostName;
            }
            String preservedUuid = existing != null ? existing.apolloUuid : "";
            boolean preservedPaired = existing != null && existing.apolloPaired;
            boolean needsPcAdd = preservedUuid.isEmpty();
            Profile profile = new Profile(
                    invite.serverUrl,
                    hostId,
                    hostName,
                    serverCert,
                    resp.optInt("apollo_http_port", NvHTTP.DEFAULT_HTTP_PORT),
                    resp.optInt("relay_port_offset", 0),
                    resp.optString("relay_ipv4", ""),
                    resp.optString("relay_ipv6", ""),
                    System.currentTimeMillis() / 1000L,
                    preservedUuid,
                    needsPcAdd,
                    preservedPaired
            );
            saveProfile(context, profile);
            return profile;
        }
    }

    public static byte[] canonicalV2SigningPayload(String method, String path, String timestamp,
                                                   String nonce, byte[] body) throws Exception {
        byte[] actualBody = body == null ? new byte[0] : body;
        String bodySha = sha256Hex(actualBody);
        String payload = SIGNATURE_DOMAIN + "\n" +
                method + "\n" +
                path + "\n" +
                timestamp + "\n" +
                nonce + "\n" +
                bodySha;
        return payload.getBytes(StandardCharsets.UTF_8);
    }

    public static Request buildSignedRequest(HttpUrl url, String method, byte[] body,
                                             LimelightCryptoProvider identity,
                                             boolean includeClientHeader) throws Exception {
        String now = Long.toString(System.currentTimeMillis() / 1000L);
        byte[] nonceBytes = new byte[16];
        RANDOM.nextBytes(nonceBytes);
        String nonce = Base64.encodeToString(nonceBytes, BASE64_URL_FLAGS);
        byte[] signingPayload = canonicalV2SigningPayload(method, url.encodedPath(), now, nonce, body);

        Signature signer = Signature.getInstance("SHA256withRSA");
        signer.initSign(identity.getClientPrivateKey());
        signer.update(signingPayload);
        String signature = Base64.encodeToString(signer.sign(), BASE64_URL_FLAGS);

        RequestBody reqBody = ("POST".equals(method) || "PUT".equals(method))
                ? RequestBody.create(body == null ? new byte[0] : body, JSON_MEDIA)
                : null;

        Request.Builder builder = new Request.Builder()
                .url(url)
                .method(method, reqBody)
                .header(HEADER_TIME, now)
                .header(HEADER_NONCE, nonce)
                .header(HEADER_SIGNATURE, signature);
        if (includeClientHeader) {
            builder.header(HEADER_CLIENT, certificateSha256(identity.getClientCertificate()));
        }
        return builder.build();
    }

    public static String certificateSha256(X509Certificate cert) throws Exception {
        return sha256Hex(cert.getEncoded());
    }

    public static String certificateToPem(X509Certificate cert) throws Exception {
        String base64 = Base64.encodeToString(cert.getEncoded(), Base64.NO_WRAP);
        StringBuilder sb = new StringBuilder();
        sb.append("-----BEGIN CERTIFICATE-----\n");
        for (int i = 0; i < base64.length(); i += 64) {
            sb.append(base64, i, Math.min(i + 64, base64.length())).append('\n');
        }
        sb.append("-----END CERTIFICATE-----\n");
        return sb.toString();
    }

    public static String normalizeFingerprint(String raw) {
        if (raw == null) return null;
        String clean = raw.replace(":", "").trim().toLowerCase(Locale.ROOT);
        return clean.matches("[0-9a-f]{64}") ? clean : null;
    }

    public static boolean isValidServerOrigin(String raw) {
        if (raw == null) return false;
        String trimmed = raw.trim();
        // Reject trailing empty '?' or '#' delimiters identically to Go protocol.ValidateHTTPSURL (#32).
        if (trimmed.indexOf('?') >= 0 || trimmed.indexOf('#') >= 0) {
            return false;
        }
        URI origin;
        try {
            origin = new URI(trimmed);
        } catch (URISyntaxException e) {
            return false;
        }
        String authority = origin.getRawAuthority();
        String path = origin.getRawPath();
        if (!"https".equalsIgnoreCase(origin.getScheme()) || authority == null
                || !path.isEmpty() && !"/".equals(path)) {
            return false;
        }
        Matcher match = ORIGIN_AUTHORITY.matcher(authority);
        if (!match.matches()) return false;
        HttpUrl url = HttpUrl.parse(trimmed);
        if (url == null) return false;

        String host = match.group(1);
        if (host.startsWith("[")) {
            // OkHttp validates IPv6 literals and canonicalizes mapped IPv4 to IPv4.
            return url.host().indexOf(':') >= 0;
        }
        String[] labels = host.split("\\.", -1);
        if (labels[labels.length - 1].matches("[0-9]+")) {
            if (labels.length != 4) return false;
            for (String part : labels) {
                if (!part.matches("0|[1-9][0-9]{0,2}") || Integer.parseInt(part) > 255) return false;
            }
            return true;
        }
        if (host.length() > 253) return false;
        for (String label : labels) {
            if (!DNS_LABEL.matcher(label).matches()) return false;
        }
        return true;
    }

    public static String formatHostPort(String host, int port) {
        String h = host.trim();
        if (h.contains(":") && !h.startsWith("[")) {
            return "[" + h + "]:" + port;
        }
        return h + ":" + port;
    }

    private static String trimTrailingSlash(String s) {
        if (s == null) return "";
        String t = s.trim();
        while (t.endsWith("/")) t = t.substring(0, t.length() - 1);
        return t;
    }

    private static String sha256Hex(byte[] data) throws Exception {
        byte[] digest = MessageDigest.getInstance("SHA-256").digest(data);
        StringBuilder sb = new StringBuilder(digest.length * 2);
        for (byte b : digest) {
            sb.append(String.format(Locale.ROOT, "%02x", b & 0xff));
        }
        return sb.toString();
    }

    private static Map<String, Profile> loadLocked() {
        if (cache != null) return cache;
        Map<String, Profile> map = new LinkedHashMap<>();
        Context ctx = appContext;
        if (ctx == null) {
            return Collections.emptyMap();
        }
        try {
            SharedPreferences prefs = ctx.getSharedPreferences(PREFS_NAME, Context.MODE_PRIVATE);
            String raw = prefs.getString(KEY_PROFILES, "[]");
            JSONArray arr = new JSONArray(raw);
            for (int i = 0; i < arr.length(); i++) {
                Profile p = Profile.fromJson(arr.optJSONObject(i));
                if (p != null) {
                    map.put(p.apolloCertSha256, p);
                }
            }
        } catch (Exception e) {
            LimeLog.warning("Failed to load AuDesk route profiles: " + e.getMessage());
        }
        cache = map;
        return cache;
    }

    private static void persistLocked(Map<String, Profile> map) {
        Context ctx = appContext;
        if (ctx == null) return;
        try {
            JSONArray arr = new JSONArray();
            for (Profile p : map.values()) {
                arr.put(p.toJson());
            }
            ctx.getSharedPreferences(PREFS_NAME, Context.MODE_PRIVATE)
                    .edit()
                    .putString(KEY_PROFILES, arr.toString())
                    .apply();
        } catch (Exception e) {
            LimeLog.warning("Failed to persist AuDesk route profiles: " + e.getMessage());
        }
    }
}
