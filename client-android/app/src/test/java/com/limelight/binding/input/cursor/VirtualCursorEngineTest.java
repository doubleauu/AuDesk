package com.limelight.binding.input.cursor;

import com.limelight.binding.input.touchpad.MouseButtonLedger;
import org.junit.Test;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;
import static org.junit.Assert.*;

public class VirtualCursorEngineTest {
    private static final int SRC_MOUSE_REL = 0x20004;
    private static final int SRC_TOUCHPAD = 0x100008;
    private static final int SRC_CLASS_POS = 0x00000008;
    private static final int SRC_TOUCHSCREEN = 0x1002;
    private static final int TOOL_MOUSE = 3;
    private static final int TOOL_FINGER = 1;
    private static final int TOOL_STYLUS = 2;

    @Test
    public void threeByThreeGridMapsOverlayAndRemoteExactlyWithLetterbox() {
        // 16:9 stream (2560x1440) centered inside a 3:2 tablet with 120px top/bottom letterbox
        CursorGeometrySnapshot geo = new CursorGeometrySnapshot(0f, 120f, 2400f, 1350f, 1f, 1f, 2560, 1440);
        assertTrue(geo.isValid());
        assertTrue(geo.isStandardUnzoomedLayout());

        float[] grid = {0f, 0.5f, 1f};
        for (float u : grid) {
            for (float v : grid) {
                assertEquals(u * 2400f, geo.overlayXFor(u), 0.01f);
                assertEquals(120f + v * 1350f, geo.overlayYFor(v), 0.01f);
                assertEquals((short) Math.round(u * 2559), geo.remoteXFor(u));
                assertEquals((short) Math.round(v * 1439), geo.remoteYFor(v));
            }
        }
        assertEquals(0, geo.remoteXFor(0f));
        assertEquals(2559, geo.remoteXFor(1f));
        assertEquals(0, geo.remoteYFor(0f));
        assertEquals(1439, geo.remoteYFor(1f));
    }

    @Test
    public void subPixelMovementsAccumulateWithoutTruncationLoss() {
        CursorGeometrySnapshot geo = new CursorGeometrySnapshot(0f, 0f, 1920f, 1080f, 1f, 1f, 1920, 1080);
        VirtualCursorEngine engine = new VirtualCursorEngine();
        engine.reanchor(0f, 0f);
        engine.setSensitivityPercent(30); // 0.3px per 1-count delta

        VirtualCursorEngine.CursorUpdate last = null;
        for (int i = 0; i < 10; i++) {
            last = engine.applyRelativeDelta(1f, 1f, geo);
        }
        assertNotNull(last);
        assertEquals(3, last.remoteX);
        assertEquals(3, last.remoteY);
        assertEquals(3f, last.overlayX, 0.05f);
        assertEquals(3f, last.overlayY, 0.05f);
    }

    @Test
    public void isotropicDeltaMovesEqualHostPixelsOnNonSquareResolution() {
        CursorGeometrySnapshot geo = new CursorGeometrySnapshot(100f, 50f, 2000f, 1250f, 1f, 1f, 2560, 1600);
        VirtualCursorEngine engine = new VirtualCursorEngine();
        engine.reanchor(0f, 0f);
        engine.setSensitivityPercent(100);

        VirtualCursorEngine.CursorUpdate update = engine.applyRelativeDelta(200f, 200f, geo);
        assertNotNull(update);
        assertEquals(200, update.remoteX);
        assertEquals(200, update.remoteY);
        assertTrue(update.moved);
    }

    @Test
    public void cursorClampsInsideStreamBounds() {
        CursorGeometrySnapshot geo = new CursorGeometrySnapshot(50f, 25f, 1000f, 500f, 1f, 1f, 1920, 1080);
        VirtualCursorEngine engine = new VirtualCursorEngine();
        VirtualCursorEngine.CursorUpdate topLeft = engine.applyRelativeDelta(-99999f, -99999f, geo);
        assertEquals(0f, topLeft.normX, 0f);
        assertEquals(0f, topLeft.normY, 0f);
        assertEquals(50f, topLeft.overlayX, 0.01f);
        assertEquals(25f, topLeft.overlayY, 0.01f);
        assertEquals(0, topLeft.remoteX);
        assertEquals(0, topLeft.remoteY);

        VirtualCursorEngine.CursorUpdate bottomRight = engine.applyRelativeDelta(99999f, 99999f, geo);
        assertEquals(1f, bottomRight.normX, 0f);
        assertEquals(1f, bottomRight.normY, 0f);
        assertEquals(1050f, bottomRight.overlayX, 0.01f);
        assertEquals(525f, bottomRight.overlayY, 0.01f);
        assertEquals(1919, bottomRight.remoteX);
        assertEquals(1079, bottomRight.remoteY);
    }

    @Test
    public void zoomedLayoutSuspendsM1VirtualCursorActivation() {
        CursorGeometrySnapshot zoomed = new CursorGeometrySnapshot(0f, 0f, 1920f, 1080f, 1.5f, 1.5f, 1920, 1080);
        assertTrue(zoomed.isValid());
        assertFalse(zoomed.isStandardUnzoomedLayout());
        assertFalse(VirtualCursorEngine.canActivate(true, true, true, true, false, false, zoomed));

        CursorGeometrySnapshot standard = new CursorGeometrySnapshot(0f, 0f, 1920f, 1080f, 1f, 1f, 1920, 1080);
        assertTrue(VirtualCursorEngine.canActivate(true, true, true, true, false, false, standard));
        assertFalse(VirtualCursorEngine.canActivate(false, true, true, true, false, false, standard));
        assertFalse(VirtualCursorEngine.canActivate(true, false, true, true, false, false, standard));
        assertFalse(VirtualCursorEngine.canActivate(true, true, false, true, false, false, standard));
        assertFalse(VirtualCursorEngine.canActivate(true, true, true, false, false, false, standard));
        assertFalse(VirtualCursorEngine.canActivate(true, true, true, true, true, false, standard));
        assertFalse(VirtualCursorEngine.canActivate(true, true, true, true, false, true, standard));
    }

    @Test
    public void preBranchClassificationRoutesOnlyExternalCapturedMouse() {
        assertEquals(VirtualCursorEngine.CapturedInputRoute.VIRTUAL_MOUSE,
                VirtualCursorEngine.classifyEvent(true, true, SRC_MOUSE_REL, TOOL_MOUSE,
                        SRC_MOUSE_REL, SRC_TOUCHPAD, SRC_CLASS_POS, TOOL_MOUSE));

        assertEquals(VirtualCursorEngine.CapturedInputRoute.CAPTURED_TOUCHPAD,
                VirtualCursorEngine.classifyEvent(true, true, SRC_TOUCHPAD, TOOL_FINGER,
                        SRC_MOUSE_REL, SRC_TOUCHPAD, SRC_CLASS_POS, TOOL_MOUSE));

        assertEquals(VirtualCursorEngine.CapturedInputRoute.PASSTHROUGH,
                VirtualCursorEngine.classifyEvent(true, true, SRC_TOUCHSCREEN, TOOL_FINGER,
                        SRC_MOUSE_REL, SRC_TOUCHPAD, SRC_CLASS_POS, TOOL_MOUSE));

        assertEquals(VirtualCursorEngine.CapturedInputRoute.PASSTHROUGH,
                VirtualCursorEngine.classifyEvent(true, true, SRC_TOUCHSCREEN, TOOL_STYLUS,
                        SRC_MOUSE_REL, SRC_TOUCHPAD, SRC_CLASS_POS, TOOL_MOUSE));

        assertEquals(VirtualCursorEngine.CapturedInputRoute.PASSTHROUGH,
                VirtualCursorEngine.classifyEvent(true, false, SRC_MOUSE_REL, TOOL_MOUSE,
                        SRC_MOUSE_REL, SRC_TOUCHPAD, SRC_CLASS_POS, TOOL_MOUSE));
    }

    @Test
    public void mouseButtonLedgerClearsSingleOwnerAndAllOwnersCleanly() {
        List<String> sent = new ArrayList<>();
        MouseButtonLedger ledger = new MouseButtonLedger((b, down) -> sent.add(b + (down ? "D" : "U")));
        ledger.setButton(1, 1, true);
        ledger.setButton(2, 1, true);
        ledger.setButton(2, 3, true);
        assertEquals(Arrays.asList("1D", "3D"), sent);

        ledger.clearOwner(2);
        // Button 1 still held by device 1; button 3 released immediately
        assertEquals(Arrays.asList("1D", "3D", "3U"), sent);
        assertTrue(ledger.isDown(1));
        assertFalse(ledger.isDown(3));

        ledger.clearAll();
        assertEquals(Arrays.asList("1D", "3D", "3U", "1U"), sent);
        assertFalse(ledger.isDown(1));
    }
}
