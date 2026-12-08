package com.limelight.nvstream;

import android.content.Context;
import android.net.ConnectivityManager;
import android.net.Network;
import android.os.Handler;
import android.os.SystemClock;

import com.limelight.binding.input.cursor.RemoteCursorSource;
import com.limelight.nvstream.http.ComputerDetails;
import com.limelight.nvstream.http.LimelightCryptoProvider;

import org.json.JSONArray;
import org.json.JSONObject;

import java.io.IOException;
import java.lang.reflect.InvocationTargetException;
import java.lang.reflect.Method;
import java.net.Proxy;
import java.nio.charset.StandardCharsets;
import java.util.UUID;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.ScheduledFuture;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;

import okhttp3.Call;
import okhttp3.HttpUrl;
import okhttp3.OkHttpClient;
import okhttp3.Request;
import okhttp3.Response;

public final class ApolloP2P implements AutoCloseable {
    private static final byte[] EMPTY = new byte[0];
    private static final ScheduledExecutorService TIMER = Executors.newSingleThreadScheduledExecutor();
    private static final ExecutorService IO = Executors.newFixedThreadPool(2);
    private static final ConcurrentHashMap<String, ApolloP2P> HANDOFF = new ConcurrentHashMap<>();
    private static final OkHttpClient HTTP = new OkHttpClient.Builder()
            .proxy(Proxy.NO_PROXY)
            .followRedirects(false).followSslRedirects(false)
            .callTimeout(3, TimeUnit.SECONDS).build();

    private final Object client;
    private final NativeBindings nativeBindings;
    private final LimelightCryptoProvider identity;
    private final AtomicBoolean closed = new AtomicBoolean();
    private volatile HttpUrl session;
    private volatile ScheduledFuture<?> lease;
    private ConnectivityManager manager;
    private ConnectivityManager.NetworkCallback networkCallback;
    private CursorDispatch cursorDispatch;

    private ApolloP2P(Object client, NativeBindings nativeBindings, LimelightCryptoProvider identity) {
        this.client = client;
        this.nativeBindings = nativeBindings;
        this.identity = identity;
    }

    static final class NativeBindings {
        private final Method create;
        private final Method offer;
        private final Method connect;
        private final Method close;
        private final Method cursorListener;

        NativeBindings() throws ReflectiveOperationException {
            Class<?> mobile = Class.forName("com.limelight.ice.mobile.Mobile", false,
                    ApolloP2P.class.getClassLoader());
            create = mobile.getMethod("newClient", String.class);
            Class<?> client = create.getReturnType();
            offer = client.getMethod("offer", long.class);
            connect = client.getMethod("connect", String.class, boolean.class, long.class, long.class);
            close = client.getMethod("close");
            Method optional = null;
            try {
                Class<?> listener = Class.forName("com.limelight.ice.mobile.CursorListener",
                        false, client.getClassLoader());
                optional = client.getMethod("setCursorListener", listener);
            } catch (ReflectiveOperationException | LinkageError ignored) {
                // Continue with the original binding and a local arrow.
            }
            cursorListener = optional;
        }

        boolean supportsCursor() {
            return cursorListener != null;
        }
    }

    public interface CursorListener {
        void onSnapshot(long generation, long seq, boolean visible, int shapeId, long receivedAt, String epoch, boolean resync);
        void onUnavailable(boolean receivedSnapshot);
    }

    static final class CursorDispatch {
        private static final class Snapshot {
            final long generation;
            final long seq;
            final boolean visible;
            final int shape;
            final long receivedAt;

            Snapshot(long generation, long seq, boolean visible, int shape, long receivedAt) {
                this.generation = generation;
                this.seq = seq;
                this.visible = visible;
                this.shape = shape;
                this.receivedAt = receivedAt;
            }
        }

        private final Handler handler;
        private final Runnable drain = this::deliver;
        private CursorListener listener;
        private final String sourceEpoch = UUID.randomUUID().toString();
        private Snapshot latest;
        private Snapshot pending;
        private boolean resync;
        private boolean posted;
        private boolean unavailable;

        CursorDispatch(Handler handler, CursorListener listener) {
            this.handler = handler;
            this.listener = listener;
        }

        Object nativeListener(Class<?> type) {
            return java.lang.reflect.Proxy.newProxyInstance(type.getClassLoader(), new Class<?>[]{type}, (proxy, method, args) -> {
                switch (method.getName()) {
                    case "onCursorSnapshot":
                        offer((Long) args[0], (Long) args[1], (Boolean) args[2], (Integer) args[3]);
                        return null;
                    case "onCursorClosed":
                        end();
                        return null;
                    case "hashCode":
                        return System.identityHashCode(proxy);
                    case "equals":
                        return proxy == args[0];
                    case "toString":
                        return "AuDesk cursor listener";
                    default:
                        throw new UnsupportedOperationException(method.getName());
                }
            });
        }

        private synchronized void offer(long generation, long seq, boolean visible, int shape) {
            if (listener == null || unavailable || generation <= 0 || seq <= 0) return;
            if (latest == null || generation > latest.generation ||
                    (generation == latest.generation && seq > latest.seq)) {
                pending = latest = new Snapshot(generation, seq, visible, shape, SystemClock.uptimeMillis());
                schedule();
            }
        }

        synchronized void end() {
            unavailable = true;
            pending = null;
            if (listener != null) schedule();
        }

        synchronized void discardPending() {
            pending = null;
            resync = false;
        }

        synchronized void replay() {
            if (listener == null || unavailable || latest == null) return;
            pending = latest;
            resync = true;
            schedule();
        }

        synchronized void detach() {
            listener = null;
            pending = null;
            handler.removeCallbacks(drain);
            posted = false;
        }

        private void schedule() {
            if (!posted) posted = handler.post(drain);
        }

        private void deliver() {
            CursorListener receiver;
            Snapshot snapshot;
            boolean ended, replay, receivedSnapshot;
            synchronized (this) {
                receiver = listener;
                snapshot = pending;
                ended = unavailable;
                receivedSnapshot = latest != null;
                replay = resync;
                resync = false;
                pending = null;
                posted = false;
                if (ended) listener = null;
            }
            if (receiver == null) return;
            if (ended) {
                receiver.onUnavailable(receivedSnapshot);
            } else if (snapshot != null) {
                receiver.onSnapshot(snapshot.generation, snapshot.seq, snapshot.visible, snapshot.shape,
                        snapshot.receivedAt, sourceEpoch, replay);
            }
        }
    }

    public synchronized void setCursorListener(Handler handler, CursorListener listener) {
        if (closed.get() || cursorDispatch != null || !nativeBindings.supportsCursor()) return;
        CursorDispatch dispatch = new CursorDispatch(handler, listener);
        try {
            Method setter = nativeBindings.cursorListener;
            invoke(setter, client, dispatch.nativeListener(setter.getParameterTypes()[0]));
            cursorDispatch = dispatch;
        } catch (Exception | LinkageError ignored) {
            dispatch.end();
        }
    }

    public synchronized void discardPendingCursorSnapshots() {
        if (cursorDispatch != null) cursorDispatch.discardPending();
    }

    public synchronized void detachCursorListener() {
        if (cursorDispatch == null) return;
        cursorDispatch.detach();
        cursorDispatch = null;
        if (closed.get()) return;
        try {
            invoke(nativeBindings.cursorListener, client, (Object) null);
        } catch (Exception | LinkageError ignored) {
        }
    }

    boolean isClosed() {
        return closed.get();
    }

    private synchronized void replayCursorSnapshot() {
        if (cursorDispatch != null) cursorDispatch.replay();
    }

    public CursorSource asCursorSource() {
        return new CursorSource(this);
    }

    // All subscription transitions run on the Game UI handler.
    public static final class CursorSource implements RemoteCursorSource, CursorListener {
        private final ApolloP2P bridge;
        private int retries;
        private final Runnable retry = () -> {
            recovering = false;
            retries++;
            subscribe();
        };
        private Handler handler;
        private Listener listener;
        private boolean paused;
        private boolean recovering;

        CursorSource(ApolloP2P bridge) {
            this.bridge = bridge;
        }

        @Override
        public void attach(Handler handler, Listener listener) {
            this.handler = handler;
            this.listener = listener;
            paused = false;
            subscribe();
        }

        private void subscribe() {
            if (!paused && listener != null && !bridge.isClosed()) {
                bridge.setCursorListener(handler, this);
            }
        }

        @Override
        public void onSnapshot(long generation, long seq, boolean visible, int shapeId,
                               long receivedAt, String epoch, boolean resync) {
            recovering = false;
            retries = 0;
            if (!paused && listener != null) {
                listener.onSnapshot(generation, seq, visible, shapeId, receivedAt, epoch, true, resync);
            }
        }

        @Override
        public void onUnavailable(boolean receivedSnapshot) {
            if (listener == null) return;
            bridge.detachCursorListener();
            listener.onUnavailable();
            if (receivedSnapshot) retries = 0;
            recovering = receivedSnapshot || retries > 0;
            scheduleRecovery();
        }

        private void scheduleRecovery() {
            if (recovering && !paused && !bridge.isClosed() && retries < 3) {
                handler.postDelayed(retry, 1000L << retries);
            }
        }

        @Override
        public void discardPending() {
            paused = true;
            if (handler != null) handler.removeCallbacks(retry);
            bridge.discardPendingCursorSnapshots();
        }

        public void resume() {
            paused = false;
            bridge.replayCursorSnapshot();
            scheduleRecovery();
        }

        @Override
        public void detach() {
            listener = null;
            if (handler != null) handler.removeCallbacks(retry);
            bridge.detachCursorListener();
        }
    }

    @FunctionalInterface
    interface HostCheck {
        void verify(ApolloRouteSelector.Selection selection, ApolloRouteSelector.CancelHandle cancel)
                throws Exception;
    }

    public static final class Failure extends RuntimeException {
        public enum Reason { HOST_UNAVAILABLE, CLIENT_UNAVAILABLE, TIMEOUT, CONNECTION }
        public final Reason reason;

        Failure(Reason reason) {
            super(reason.name());
            this.reason = reason;
        }
    }

    static ApolloRouteSelector.Selection prepare(ApolloRouteStore.Profile profile,
            LimelightCryptoProvider identity, JSONArray stun, boolean deep,
            ApolloRouteSelector.CancelHandle parent, HostCheck check) {
        if (stun == null || stun.length() != 2) {
            throw new Failure(Failure.Reason.HOST_UNAVAILABLE);
        }
        long budget = deep ? 30000 : 3000;
        long deadline = SystemClock.elapsedRealtime() + budget;
        ApolloRouteSelector.CancelHandle attempt = new ApolloRouteSelector.CancelHandle();
        Runnable unregisterParent = parent == null ? () -> {} : parent.registerHook(attempt::cancel);
        ScheduledFuture<?> timeout = TIMER.schedule(attempt::cancel, budget, TimeUnit.MILLISECONDS);
        ApolloP2P bridge = null;
        Runnable unregisterBridge = () -> {};
        boolean chosen = false;
        try {
            NativeBindings bindings = new NativeBindings();
            Object nativeClient = invoke(bindings.create, null, stun.toString());
            bridge = new ApolloP2P(nativeClient, bindings, identity);
            unregisterBridge = attempt.registerHook(bridge::close);
            HttpUrl base = HttpUrl.get(profile.serverUrl).newBuilder()
                    .addPathSegments("api/v2/hosts").addPathSegment(profile.hostId)
                    .addPathSegment("p2p").build();
            String offer = (String) invoke(bindings.offer, nativeClient, (long) remaining(deadline, attempt));
            JSONObject body = new JSONObject().put("description", new JSONObject(offer)).put("deep", deep);
            JSONObject ticket = bridge.requestJson(base, "POST",
                    body.toString().getBytes(StandardCharsets.UTF_8), deadline, attempt);
            String id = ticket.getString("id");
            if (!id.matches("[a-f0-9]{32}")) throw new IOException("Invalid P2P ticket");
            bridge.session = base.newBuilder().addPathSegment(id).build();
            JSONObject answer;
            do {
                JSONObject state = bridge.requestJson(bridge.session, "GET", EMPTY, deadline, attempt);
                if (state.optBoolean("rejected")) throw new Failure(Failure.Reason.HOST_UNAVAILABLE);
                answer = state.optJSONObject("answer");
            } while (answer == null);
            invoke(bindings.connect, nativeClient, answer.toString(), deep,
                    (long) profile.apolloHttpPort, (long) remaining(deadline, attempt));
            ApolloRouteSelector.Selection selection = new ApolloRouteSelector.Selection(
                    new ComputerDetails.AddressTuple("127.0.0.1", profile.apolloHttpPort),
                    ApolloRouteSelector.RouteStep.P2P, 0, bridge);
            check.verify(selection, attempt);
            bridge.request(bridge.session, "PUT", EMPTY, deadline, attempt, false);
            remaining(deadline, attempt);
            unregisterBridge.run();
            if (attempt.isCancelled()) throw new Failure(Failure.Reason.TIMEOUT);
            bridge.startLease();
            chosen = true;
            return selection;
        } catch (Failure failure) {
            throw failure;
        } catch (ReflectiveOperationException | LinkageError error) {
            throw new Failure(Failure.Reason.CLIENT_UNAVAILABLE);
        } catch (Exception error) {
            throw new Failure(attempt.isCancelled() || SystemClock.elapsedRealtime() >= deadline
                    ? Failure.Reason.TIMEOUT : Failure.Reason.CONNECTION);
        } finally {
            timeout.cancel(false);
            unregisterParent.run();
            unregisterBridge.run();
            if (!chosen && bridge != null) bridge.close();
        }
    }

    private static Object invoke(Method method, Object receiver, Object... parameters) throws Exception {
        try {
            return method.invoke(receiver, parameters);
        } catch (InvocationTargetException error) {
            if (error.getCause() instanceof Exception) throw (Exception) error.getCause();
            if (error.getCause() instanceof LinkageError) throw (LinkageError) error.getCause();
            throw error;
        }
    }

    private static int remaining(long deadline, ApolloRouteSelector.CancelHandle cancel) throws IOException {
        long remaining = deadline - SystemClock.elapsedRealtime();
        if (remaining <= 0 || (cancel != null && cancel.isCancelledOrInterrupted())) {
            throw new IOException("P2P deadline or cancellation");
        }
        return (int) remaining;
    }

    private JSONObject requestJson(HttpUrl address, String verb, byte[] body, long deadline,
                                   ApolloRouteSelector.CancelHandle cancel) throws Exception {
        return new JSONObject(request(address, verb, body, deadline, cancel, true));
    }

    private String request(HttpUrl address, String verb, byte[] body, long deadline,
                           ApolloRouteSelector.CancelHandle cancel, boolean read) throws Exception {
        Request request = ApolloRouteStore.buildSignedRequest(address, verb, body, identity, true);
        Call call = HTTP.newCall(request);
        call.timeout().timeout(Math.min(3000, remaining(deadline, cancel)), TimeUnit.MILLISECONDS);
        Runnable unregister = cancel == null ? () -> {} : cancel.registerHook(call::cancel);
        try (Response response = call.execute()) {
            if (read) return ApolloRouteSelector.readResponse(response);
            if (!response.isSuccessful()) throw new IOException("P2P control request rejected");
            return "";
        } finally {
            unregister.run();
        }
    }

    private void startLease() {
        lease = TIMER.scheduleAtFixedRate(() -> {
            if (closed.get()) return;
            IO.execute(() -> {
                if (closed.get()) return;
                try {
                    request(session, "PUT", EMPTY, SystemClock.elapsedRealtime() + 3000, null, false);
                } catch (Exception ignored) {
                    // Retry on the next tick while the host's lease remains valid.
                }
            });
        }, 20, 20, TimeUnit.SECONDS);
        if (closed.get()) lease.cancel(false);
    }

    public String park() {
        String id = UUID.randomUUID().toString();
        HANDOFF.put(id, this);
        TIMER.schedule(() -> {
            if (HANDOFF.remove(id, this)) close();
        }, 10, TimeUnit.SECONDS);
        return id;
    }

    public static ApolloP2P take(String id) {
        return id == null ? null : HANDOFF.remove(id);
    }

    public synchronized void watchNetwork(Context context) {
        if (closed.get()) return;
        ConnectivityManager connectivity = context.getSystemService(ConnectivityManager.class);
        if (connectivity == null) return;
        Network initial;
        try {
            initial = connectivity.getActiveNetwork();
        } catch (RuntimeException ignored) {
            return;
        }
        ConnectivityManager.NetworkCallback callback = new ConnectivityManager.NetworkCallback() {
            @Override public void onAvailable(Network network) {
                if (initial != null && !initial.equals(network)) close();
            }
            @Override public void onLost(Network network) {
                if (initial == null || initial.equals(network)) close();
            }
        };
        try {
            connectivity.registerDefaultNetworkCallback(callback);
            manager = connectivity;
            networkCallback = callback;
        } catch (RuntimeException ignored) {
            // The bridge still ends when the remote data path times out.
        }
    }

    @Override
    public synchronized void close() {
        if (!closed.compareAndSet(false, true)) return;
        if (cursorDispatch != null) {
            cursorDispatch.end();
            cursorDispatch = null;
        }
        if (lease != null) lease.cancel(false);
        if (networkCallback != null) {
            try {
                manager.unregisterNetworkCallback(networkCallback);
            } catch (IllegalArgumentException ignored) {
            }
            networkCallback = null;
        }
        try {
            invoke(nativeBindings.close, client);
        } catch (Exception | LinkageError ignored) {
        }
        IO.execute(() -> {
            HttpUrl ticket = session;
            if (ticket == null) return;
            try {
                request(ticket, "DELETE", EMPTY, SystemClock.elapsedRealtime() + 3000, null, false);
            } catch (Exception ignored) {
                // The server expires abandoned tickets.
            }
        });
    }
}
