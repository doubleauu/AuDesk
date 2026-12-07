package com.limelight.binding.input.cursor;

import android.graphics.Path;
import android.graphics.RectF;

/**
 * Standard desktop cursor semantic shapes mapped 1:1 to Windows system cursor IDs (M2/M3).
 * Every shape is defined in a 20-unit design box with mathematically uniform miter-inset borders
 * and exact design-space hotspot coordinates (hotspotX, hotspotY).
 */
public enum SoftCursorShape {
    ARROW(32512, 0f, 0f),
    IBEAM(32513, 6.0f, 10.0f),
    WAIT(32514, 10.0f, 10.0f),
    CROSS(32515, 10.0f, 10.0f),
    UP_ARROW(32516, 10.0f, 0f),
    SIZE_NWSE(32642, 10.0f, 10.0f),
    SIZE_NESW(32643, 10.0f, 10.0f),
    SIZE_WE(32644, 10.0f, 10.0f),
    SIZE_NS(32645, 10.0f, 10.0f),
    SIZE_ALL(32646, 10.0f, 10.0f),
    NO(32648, 10.0f, 10.0f),
    HAND(32649, 7.0f, 0f),
    APP_STARTING(32650, 0f, 0f),
    HELP(32651, 0f, 0f);

    public final int windowsCursorId;
    public final float hotspotX;
    public final float hotspotY;

    SoftCursorShape(int windowsCursorId, float hotspotX, float hotspotY) {
        this.windowsCursorId = windowsCursorId;
        this.hotspotX = hotspotX;
        this.hotspotY = hotspotY;
    }

    public static SoftCursorShape fromWindowsCursorId(int id) {
        for (SoftCursorShape shape : values()) {
            if (shape.windowsCursorId == id) {
                return shape;
            }
        }
        return ARROW;
    }

    private static final float[] IBEAM_OUTER = {
            1.200f, 0.000f, 5.200f, 0.000f, 6.000f, 0.800f, 6.800f, 0.000f, 10.800f, 0.000f,
            10.800f, 2.900f, 8.000f, 2.900f, 7.500f, 3.400f, 7.500f, 16.600f, 8.000f, 17.100f,
            10.800f, 17.100f, 10.800f, 20.000f, 6.800f, 20.000f, 6.000f, 19.200f, 5.200f, 20.000f,
            1.200f, 20.000f, 1.200f, 17.100f, 4.000f, 17.100f, 4.500f, 16.600f, 4.500f, 3.400f,
            4.000f, 2.900f, 1.200f, 2.900f
    };
    private static final float[] IBEAM_INNER = {
            2.050f, 0.850f, 4.848f, 0.850f, 6.000f, 2.002f, 7.152f, 0.850f, 9.950f, 0.850f,
            9.950f, 2.050f, 7.648f, 2.050f, 6.650f, 3.048f, 6.650f, 16.952f, 7.648f, 17.950f,
            9.950f, 17.950f, 9.950f, 19.150f, 7.152f, 19.150f, 6.000f, 17.998f, 4.848f, 19.150f,
            2.050f, 19.150f, 2.050f, 17.950f, 4.352f, 17.950f, 5.350f, 16.952f, 5.350f, 3.048f,
            4.352f, 2.050f, 2.050f, 2.050f
    };

    private static final float[] HAND_OUTER = {
            5.300f, 1.000f, 6.100f, 0.000f, 7.900f, 0.000f, 8.700f, 1.000f,
            8.700f, 6.200f, 10.500f, 5.500f, 11.600f, 6.200f, 11.900f, 7.100f,
            13.500f, 6.400f, 14.600f, 7.100f, 14.900f, 8.100f,
            16.200f, 7.700f, 17.200f, 8.700f, 17.200f, 13.800f,
            15.800f, 17.600f, 14.900f, 20.000f, 5.500f, 20.000f, 4.300f, 17.400f,
            0.900f, 12.200f, 0.500f, 10.800f, 1.400f, 9.600f, 2.900f, 9.500f,
            4.200f, 10.700f, 5.300f, 11.800f
    };
    private static final float[] HAND_INNER = {
            6.220f, 1.323f, 6.542f, 0.920f, 7.458f, 0.920f, 7.780f, 1.323f,
            7.780f, 7.545f, 10.399f, 6.526f, 10.831f, 6.801f, 11.346f, 8.347f,
            13.420f, 7.439f, 13.817f, 7.692f, 14.285f, 9.252f,
            15.941f, 8.742f, 16.280f, 9.081f, 16.280f, 13.636f,
            14.938f, 17.279f, 14.262f, 19.080f, 6.089f, 19.080f, 5.107f, 16.953f,
            1.746f, 11.813f, 1.510f, 10.987f, 1.883f, 10.490f, 2.567f, 10.444f,
            3.562f, 11.364f, 6.220f, 14.021f
    };

    private static final float[] UP_OUTER = {
            10.000f, 0.000f, 16.200f, 7.600f, 12.400f, 7.600f, 12.400f, 20.000f,
            7.600f, 20.000f, 7.600f, 7.600f, 3.800f, 7.600f
    };
    private static final float[] UP_INNER = {
            10.000f, 1.503f, 14.199f, 6.650f, 11.450f, 6.650f, 11.450f, 19.050f,
            8.550f, 19.050f, 8.550f, 6.650f, 5.801f, 6.650f
    };

    private static final float[] NS_OUTER = {
            10.000f, 0.000f, 15.000f, 5.400f, 12.000f, 5.400f, 12.000f, 14.600f, 15.000f, 14.600f,
            10.000f, 20.000f, 5.000f, 14.600f, 8.000f, 14.600f, 8.000f, 5.400f, 5.000f, 5.400f
    };
    private static final float[] NS_INNER = {
            10.000f, 1.354f, 12.894f, 4.480f, 11.080f, 4.480f, 11.080f, 15.520f, 12.894f, 15.520f,
            10.000f, 18.646f, 7.106f, 15.520f, 8.920f, 15.520f, 8.920f, 4.480f, 7.106f, 4.480f
    };

    private static final float[] WE_OUTER = {
            20.000f, 10.000f, 14.600f, 15.000f, 14.600f, 12.000f, 5.400f, 12.000f, 5.400f, 15.000f,
            0.000f, 10.000f, 5.400f, 5.000f, 5.400f, 8.000f, 14.600f, 8.000f, 14.600f, 5.000f
    };
    private static final float[] WE_INNER = {
            18.646f, 10.000f, 15.520f, 12.894f, 15.520f, 11.080f, 4.480f, 11.080f, 4.480f, 12.894f,
            1.354f, 10.000f, 4.480f, 7.106f, 4.480f, 8.920f, 15.520f, 8.920f, 15.520f, 7.106f
    };

    private static final float[] NWSE_OUTER = {
            3.353f, 3.353f, 10.424f, 3.636f, 8.374f, 5.687f, 14.313f, 11.626f, 16.364f, 9.576f,
            16.647f, 16.647f, 9.576f, 16.364f, 11.626f, 14.313f, 5.687f, 8.374f, 3.636f, 10.424f
    };
    private static final float[] NWSE_INNER = {
            4.312f, 4.312f, 8.288f, 4.471f, 7.073f, 5.687f, 14.313f, 12.927f, 15.529f, 11.712f,
            15.688f, 15.688f, 11.712f, 15.529f, 12.927f, 14.313f, 5.687f, 7.073f, 4.471f, 8.288f
    };

    private static final float[] NESW_OUTER = {
            16.647f, 3.353f, 16.364f, 10.424f, 14.313f, 8.374f, 8.374f, 14.313f, 10.424f, 16.364f,
            3.353f, 16.647f, 3.636f, 9.576f, 5.687f, 11.626f, 11.626f, 5.687f, 9.576f, 3.636f
    };
    private static final float[] NESW_INNER = {
            15.688f, 4.312f, 15.529f, 8.288f, 14.313f, 7.073f, 7.073f, 14.313f, 8.288f, 15.529f,
            4.312f, 15.688f, 4.471f, 11.712f, 5.687f, 12.927f, 12.927f, 5.687f, 11.712f, 4.471f
    };

    private static final float[] ALL_OUTER = {
            10.000f, 0.000f, 14.200f, 4.400f, 11.800f, 4.400f, 11.800f, 8.200f,
            15.600f, 8.200f, 15.600f, 5.800f, 20.000f, 10.000f, 15.600f, 14.200f,
            15.600f, 11.800f, 11.800f, 11.800f, 11.800f, 15.600f, 14.200f, 15.600f,
            10.000f, 20.000f, 5.800f, 15.600f, 8.200f, 15.600f, 8.200f, 11.800f,
            4.400f, 11.800f, 4.400f, 14.200f, 0.000f, 10.000f, 4.400f, 5.800f,
            4.400f, 8.200f, 8.200f, 8.200f, 8.200f, 4.400f, 5.800f, 4.400f
    };
    private static final float[] ALL_INNER = {
            10.000f, 1.274f, 12.143f, 3.520f, 10.920f, 3.520f, 10.920f, 9.080f,
            16.480f, 9.080f, 16.480f, 7.857f, 18.726f, 10.000f, 16.480f, 12.143f,
            16.480f, 10.920f, 10.920f, 10.920f, 10.920f, 16.480f, 12.143f, 16.480f,
            10.000f, 18.726f, 7.857f, 16.480f, 9.080f, 16.480f, 9.080f, 10.920f,
            3.520f, 10.920f, 3.520f, 12.143f, 1.274f, 10.000f, 3.520f, 7.857f,
            3.520f, 9.080f, 9.080f, 9.080f, 9.080f, 3.520f, 7.857f, 3.520f
    };

    private static final float[] CROSS_OUTER = {
            8.200f, 0.000f, 11.800f, 0.000f, 11.800f, 8.200f, 20.000f, 8.200f,
            20.000f, 11.800f, 11.800f, 11.800f, 11.800f, 20.000f, 8.200f, 20.000f,
            8.200f, 11.800f, 0.000f, 11.800f, 0.000f, 8.200f, 8.200f, 8.200f
    };
    private static final float[] CROSS_INNER = {
            9.120f, 0.920f, 10.880f, 0.920f, 10.880f, 9.120f, 19.080f, 9.120f,
            19.080f, 10.880f, 10.880f, 10.880f, 10.880f, 19.080f, 9.120f, 19.080f,
            9.120f, 10.880f, 0.920f, 10.880f, 0.920f, 9.120f, 9.120f, 9.120f
    };

    void buildPaths(SoftCursorStyle style, Path outline, Path fill, Path detail, Path accent) {
        outline.reset();
        fill.reset();
        detail.reset();
        accent.reset();
        outline.setFillType(Path.FillType.WINDING);
        fill.setFillType(Path.FillType.WINDING);

        switch (this) {
            case ARROW:
                style.buildArrowPaths(outline, fill);
                break;
            case IBEAM:
                addPolygon(outline, IBEAM_OUTER);
                addPolygon(fill, IBEAM_INNER);
                break;
            case HAND:
                addPolygon(outline, HAND_OUTER);
                addPolygon(fill, HAND_INNER);
                // Crisp finger separation creases matching Windows 11 / macOS link hand.
                detail.moveTo(8.5f, 6.8f);
                detail.lineTo(8.5f, 11.6f);
                detail.moveTo(11.6f, 7.6f);
                detail.lineTo(11.6f, 11.8f);
                detail.moveTo(14.4f, 8.6f);
                detail.lineTo(14.4f, 12.0f);
                break;
            case UP_ARROW:
                addPolygon(outline, UP_OUTER);
                addPolygon(fill, UP_INNER);
                break;
            case SIZE_NS:
                addPolygon(outline, NS_OUTER);
                addPolygon(fill, NS_INNER);
                break;
            case SIZE_WE:
                addPolygon(outline, WE_OUTER);
                addPolygon(fill, WE_INNER);
                break;
            case SIZE_NWSE:
                addPolygon(outline, NWSE_OUTER);
                addPolygon(fill, NWSE_INNER);
                break;
            case SIZE_NESW:
                addPolygon(outline, NESW_OUTER);
                addPolygon(fill, NESW_INNER);
                break;
            case SIZE_ALL:
                addPolygon(outline, ALL_OUTER);
                addPolygon(fill, ALL_INNER);
                break;
            case CROSS:
                addPolygon(outline, CROSS_OUTER);
                addPolygon(fill, CROSS_INNER);
                break;
            case NO:
                buildForbiddenPaths(outline, fill);
                break;
            case WAIT:
                buildBusyRing(10f, 10f, 8.8f, 4.2f, 0.90f, -90f, 115f, outline, fill, accent);
                break;
            case APP_STARTING:
                style.buildArrowPaths(outline, fill);
                buildBusyRing(16.2f, 15.4f, 4.2f, 1.4f, 0.80f, -90f, 120f, outline, fill, accent);
                break;
            case HELP:
                style.buildArrowPaths(outline, fill);
                buildHelpBadge(16.2f, 15.4f, 4.2f, 0.80f, outline, fill, detail);
                break;
        }
    }

    private static void addPolygon(Path path, float[] coords) {
        if (coords.length < 6) {
            return;
        }
        path.moveTo(coords[0], coords[1]);
        for (int i = 2; i < coords.length; i += 2) {
            path.lineTo(coords[i], coords[i + 1]);
        }
        path.close();
    }

    /**
     * Seamless circle + 45-degree slash constructed as an outer circle minus two disjoint
     * D-shaped chord cutouts under EVEN_ODD fill so ring and bar merge without internal seams.
     */
    private static void buildForbiddenPaths(Path outline, Path fill) {
        final float cx = 10f;
        final float cy = 10f;
        outline.setFillType(Path.FillType.EVEN_ODD);
        fill.setFillType(Path.FillType.EVEN_ODD);

        outline.addCircle(cx, cy, 9.2f, Path.Direction.CW);
        addCircularSegment(outline, cx, cy, 5.2f, 1.9f, -45f);
        addCircularSegment(outline, cx, cy, 5.2f, 1.9f, 135f);

        fill.addCircle(cx, cy, 8.3f, Path.Direction.CW);
        addCircularSegment(fill, cx, cy, 6.1f, 1.0f, -45f);
        addCircularSegment(fill, cx, cy, 6.1f, 1.0f, 135f);
    }

    private static void addCircularSegment(Path path, float cx, float cy, float radius, float chordDist, float centerDeg) {
        float halfAngle = (float) Math.toDegrees(Math.acos(Math.max(-1f, Math.min(1f, chordDist / radius))));
        RectF oval = new RectF(cx - radius, cy - radius, cx + radius, cy + radius);
        path.arcTo(oval, centerDeg - halfAngle, halfAngle * 2f, true);
        path.close();
    }

    private static void buildBusyRing(
            float cx,
            float cy,
            float outerR,
            float innerHoleR,
            float border,
            float accentStartDeg,
            float accentSweepDeg,
            Path outline,
            Path fill,
            Path accent) {
        outline.setFillType(Path.FillType.EVEN_ODD);
        fill.setFillType(Path.FillType.EVEN_ODD);

        outline.addCircle(cx, cy, outerR, Path.Direction.CW);
        outline.addCircle(cx, cy, innerHoleR, Path.Direction.CW);

        float fillOuterR = outerR - border;
        float fillInnerR = innerHoleR + border;
        fill.addCircle(cx, cy, fillOuterR, Path.Direction.CW);
        fill.addCircle(cx, cy, fillInnerR, Path.Direction.CW);

        RectF outerOval = new RectF(cx - fillOuterR, cy - fillOuterR, cx + fillOuterR, cy + fillOuterR);
        RectF innerOval = new RectF(cx - fillInnerR, cy - fillInnerR, cx + fillInnerR, cy + fillInnerR);
        accent.arcTo(outerOval, accentStartDeg, accentSweepDeg, true);
        accent.arcTo(innerOval, accentStartDeg + accentSweepDeg, -accentSweepDeg, false);
        accent.close();
    }

    private static void buildHelpBadge(
            float cx,
            float cy,
            float outerR,
            float border,
            Path outline,
            Path fill,
            Path detail) {
        outline.addCircle(cx, cy, outerR, Path.Direction.CW);
        fill.addCircle(cx, cy, outerR - border, Path.Direction.CW);

        // Clean vector '?' centered inside the circular badge.
        RectF hookOval = new RectF(cx - 1.35f, cy - 2.15f, cx + 1.35f, cy + 0.35f);
        detail.arcTo(hookOval, 195f, 225f, true);
        detail.lineTo(cx, cy + 0.95f);
        detail.moveTo(cx, cy + 1.85f);
        detail.lineTo(cx, cy + 2.25f);
    }
}
