package com.limelight.binding.input.cursor;

/**
 * Immutable geometry snapshot shared by local soft-cursor rendering and remote absolute mouse sending.
 *
 * Maps normalized remote video coordinates (u, v) in [0, 1] to both transformed overlay pixel
 * coordinates (supporting FIT letterbox/pillarbox, FILL crop, STRETCH, and PanZoomHandler
 * scale/translation with arbitrary view pivot) and Moonlight/Apollo absolute mouse coordinates.
 */
public final class CursorGeometrySnapshot {
    private static final float SCALE_EPSILON = 0.005f;
    private static final float MIN_EFFECTIVE_SCALE = 0.25f;
    private static final int MIN_REFERENCE_DIM = 2;
    private static final int MAX_REFERENCE_DIM = Short.MAX_VALUE;

    /** Rendered/transformed stream rectangle in LocalCursorOverlayView pixel coordinates. */
    public final float streamLeft;
    public final float streamTop;
    public final float streamWidth;
    public final float streamHeight;
    public final float scaleX;
    public final float scaleY;
    /** Visible overlay viewport dimensions (0 if unspecified). */
    public final float viewportWidth;
    public final float viewportHeight;
    /** Normalized [0, 1] remote range currently visible inside the overlay viewport. */
    public final float visibleMinU;
    public final float visibleMaxU;
    public final float visibleMinV;
    public final float visibleMaxV;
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
        this(
                streamLeft,
                streamTop,
                streamWidth * scaleX,
                streamHeight * scaleY,
                scaleX,
                scaleY,
                0f,
                0f,
                referenceWidth,
                referenceHeight);
    }

    private CursorGeometrySnapshot(
            float renderedLeft,
            float renderedTop,
            float renderedWidth,
            float renderedHeight,
            float scaleX,
            float scaleY,
            float viewportWidth,
            float viewportHeight,
            int referenceWidth,
            int referenceHeight) {
        this.streamLeft = renderedLeft;
        this.streamTop = renderedTop;
        this.streamWidth = renderedWidth;
        this.streamHeight = renderedHeight;
        this.scaleX = scaleX;
        this.scaleY = scaleY;
        this.viewportWidth = Math.max(0f, viewportWidth);
        this.viewportHeight = Math.max(0f, viewportHeight);
        this.referenceWidth = clampReferenceDim(referenceWidth, renderedWidth);
        this.referenceHeight = clampReferenceDim(referenceHeight, renderedHeight);

        float minU = 0f;
        float maxU = 1f;
        if (this.viewportWidth > 0f && isFinitePositive(renderedWidth)) {
            float visLeft = Math.max(0f, renderedLeft);
            float visRight = Math.min(this.viewportWidth, renderedLeft + renderedWidth);
            if (visRight > visLeft) {
                minU = clamp01((visLeft - renderedLeft) / renderedWidth);
                maxU = clamp01((visRight - renderedLeft) / renderedWidth);
            }
        }
        float minV = 0f;
        float maxV = 1f;
        if (this.viewportHeight > 0f && isFinitePositive(renderedHeight)) {
            float visTop = Math.max(0f, renderedTop);
            float visBottom = Math.min(this.viewportHeight, renderedTop + renderedHeight);
            if (visBottom > visTop) {
                minV = clamp01((visTop - renderedTop) / renderedHeight);
                maxV = clamp01((visBottom - renderedTop) / renderedHeight);
            }
        }
        this.visibleMinU = Math.min(minU, maxU);
        this.visibleMaxU = Math.max(minU, maxU);
        this.visibleMinV = Math.min(minV, maxV);
        this.visibleMaxV = Math.max(minV, maxV);
    }

    /**
     * Builds a geometry snapshot directly from Android View layout/transform parameters.
     * Supports arbitrary pivot (e.g. PanZoomHandler pivot (0, 0) or default center pivot),
     * FIT letterbox/pillarbox, FILL crop, STRETCH, and non-zero overlay parent offsets.
     */
    public static CursorGeometrySnapshot fromTransformedView(
            float viewX,
            float viewY,
            float viewWidth,
            float viewHeight,
            float pivotX,
            float pivotY,
            float scaleX,
            float scaleY,
            float overlayOffsetX,
            float overlayOffsetY,
            float viewportWidth,
            float viewportHeight,
            int referenceWidth,
            int referenceHeight) {
        float renderedLeft = (viewX + pivotX * (1f - scaleX)) - overlayOffsetX;
        float renderedTop = (viewY + pivotY * (1f - scaleY)) - overlayOffsetY;
        float renderedWidth = viewWidth * scaleX;
        float renderedHeight = viewHeight * scaleY;
        return new CursorGeometrySnapshot(
                renderedLeft,
                renderedTop,
                renderedWidth,
                renderedHeight,
                scaleX,
                scaleY,
                viewportWidth,
                viewportHeight,
                referenceWidth,
                referenceHeight);
    }

    private static boolean isFinitePositive(float value) {
        return !Float.isNaN(value) && !Float.isInfinite(value) && value > 0f;
    }

    private static boolean isFinite(float value) {
        return !Float.isNaN(value) && !Float.isInfinite(value);
    }

    private static int clampReferenceDim(int preferred, float fallbackViewDim) {
        int dim = preferred >= MIN_REFERENCE_DIM ? preferred : Math.round(fallbackViewDim);
        if (dim < MIN_REFERENCE_DIM) {
            return 0;
        }
        return Math.min(dim, MAX_REFERENCE_DIM);
    }

    public boolean isValid() {
        return isFinitePositive(streamWidth)
                && isFinitePositive(streamHeight)
                && streamWidth >= MIN_REFERENCE_DIM
                && streamHeight >= MIN_REFERENCE_DIM
                && referenceWidth >= MIN_REFERENCE_DIM
                && referenceHeight >= MIN_REFERENCE_DIM
                && isFinite(streamLeft)
                && isFinite(streamTop)
                && isFinitePositive(scaleX)
                && isFinitePositive(scaleY);
    }

    /** Returns true when the stream view is unscaled (scale ~= 1.0). */
    public boolean isStandardUnzoomedLayout() {
        return isValid()
                && Math.abs(scaleX - 1.0f) <= SCALE_EPSILON
                && Math.abs(scaleY - 1.0f) <= SCALE_EPSILON;
    }

    public boolean isZoomed() {
        return isValid() && !isStandardUnzoomedLayout();
    }

    public boolean hasCroppedViewport() {
        return visibleMinU > 0.0005f || visibleMaxU < 0.9995f
                || visibleMinV > 0.0005f || visibleMaxV < 0.9995f;
    }

    public float effectiveScaleX() {
        return isFinitePositive(scaleX) ? Math.max(MIN_EFFECTIVE_SCALE, scaleX) : 1.0f;
    }

    public float effectiveScaleY() {
        return isFinitePositive(scaleY) ? Math.max(MIN_EFFECTIVE_SCALE, scaleY) : 1.0f;
    }

    public float clampVisibleU(float u) {
        float safe = clamp01(u);
        return Math.max(visibleMinU, Math.min(visibleMaxU, safe));
    }

    public float clampVisibleV(float v) {
        float safe = clamp01(v);
        return Math.max(visibleMinV, Math.min(visibleMaxV, safe));
    }

    public boolean isInsideVisibleBounds(float u, float v) {
        return u >= visibleMinU && u <= visibleMaxU && v >= visibleMinV && v <= visibleMaxV;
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
        if (!isFinitePositive(streamWidth)) return 0.5f;
        return clamp01((overlayX - streamLeft) / streamWidth);
    }

    public float normalizedVForOverlayY(float overlayY) {
        if (!isFinitePositive(streamHeight)) return 0.5f;
        return clamp01((overlayY - streamTop) / streamHeight);
    }

    public static float clamp01(float value) {
        if (Float.isNaN(value) || value <= 0f) return 0f;
        return Math.min(value, 1f);
    }
}
