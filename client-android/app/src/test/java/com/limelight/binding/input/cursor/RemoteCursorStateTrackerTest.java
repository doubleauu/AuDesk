package com.limelight.binding.input.cursor;

import org.junit.Test;

import static org.junit.Assert.*;

public class RemoteCursorStateTrackerTest {
    private final RemoteCursorStateTracker tracker = new RemoteCursorStateTracker();

    @Test
    public void mapsEveryStandardShapeAndKeepsUnknownVisible() {
        long seq = 0;
        for (SoftCursorShape shape : SoftCursorShape.values()) {
            assertTrue(tracker.accept(1, ++seq, true, shape.windowsCursorId, 0, 0));
            assertSame(shape, tracker.getShape());
            assertTrue(tracker.isVisible());
        }
        assertTrue(tracker.accept(1, ++seq, false, 0, 0, 0));
        assertDefault();
        assertTrue(tracker.accept(1, ++seq, false, 32647, 0, 0));
        assertDefault();
    }

    @Test
    public void rejectsReplayAcrossPresentationResetAndGenerationChange() {
        assertFalse(tracker.accept(0, 1, false, 32649, 0, 0));
        assertFalse(tracker.accept(1, 0, false, 32649, 0, 0));
        assertTrue(tracker.accept(1, 300, true, 32513, 0, 0));
        tracker.reset();
        assertFalse(tracker.accept(1, 300, false, 32649, 0, 0));
        assertDefault();
        assertTrue(tracker.accept(2, 1, true, 32649, 0, 0));
        assertFalse(tracker.accept(1, 301, false, 32513, 0, 0));
        assertFalse(tracker.accept(2, 1, false, 32513, 0, 0));
        assertSame(SoftCursorShape.HAND, tracker.getShape());
    }

    @Test
    public void hiddenIsShortLivedAndAStaleQueuedSnapshotCannotHide() {
        long receivedAt = 9000;
        long expires = receivedAt + RemoteCursorStateTracker.HIDDEN_TIMEOUT_MS;
        assertTrue(tracker.accept(2, 1, false, 32649, receivedAt, receivedAt + 500));
        assertFalse(tracker.isVisible());
        assertEquals(expires, tracker.getHiddenUntil());
        tracker.expire(expires - 1);
        assertFalse(tracker.isVisible());
        tracker.expire(expires);
        assertDefault();
        assertTrue(tracker.accept(2, 2, false, 32649, receivedAt, expires));
        assertDefault();
    }

    @Test
    public void relayHiddenSnapshotAlwaysFallsBackToVisibleArrow() {
        assertTrue(tracker.accept("epoch-1", 1, 1, true, 32513, 1000, 1000, false));
        assertSame(SoftCursorShape.IBEAM, tracker.getShape());
        assertTrue(tracker.isVisible());

        // Relay transport sets allowHide=false so hidden snapshots render as visible arrow.
        assertTrue(tracker.accept("epoch-1", 1, 2, false, 32649, 1050, 1050, false));
        assertDefault();

        // Same epoch still enforces monotonic replay boundary.
        assertFalse(tracker.accept("epoch-1", 1, 2, true, 32649, 1060, 1060, false));
        assertDefault();

        // New sourceEpoch resets monotonic boundary after control-plane restart or re-grant.
        assertTrue(tracker.accept("epoch-2", 1, 1, true, 32649, 1100, 1100, false));
        assertSame(SoftCursorShape.HAND, tracker.getShape());
        assertTrue(tracker.isVisible());

        // Explicit resync after transient fallback allows re-presenting the same validated position,
        // while strictly older snapshots remain rejected.
        tracker.reset();
        assertDefault();
        assertFalse(tracker.accept("epoch-2", 1, 1, true, 32649, 1150, 1150, false, false));
        assertTrue(tracker.accept("epoch-2", 1, 1, true, 32649, 1160, 1160, false, true));
        assertSame(SoftCursorShape.HAND, tracker.getShape());
        assertTrue(tracker.accept("epoch-2", 1, 2, true, 32513, 1170, 1170, false, false));
        assertFalse(tracker.accept("epoch-2", 1, 1, true, 32649, 1180, 1180, false, true));
        assertSame(SoftCursorShape.IBEAM, tracker.getShape());
    }

    private void assertDefault() {
        assertSame(SoftCursorShape.ARROW, tracker.getShape());
        assertTrue(tracker.isVisible());
        assertEquals(0, tracker.getHiddenUntil());
    }
}
