package com.limelight.nvstream;

import android.os.Handler;
import android.os.SystemClock;
import android.util.Base64;

import com.limelight.binding.input.cursor.RemoteCursorSource;
import com.limelight.binding.input.cursor.SoftCursorShape;
import com.limelight.nvstream.http.LimelightCryptoProvider;

import org.json.JSONException;
import org.json.JSONObject;

import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.nio.charset.StandardCharsets;
import java.security.SecureRandom;
import java.util.Iterator;
import java.util.LinkedHashMap;
import java.util.Map;
import java.util.concurrent.TimeUnit;

import okhttp3.Call;
import okhttp3.HttpUrl;
import okhttp3.OkHttpClient;
import okhttp3.Request;
import okhttp3.Response;
import okhttp3.ResponseBody;

/**
 * Bounded HTTPS long-polling remote cursor source for relay_ipv4 / relay_ipv6 routes.
 * Reuses audesk-v2 client certificate request signing and falls back cleanly to a
 * visible local arrow on legacy VPS (404/405), unverified/legacy host (45s cap),
 * auth revocation (401/403), or transient network errors.
 */
public final class AuDeskRelayCursorSource implements RemoteCursorSource {
    static final int MAX_RESPONSE_BYTES = 2048;
    static final long DEFAULT_MIN_POLL_INTERVAL_MS = 125L;
    static final long DEFAULT_PENDING_TIMEOUT_MS = 45_000L;
    static final long UNSUPPORTED_TTL_MS = 30L * 60L * 1000L;
    static final int MAX_UNSUPPORTED_ORIGINS = 16;
    private static final long[] ERROR_BACKOFF_MS = {1000L, 2000L, 4000L, 8000L, 15000L, 30000L};
    private static final long[] UNAVAILABLE_BACKOFF_MS = {350L, 800L, 1500L, 2000L};
    private static final int BASE64_URL_FLAGS = Base64.URL_SAFE | Base64.NO_WRAP | Base64.NO_PADDING;
    private static final SecureRandom RANDOM = new SecureRandom();

    private static final class DefaultHttpHolder {
        private static final OkHttpClient INSTANCE = new OkHttpClient.Builder()
                .connectTimeout(5, TimeUnit.SECONDS)
                .readTimeout(11, TimeUnit.SECONDS)
                .callTimeout(12, TimeUnit.SECONDS)
                .followRedirects(false)
                .followSslRedirects(false)
                .retryOnConnectionFailure(false)
                .build();
    }

    private static final Object UNSUPPORTED_LOCK = new Object();
    private static final LinkedHashMap<String, Long> UNSUPPORTED_ORIGINS =
            new LinkedHashMap<String, Long>(MAX_UNSUPPORTED_ORIGINS, 0.75f, true) {
                @Override
                protected boolean removeEldestEntry(Map.Entry<String, Long> eldest) {
                    return size() > MAX_UNSUPPORTED_ORIGINS;
                }
            };

    interface Clock {
        long uptimeMillis();
        void sleep(long millis) throws InterruptedException;
    }

    private static final Clock SYSTEM_CLOCK = new Clock() {
        @Override
        public long uptimeMillis() {
            return SystemClock.uptimeMillis();
        }

        @Override
        public void sleep(long millis) throws InterruptedException {
            if (millis > 0) {
                Thread.sleep(millis);
            }
        }
    };

    private static final class Snapshot {
        final long generation;
        final long seq;
        final boolean visible;
        final int shapeId;
        final long receivedAt;
        final String sourceEpoch;
        final boolean resync;

        Snapshot(long generation, long seq, boolean visible, int shapeId, long receivedAt,
                 String sourceEpoch, boolean resync) {
            this.generation = generation;
            this.seq = seq;
            this.visible = visible;
            this.shapeId = shapeId;
            this.receivedAt = receivedAt;
            this.sourceEpoch = sourceEpoch;
            this.resync = resync;
        }

        Snapshot withResync(boolean allowSamePosition) {
            return new Snapshot(generation, seq, visible, shapeId, receivedAt, sourceEpoch, allowSamePosition);
        }
    }

    private final OkHttpClient httpClient;
    private final HttpUrl endpoint;
    private final String originKey;
    private final LimelightCryptoProvider crypto;
    private final AuDeskStreamReporter streamReporter;
    private final Clock clock;
    private final long minPollIntervalMs;
    private final long pendingTimeoutMs;

    private final Object stateLock = new Object();
    private final Runnable drain = this::deliver;
    private Handler uiHandler;
    private Listener listener;
    private long sessionToken;
    private Snapshot pendingSnapshot;
    private boolean pendingUnavailable;
    private boolean posted;
    private Thread worker;
    private volatile Call inFlightCall;

    private AuDeskRelayCursorSource(OkHttpClient httpClient, HttpUrl endpoint, String originKey,
                                    LimelightCryptoProvider crypto, AuDeskStreamReporter streamReporter,
                                    Clock clock, long minPollIntervalMs, long pendingTimeoutMs) {
        this.httpClient = httpClient;
        this.endpoint = endpoint;
        this.originKey = originKey;
        this.crypto = crypto;
        this.streamReporter = streamReporter;
        this.clock = clock;
        this.minPollIntervalMs = minPollIntervalMs;
        this.pendingTimeoutMs = pendingTimeoutMs;
    }

    public static boolean isEligibleRoute(ApolloRouteSelector.RouteStep step) {
        return step == ApolloRouteSelector.RouteStep.RELAY_IPV4 ||
                step == ApolloRouteSelector.RouteStep.RELAY_IPV6;
    }

    public static AuDeskRelayCursorSource create(ApolloRouteStore.Profile profile,
                                                 ApolloRouteSelector.RouteStep routeStep,
                                                 LimelightCryptoProvider crypto,
                                                 AuDeskStreamReporter streamReporter) {
        if (profile == null || crypto == null || !isEligibleRoute(routeStep)) {
            return null;
        }
        HttpUrl endpoint = HttpUrl.parse(profile.serverUrl + "/api/v2/hosts/" + profile.hostId +
                "/clients/self/cursor/poll");
        if (endpoint == null || !endpoint.isHttps()) {
            return null;
        }
        String originKey = profile.serverUrl + "|" + profile.hostId;
        return new AuDeskRelayCursorSource(DefaultHttpHolder.INSTANCE, endpoint, originKey, crypto, streamReporter,
                SYSTEM_CLOCK, DEFAULT_MIN_POLL_INTERVAL_MS, DEFAULT_PENDING_TIMEOUT_MS);
    }

    static AuDeskRelayCursorSource createForTest(OkHttpClient client, HttpUrl endpoint, String originKey,
                                                 LimelightCryptoProvider crypto, AuDeskStreamReporter streamReporter,
                                                 Clock clock, long minPollIntervalMs, long pendingTimeoutMs) {
        return new AuDeskRelayCursorSource(client, endpoint, originKey, crypto, streamReporter,
                clock != null ? clock : SYSTEM_CLOCK, minPollIntervalMs, pendingTimeoutMs);
    }

    static void clearUnsupportedCacheForTest() {
        synchronized (UNSUPPORTED_LOCK) {
            UNSUPPORTED_ORIGINS.clear();
        }
    }

    private boolean isOriginUnsupported(long now) {
        synchronized (UNSUPPORTED_LOCK) {
            Iterator<Map.Entry<String, Long>> it = UNSUPPORTED_ORIGINS.entrySet().iterator();
            while (it.hasNext()) {
                if (it.next().getValue() <= now) {
                    it.remove();
                }
            }
            Long expires = UNSUPPORTED_ORIGINS.get(originKey);
            return expires != null && expires > now;
        }
    }

    private void markOriginUnsupported(long now) {
        synchronized (UNSUPPORTED_LOCK) {
            UNSUPPORTED_ORIGINS.put(originKey, now + UNSUPPORTED_TTL_MS);
        }
    }

    @Override
    public void attach(Handler handler, Listener listener) {
        if (handler == null || listener == null) {
            return;
        }
        long token;
        Thread prevWorker;
        Call prevCall;
        synchronized (stateLock) {
            prevWorker = worker;
            prevCall = inFlightCall;
            if (uiHandler != null) {
                uiHandler.removeCallbacks(drain);
            }
            sessionToken++;
            token = sessionToken;
            uiHandler = handler;
            this.listener = listener;
            pendingSnapshot = null;
            pendingUnavailable = false;
            posted = false;
            worker = null;
        }
        if (prevCall != null) {
            prevCall.cancel();
        }
        if (prevWorker != null) {
            prevWorker.interrupt();
        }

        if (isOriginUnsupported(clock.uptimeMillis())) {
            if (streamReporter != null) {
                streamReporter.setCursorStreamId(null);
            }
            postUnavailable(token);
            return;
        }

        String streamId = generateStreamId();
        if (streamReporter != null) {
            streamReporter.setCursorStreamId(streamId);
        }

        Thread nextWorker = new Thread(() -> pollLoop(token, streamId), "AuDeskRelayCursor");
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
            pendingSnapshot = null;
            pendingUnavailable = false;
        }
    }

    @Override
    public void detach() {
        Thread activeWorker;
        Call activeCall;
        synchronized (stateLock) {
            sessionToken++;
            if (uiHandler != null) {
                uiHandler.removeCallbacks(drain);
            }
            uiHandler = null;
            listener = null;
            pendingSnapshot = null;
            pendingUnavailable = false;
            posted = false;
            activeWorker = worker;
            worker = null;
            activeCall = inFlightCall;
            inFlightCall = null;
        }
        if (activeCall != null) {
            activeCall.cancel();
        }
        if (activeWorker != null) {
            activeWorker.interrupt();
        }
        if (streamReporter != null) {
            streamReporter.setCursorStreamId(null);
        }
    }

    private boolean isSessionActive(long token) {
        synchronized (stateLock) {
            return sessionToken == token && listener != null;
        }
    }

    private void postSnapshot(long token, Snapshot snapshot) {
        synchronized (stateLock) {
            if (sessionToken != token || listener == null || uiHandler == null) {
                return;
            }
            pendingSnapshot = snapshot;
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
            pendingSnapshot = null;
            pendingUnavailable = true;
            if (!posted) {
                posted = uiHandler.post(drain);
            }
        }
    }

    private void deliver() {
        Listener receiver;
        Snapshot snap;
        boolean unavailable;
        synchronized (stateLock) {
            receiver = listener;
            snap = pendingSnapshot;
            unavailable = pendingUnavailable;
            pendingSnapshot = null;
            pendingUnavailable = false;
            posted = false;
        }
        if (receiver == null) {
            return;
        }
        if (unavailable) {
            receiver.onUnavailable();
        } else if (snap != null) {
            // Relay v1 always preserves visible validation while presenting hidden snapshots as visible arrow.
            receiver.onSnapshot(snap.generation, snap.seq, snap.visible, snap.shapeId,
                    snap.receivedAt, snap.sourceEpoch, false, snap.resync);
        }
    }

    private void pollLoop(long token, String streamId) {
        String after = null;
        long lastPollStartMs = 0L;
        long pendingStartMs = clock.uptimeMillis();
        boolean hasBeenActive = false;
        boolean needResync = false;
        int errorStreak = 0;
        int unavailableStreak = 0;

        while (isSessionActive(token) && !Thread.currentThread().isInterrupted()) {
            long now = clock.uptimeMillis();
            if (lastPollStartMs != 0L && minPollIntervalMs > 0L) {
                long elapsed = now - lastPollStartMs;
                if (elapsed < minPollIntervalMs) {
                    if (!sleepSafely(token, minPollIntervalMs - elapsed)) {
                        return;
                    }
                }
            }
            if (!isSessionActive(token)) {
                return;
            }

            lastPollStartMs = clock.uptimeMillis();
            Call call = null;
            try {
                JSONObject reqBody = new JSONObject().put("stream_id", streamId);
                if (after != null && !after.isEmpty()) {
                    reqBody.put("after", after);
                }
                byte[] bodyBytes = reqBody.toString().getBytes(StandardCharsets.UTF_8);
                Request request = ApolloRouteStore.buildSignedRequest(endpoint, "POST", bodyBytes, crypto, true);
                call = httpClient.newCall(request);
                inFlightCall = call;
                if (!isSessionActive(token)) {
                    call.cancel();
                    return;
                }

                try (Response response = call.execute()) {
                    int code = response.code();
                    if (code == 204) {
                        errorStreak = 0;
                        if (!hasBeenActive && pendingExpired(pendingStartMs)) {
                            clearReporterIfSessionActive(token);
                            postUnavailable(token);
                            return;
                        }
                        continue;
                    }
                    if (code == 404 || code == 405) {
                        markOriginUnsupported(clock.uptimeMillis());
                        clearReporterIfSessionActive(token);
                        postUnavailable(token);
                        return;
                    }
                    if (code == 401 || code == 403) {
                        clearReporterIfSessionActive(token);
                        postUnavailable(token);
                        return;
                    }
                    if (code == 429) {
                        after = null;
                        needResync = true;
                        postUnavailable(token);
                        long delayMs = parseRetryAfterMs(response.header("Retry-After"));
                        if (!sleepSafely(token, applyJitter(delayMs))) {
                            return;
                        }
                        continue;
                    }
                    if (code != 200) {
                        after = null;
                        hasBeenActive = false;
                        needResync = true;
                        pendingStartMs = clock.uptimeMillis();
                        postUnavailable(token);
                        long backoff = ERROR_BACKOFF_MS[Math.min(errorStreak, ERROR_BACKOFF_MS.length - 1)];
                        errorStreak++;
                        if (!sleepSafely(token, applyJitter(backoff))) {
                            return;
                        }
                        continue;
                    }

                    String rawBody = readBoundedResponse(response.body());
                    JSONObject json = new JSONObject(rawBody);
                    String state = json.optString("state", "");
                    String nextAfter = json.optString("after", "");

                    if ("active".equals(state)) {
                        JSONObject snapJson = json.optJSONObject("snapshot");
                        String sourceEpoch = json.optString("source_epoch", "");
                        Snapshot parsed = parseSnapshot(snapJson, sourceEpoch, clock.uptimeMillis());
                        if (parsed == null) {
                            after = null;
                            hasBeenActive = false;
                            needResync = true;
                            pendingStartMs = clock.uptimeMillis();
                            postUnavailable(token);
                            long backoff = ERROR_BACKOFF_MS[Math.min(errorStreak, ERROR_BACKOFF_MS.length - 1)];
                            errorStreak++;
                            if (!sleepSafely(token, applyJitter(backoff))) {
                                return;
                            }
                            continue;
                        }
                        boolean resyncNow = needResync;
                        needResync = false;
                        errorStreak = 0;
                        unavailableStreak = 0;
                        hasBeenActive = true;
                        pendingStartMs = 0L;
                        after = nextAfter.isEmpty() ? null : nextAfter;
                        postSnapshot(token, resyncNow ? parsed.withResync(true) : parsed);
                    } else if ("pending".equals(state)) {
                        errorStreak = 0;
                        unavailableStreak = 0;
                        if (!nextAfter.isEmpty()) {
                            after = nextAfter;
                        }
                        if (hasBeenActive) {
                            hasBeenActive = false;
                            needResync = true;
                            pendingStartMs = clock.uptimeMillis();
                            postUnavailable(token);
                        } else if (pendingExpired(pendingStartMs)) {
                            clearReporterIfSessionActive(token);
                            postUnavailable(token);
                            return;
                        }
                    } else if ("unavailable".equals(state)) {
                        errorStreak = 0;
                        after = null;
                        needResync = true;
                        if (hasBeenActive) {
                            hasBeenActive = false;
                            pendingStartMs = clock.uptimeMillis();
                        }
                        postUnavailable(token);
                        if (pendingExpired(pendingStartMs)) {
                            clearReporterIfSessionActive(token);
                            return;
                        }
                        long waitMs = UNAVAILABLE_BACKOFF_MS[Math.min(unavailableStreak, UNAVAILABLE_BACKOFF_MS.length - 1)];
                        unavailableStreak++;
                        if (!sleepSafely(token, waitMs)) {
                            return;
                        }
                    } else {
                        after = null;
                        hasBeenActive = false;
                        needResync = true;
                        pendingStartMs = clock.uptimeMillis();
                        postUnavailable(token);
                        long backoff = ERROR_BACKOFF_MS[Math.min(errorStreak, ERROR_BACKOFF_MS.length - 1)];
                        errorStreak++;
                        if (!sleepSafely(token, applyJitter(backoff))) {
                            return;
                        }
                    }
                }
            } catch (Exception e) {
                if (!isSessionActive(token) || Thread.currentThread().isInterrupted()) {
                    return;
                }
                after = null;
                hasBeenActive = false;
                needResync = true;
                pendingStartMs = clock.uptimeMillis();
                postUnavailable(token);
                long backoff = ERROR_BACKOFF_MS[Math.min(errorStreak, ERROR_BACKOFF_MS.length - 1)];
                errorStreak++;
                if (!sleepSafely(token, applyJitter(backoff))) {
                    return;
                }
            } finally {
                if (inFlightCall == call) {
                    inFlightCall = null;
                }
            }
        }
    }

    private void clearReporterIfSessionActive(long token) {
        if (streamReporter != null && isSessionActive(token)) {
            streamReporter.setCursorStreamId(null);
        }
    }

    private boolean pendingExpired(long pendingStartMs) {
        return pendingTimeoutMs > 0L && pendingStartMs > 0L &&
                (clock.uptimeMillis() - pendingStartMs) >= pendingTimeoutMs;
    }

    private boolean sleepSafely(long token, long millis) {
        if (!isSessionActive(token)) {
            return false;
        }
        try {
            clock.sleep(millis);
            return isSessionActive(token);
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
            return false;
        }
    }

    static Snapshot parseSnapshot(JSONObject obj, String sourceEpoch, long receivedAt) {
        if (obj == null) {
            return null;
        }
        Object genRaw = obj.opt("generation");
        Object seqRaw = obj.opt("seq");
        Object visRaw = obj.opt("visible");
        Object shapeRaw = obj.opt("shape_id");
        if (!(genRaw instanceof String) || !(seqRaw instanceof String) ||
                !(visRaw instanceof Boolean) || !(shapeRaw instanceof Number)) {
            return null;
        }
        long generation = parsePositiveDecimalLong((String) genRaw);
        long seq = parsePositiveDecimalLong((String) seqRaw);
        if (generation <= 0 || seq <= 0) {
            return null;
        }
        double shapeDouble = ((Number) shapeRaw).doubleValue();
        int shapeId = ((Number) shapeRaw).intValue();
        if (shapeDouble != shapeId || shapeId < 0 || shapeId > 65535) {
            return null;
        }
        boolean visible = (Boolean) visRaw;
        if (shapeId == 0) {
            if (!visible) {
                return null;
            }
        } else {
            SoftCursorShape mapped = SoftCursorShape.fromWindowsCursorId(shapeId);
            if (mapped.windowsCursorId != shapeId) {
                return null;
            }
        }
        String normalizedEpoch = (sourceEpoch != null && !sourceEpoch.isEmpty()) ? sourceEpoch : null;
        return new Snapshot(generation, seq, visible, shapeId, receivedAt, normalizedEpoch, false);
    }

    static long parsePositiveDecimalLong(String raw) {
        if (raw == null || raw.isEmpty() || raw.length() > 19) {
            return -1L;
        }
        char first = raw.charAt(0);
        if (first < '1' || first > '9') {
            return -1L;
        }
        for (int i = 1; i < raw.length(); i++) {
            char c = raw.charAt(i);
            if (c < '0' || c > '9') {
                return -1L;
            }
        }
        try {
            long val = Long.parseLong(raw);
            return val > 0 ? val : -1L;
        } catch (NumberFormatException e) {
            return -1L;
        }
    }

    static String readBoundedResponse(ResponseBody body) throws IOException {
        if (body == null) {
            throw new IOException("Empty relay cursor response body");
        }
        try (InputStream in = body.byteStream()) {
            ByteArrayOutputStream out = new ByteArrayOutputStream(256);
            byte[] buf = new byte[512];
            int total = 0;
            int read;
            while ((read = in.read(buf)) != -1) {
                total += read;
                if (total > MAX_RESPONSE_BYTES) {
                    throw new IOException("Relay cursor response exceeds 2 KiB limit");
                }
                out.write(buf, 0, read);
            }
            return new String(out.toByteArray(), StandardCharsets.UTF_8);
        }
    }

    static long parseRetryAfterMs(String header) {
        if (header == null || header.trim().isEmpty()) {
            return 2000L;
        }
        try {
            long seconds = Long.parseLong(header.trim());
            if (seconds < 1L) seconds = 1L;
            if (seconds > 60L) seconds = 60L;
            return seconds * 1000L;
        } catch (NumberFormatException ignored) {
            return 2000L;
        }
    }

    private static long applyJitter(long baseMs) {
        if (baseMs <= 0L) {
            return 0L;
        }
        long spread = Math.max(1L, baseMs / 5L);
        long delta = (RANDOM.nextLong() & Long.MAX_VALUE) % (2L * spread + 1L) - spread;
        return Math.max(100L, baseMs + delta);
    }

    private static String generateStreamId() {
        byte[] bytes = new byte[18];
        RANDOM.nextBytes(bytes);
        return Base64.encodeToString(bytes, BASE64_URL_FLAGS);
    }
}
