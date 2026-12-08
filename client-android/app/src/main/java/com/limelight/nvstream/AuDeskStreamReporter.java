package com.limelight.nvstream;

import com.limelight.binding.video.MediaCodecDecoderRenderer;
import com.limelight.nvstream.http.LimelightCryptoProvider;

import org.json.JSONObject;

import java.nio.charset.StandardCharsets;
import java.util.Locale;
import java.util.Objects;
import java.util.concurrent.Executors;
import java.util.concurrent.RejectedExecutionException;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.ScheduledFuture;
import java.util.concurrent.TimeUnit;

import okhttp3.Call;
import okhttp3.HttpUrl;
import okhttp3.OkHttpClient;
import okhttp3.Response;

/** Sends a short-lived connection sample to the host's own control plane. */
public final class AuDeskStreamReporter implements AutoCloseable {
    private static final int REPORT_INTERVAL_SECONDS = 5;
    private static final int RETRY_INTERVAL_SECONDS = 15;
    private static final OkHttpClient HTTP = new OkHttpClient.Builder()
            .callTimeout(3, TimeUnit.SECONDS)
            .followRedirects(false)
            .followSslRedirects(false)
            .build();

    private final OkHttpClient httpClient;
    private final HttpUrl endpoint;
    private final String route;
    private final LimelightCryptoProvider crypto;
    private final MediaCodecDecoderRenderer renderer;
    private final ScheduledExecutorService worker;
    private final Object scheduleLock = new Object();
    private ScheduledFuture<?> nextReport;
    private int cursorFailures;
    private boolean inFlight;
    private boolean immediateRefreshPending;
    private volatile String cursorStreamId;
    private volatile boolean closed;
    private volatile Call pending;

    private AuDeskStreamReporter(OkHttpClient httpClient, HttpUrl endpoint, String route,
                                 LimelightCryptoProvider crypto, MediaCodecDecoderRenderer renderer) {
        this.httpClient = httpClient;
        this.endpoint = endpoint;
        this.route = route;
        this.crypto = crypto;
        this.renderer = renderer;
        worker = Executors.newSingleThreadScheduledExecutor(task -> new Thread(task, "AuDeskStreamReport"));
    }

    public static AuDeskStreamReporter start(ApolloRouteStore.Profile profile, String route,
                                             LimelightCryptoProvider crypto, MediaCodecDecoderRenderer renderer) {
        if (profile == null || route == null || crypto == null || renderer == null) {
            return null;
        }
        String kind = route.toLowerCase(Locale.ROOT);
        if (!kind.equals("p2p") && !kind.equals("direct") && !kind.equals("relay_ipv4") && !kind.equals("relay_ipv6")) {
            return null;
        }
        HttpUrl endpoint = HttpUrl.parse(profile.serverUrl + "/api/v2/hosts/" + profile.hostId + "/clients/self/stream");
        if (endpoint == null || !endpoint.isHttps()) {
            return null;
        }
        return startWithEndpoint(HTTP, endpoint, kind, crypto, renderer);
    }

    static AuDeskStreamReporter startWithEndpoint(OkHttpClient client, HttpUrl endpoint, String kind,
                                                  LimelightCryptoProvider crypto, MediaCodecDecoderRenderer renderer) {
        AuDeskStreamReporter reporter = new AuDeskStreamReporter(client, endpoint, kind, crypto, renderer);
        synchronized (reporter.scheduleLock) {
            reporter.scheduleNextLocked(0L, TimeUnit.MILLISECONDS);
        }
        return reporter;
    }

    private void scheduleNextLocked(long delay, TimeUnit unit) {
        if (closed) {
            return;
        }
        if (nextReport != null) {
            nextReport.cancel(false);
            nextReport = null;
        }
        try {
            nextReport = worker.schedule(this::report, delay, unit);
        } catch (RejectedExecutionException ignored) {
            // Stream closed concurrently.
        }
    }

    /**
     * Attaches or clears an optional relay cursor session identifier on subsequent
     * stream reports. Only relay_ipv4/relay_ipv6 routes carry this field; other
     * routes and disabled virtual cursor always omit it.
     */
    public void setCursorStreamId(String streamId) {
        String normalized = null;
        if (streamId != null && !streamId.isEmpty() &&
                (route.equals("relay_ipv4") || route.equals("relay_ipv6"))) {
            normalized = streamId;
        }
        if (Objects.equals(cursorStreamId, normalized)) {
            return;
        }
        cursorStreamId = normalized;
        if (closed) {
            return;
        }
        synchronized (scheduleLock) {
            if (closed) {
                return;
            }
            cursorFailures = 0;
            if (inFlight) {
                // Coalesce into a single follow-up report when the in-flight request finishes.
                immediateRefreshPending = true;
                return;
            }
            scheduleNextLocked(0L, TimeUnit.MILLISECONDS);
        }
    }

    static int retrySeconds(String cursorStreamId, int failures) {
        if (cursorStreamId == null || failures >= 3) return RETRY_INTERVAL_SECONDS;
        return failures == 1 ? 2 : 5;
    }

    private void report() {
        synchronized (scheduleLock) {
            if (closed || inFlight) {
                return;
            }
            inFlight = true;
            nextReport = null;
            immediateRefreshPending = false;
        }
        boolean success = false;
        try {
            JSONObject body = new JSONObject().put("route", route);
            if (renderer != null) {
                int loss = renderer.getNetworkFrameLossBasisPoints();
                if (loss >= 0) {
                    body.put("frame_loss_bp", loss);
                }
                int rtt = renderer.getControlRttMs();
                if (rtt >= 0) {
                    body.put("control_rtt_ms", rtt);
                }
            }
            String csid = cursorStreamId;
            if (csid != null && !csid.isEmpty()) {
                body.put("cursor_stream_id", csid);
            }

            Call call = httpClient.newCall(ApolloRouteStore.buildSignedRequest(endpoint, "PUT",
                    body.toString().getBytes(StandardCharsets.UTF_8), crypto, true));
            pending = call;
            if (closed) {
                call.cancel();
                return;
            }
            try (Response response = call.execute()) {
                success = response.isSuccessful();
            }
        } catch (Exception ignored) {
            // Signaling failure does not affect the stream or its route.
        } finally {
            pending = null;
            synchronized (scheduleLock) {
                inFlight = false;
                cursorFailures = success || immediateRefreshPending || cursorStreamId == null
                        ? 0 : cursorFailures + 1;
                if (!closed) {
                    if (immediateRefreshPending) {
                        immediateRefreshPending = false;
                        scheduleNextLocked(0L, TimeUnit.MILLISECONDS);
                    } else {
                        scheduleNextLocked(success ? REPORT_INTERVAL_SECONDS :
                                retrySeconds(cursorStreamId, cursorFailures), TimeUnit.SECONDS);
                    }
                }
            }
        }
    }

    @Override
    public void close() {
        closed = true;
        cursorStreamId = null;
        synchronized (scheduleLock) {
            immediateRefreshPending = false;
            if (nextReport != null) {
                nextReport.cancel(false);
                nextReport = null;
            }
        }
        Call call = pending;
        if (call != null) {
            call.cancel();
        }
        worker.shutdownNow();
    }
}
