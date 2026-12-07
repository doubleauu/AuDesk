package com.limelight.binding.input.cursor;

/** Reduces snapshots for a single P2P connection on the UI thread. */
public final class RemoteCursorStateTracker {
    static final long HIDDEN_TIMEOUT_MS = 1200;

    private long generation;
    private long seq;
    private SoftCursorShape shape = SoftCursorShape.ARROW;
    private long hiddenUntil;

    public boolean accept(long generation, long seq, boolean visible, int shapeId,
                          long receivedAt, long now) {
        if (generation <= 0 || seq <= 0 || generation < this.generation ||
                (generation == this.generation && seq <= this.seq)) {
            return false;
        }
        this.generation = generation;
        this.seq = seq;
        SoftCursorShape standard = SoftCursorShape.fromWindowsCursorId(shapeId);
        if (standard.windowsCursorId != shapeId) {
            reset();
        } else if (visible) {
            shape = standard;
            hiddenUntil = 0;
        } else if (now < receivedAt + HIDDEN_TIMEOUT_MS) {
            shape = standard;
            hiddenUntil = receivedAt + HIDDEN_TIMEOUT_MS;
        } else {
            reset();
        }
        return true;
    }

    /** Clear presentation while retaining the replay boundary for this connection. */
    public void reset() {
        shape = SoftCursorShape.ARROW;
        hiddenUntil = 0;
    }

    public void expire(long now) {
        if (hiddenUntil != 0 && now >= hiddenUntil) {
            reset();
        }
    }

    public SoftCursorShape getShape() {
        return shape;
    }

    public boolean isVisible() {
        return hiddenUntil == 0;
    }

    public long getHiddenUntil() {
        return hiddenUntil;
    }
}
