package com.limelight.binding.input.cursor;

import android.view.MotionEvent;

/** Converts captured physical mouse counts to screen pixels on the UI thread. */
public final class CapturedMouseMotion {
    // 200 counts * 0.90 dp/count * 2.25 px/dp = 405 px (~13.3% of a 3048 px viewport).
    private static final double BASE_DP_PER_COUNT = 0.90;

    private CapturedMouseMotion() {
    }

    /** Integrates SOURCE_MOUSE_RELATIVE samples in order and returns one position for the event. */
    public static VirtualCursorEngine.CursorUpdate applyEvent(MotionEvent event,
            VirtualCursorEngine cursor, CursorGeometrySnapshot geometry, float density,
            float pointerSpeedMultiplier) {
        float safeDensity = Float.isFinite(density) && density > 0f ? density : 1f;
        float safeSpeed = Float.isFinite(pointerSpeedMultiplier) && pointerSpeedMultiplier > 0f
                ? pointerSpeedMultiplier : 1f;
        double pixelsPerCount = BASE_DP_PER_COUNT * safeDensity * safeSpeed;

        // Integrate in sample order so a reversal after reaching an edge takes effect immediately.
        boolean moved = false;
        int historySize = event.getHistorySize();
        for (int i = 0; i < historySize; i++) {
            moved |= applySample(event.getHistoricalX(0, i), event.getHistoricalY(0, i),
                    pixelsPerCount, cursor, geometry);
        }
        moved |= applySample(event.getX(), event.getY(), pixelsPerCount, cursor, geometry);
        return cursor.buildUpdate(geometry, moved);
    }

    private static boolean applySample(float dx, float dy, double pixelsPerCount,
            VirtualCursorEngine cursor, CursorGeometrySnapshot geometry) {
        float safeDx = Float.isFinite(dx) ? dx : 0f;
        float safeDy = Float.isFinite(dy) ? dy : 0f;
        if (safeDx == 0f && safeDy == 0f) {
            return false;
        }

        cursor.moveByOverlayPixels(safeDx * pixelsPerCount, safeDy * pixelsPerCount, geometry);
        return true;
    }
}
