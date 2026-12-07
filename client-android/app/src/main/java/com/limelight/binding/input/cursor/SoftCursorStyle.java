package com.limelight.binding.input.cursor;

import android.graphics.Path;

/**
 * Desktop pointer visual themes in a 20-unit height viewbox with the arrow outer tip at (0, 0).
 * Inner fill polygons are exact uniform miter-insets of the outer silhouette so every edge
 * has identical outline thickness and symmetric left/right wings around the stem bisector.
 */
public enum SoftCursorStyle {
    WINDOWS(0xFFFDFDFD, 0xFF141618, 0xFF2684FF),
    WINDOWS_BLACK(0xFF121416, 0xFFFCFCFC, 0xFF4AA3FF),
    MACOS(0xFF121416, 0xFFFCFCFC, 0xFF4AA3FF);

    static final float HEIGHT = 20f;
    final int fillColor;
    final int outlineColor;
    final int accentColor;

    SoftCursorStyle(int fillColor, int outlineColor, int accentColor) {
        this.fillColor = fillColor;
        this.outlineColor = outlineColor;
        this.accentColor = accentColor;
    }

    public static SoftCursorStyle fromPreference(String value) {
        if ("windows_black".equals(value)) {
            return WINDOWS_BLACK;
        }
        if ("macos".equals(value)) {
            return MACOS;
        }
        return WINDOWS;
    }

    /** Convenience helper for building the default arrow silhouette (kept for callers & tests). */
    void buildPaths(Path outline, Path fill) {
        outline.reset();
        fill.reset();
        outline.setFillType(Path.FillType.WINDING);
        fill.setFillType(Path.FillType.WINDING);
        buildArrowPaths(outline, fill);
    }

    void buildShapePaths(SoftCursorShape shape, Path outline, Path fill, Path detail, Path accent) {
        SoftCursorShape target = shape == null ? SoftCursorShape.ARROW : shape;
        target.buildPaths(this, outline, fill, detail, accent);
    }

    void buildArrowPaths(Path outline, Path fill) {
        if (this == MACOS) {
            // Canonical 45-deg isosceles macOS pointer (22.5-deg stem, uniform 1.08 border).
            outline.moveTo(0f, 0f);
            outline.lineTo(12.431f, 12.431f);
            outline.lineTo(7.444f, 12.431f);
            outline.lineTo(9.907f, 18.377f);
            outline.lineTo(5.990f, HEIGHT);
            outline.lineTo(3.526f, 14.054f);
            outline.lineTo(0f, 17.580f);

            fill.moveTo(1.080f, 2.607f);
            fill.lineTo(9.824f, 11.351f);
            fill.lineTo(5.827f, 11.351f);
            fill.lineTo(8.496f, 17.793f);
            fill.lineTo(6.574f, 18.589f);
            fill.lineTo(3.906f, 12.147f);
            fill.lineTo(1.080f, 14.973f);
        } else {
            // Windows 11 desktop pointer (47-deg isosceles head, sturdy centered stem, uniform 0.95 border).
            outline.moveTo(0f, 0f);
            outline.lineTo(12.799f, 11.935f);
            outline.lineTo(7.523f, 12.235f);
            outline.lineTo(10.198f, 18.389f);
            outline.lineTo(6.494f, HEIGHT);
            outline.lineTo(4.256f, 14.855f);
            outline.lineTo(0f, 17.500f);

            fill.moveTo(0.950f, 2.185f);
            fill.lineTo(10.524f, 11.113f);
            fill.lineTo(6.108f, 11.364f);
            fill.lineTo(8.948f, 17.897f);
            fill.lineTo(6.986f, 18.750f);
            fill.lineTo(4.689f, 13.467f);
            fill.lineTo(0.950f, 15.791f);
        }
        outline.close();
        fill.close();
    }
}
