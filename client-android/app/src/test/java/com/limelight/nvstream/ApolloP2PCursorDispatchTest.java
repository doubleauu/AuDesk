package com.limelight.nvstream;

import android.os.Handler;
import android.os.Looper;

import com.limelight.binding.input.cursor.RemoteCursorSource;
import com.limelight.binding.input.cursor.RemoteCursorStateTracker;
import java.util.concurrent.TimeUnit;
import static org.mockito.Mockito.*;

import org.junit.Test;
import org.junit.runner.RunWith;
import org.robolectric.RobolectricTestRunner;
import org.robolectric.annotation.Config;
import org.robolectric.annotation.ConscryptMode;

import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;

import static org.junit.Assert.*;
import static org.robolectric.Shadows.shadowOf;

@RunWith(RobolectricTestRunner.class)
@Config(sdk = 33)
@ConscryptMode(ConscryptMode.Mode.OFF)
public class ApolloP2PCursorDispatchTest {
    public interface NativeListener {
        void onCursorSnapshot(long generation, long seq, boolean visible, int shapeId);
        void onCursorClosed();
    }

    private final RemoteCursorStateTracker tracker = new RemoteCursorStateTracker();
    private boolean receivedBeforeClose;
    private final List<String> events = new ArrayList<>();
    private final ApolloP2P.CursorDispatch dispatch = new ApolloP2P.CursorDispatch(
            new Handler(Looper.getMainLooper()), new ApolloP2P.CursorListener() {
        @Override
        public void onSnapshot(long generation, long seq, boolean visible, int shapeId, long receivedAt, String epoch, boolean resync) {
            assertTrue(tracker.accept(epoch, generation, seq, visible, shapeId, receivedAt,
                    android.os.SystemClock.uptimeMillis(), true, resync));
            assertSame(Looper.getMainLooper(), Looper.myLooper());
            events.add(generation + "/" + seq + "/" + visible + "/" + shapeId);
        }

        @Override
        public void onUnavailable(boolean receivedSnapshot) {
            receivedBeforeClose = receivedSnapshot;
            events.add("closed");
        }
    });
    private final NativeListener nativeListener = (NativeListener) dispatch.nativeListener(NativeListener.class);

    @Test
    public void nativeWorkerCoalescesLatestSnapshotOnTheMainThread() throws InterruptedException {
        Thread worker = new Thread(() -> {
            nativeListener.onCursorSnapshot(1, 88, true, 32513);
            nativeListener.onCursorSnapshot(2, 1, false, 32649);
            nativeListener.onCursorSnapshot(1, 89, false, 32514);
        });
        worker.start();
        worker.join();
        assertTrue(events.isEmpty());
        shadowOf(Looper.getMainLooper()).idle();
        assertEquals(Arrays.asList("2/1/false/32649"), events);
    }

    @Test
    public void closeDiscardsQueuedStateAndIgnoresLateCallbacks() {
        nativeListener.onCursorSnapshot(1, 1, false, 32649);
        nativeListener.onCursorClosed();
        nativeListener.onCursorSnapshot(1, 2, true, 32513);
        shadowOf(Looper.getMainLooper()).idle();
        assertTrue(receivedBeforeClose);
        assertEquals(Arrays.asList("closed"), events);
    }

    @Test
    public void resumeReplaysSameSnapshotWithoutExtendingHide() {
        dispatch.replay();
        shadowOf(Looper.getMainLooper()).idle();
        assertTrue(events.isEmpty());
        nativeListener.onCursorSnapshot(1, 2, false, 32649);
        shadowOf(Looper.getMainLooper()).idle();
        assertFalse(tracker.isVisible());
        dispatch.discardPending();
        tracker.reset();
        shadowOf(Looper.getMainLooper()).idleFor(1300, TimeUnit.MILLISECONDS);
        nativeListener.onCursorSnapshot(1, 1, true, 32513);
        dispatch.replay();
        shadowOf(Looper.getMainLooper()).idle();
        assertEquals(Arrays.asList("1/2/false/32649", "1/2/false/32649"), events);
        assertTrue(tracker.isVisible());
    }

    @Test
    public void onlyPreviouslyWorkingStreamRetriesAndMenuPausesBackoff() {
        ApolloP2P bridge = mock(ApolloP2P.class);
        ApolloP2P.CursorSource source = new ApolloP2P.CursorSource(bridge);
        Handler handler = new Handler(Looper.getMainLooper());
        source.attach(handler, mock(RemoteCursorSource.Listener.class));
        source.onUnavailable(false);
        shadowOf(Looper.getMainLooper()).idleFor(5, TimeUnit.SECONDS);
        verify(bridge).setCursorListener(handler, source);
        source.onUnavailable(true);
        source.discardPending();
        shadowOf(Looper.getMainLooper()).idleFor(2, TimeUnit.SECONDS);
        verify(bridge).setCursorListener(handler, source);
        source.resume();
        for (int i = 0; i < 3; i++) {
            shadowOf(Looper.getMainLooper()).idleFor(1 << i, TimeUnit.SECONDS);
            verify(bridge, times(i + 2)).setCursorListener(handler, source);
            source.onUnavailable(false);
        }
        shadowOf(Looper.getMainLooper()).idleFor(10, TimeUnit.SECONDS);
        verify(bridge, times(4)).setCursorListener(handler, source);
    }

    @Test
    public void lifecycleBoundaryDiscardsStateAndDetachDropsAllCallbacks() {
        nativeListener.onCursorSnapshot(1, 1, false, 32649);
        dispatch.discardPending();
        shadowOf(Looper.getMainLooper()).idle();
        assertTrue(events.isEmpty());
        nativeListener.onCursorSnapshot(1, 2, true, 32513);
        dispatch.detach();
        nativeListener.onCursorClosed();
        shadowOf(Looper.getMainLooper()).idle();
        assertTrue(events.isEmpty());
    }
}
