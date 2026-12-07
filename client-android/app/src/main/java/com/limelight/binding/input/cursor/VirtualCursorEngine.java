package com.limelight.binding.input.cursor;

/**
 * Pure-Java virtual cursor integrator and routing policy for captured absolute mouse mode (M1).
 * Maintains normalized [0, 1] floating-point coordinates so sub-pixel deltas never truncate away.
 */
public final class VirtualCursorEngine {
    public static final float MIN_SENSITIVITY = 0.25f;
    public static final float MAX_SENSITIVITY = 3.0f;

    public enum CapturedInputRoute {
        /** Captured external physical mouse driven through VirtualCursorEngine. */
        VIRTUAL_MOUSE,
        /** Captured hardware touchpad (e.g. HyperOS magnetic keyboard touchpad) driven through CapturedTouchpadEngine. */
        CAPTURED_TOUCHPAD,
        /** Non-mouse or inactive state; let existing handlers process untouched. */
        PASSTHROUGH
    }

    public static final class CursorUpdate {
        public final float normX;
        public final float normY;
        public final float overlayX;
        public final float overlayY;
        public final short remoteX;
        public final short remoteY;
        public final short referenceWidth;
        public final short referenceHeight;
        public final boolean moved;

        CursorUpdate(
                float normX,
                float normY,
                float overlayX,
                float overlayY,
                short remoteX,
                short remoteY,
                short referenceWidth,
                short referenceHeight,
                boolean moved) {
            this.normX = normX;
            this.normY = normY;
            this.overlayX = overlayX;
            this.overlayY = overlayY;
            this.remoteX = remoteX;
            this.remoteY = remoteY;
            this.referenceWidth = referenceWidth;
            this.referenceHeight = referenceHeight;
            this.moved = moved;
        }
    }

    private double normX = 0.5;
    private double normY = 0.5;
    private float sensitivity = 1.0f;
    private boolean anchored = false;

    public void setSensitivityPercent(int percent) {
        setSensitivity(percent / 100f);
    }

    public void setSensitivity(float factor) {
        if (Float.isNaN(factor)) {
            this.sensitivity = 1.0f;
            return;
        }
        this.sensitivity = Math.max(MIN_SENSITIVITY, Math.min(MAX_SENSITIVITY, factor));
    }

    public float getSensitivity() {
        return sensitivity;
    }

    public float getNormX() {
        return (float) normX;
    }

    public float getNormY() {
        return (float) normY;
    }

    public boolean isAnchored() {
        return anchored;
    }

    public void reanchor(float u, float v) {
        this.normX = CursorGeometrySnapshot.clamp01(u);
        this.normY = CursorGeometrySnapshot.clamp01(v);
        this.anchored = true;
    }

    public void resetToCenter() {
        this.normX = 0.5f;
        this.normY = 0.5f;
        this.anchored = false;
    }

    /**
     * Clamps the current cursor position inside the visible normalized viewport bounds of the given
     * geometry snapshot (e.g. after PanZoom panning, aspect-ratio change, or FILL crop).
     * Returns true if the cursor position was moved to stay on-screen.
     */
    public boolean reanchorToVisibleBounds(CursorGeometrySnapshot geometry) {
        if (geometry == null || !geometry.isValid()) {
            return false;
        }
        double clampedX = clampToBounds(normX, geometry.visibleMinU, geometry.visibleMaxU);
        double clampedY = clampToBounds(normY, geometry.visibleMinV, geometry.visibleMaxV);
        boolean changed = clampedX != normX || clampedY != normY;
        normX = clampedX;
        normY = clampedY;
        if (changed) {
            anchored = true;
        }
        return changed;
    }

    /**
     * Checks all preconditions required before rendering and sending captured virtual cursor input.
     * Supports standard, FIT/FILL/STRETCH, and PanZoom-transformed layouts when not actively
     * dragging in touch PanZoom mode.
     */
    public static boolean canActivate(
            boolean featureEnabled,
            boolean modeSelected,
            boolean grabbedInput,
            boolean confirmedPointerCapture,
            boolean isPanZoomMode,
            boolean isOnExternalDisplay,
            CursorGeometrySnapshot geometry) {
        return featureEnabled
                && modeSelected
                && grabbedInput
                && confirmedPointerCapture
                && !isPanZoomMode
                && !isOnExternalDisplay
                && geometry != null
                && geometry.isValid();
    }

    /**
     * Deterministic pre-branch input classification for captured events (M1).
     * Mirrors InputDevice / MotionEvent constants so unit tests run without Android framework dependencies.
     */
    public static CapturedInputRoute classifyEvent(
            boolean virtualCursorActive,
            boolean confirmedPointerCapture,
            int eventSource,
            int toolType,
            int sourceMouseRelative,
            int sourceTouchpad,
            int sourceClassPosition,
            int toolTypeMouse) {
        if (!virtualCursorActive || !confirmedPointerCapture) {
            return CapturedInputRoute.PASSTHROUGH;
        }
        if (eventSource == sourceMouseRelative && toolType == toolTypeMouse) {
            return CapturedInputRoute.VIRTUAL_MOUSE;
        }
        if ((eventSource & sourceTouchpad) == sourceTouchpad || (eventSource & sourceClassPosition) != 0) {
            return CapturedInputRoute.CAPTURED_TOUCHPAD;
        }
        return CapturedInputRoute.PASSTHROUGH;
    }

    public CursorUpdate applyRelativeDelta(float rawDx, float rawDy, CursorGeometrySnapshot geometry) {
        if (geometry == null || !geometry.isValid()) {
            return null;
        }
        float safeDx = Float.isNaN(rawDx) || Float.isInfinite(rawDx) ? 0f : rawDx;
        float safeDy = Float.isNaN(rawDy) || Float.isInfinite(rawDy) ? 0f : rawDy;

        // Scale raw hardware counts by reference desktop pixels * active zoom factor so visual
        // cursor velocity on the tablet screen stays consistent (finer precision when zoomed in).
        float denomX = Math.max(1f, (geometry.referenceWidth - 1) * geometry.effectiveScaleX());
        float denomY = Math.max(1f, (geometry.referenceHeight - 1) * geometry.effectiveScaleY());
        // Keep the existing float arithmetic for captured touchpad deltas.
        float previousX = getNormX();
        float previousY = getNormY();
        float nextX = geometry.clampVisibleU(previousX + (safeDx * sensitivity) / denomX);
        float nextY = geometry.clampVisibleV(previousY + (safeDy * sensitivity) / denomY);
        boolean moved = nextX != previousX || nextY != previousY || safeDx != 0f || safeDy != 0f;
        normX = nextX;
        normY = nextY;
        anchored = true;

        return buildUpdate(geometry, moved);
    }

    void moveByOverlayPixels(double dx, double dy, CursorGeometrySnapshot geometry) {
        // The rendered rectangle includes zoom, so the same screen travel covers less remote area.
        normX = clampToBounds(normX + dx * sensitivity / geometry.streamWidth,
                geometry.visibleMinU, geometry.visibleMaxU);
        normY = clampToBounds(normY + dy * sensitivity / geometry.streamHeight,
                geometry.visibleMinV, geometry.visibleMaxV);
        anchored = true;
    }

    private static double clampToBounds(double coordinate, float min, float max) {
        return Math.max(min, Math.min(max, coordinate));
    }

    public CursorUpdate currentSnapshot(CursorGeometrySnapshot geometry) {
        if (geometry == null || !geometry.isValid()) {
            return null;
        }
        return buildUpdate(geometry, false);
    }

    CursorUpdate buildUpdate(CursorGeometrySnapshot geometry, boolean moved) {
        float u = getNormX();
        float v = getNormY();
        return new CursorUpdate(
                u,
                v,
                geometry.overlayXFor(u),
                geometry.overlayYFor(v),
                geometry.remoteXFor(u),
                geometry.remoteYFor(v),
                (short) geometry.referenceWidth,
                (short) geometry.referenceHeight,
                moved);
    }
}
