package com.limelight.binding.input.cursor;

import com.limelight.binding.input.touchpad.MouseButtonLedger;
import org.junit.Before;
import org.junit.Test;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;
import static com.limelight.binding.input.cursor.CapturedTouchpadEngine.*;
import static org.junit.Assert.*;

/**
 * Deterministic replay tests modeled directly on Xiaomi Pad 6S Pro (HyperOS SDK 36)
 * captured SOURCE_TOUCHPAD event sequences.
 */
public class CapturedTouchpadEngineTest {
    private List<String> buttons;
    private List<float[]> moves;
    private List<short[]> scrolls;
    private MouseButtonLedger ledger;
    private CapturedTouchpadEngine engine;
    private int dragStarts;

    @Before
    public void setUp() {
        buttons = new ArrayList<>();
        moves = new ArrayList<>();
        scrolls = new ArrayList<>();
        ledger = new MouseButtonLedger((b, down) -> buttons.add(b + (down ? "D" : "U")));
        configure(true, true, false);
    }

    private void configure(boolean natural, boolean reverseVertical, boolean swapAxis) {
        engine = new CapturedTouchpadEngine(
                ledger,
                Integer.valueOf(13),
                new CapturedTouchpadEngine.Output() {
                    @Override public void moveCursor(float dx, float dy) { moves.add(new float[]{dx, dy}); }
                    @Override public void scroll(short h, short v) { scrolls.add(new short[]{h, v}); }
                    @Override public void dragStarted() { dragStarts++; }
                },
                1f, 1f, 0.22f, 0.28f, natural, reverseVertical, swapAxis, 250L);
    }

    private CapturedTouchpadEngine.Sample s(int action, long time, int pointers, float cx, float cy, float dx, float dy) {
        CapturedTouchpadEngine.Sample sample = new CapturedTouchpadEngine.Sample();
        sample.action = action;
        sample.eventTime = time;
        sample.pointers = pointers;
        sample.centroidX = cx;
        sample.centroidY = cy;
        sample.dx = dx;
        sample.dy = dy;
        return sample;
    }

    @Test
    public void singleFingerMoveDrivesVirtualCursorWithoutSyntheticTap() {
        engine.process(s(CapturedTouchpadEngine.DOWN, 1000, 1, 1371, 1113, 0, 0));
        engine.process(s(CapturedTouchpadEngine.MOVE, 1008, 1, 1479, 983, 108, -130));
        engine.process(s(CapturedTouchpadEngine.MOVE, 1016, 1, 1517, 948, 38, -35));
        engine.process(s(CapturedTouchpadEngine.UP, 1040, 1, 1517, 948, 0, 0));

        assertEquals(2, moves.size());
        assertTrue(moves.get(0)[0] > 108f);
        assertTrue(moves.get(0)[1] < -130f);
        assertTrue(moves.get(1)[0] > 0f);
        assertTrue(moves.get(1)[1] < 0f);
        assertTrue(buttons.isEmpty());
        assertTrue(scrolls.isEmpty());
    }

    @Test
    public void singleFingerTapProducesLeftClickOnly() {
        engine.process(s(CapturedTouchpadEngine.DOWN, 2000, 1, 1500, 1000, 0, 0));
        engine.process(s(CapturedTouchpadEngine.MOVE, 2020, 1, 1501, 1001, 1, 1));
        engine.process(s(CapturedTouchpadEngine.UP, 2060, 1, 1505, 1004, 0, 0));

        assertEquals(Arrays.asList("1D", "1U"), buttons);
        assertTrue(moves.isEmpty());
        assertTrue(scrolls.isEmpty());
    }

    @Test
    public void twoFingerTapProducesRightClickWithoutMovingCursor() {
        engine.process(s(CapturedTouchpadEngine.DOWN, 3000, 1, 1700, 900, 0, 0));
        engine.process(s(CapturedTouchpadEngine.POINTER_DOWN, 3008, 2, 1470, 1070, 0, 0));
        engine.process(s(CapturedTouchpadEngine.MOVE, 3030, 2, 1472, 1068, 2, -2));
        engine.process(s(CapturedTouchpadEngine.POINTER_UP, 3060, 2, 1472, 1068, 0, 0));
        engine.process(s(CapturedTouchpadEngine.UP, 3070, 1, 1400, 1000, 0, 0));

        assertEquals(Arrays.asList("3D", "3U"), buttons);
        assertTrue(moves.isEmpty());
        assertTrue(scrolls.isEmpty());
    }

    @Test
    public void twoFingerSwipeScrollsAndSuppressesTrailingSingleFingerJitter() {
        // Exact Xiaomi Pad 6S Pro 2-finger upward scroll sequence (ry < 0)
        engine.process(s(CapturedTouchpadEngine.DOWN, 4000, 1, 1701, 917, 0, 0));
        engine.process(s(CapturedTouchpadEngine.POINTER_DOWN, 4000, 2, 1473, 1075, 0, 0));
        engine.process(s(CapturedTouchpadEngine.MOVE, 4008, 2, 1474, 1012, 1, -63));
        engine.process(s(CapturedTouchpadEngine.MOVE, 4016, 2, 1479, 919, 5, -93));
        engine.process(s(CapturedTouchpadEngine.POINTER_UP, 4024, 2, 1619, 321, 0, 0));
        // Trailing 1-finger move after lifting first finger MUST NOT move cursor
        engine.process(s(CapturedTouchpadEngine.MOVE, 4028, 1, 1401, 388, 12, -15));
        engine.process(s(CapturedTouchpadEngine.UP, 4032, 1, 1401, 388, 0, 0));

        assertTrue(moves.isEmpty());
        assertTrue(buttons.isEmpty());
        assertFalse(scrolls.isEmpty());
        for (short[] scroll : scrolls) {
            assertEquals(0, scroll[0]);
            // HyperOS natural scroll is already applied in Android's native gesture axes.
            assertTrue(scroll[1] < 0);
        }
    }

    @Test
    public void physicalClickAndDragHoldsLeftButtonAndSuppressesSyntheticTap() {
        engine.process(s(CapturedTouchpadEngine.DOWN, 5000, 1, 1500, 1356, 0, 0));

        CapturedTouchpadEngine.Sample press = s(CapturedTouchpadEngine.BUTTON_PRESS, 5020, 1, 1500, 1356, 0, 0);
        press.buttons = CapturedTouchpadEngine.PRIMARY;
        press.actionButton = CapturedTouchpadEngine.PRIMARY;
        engine.process(press);

        CapturedTouchpadEngine.Sample drag = s(CapturedTouchpadEngine.MOVE, 5040, 1, 1520, 1340, 20, -16);
        drag.buttons = CapturedTouchpadEngine.PRIMARY;
        engine.process(drag);

        CapturedTouchpadEngine.Sample release = s(CapturedTouchpadEngine.BUTTON_RELEASE, 5080, 1, 1520, 1340, 0, 0);
        release.buttons = 0;
        release.actionButton = CapturedTouchpadEngine.PRIMARY;
        engine.process(release);

        engine.process(s(CapturedTouchpadEngine.UP, 5100, 1, 1520, 1340, 0, 0));

        assertEquals(Arrays.asList("1D", "1U"), buttons);
        assertEquals(1, moves.size());
        assertTrue(moves.get(0)[0] > 0f);
        assertTrue(moves.get(0)[1] < 0f);
    }

    @Test
    public void twoFingerPhysicalPressMapsToRightClick() {
        engine.process(s(CapturedTouchpadEngine.DOWN, 6000, 1, 1500, 1000, 0, 0));
        engine.process(s(CapturedTouchpadEngine.POINTER_DOWN, 6005, 2, 1500, 1000, 0, 0));

        CapturedTouchpadEngine.Sample press = s(CapturedTouchpadEngine.BUTTON_PRESS, 6015, 2, 1500, 1000, 0, 0);
        press.buttons = CapturedTouchpadEngine.PRIMARY;
        press.actionButton = CapturedTouchpadEngine.PRIMARY;
        engine.process(press);

        // Keep the right-button interpretation through a change in finger count.
        CapturedTouchpadEngine.Sample lift = s(POINTER_UP, 6040, 2, 1500, 1000, 0, 0);
        lift.buttons = PRIMARY;
        engine.process(lift);
        CapturedTouchpadEngine.Sample held = s(MOVE, 6048, 1, 1504, 1000, 4, 0);
        held.buttons = PRIMARY;
        engine.process(held);
        assertEquals(Arrays.asList("3D"), buttons);
        assertTrue(moves.isEmpty());
        CapturedTouchpadEngine.Sample release = s(CapturedTouchpadEngine.BUTTON_RELEASE, 6060, 1, 1500, 1000, 0, 0);
        release.buttons = 0;
        release.actionButton = CapturedTouchpadEngine.PRIMARY;
        engine.process(release);

        engine.process(s(CapturedTouchpadEngine.UP, 6080, 1, 1500, 1000, 0, 0));

        assertEquals(Arrays.asList("3D", "3U"), buttons);
    }

    private void beginTwoFingerGesture() {
        engine.process(s(DOWN, 1000, 1, 1500, 1000, 0, 0));
        engine.process(s(POINTER_DOWN, 1008, 2, 1400, 900, 0, 0));
    }

    @Test
    public void scrollSignsMatchNativeGestureAxesForAllNaturalAndReverseCombinations() {
        for (boolean natural : new boolean[]{true, false}) {
            for (boolean reverse : new boolean[]{true, false}) {
                configure(natural, reverse, false);
                scrolls.clear();
                beginTwoFingerGesture();
                // Definite diagonal: raw down/right. Centroid motion drives both axes.
                engine.process(s(MOVE, 1016, 2, 1440, 940, 0, 0));
                assertEquals(1, scrolls.size());
                assertEquals(natural ? 1 : -1, Integer.signum(scrolls.get(0)[0]));
                assertEquals(natural == reverse ? 1 : -1, Integer.signum(scrolls.get(0)[1]));
            }
        }
    }

    @Test
    public void locksVerticalWithDriftAndKeepsLockThroughAnOffAxisFrame() {
        beginTwoFingerGesture();
        engine.process(s(MOVE, 1016, 2, 1410, 940, 0, 0));
        engine.process(s(MOVE, 1024, 2, 1424, 964, 0, 0));
        engine.process(s(MOVE, 1032, 2, 1460, 965, 0, 0));
        assertTrue(scrolls.size() >= 2);
        for (short[] scroll : scrolls) assertEquals(0, scroll[0]);
    }

    @Test
    public void locksHorizontalWithDriftAndAppliesAxisSwapBeforeLock() {
        beginTwoFingerGesture();
        engine.process(s(MOVE, 1016, 2, 1445, 914, 0, 0));
        engine.process(s(MOVE, 1024, 2, 1472, 929, 0, 0));
        assertEquals(2, scrolls.size());
        for (short[] scroll : scrolls) {
            assertTrue(scroll[0] > 0);
            assertEquals(0, scroll[1]);
        }

        configure(true, true, true);
        scrolls.clear();
        beginTwoFingerGesture();
        engine.process(s(MOVE, 1016, 2, 1445, 914, 0, 0));
        assertEquals(0, scrolls.get(0)[0]);
        assertTrue(scrolls.get(0)[1] > 0);
    }

    @Test
    public void slowScrollingCarriesFractionsAndReversalDropsOldRemainder() {
        beginTwoFingerGesture();
        engine.process(s(MOVE, 1016, 2, 1400, 918, 0, 0));
        assertTrue(scrolls.isEmpty());
        for (int i = 1; i <= 10; i++) {
            engine.process(s(MOVE, 1016 + 8L * i, 2, 1400, 918 + i, 0, 0));
        }
        assertFalse(scrolls.isEmpty());
        for (short[] scroll : scrolls) assertArrayEquals(new short[]{0, 1}, scroll);
        scrolls.clear();
        engine.process(s(MOVE, 1104, 2, 1400, 922, 0, 0));
        assertEquals(1, scrolls.size());
        assertTrue(scrolls.get(0)[1] < 0);
        engine.process(s(MOVE, 1112, 2, 1400, 922, 0, 0));
        engine.process(s(POINTER_UP, 1120, 2, 1510, 1050, 0, 0));
        engine.process(s(MOVE, 1128, 1, 1500, 1000, -10, -50));
        engine.process(s(POINTER_DOWN, 1136, 2, 1420, 940, 0, 0));
        engine.process(s(MOVE, 1144, 2, 1480, 970, 0, 0));
        engine.process(s(UP, 1152, 1, 1450, 900, 0, 0));
        assertEquals(1, scrolls.size());
        assertTrue(moves.isEmpty());
        assertTrue(buttons.isEmpty());
    }

    @Test
    public void opposedFingersAndThreeFingerInterruptionsDoNotGenerateScrollOrClicks() {
        beginTwoFingerGesture();
        Sample pinch = s(MOVE, 1016, 2, 1423, 900, 0, 0);
        pinch.spanX = 110f;
        engine.process(pinch);
        engine.process(s(POINTER_UP, 1024, 2, 1423, 900, 0, 0));
        engine.process(s(UP, 1032, 1, 1500, 900, 0, 0));
        assertTrue(scrolls.isEmpty());
        assertTrue(buttons.isEmpty());

        beginTwoFingerGesture();
        engine.process(s(MOVE, 1016, 2, 1400, 960, 0, 0));
        assertEquals(1, scrolls.size());
        engine.process(s(POINTER_DOWN, 1024, 3, 1400, 960, 0, 0));
        engine.process(s(POINTER_UP, 1032, 3, 1400, 960, 0, 0));
        engine.process(s(MOVE, 1040, 2, 1400, 1030, 0, 0));
        engine.process(s(UP, 1048, 1, 1400, 1030, 0, 0));
        assertEquals(1, scrolls.size());
        assertTrue(buttons.isEmpty());
    }

    @Test
    public void staggeredSwipeStartsWhenTheSecondFingerBeginsMovingWithTheFirst() {
        // Second captured HyperOS swipe: pointer 0 is stationary for 75 ms.
        engine.process(s(DOWN, 1000, 1, 1181, 1205, 0, 0));
        twoContacts(POINTER_DOWN, 1008, 1181, 1205, 1557, 1487);
        twoContacts(MOVE, 1058, 1181, 1205, 1554, 1469);
        twoContacts(MOVE, 1067, 1181, 1205, 1554, 1448);
        twoContacts(MOVE, 1075, 1181, 1205, 1551, 1416);
        twoContacts(MOVE, 1083, 1181, 1205, 1545, 1376);
        assertTrue(scrolls.isEmpty());

        twoContacts(MOVE, 1091, 1174, 1180, 1536, 1335);
        twoContacts(MOVE, 1100, 1160, 1138, 1524, 1291);
        assertEquals(2, scrolls.size());
        for (short[] scroll : scrolls) {
            assertEquals(0, scroll[0]);
            assertTrue(scroll[1] < 0);
        }
        twoContacts(POINTER_UP, 1108, 1160, 1138, 1524, 1291);
        engine.process(s(UP, 1116, 1, 1524, 1291, 0, 0));
        assertTrue(buttons.isEmpty());
        assertTrue(moves.isEmpty());
    }

    private void twoContacts(int action, long time, float x0, float y0, float x1, float y1) {
        Sample sample = s(action, time, 2, (x0 + x1) / 2f, (y0 + y1) / 2f, 0, 0);
        sample.spanX = x1 - x0;
        sample.spanY = y1 - y0;
        engine.process(sample);
    }

    @Test
    public void pointerGainUsesSampleTimeAndPreservesSubpixelPrecision() {
        engine.process(s(DOWN, 1000, 1, 100, 100, 0, 0));
        engine.process(s(MOVE, 1032, 1, 148, 100, 48, 0));
        float slow = moves.get(0)[0];
        engine.process(s(UP, 1040, 1, 148, 100, 0, 0));
        engine.process(s(DOWN, 1050, 1, 100, 100, 0, 0));
        engine.process(s(MOVE, 1054, 1, 148, 100, 48, 0));
        assertTrue(moves.get(1)[0] > 2 * slow);

        engine.process(s(UP, 1060, 1, 148, 100, 0, 0));
        moves.clear();
        engine.process(s(DOWN, 1070, 1, 100, 100, 0, 0));
        engine.process(s(MOVE, 1078, 1, 101, 100, 1, 0));
        engine.process(s(MOVE, 1086, 1, 100, 100, -1, 0));
        assertTrue(moves.isEmpty());
        for (int i = 1; i <= 5; i++) {
            engine.process(s(MOVE, 1086 + 8L * i, 1, 100 + i, 100, 1, 0));
        }
        assertEquals(3, moves.size());
        assertEquals(0.225f, moves.get(0)[0], 0.001f);
        assertEquals(0.45f, moves.get(1)[0], 0.001f);
        engine.process(s(UP, 1134, 1, 119, 118, 14, 18));
        assertEquals(3, moves.size());
    }

    @Test
    public void holdDragStartsOnMovementAndHandsOffToPhysicalLeftWithoutGlitch() {
        engine.process(s(DOWN, 1000, 1, 100, 100, 0, 0));
        engine.process(s(MOVE, 1250, 1, 101, 100, 1, 0));
        assertTrue(buttons.isEmpty());
        engine.process(s(MOVE, 1260, 1, 115, 100, 14, 0));
        assertEquals(Arrays.asList("1D"), buttons);
        assertEquals(1, dragStarts);
        assertEquals(1, moves.size());
        Sample press = s(BUTTON_PRESS, 1268, 1, 115, 100, 0, 0);
        press.actionButton = PRIMARY;
        engine.process(press);
        assertEquals(Arrays.asList("1D"), buttons);
        engine.process(s(CANCEL, 1270, 1, 115, 100, 0, 0));
        assertTrue(ledger.isDown(1));
        Sample release = s(BUTTON_RELEASE, 1274, 1, 115, 100, 0, 0);
        release.actionButton = PRIMARY;
        release.cancelled = true;
        engine.process(release);
        assertEquals(Arrays.asList("1D", "1U"), buttons);
    }

    @Test
    public void holdDragReleasesOnLiftAndAnOrdinaryDoubleTapHasNoDelay() {
        engine.process(s(DOWN, 1000, 1, 100, 100, 0, 0));
        engine.process(s(UP, 1040, 1, 100, 100, 0, 0));
        assertEquals(Arrays.asList("1D", "1U"), buttons);
        engine.process(s(DOWN, 1090, 1, 100, 100, 0, 0));
        engine.process(s(UP, 1130, 1, 100, 100, 0, 0));
        assertEquals(Arrays.asList("1D", "1U", "1D", "1U"), buttons);

        engine.process(s(DOWN, 1500, 1, 100, 100, 0, 0));
        engine.process(s(MOVE, 1760, 1, 120, 100, 20, 0));
        assertTrue(ledger.isDown(1));
        engine.process(s(UP, 1800, 1, 120, 100, 0, 0));
        assertEquals(Arrays.asList("1D", "1U", "1D", "1U", "1D", "1U"), buttons);
    }

    @Test
    public void touchpadResetAndSyntheticTapCannotReleaseTheExternalMouse() {
        Object mouse = Integer.valueOf(125);
        ledger.setButton(mouse, 1, true);
        engine.process(s(DOWN, 1000, 1, 100, 100, 0, 0));
        engine.process(s(UP, 1050, 1, 100, 100, 0, 0));
        Sample press = s(BUTTON_PRESS, 1060, 1, 100, 100, 0, 0);
        press.actionButton = PRIMARY;
        engine.process(press);
        engine.resetAll();
        assertEquals(Arrays.asList("1D"), buttons);
        assertTrue(ledger.isDown(1));
        ledger.clearOwner(mouse);
        engine.process(s(MOVE, 1070, 1, 100, 100, 0, 0));
        engine.process(s(UP, 1100, 1, 100, 100, 0, 0));
        assertEquals(Arrays.asList("1D", "1U"), buttons);
    }

    @Test
    public void externalMouseInterruptsPendingTapWithoutDisablingTouchpadScroll() {
        engine.process(s(DOWN, 1000, 1, 100, 100, 0, 0));
        engine.interruptTap();
        engine.process(s(UP, 1060, 1, 100, 100, 0, 0));
        assertTrue(buttons.isEmpty());

        beginTwoFingerGesture();
        engine.interruptTap();
        engine.process(s(MOVE, 1016, 2, 1403, 943, 0, 0));
        assertFalse(scrolls.isEmpty());
    }

    @Test
    public void fastTwoFingerSwipeAcceleratesStronglyOverSlowScroll() {
        configure(true, true, false);
        // Slow 2-finger vertical scroll: 8 units per 8ms (speed = 1.0 units/ms)
        beginTwoFingerGesture();
        engine.process(s(MOVE, 1016, 2, 1400, 920, 0, 0)); // unlock axis
        scrolls.clear();
        for (int i = 1; i <= 8; i++) {
            engine.process(s(MOVE, 1016 + 8L * i, 2, 1400, 920 + 8 * i, 0, 0));
        }
        int slowTotal = 0;
        for (short[] sc : scrolls) slowTotal += Math.abs(sc[1]);
        engine.resetAll();

        // Fast 2-finger vertical scroll over the EXACT SAME total distance (64 units in 8ms = 8 units/ms)
        scrolls.clear();
        beginTwoFingerGesture();
        engine.process(s(MOVE, 1016, 2, 1400, 920, 0, 0)); // unlock axis
        scrolls.clear();
        engine.process(s(MOVE, 1024, 2, 1400, 984, 0, 0));
        int fastTotal = 0;
        for (short[] sc : scrolls) fastTotal += Math.abs(sc[1]);

        assertTrue("Expected fastTotal (" + fastTotal + ") > 2.5 * slowTotal (" + slowTotal + ")",
                fastTotal > slowTotal * 2.5f);
    }

    @Test
    public void unevenFingerSpeedMidScrollDoesNotDropFrameOrStutter() {
        // Modeled directly on Xiaomi Pad 6S Pro log lines 456189434-456189441:
        // finger 0 pauses while finger 1 keeps moving upward.
        engine.process(s(DOWN, 1000, 1, 1701, 917, 0, 0));
        twoContacts(POINTER_DOWN, 1004, 1701, 917, 1246, 1234);
        twoContacts(MOVE, 1012, 1720, 820, 1265, 1130);
        assertEquals(1, scrolls.size());

        // Finger 0 pauses (dp0=0), finger 1 keeps sliding up -94 units (dp1=(10,-94))
        twoContacts(MOVE, 1020, 1720, 820, 1275, 1036);
        assertEquals(2, scrolls.size());
        assertEquals(0, scrolls.get(1)[0]);
        assertTrue(scrolls.get(1)[1] < 0);
    }

    @Test
    public void fastSwipeStartsKineticMomentumFlingThatBrakesInstantlyOnTouch() {
        final int[] flingStarts = {0};
        engine = new CapturedTouchpadEngine(
                ledger,
                Integer.valueOf(13),
                new CapturedTouchpadEngine.Output() {
                    @Override public void moveCursor(float dx, float dy) { moves.add(new float[]{dx, dy}); }
                    @Override public void scroll(short h, short v) { scrolls.add(new short[]{h, v}); }
                    @Override public void dragStarted() { dragStarts++; }
                    @Override public void onFlingStarted() { flingStarts[0]++; }
                },
                1f, 1f, 0.36f, 0.48f, true, true, false, 250L);

        beginTwoFingerGesture();
        engine.process(s(MOVE, 1016, 2, 1400, 840, 0, 0));
        engine.process(s(MOVE, 1024, 2, 1400, 740, 0, 0));
        engine.process(s(MOVE, 1032, 2, 1400, 640, 0, 0));
        // Lift first finger, then second finger 6ms later (real HyperOS lift sequence)
        engine.process(s(POINTER_UP, 1038, 2, 1400, 640, 0, 0));
        engine.process(s(UP, 1044, 1, 1400, 640, 0, 0));

        assertEquals(1, flingStarts[0]);
        assertTrue(engine.isFlinging());

        scrolls.clear();
        assertTrue(engine.advanceFling(8.33f));
        assertTrue(engine.advanceFling(8.33f));
        assertEquals(2, scrolls.size());
        // Locked vertical axis only, strictly decaying
        assertEquals(0, scrolls.get(0)[0]);
        assertEquals(0, scrolls.get(1)[0]);
        assertTrue(scrolls.get(0)[1] < 0);
        assertTrue(Math.abs(scrolls.get(1)[1]) <= Math.abs(scrolls.get(0)[1]));

        // Touching down immediately brakes kinetic glide
        engine.process(s(DOWN, 1100, 1, 1400, 900, 0, 0));
        assertFalse(engine.isFlinging());
        scrolls.clear();
        assertFalse(engine.advanceFling(8.33f));
        assertTrue(scrolls.isEmpty());
    }

    @Test
    public void pausedSlowScrollDoesNotTriggerMomentumFling() {
        beginTwoFingerGesture();
        engine.process(s(MOVE, 1016, 2, 1400, 930, 0, 0));
        engine.process(s(MOVE, 1024, 2, 1400, 936, 0, 0));
        // Hold fingers still for 120ms before lifting
        engine.process(s(POINTER_UP, 1144, 2, 1400, 936, 0, 0));
        engine.process(s(UP, 1150, 1, 1400, 936, 0, 0));
        assertFalse(engine.isFlinging());
    }
}
