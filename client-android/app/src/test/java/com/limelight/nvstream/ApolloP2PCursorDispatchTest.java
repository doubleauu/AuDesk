package com.limelight.nvstream;

import android.os.Handler;
import android.os.Looper;

import org.junit.Test;
import org.junit.runner.RunWith;
import org.robolectric.RobolectricTestRunner;
import org.robolectric.annotation.Config;

import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;

import static org.junit.Assert.*;
import static org.robolectric.Shadows.shadowOf;

@RunWith(RobolectricTestRunner.class)
@Config(sdk = 33)
public class ApolloP2PCursorDispatchTest {
    public interface NativeListener {
        void onCursorSnapshot(long generation, long seq, boolean visible, int shapeId);
        void onCursorClosed();
    }

    private final List<String> events = new ArrayList<>();
    private final ApolloP2P.CursorDispatch dispatch = new ApolloP2P.CursorDispatch(
            new Handler(Looper.getMainLooper()), new ApolloP2P.CursorListener() {
        @Override
        public void onSnapshot(long generation, long seq, boolean visible, int shapeId, long receivedAt) {
            assertSame(Looper.getMainLooper(), Looper.myLooper());
            events.add(generation + "/" + seq + "/" + visible + "/" + shapeId);
        }

        @Override
        public void onUnavailable() {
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
        assertEquals(Arrays.asList("closed"), events);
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
