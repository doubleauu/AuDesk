package com.limelight.binding.input.cursor;

/** Reduces remote cursor snapshots for a single connection/source on the UI thread. */
public final class RemoteCursorStateTracker {
    static final long HIDDEN_TIMEOUT_MS = 1200;

    private String sourceEpoch;
    private long generation;
    private long seq;
    private SoftCursorShape shape = SoftCursorShape.ARROW;
    private long hiddenUntil;

    public boolean accept(long generation, long seq, boolean visible, int shapeId,
                          long receivedAt, long now) {
        return accept(null, generation, seq, visible, shapeId, receivedAt, now, true, false);
    }

    public boolean accept(String sourceEpoch, long generation, long seq, boolean visible, int shapeId,
                          long receivedAt, long now, boolean allowHide) {
        return accept(sourceEpoch, generation, seq, visible, shapeId, receivedAt, now, allowHide, false);
    }

    public boolean accept(String sourceEpoch, long generation, long seq, boolean visible, int shapeId,
                          long receivedAt, long now, boolean allowHide, boolean allowSamePosition) {
        if (generation <= 0 || seq <= 0) {
            return false;
        }
        if (sourceEpoch != null && !sourceEpoch.equals(this.sourceEpoch)) {
            this.sourceEpoch = sourceEpoch;
            this.generation = 0;
            this.seq = 0;
        }
        boolean older = generation < this.generation || (generation == this.generation && seq < this.seq);
        boolean same = generation == this.generation && seq == this.seq;
        if (older || (same && !allowSamePosition)) {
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
        } else if (allowHide && now < receivedAt + HIDDEN_TIMEOUT_MS) {
            shape = standard;
            hiddenUntil = receivedAt + HIDDEN_TIMEOUT_MS;
        } else {
            reset();
        }
        return true;
    }

    /** Clear presentation while retaining the replay boundary for this connection/epoch. */
    public void reset() {
        shape = SoftCursorShape.ARROW;
        hiddenUntil = 0;
    }

    /** Reset presentation and monotonic replay boundary when switching transport sources. */
    public void resetSource() {
        sourceEpoch = null;
        generation = 0;
        seq = 0;
        reset();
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
