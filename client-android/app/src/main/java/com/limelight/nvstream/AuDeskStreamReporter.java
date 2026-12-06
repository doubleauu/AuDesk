package com.limelight.nvstream;

import com.limelight.binding.video.MediaCodecDecoderRenderer;
import com.limelight.nvstream.http.LimelightCryptoProvider;

import org.json.JSONObject;

import java.nio.charset.StandardCharsets;
import java.util.Locale;
import java.util.concurrent.Executors;
import java.util.concurrent.RejectedExecutionException;
import java.util.concurrent.ScheduledExecutorService;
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

    private final HttpUrl endpoint;
    private final String route;
    private final LimelightCryptoProvider crypto;
    private final MediaCodecDecoderRenderer renderer;
    private final ScheduledExecutorService worker;
    private volatile boolean closed;
    private volatile Call pending;

    private AuDeskStreamReporter(HttpUrl endpoint, String route, LimelightCryptoProvider crypto,
                                 MediaCodecDecoderRenderer renderer) {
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
        AuDeskStreamReporter reporter = new AuDeskStreamReporter(endpoint, kind, crypto, renderer);
        reporter.worker.execute(reporter::report);
        return reporter;
    }

    private void report() {
        if (closed) {
            return;
        }
        int delaySeconds = RETRY_INTERVAL_SECONDS;
        try {
            JSONObject body = new JSONObject().put("route", route);
            int loss = renderer.getNetworkFrameLossBasisPoints();
            if (loss >= 0) {
                body.put("frame_loss_bp", loss);
            }
            int rtt = renderer.getControlRttMs();
            if (rtt >= 0) {
                body.put("control_rtt_ms", rtt);
            }

            Call call = HTTP.newCall(ApolloRouteStore.buildSignedRequest(endpoint, "PUT",
                    body.toString().getBytes(StandardCharsets.UTF_8), crypto, true));
            pending = call;
            if (closed) {
                call.cancel();
                return;
            }
            try (Response response = call.execute()) {
                if (response.isSuccessful()) {
                    delaySeconds = REPORT_INTERVAL_SECONDS;
                }
            }
        } catch (Exception ignored) {
            // Signaling failure does not affect the stream or its route.
        } finally {
            pending = null;
            if (!closed) {
                try {
                    worker.schedule(this::report, delaySeconds, TimeUnit.SECONDS);
                } catch (RejectedExecutionException ignored) {
                    // The stream closed while the report was being sent.
                }
            }
        }
    }

    @Override
    public void close() {
        closed = true;
        Call call = pending;
        if (call != null) {
            call.cancel();
        }
        worker.shutdownNow();
    }
}
