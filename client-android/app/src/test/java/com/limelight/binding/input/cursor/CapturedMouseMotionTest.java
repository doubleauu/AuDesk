package com.limelight.binding.input.cursor;

import android.content.ContentResolver;
import android.provider.Settings;
import android.view.InputDevice;
import android.view.MotionEvent;

import org.junit.Test;
import org.junit.runner.RunWith;
import org.robolectric.RobolectricTestRunner;
import org.robolectric.RuntimeEnvironment;
import org.robolectric.annotation.Config;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

@RunWith(RobolectricTestRunner.class)
@Config(sdk = 33)
public class CapturedMouseMotionTest {
    private static final float DENSITY = 2.25f;
    private static final float PIXELS_PER_COUNT = 2.025f;
    private static final float PIXEL_TOLERANCE = 0.001f;
    private static final CursorGeometrySnapshot TABLET = new CursorGeometrySnapshot(
            0f, 0f, 3048f, 2032f, 1f, 1f, 3048, 2032);

    @Test
    public void equalCountsHaveEqualTravelRegardlessOfTimingOrReportCount() {
        VirtualCursorEngine.CursorUpdate fast = replay(1, 8);
        assertEquals(200f * PIXELS_PER_COUNT, fast.overlayX - 1524f, PIXEL_TOLERANCE);
        assertEquals(100f * PIXELS_PER_COUNT, fast.overlayY - 1016f, PIXEL_TOLERANCE);

        assertSamePosition(fast, replay(1, 500));
        for (int intervalMs : new int[]{0, 4, 40, 500}) {
            assertSamePosition(fast, replay(20, intervalMs));
        }
    }

    @Test
    public void calibratedTabletTravelSupportsSmallMovementsAndFullWidthSweeps() {
        VirtualCursorEngine cursor = new VirtualCursorEngine();
        cursor.reanchor(0f, 0.5f);
        VirtualCursorEngine.CursorUpdate small = dispatch(cursor, TABLET,
                100, 200f, 0f, DENSITY, 1f);
        assertEquals(405f, small.overlayX, PIXEL_TOLERANCE);
        assertTrue(small.overlayX >= TABLET.streamWidth / 10f);
        assertTrue(small.overlayX <= TABLET.streamWidth / 6f);

        for (float density : new float[]{2f, DENSITY}) {
            cursor.reanchor(0f, 0.5f);
            VirtualCursorEngine.CursorUpdate sweep = dispatch(cursor, TABLET,
                    100, 1700f, 0f, density, 1f);
            assertEquals(TABLET.streamWidth, sweep.overlayX, 0f);
            assertEquals(TABLET.referenceWidth - 1, sweep.remoteX);
        }
    }

    @Test
    public void visualTravelMatchesAcrossRemoteResolutionsAndAspectRatios() {
        CursorGeometrySnapshot letterboxed = new CursorGeometrySnapshot(
                0f, 159f, 3048f, 1714f, 1f, 1f, 1920, 1080);
        for (CursorGeometrySnapshot geometry : new CursorGeometrySnapshot[]{TABLET, letterboxed}) {
            VirtualCursorEngine cursor = new VirtualCursorEngine();
            VirtualCursorEngine.CursorUpdate before = cursor.currentSnapshot(geometry);
            VirtualCursorEngine.CursorUpdate after = dispatch(cursor, geometry,
                    100, 8f, -4f, DENSITY, 1f);

            assertEquals(8f * PIXELS_PER_COUNT, after.overlayX - before.overlayX, PIXEL_TOLERANCE);
            assertEquals(-4f * PIXELS_PER_COUNT, after.overlayY - before.overlayY, PIXEL_TOLERANCE);
            assertEquals(geometry.referenceWidth, after.referenceWidth);
            assertEquals(geometry.referenceHeight, after.referenceHeight);
        }
    }

    @Test
    public void zoomMaintainsVisualTravelAndDividesRemoteTravelByThree() {
        CursorGeometrySnapshot zoomed = CursorGeometrySnapshot.fromTransformedView(0f, 0f,
                3048f, 2032f, 1524f, 1016f, 3f, 3f, 0f, 0f, 3048f, 2032f, 3048, 2032);
        VirtualCursorEngine cursor = new VirtualCursorEngine();
        VirtualCursorEngine.CursorUpdate before = cursor.currentSnapshot(TABLET);
        VirtualCursorEngine.CursorUpdate normal = dispatch(cursor, TABLET,
                100, 24f, -12f, DENSITY, 1f);
        cursor.reanchor(0.5f, 0.5f);
        VirtualCursorEngine.CursorUpdate zoom = dispatch(cursor, zoomed,
                100, 24f, -12f, DENSITY, 1f);

        assertEquals(normal.overlayX, zoom.overlayX, PIXEL_TOLERANCE);
        assertEquals(normal.overlayY, zoom.overlayY, PIXEL_TOLERANCE);
        assertEquals((normal.normX - before.normX) / 3f, zoom.normX - before.normX, 0.000001f);
        assertEquals((normal.normY - before.normY) / 3f, zoom.normY - before.normY, 0.000001f);
        // The wire format rounds absolute positions to whole remote pixels.
        assertEquals((normal.remoteX - before.remoteX) / 3f, zoom.remoteX - before.remoteX, 1f);
        assertEquals((normal.remoteY - before.remoteY) / 3f, zoom.remoteY - before.remoteY, 1f);
    }

    @Test
    public void cachedSystemSpeedAndUserSensitivityMultiplyTravel() {
        ContentResolver resolver = RuntimeEnvironment.getApplication().getContentResolver();
        PointerSpeedSetting setting = new PointerSpeedSetting(resolver);
        int[] speeds = {-7, 0, 7};
        float[] multipliers = {0.5f, 1f, 2f};
        for (int i = 0; i < speeds.length; i++) {
            Settings.System.putInt(resolver, "pointer_speed", speeds[i]);
            setting.refresh();
            for (int sensitivity : new int[]{25, 100, 150, 300}) {
                VirtualCursorEngine cursor = new VirtualCursorEngine();
                cursor.setSensitivityPercent(sensitivity);
                VirtualCursorEngine.CursorUpdate before = cursor.currentSnapshot(TABLET);
                VirtualCursorEngine.CursorUpdate after = dispatch(cursor, TABLET,
                        100, 12f, -8f, DENSITY, setting.getMultiplier());
                float scale = PIXELS_PER_COUNT * multipliers[i] * sensitivity / 100f;
                assertEquals(12f * scale, after.overlayX - before.overlayX, PIXEL_TOLERANCE);
                assertEquals(-8f * scale, after.overlayY - before.overlayY, PIXEL_TOLERANCE);
            }
        }
    }

    @Test
    public void historicalAndCurrentSamplesProduceOneCombinedPosition() {
        VirtualCursorEngine.CursorUpdate combined = dispatch(new VirtualCursorEngine(), TABLET,
                100, 4.5f, -3.75f, DENSITY, 1f);
        VirtualCursorEngine cursor = new VirtualCursorEngine();
        MotionEvent batch = event(100, 1.25f, -3.5f);
        try {
            batch.addBatch(104, new MotionEvent.PointerCoords[]{coords(3.75f, 0.25f)}, 0);
            batch.addBatch(604, new MotionEvent.PointerCoords[]{coords(-0.5f, -0.5f)}, 0);
            assertEquals(2, batch.getHistorySize());
            VirtualCursorEngine.CursorUpdate update = CapturedMouseMotion.applyEvent(
                    batch, cursor, TABLET, DENSITY, 1f);
            assertTrue(update.moved);
            assertSamePosition(combined, update);
            assertSamePosition(update, cursor.currentSnapshot(TABLET));
        } finally {
            batch.recycle();
        }
    }

    @Test
    public void historicalSamplesPreserveReversalsAtTheEdge() {
        VirtualCursorEngine cursor = new VirtualCursorEngine();
        cursor.reanchor(0.99f, 0.5f);
        assertEquals(1f, dispatch(cursor, TABLET, 100, 29f, 0f, DENSITY, 1f).normX, 0f);
        VirtualCursorEngine.CursorUpdate individual = dispatch(cursor, TABLET,
                104, -8.25f, 2f, DENSITY, 1f);

        cursor.reanchor(0.99f, 0.5f);
        MotionEvent batch = event(100, 29f, 0f);
        try {
            batch.addBatch(104, new MotionEvent.PointerCoords[]{coords(-8.25f, 2f)}, 0);
            VirtualCursorEngine.CursorUpdate batched = CapturedMouseMotion.applyEvent(
                    batch, cursor, TABLET, DENSITY, 1f);
            assertEquals(3048f - 8.25f * PIXELS_PER_COUNT, batched.overlayX, PIXEL_TOLERANCE);
            assertSamePosition(individual, batched);
        } finally {
            batch.recycle();
        }
    }

    @Test
    public void ignoresNonFiniteAxesIndependentlyInHistoryAndCurrentSample() {
        VirtualCursorEngine cursor = new VirtualCursorEngine();
        VirtualCursorEngine.CursorUpdate before = cursor.currentSnapshot(TABLET);
        VirtualCursorEngine.CursorUpdate invalid = dispatch(cursor, TABLET,
                90, Float.NEGATIVE_INFINITY, Float.NaN, DENSITY, 1f);
        assertFalse(invalid.moved);
        assertFalse(cursor.isAnchored());
        assertSamePosition(before, invalid);

        MotionEvent batch = event(100, Float.NaN, -3.5f);
        try {
            batch.addBatch(104, new MotionEvent.PointerCoords[]{coords(1.25f, Float.NEGATIVE_INFINITY)}, 0);
            batch.addBatch(108, new MotionEvent.PointerCoords[]{coords(Float.POSITIVE_INFINITY, 0.5f)}, 0);
            VirtualCursorEngine.CursorUpdate update = CapturedMouseMotion.applyEvent(
                    batch, cursor, TABLET, DENSITY, 1f);
            assertTrue(update.moved);
            assertEquals(1.25f * PIXELS_PER_COUNT, update.overlayX - before.overlayX, PIXEL_TOLERANCE);
            assertEquals(-3f * PIXELS_PER_COUNT, update.overlayY - before.overlayY, PIXEL_TOLERANCE);
        } finally {
            batch.recycle();
        }
    }

    @Test
    public void tinyDeltasAccumulateAcrossReports() {
        VirtualCursorEngine cursor = new VirtualCursorEngine();
        VirtualCursorEngine.CursorUpdate before = cursor.currentSnapshot(TABLET);
        for (int i = 0; i < 80; i++) {
            dispatch(cursor, TABLET, 100 + i, 0.00001f, -0.00001f, DENSITY, 1f);
        }
        VirtualCursorEngine.CursorUpdate after = cursor.currentSnapshot(TABLET);
        VirtualCursorEngine.CursorUpdate single = dispatch(new VirtualCursorEngine(), TABLET,
                100, 0.0008f, -0.0008f, DENSITY, 1f);
        assertEquals(0.0008f * PIXELS_PER_COUNT, after.overlayX - before.overlayX, PIXEL_TOLERANCE);
        assertEquals(-0.0008f * PIXELS_PER_COUNT, after.overlayY - before.overlayY, PIXEL_TOLERANCE);
        assertSamePosition(single, after);
    }

    private static VirtualCursorEngine.CursorUpdate replay(int reports, int intervalMs) {
        VirtualCursorEngine cursor = new VirtualCursorEngine();
        VirtualCursorEngine.CursorUpdate update = dispatch(cursor, TABLET, 100, 0f, 0f, DENSITY, 1f);
        for (int i = 1; i <= reports; i++) {
            update = dispatch(cursor, TABLET, 100 + i * intervalMs,
                    200f / reports, 100f / reports, DENSITY, 1f);
        }
        return update;
    }

    private static void assertSamePosition(VirtualCursorEngine.CursorUpdate expected,
            VirtualCursorEngine.CursorUpdate actual) {
        assertEquals(expected.overlayX, actual.overlayX, PIXEL_TOLERANCE);
        assertEquals(expected.overlayY, actual.overlayY, PIXEL_TOLERANCE);
        assertEquals(expected.remoteX, actual.remoteX);
        assertEquals(expected.remoteY, actual.remoteY);
    }

    private static VirtualCursorEngine.CursorUpdate dispatch(VirtualCursorEngine cursor,
            CursorGeometrySnapshot geometry, long time, float dx, float dy, float density,
            float pointerSpeed) {
        MotionEvent event = event(time, dx, dy);
        try {
            return CapturedMouseMotion.applyEvent(event, cursor, geometry, density, pointerSpeed);
        } finally {
            event.recycle();
        }
    }

    private static MotionEvent event(long time, float dx, float dy) {
        MotionEvent.PointerProperties mouse = new MotionEvent.PointerProperties();
        mouse.id = 0;
        mouse.toolType = MotionEvent.TOOL_TYPE_MOUSE;
        return MotionEvent.obtain(0, time, MotionEvent.ACTION_MOVE, 1,
                new MotionEvent.PointerProperties[]{mouse}, new MotionEvent.PointerCoords[]{coords(dx, dy)},
                0, 0, 1f, 1f, 10, 0, InputDevice.SOURCE_MOUSE_RELATIVE, 0);
    }

    private static MotionEvent.PointerCoords coords(float dx, float dy) {
        MotionEvent.PointerCoords coords = new MotionEvent.PointerCoords();
        coords.x = dx;
        coords.y = dy;
        return coords;
    }
}
