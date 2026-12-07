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

    private void assertDefault() {
        assertSame(SoftCursorShape.ARROW, tracker.getShape());
        assertTrue(tracker.isVisible());
        assertEquals(0, tracker.getHiddenUntil());
    }
}
