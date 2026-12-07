package com.limelight.binding.input.cursor;

import android.content.Context;
import android.graphics.Canvas;
import android.graphics.Matrix;
import android.graphics.Paint;
import android.graphics.Path;
import android.graphics.RectF;
import android.graphics.Region;
import android.util.AttributeSet;
import android.view.Choreographer;
import android.view.Gravity;
import android.view.View;
import android.view.ViewParent;
import android.widget.FrameLayout;

/**
 * Full-screen non-interactive overlay container hosting a tiny self-drawn cursor sprite.
 *
 * Spanning match_parent and clearing transparentRegionHint while visible prevents
 * SurfaceView's transparent hole-punch from causing SurfaceFlinger/HWC to clip the
 * hardware-translated cursor sprite outside its last layout bounds.
 */
public class LocalCursorOverlayView extends FrameLayout {
    private static final float BASE_ARROW_HEIGHT_DP = 22f;
    private static final float PADDING_DP = 3f;
    private static final int MIN_SIZE_PERCENT = 60;
    private static final int MAX_SIZE_PERCENT = 200;

    private CursorSpriteView spriteView;
    private float pendingOverlayX;
    private float pendingOverlayY;
    private boolean hasPosition = false;
    private boolean cursorShown = false;
    private boolean frameScheduled = false;

    private final Choreographer.FrameCallback frameCallback = new Choreographer.FrameCallback() {
        @Override
        public void doFrame(long frameTimeNanos) {
            frameScheduled = false;
            if (cursorShown && hasPosition) {
                applyTranslationNow();
            }
        }
    };

    public LocalCursorOverlayView(Context context) {
        super(context);
        init(context);
    }

    public LocalCursorOverlayView(Context context, AttributeSet attrs) {
        super(context, attrs);
        init(context);
    }

    public LocalCursorOverlayView(Context context, AttributeSet attrs, int defStyleAttr) {
        super(context, attrs, defStyleAttr);
        init(context);
    }

    private void init(Context context) {
        setClickable(false);
        setFocusable(false);
        setFocusableInTouchMode(false);
        setImportantForAccessibility(IMPORTANT_FOR_ACCESSIBILITY_NO);
        setClipChildren(false);
        setClipToPadding(false);
        setVisibility(GONE);

        spriteView = new CursorSpriteView(context);
        FrameLayout.LayoutParams params = new FrameLayout.LayoutParams(
                LayoutParams.WRAP_CONTENT,
                LayoutParams.WRAP_CONTENT,
                Gravity.TOP | Gravity.LEFT);
        addView(spriteView, params);
    }

    public void setSizePercent(int percent) {
        spriteView.setSizePercent(percent);
        if (cursorShown && hasPosition) {
            applyTranslationNow();
        }
    }

    public void setStyle(SoftCursorStyle style) {
        spriteView.setStyle(style);
        if (cursorShown && hasPosition) {
            applyTranslationNow();
        }
    }

    public void setShape(SoftCursorShape shape) {
        spriteView.setShape(shape);
        if (cursorShown && hasPosition) {
            applyTranslationNow();
        }
    }

    public SoftCursorShape getShape() {
        return spriteView.cursorShape;
    }

    public void setCursorPresentation(SoftCursorShape shape, boolean visible) {
        if (!visible) setCursorVisible(false);
        if (getShape() != shape) setShape(shape);
        if (visible) setCursorVisible(true);
    }

    public float getHotspotX() {
        return spriteView.hotspotX;
    }

    public float getHotspotY() {
        return spriteView.hotspotY;
    }

    public float getCursorTranslationX() {
        return spriteView.getTranslationX();
    }

    public float getCursorTranslationY() {
        return spriteView.getTranslationY();
    }

    public boolean isCursorShown() {
        return cursorShown;
    }

    public boolean isFrameScheduled() {
        return frameScheduled;
    }

    public void setCursorVisible(boolean visible) {
        if (cursorShown == visible) {
            return;
        }
        cursorShown = visible;
        if (!visible) {
            cancelScheduledFrame();
            setVisibility(GONE);
        } else {
            if (hasPosition) {
                applyTranslationNow();
            }
            setVisibility(VISIBLE);
        }
        ViewParent parent = getParent();
        if (parent != null) {
            parent.requestTransparentRegion(this);
        }
    }

    public void updateCursorPosition(float overlayX, float overlayY) {
        pendingOverlayX = overlayX;
        pendingOverlayY = overlayY;
        hasPosition = true;
        if (!cursorShown) {
            return;
        }
        if (!isAttachedToWindow()) {
            applyTranslationNow();
            return;
        }
        if (!frameScheduled) {
            frameScheduled = true;
            Choreographer.getInstance().postFrameCallback(frameCallback);
        }
    }

    public void snapToPosition(float overlayX, float overlayY) {
        pendingOverlayX = overlayX;
        pendingOverlayY = overlayY;
        hasPosition = true;
        cancelScheduledFrame();
        applyTranslationNow();
    }

    private void applyTranslationNow() {
        spriteView.setTranslationX(pendingOverlayX - spriteView.hotspotX);
        spriteView.setTranslationY(pendingOverlayY - spriteView.hotspotY);
    }

    private void cancelScheduledFrame() {
        if (frameScheduled) {
            frameScheduled = false;
            Choreographer.getInstance().removeFrameCallback(frameCallback);
        }
    }

    @Override
    public boolean gatherTransparentRegion(Region region) {
        if (cursorShown && region != null) {
            // Clear transparentRegionHint while the moving soft cursor is visible so
            // SurfaceFlinger/HWC composites the overlay window across the full stream area.
            region.setEmpty();
            return true;
        }
        return super.gatherTransparentRegion(region);
    }

    @Override
    protected void onDetachedFromWindow() {
        cancelScheduledFrame();
        super.onDetachedFromWindow();
    }

    private static final class CursorSpriteView extends View {
        private final Paint paint = new Paint(Paint.ANTI_ALIAS_FLAG);
        private final Path outline = new Path();
        private final Path fill = new Path();
        private final Path detail = new Path();
        private final Path accent = new Path();

        private SoftCursorStyle cursorStyle = SoftCursorStyle.WINDOWS;
        private SoftCursorShape cursorShape = SoftCursorShape.ARROW;
        private float sizeScale = 1.0f;
        private float density;
        private float detailStrokePx;
        float hotspotX;
        float hotspotY;
        private int spriteWidthPx;
        private int spriteHeightPx;

        CursorSpriteView(Context context) {
            super(context);
            setClickable(false);
            setFocusable(false);
            setFocusableInTouchMode(false);
            setImportantForAccessibility(IMPORTANT_FOR_ACCESSIBILITY_NO);

            paint.setStrokeJoin(Paint.Join.ROUND);
            paint.setStrokeCap(Paint.Cap.ROUND);
            rebuildGeometry();
        }

        void setSizePercent(int percent) {
            int clamped = Math.max(MIN_SIZE_PERCENT, Math.min(MAX_SIZE_PERCENT, percent));
            float nextScale = clamped / 100f;
            if (Math.abs(nextScale - sizeScale) < 0.001f) {
                return;
            }
            sizeScale = nextScale;
            refreshGeometry();
        }

        void setStyle(SoftCursorStyle style) {
            SoftCursorStyle next = style == null ? SoftCursorStyle.WINDOWS : style;
            if (cursorStyle == next) return;
            cursorStyle = next;
            refreshGeometry();
        }

        void setShape(SoftCursorShape shape) {
            SoftCursorShape next = shape == null ? SoftCursorShape.ARROW : shape;
            if (cursorShape == next) return;
            cursorShape = next;
            refreshGeometry();
        }

        private void refreshGeometry() {
            rebuildGeometry();
            requestLayout();
            invalidate();
        }

        private void rebuildGeometry() {
            density = getResources().getDisplayMetrics().density;
            float scale = BASE_ARROW_HEIGHT_DP * density * sizeScale / SoftCursorStyle.HEIGHT;
            float pad = PADDING_DP * density;
            detailStrokePx = Math.max(1f, 0.85f * scale);

            cursorStyle.buildShapePaths(cursorShape, outline, fill, detail, accent);
            RectF designBounds = new RectF();
            outline.computeBounds(designBounds, true);
            float tx = pad - designBounds.left * scale;
            float ty = pad - designBounds.top * scale;
            hotspotX = tx + cursorShape.hotspotX * scale;
            hotspotY = ty + cursorShape.hotspotY * scale;

            Matrix transform = new Matrix();
            transform.setScale(scale, scale);
            transform.postTranslate(tx, ty);
            outline.transform(transform);
            fill.transform(transform);
            if (!detail.isEmpty()) {
                detail.transform(transform);
            }
            if (!accent.isEmpty()) {
                accent.transform(transform);
            }
            RectF bounds = new RectF();
            outline.computeBounds(bounds, true);
            spriteWidthPx = Math.max(1, (int) Math.ceil(bounds.right + pad));
            spriteHeightPx = Math.max(1, (int) Math.ceil(bounds.bottom + pad));
        }

        @Override
        protected void onMeasure(int widthMeasureSpec, int heightMeasureSpec) {
            setMeasuredDimension(spriteWidthPx, spriteHeightPx);
        }

        @Override
        protected void onDraw(Canvas canvas) {
            canvas.save();
            canvas.translate(0.45f * density, 0.85f * density);
            paint.setStyle(Paint.Style.FILL_AND_STROKE);
            paint.setStrokeWidth(3.6f * density);
            paint.setColor(0x10000000);
            canvas.drawPath(outline, paint);
            paint.setStrokeWidth(2.2f * density);
            paint.setColor(0x17000000);
            canvas.drawPath(outline, paint);
            paint.setStrokeWidth(1f * density);
            paint.setColor(0x22000000);
            canvas.drawPath(outline, paint);
            canvas.restore();

            paint.setStyle(Paint.Style.FILL);
            paint.setColor(cursorStyle.outlineColor);
            canvas.drawPath(outline, paint);
            paint.setColor(cursorStyle.fillColor);
            canvas.drawPath(fill, paint);
            if (!accent.isEmpty()) {
                paint.setColor(cursorStyle.accentColor);
                canvas.drawPath(accent, paint);
            }
            if (!detail.isEmpty()) {
                paint.setStyle(Paint.Style.STROKE);
                paint.setStrokeWidth(detailStrokePx);
                paint.setColor(cursorStyle.outlineColor);
                canvas.drawPath(detail, paint);
            }
        }
    }
}
