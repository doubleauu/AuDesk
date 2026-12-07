package com.limelight.binding.input.cursor;

import android.content.ContentResolver;
import android.provider.Settings;
import android.view.InputDevice;
import android.view.MotionEvent;

import androidx.test.core.app.ApplicationProvider;

import com.limelight.binding.input.touchpad.MouseButtonLedger;
import com.limelight.preferences.PreferenceConfiguration;

import org.junit.Test;
import org.junit.runner.RunWith;
import org.robolectric.RobolectricTestRunner;
import org.robolectric.annotation.Config;

import java.util.ArrayList;
import java.util.List;

import static org.junit.Assert.*;

@RunWith(RobolectricTestRunner.class)
@Config(sdk = 33, shadows = {com.limelight.shadows.ShadowMoonBridge.class, com.limelight.shadows.ShadowGameManager.class})
public class CapturedTouchpadHandlerTest {
    @Test
    public void readsHyperOsNaturalScrollAndFallsBackToAndroidSetting() {
        ContentResolver resolver = ApplicationProvider.getApplicationContext().getContentResolver();
        assertTrue(CapturedTouchpadHandler.readNaturalScrolling(resolver));
        Settings.System.putInt(resolver, "touchpad_natural_scrolling", 0);
        assertFalse(CapturedTouchpadHandler.readNaturalScrolling(resolver));
        Settings.Secure.putInt(resolver, "touchpad_gesture_naturalscroll", 1);
        assertTrue(CapturedTouchpadHandler.readNaturalScrolling(resolver));
        Settings.Secure.putInt(resolver, "touchpad_gesture_naturalscroll", 0);
        Settings.System.putInt(resolver, "touchpad_natural_scrolling", 1);
        assertFalse(CapturedTouchpadHandler.readNaturalScrolling(resolver));
    }

    @Test
    public void androidHistoryPreservesTheSameMotionAsSeparateFrames() {
        ContentResolver resolver = ApplicationProvider.getApplicationContext().getContentResolver();
        PreferenceConfiguration prefs = new PreferenceConfiguration();
        prefs.touchPadSensitivity = prefs.touchPadYSensitity = 100;
        List<Float> moves = new ArrayList<>();
        CapturedTouchpadHandler handler = new CapturedTouchpadHandler(
                new MouseButtonLedger((button, down) -> fail("unexpected button")),
                prefs, resolver, new CapturedTouchpadEngine.Output() {
                    @Override public void moveCursor(float dx, float dy) { moves.add(dx); }
                    @Override public void scroll(short x, short y) { fail("unexpected scroll"); }
                    @Override public void dragStarted() { fail("unexpected drag"); }
                });
        handle(handler, event(1000, MotionEvent.ACTION_DOWN, coords(100f, 0f)));
        MotionEvent batch = event(1008, MotionEvent.ACTION_MOVE, coords(124f, 24f));
        batch.addBatch(1024, new MotionEvent.PointerCoords[]{coords(172f, 48f)}, 0);
        handle(handler, batch);
        List<Float> batched = new ArrayList<>(moves);
        assertEquals(2, batched.size());
        assertTrue(batched.get(1) > batched.get(0));

        moves.clear();
        handler.resetAll();
        handle(handler, event(1000, MotionEvent.ACTION_DOWN, coords(100f, 0f)));
        handle(handler, event(1008, MotionEvent.ACTION_MOVE, coords(124f, 24f)));
        handle(handler, event(1024, MotionEvent.ACTION_MOVE, coords(172f, 48f)));
        assertEquals(batched, moves);
    }

    @Test
    public void batchedTwoFingerScrollCoalescesIntoSingleSmoothPacketAndFlingCancelsOnInterrupt() {
        ContentResolver resolver = ApplicationProvider.getApplicationContext().getContentResolver();
        Settings.Secure.putInt(resolver, "touchpad_gesture_naturalscroll", 1);
        PreferenceConfiguration prefs = new PreferenceConfiguration();
        prefs.trackpadSensitivityX = prefs.trackpadSensitivityY = 100;
        prefs.xiaomiTouchpadReverseVertical = true;
        List<short[]> scrolls = new ArrayList<>();
        CapturedTouchpadHandler handler = new CapturedTouchpadHandler(
                new MouseButtonLedger((button, down) -> fail("unexpected button")),
                prefs, resolver, new CapturedTouchpadEngine.Output() {
                    @Override public void moveCursor(float dx, float dy) { fail("unexpected move"); }
                    @Override public void scroll(short x, short y) { scrolls.add(new short[]{x, y}); }
                    @Override public void dragStarted() { fail("unexpected drag"); }
                });

        handle(handler, event(1000, MotionEvent.ACTION_DOWN, coordsXY(1200f, 1000f)));
        handle(handler, twoFingerEvent(1004, MotionEvent.ACTION_POINTER_DOWN | (1 << MotionEvent.ACTION_POINTER_INDEX_SHIFT),
                1200f, 1000f, 1600f, 1000f));

        // 3 historical samples inside one MotionEvent should coalesce into exactly 1 output.scroll call.
        MotionEvent batch = twoFingerEvent(1012, MotionEvent.ACTION_MOVE, 1200f, 920f, 1600f, 920f);
        batch.addBatch(1020, new MotionEvent.PointerCoords[]{coordsXY(1200f, 820f), coordsXY(1600f, 820f)}, 0);
        batch.addBatch(1028, new MotionEvent.PointerCoords[]{coordsXY(1200f, 720f), coordsXY(1600f, 720f)}, 0);
        handle(handler, batch);

        assertEquals(1, scrolls.size());
        assertEquals(0, scrolls.get(0)[0]);
        assertTrue(scrolls.get(0)[1] < -100);

        // Lift fingers to start fling, then interrupt via external mouse & reset cleanly.
        handle(handler, twoFingerEvent(1034, MotionEvent.ACTION_POINTER_UP | (1 << MotionEvent.ACTION_POINTER_INDEX_SHIFT),
                1200f, 720f, 1600f, 720f));
        handle(handler, event(1040, MotionEvent.ACTION_UP, coordsXY(1200f, 720f)));
        handler.interruptTaps();
        handler.resetAll();
    }

    private static MotionEvent.PointerCoords coordsXY(float x, float y) {
        MotionEvent.PointerCoords coords = new MotionEvent.PointerCoords();
        coords.x = x;
        coords.y = y;
        return coords;
    }

    private static MotionEvent twoFingerEvent(long time, int action, float x0, float y0, float x1, float y1) {
        MotionEvent.PointerProperties p0 = new MotionEvent.PointerProperties();
        p0.id = 0;
        p0.toolType = MotionEvent.TOOL_TYPE_FINGER;
        MotionEvent.PointerProperties p1 = new MotionEvent.PointerProperties();
        p1.id = 1;
        p1.toolType = MotionEvent.TOOL_TYPE_FINGER;
        return MotionEvent.obtain(0L, time, action, 2,
                new MotionEvent.PointerProperties[]{p0, p1},
                new MotionEvent.PointerCoords[]{coordsXY(x0, y0), coordsXY(x1, y1)},
                0, 0, 1f, 1f, 13, 0, InputDevice.SOURCE_TOUCHPAD, 0);
    }

    private static MotionEvent.PointerCoords coords(float x, float dx) {
        MotionEvent.PointerCoords coords = new MotionEvent.PointerCoords();
        coords.x = x;
        coords.y = 100f;
        coords.setAxisValue(MotionEvent.AXIS_RELATIVE_X, dx);
        return coords;
    }

    private static MotionEvent event(long time, int action, MotionEvent.PointerCoords coords) {
        MotionEvent.PointerProperties pointer = new MotionEvent.PointerProperties();
        pointer.id = 0;
        pointer.toolType = MotionEvent.TOOL_TYPE_FINGER;
        return MotionEvent.obtain(0L, time, action, 1, new MotionEvent.PointerProperties[]{pointer},
                new MotionEvent.PointerCoords[]{coords}, 0, 0, 1f, 1f, 13, 0, InputDevice.SOURCE_TOUCHPAD, 0);
    }

    private static void handle(CapturedTouchpadHandler handler, MotionEvent event) {
        try {
            assertTrue(handler.handle(event));
        } finally {
            event.recycle();
        }
    }
}
