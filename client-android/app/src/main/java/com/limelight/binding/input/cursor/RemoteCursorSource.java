package com.limelight.binding.input.cursor;

import android.os.Handler;

/**
 * Unified cancelable remote cursor source shared by P2P, HTTPS Relay, and
 * future LAN direct cursor channels.
 */
public interface RemoteCursorSource {
    interface Listener {
        /**
         * Delivers a validated cursor snapshot on the UI thread.
         *
         * @param sourceEpoch       optional opaque delivery boundary; when non-null and changed
         *                          from the previous snapshot, the tracker resets its monotonic boundary.
         * @param allowHide         true when low-latency transport allows bounded hiding (P2P);
         *                          false for HTTPS relay where hidden snapshots always render as a visible arrow.
         * @param allowSamePosition true on explicit relay resync after transient fallback (e.g. 429/5xx)
         *                          so an unchanged current snapshot can be re-presented while older ones remain rejected.
         */
        void onSnapshot(long generation, long seq, boolean visible, int shapeId,
                        long receivedAt, String sourceEpoch, boolean allowHide, boolean allowSamePosition);

        void onUnavailable();
    }

    void attach(Handler handler, Listener listener);

    void discardPending();

    void detach();
}
