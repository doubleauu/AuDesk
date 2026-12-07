package com.limelight.binding.input.cursor;

/**
 * Immutable geometry snapshot shared by local soft-cursor rendering and remote absolute mouse sending.
 * Maps normalized remote video coordinates (u, v) in [0, 1] to both overlay pixel coordinates
 * and Moonlight/Apollo absolute mouse reference coordinates.
 */
public final class CursorGeometrySnapshot {
    private static final float SCALE_EPSILON = 0.005f;
    private static final int MIN_REFERENCE_DIM = 2;
    private static final int MAX_REFERENCE_DIM = Short.MAX_VALUE;

    public final float streamLeft;
    public final float streamTop;
    public final float streamWidth;
    public final float streamHeight;
    public final float scaleX;
    public final float scaleY;
    public final int referenceWidth;
    public final int referenceHeight;

    public CursorGeometrySnapshot(
            float streamLeft,
            float streamTop,
            float streamWidth,
            float streamHeight,
            float scaleX,
            float scaleY,
            int referenceWidth,
            int referenceHeight) {
        this.streamLeft = streamLeft;
        this.streamTop = streamTop;
        this.streamWidth = streamWidth;
        this.streamHeight = streamHeight;
        this.scaleX = scaleX;
        this.scaleY = scaleY;
        this.referenceWidth = clampReferenceDim(referenceWidth, streamWidth);
        this.referenceHeight = clampReferenceDim(referenceHeight, streamHeight);
    }

    private static int clampReferenceDim(int preferred, float fallbackViewDim) {
        int dim = preferred >= MIN_REFERENCE_DIM ? preferred : Math.round(fallbackViewDim);
        if (dim < MIN_REFERENCE_DIM) {
            return 0;
        }
        return Math.min(dim, MAX_REFERENCE_DIM);
    }

    public boolean isValid() {
        return streamWidth >= MIN_REFERENCE_DIM
                && streamHeight >= MIN_REFERENCE_DIM
                && referenceWidth >= MIN_REFERENCE_DIM
                && referenceHeight >= MIN_REFERENCE_DIM
                && !Float.isNaN(streamLeft)
                && !Float.isNaN(streamTop)
                && !Float.isNaN(scaleX)
                && !Float.isNaN(scaleY);
    }

    /** M1 restricts soft cursor to standard unzoomed (scale ~= 1.0) layouts; PanZoom lands in M2. */
    public boolean isStandardUnzoomedLayout() {
        return isValid()
                && Math.abs(scaleX - 1.0f) <= SCALE_EPSILON
                && Math.abs(scaleY - 1.0f) <= SCALE_EPSILON;
    }

    public float overlayXFor(float u) {
        return streamLeft + clamp01(u) * streamWidth;
    }

    public float overlayYFor(float v) {
        return streamTop + clamp01(v) * streamHeight;
    }

    public short remoteXFor(float u) {
        return (short) Math.round(clamp01(u) * (referenceWidth - 1));
    }

    public short remoteYFor(float v) {
        return (short) Math.round(clamp01(v) * (referenceHeight - 1));
    }

    public float normalizedUForOverlayX(float overlayX) {
        if (streamWidth <= 0f) return 0.5f;
        return clamp01((overlayX - streamLeft) / streamWidth);
    }

    public float normalizedVForOverlayY(float overlayY) {
        if (streamHeight <= 0f) return 0.5f;
        return clamp01((overlayY - streamTop) / streamHeight);
    }

    public static float clamp01(float value) {
        if (Float.isNaN(value) || value <= 0f) return 0f;
        return Math.min(value, 1f);
    }
}
