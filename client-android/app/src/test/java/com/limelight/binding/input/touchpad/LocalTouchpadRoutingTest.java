package com.limelight.binding.input.touchpad;

import android.view.InputDevice;
import android.view.MotionEvent;
import org.junit.Test;
import static org.junit.Assert.*;

public class LocalTouchpadRoutingTest {
    private boolean eligible(boolean enabled,String vendor,boolean visible,boolean captured,int source,int tool,boolean known) {
        return LocalTouchpadHandler.isEligible(enabled,vendor,visible,captured,source,tool,known);
    }
    @Test public void localXiaomiFingerMouseAndTouchpadAreHandled() {
        assertTrue(eligible(true,"Xiaomi",true,false,InputDevice.SOURCE_MOUSE,MotionEvent.TOOL_TYPE_FINGER,false));
        assertTrue(eligible(true,"Xiaomi",true,false,InputDevice.SOURCE_TOUCHPAD,MotionEvent.TOOL_TYPE_FINGER,false));
    }
    @Test public void ordinaryMouseStaysOnUpstreamPath() {
        assertFalse(eligible(true,"Xiaomi",true,false,InputDevice.SOURCE_MOUSE,MotionEvent.TOOL_TYPE_MOUSE,false));
    }
    @Test public void touchscreenStylusAndEraserStayOnUpstreamPath() {
        assertFalse(eligible(true,"Xiaomi",true,false,InputDevice.SOURCE_TOUCHSCREEN,MotionEvent.TOOL_TYPE_FINGER,false));
        assertFalse(eligible(true,"Xiaomi",true,false,InputDevice.SOURCE_MOUSE,MotionEvent.TOOL_TYPE_STYLUS,true));
        assertFalse(eligible(true,"Xiaomi",true,false,InputDevice.SOURCE_MOUSE,MotionEvent.TOOL_TYPE_ERASER,true));
    }
    @Test public void captureAndHiddenCursorModesAreNotChanged() {
        assertFalse(eligible(true,"Xiaomi",false,false,InputDevice.SOURCE_MOUSE,MotionEvent.TOOL_TYPE_FINGER,false));
        assertFalse(eligible(true,"Xiaomi",true,true,InputDevice.SOURCE_TOUCHPAD,MotionEvent.TOOL_TYPE_FINGER,false));
        assertFalse(eligible(true,"Xiaomi",true,false,InputDevice.SOURCE_MOUSE_RELATIVE,MotionEvent.TOOL_TYPE_FINGER,true));
    }
    @Test public void otherManufacturersAndDexStayOnUpstreamPath() {
        assertFalse(eligible(true,"Samsung",true,false,InputDevice.SOURCE_MOUSE,MotionEvent.TOOL_TYPE_FINGER,false));
        assertFalse(eligible(true,"Xiaomi",true,false,12290,MotionEvent.TOOL_TYPE_FINGER,false));
    }
    @Test public void compatSwitchCanDisablePatch() {
        assertFalse(eligible(false,"Xiaomi",true,false,InputDevice.SOURCE_MOUSE,MotionEvent.TOOL_TYPE_FINGER,false));
    }
    @Test public void knownTouchpadButtonEventsCanChangeToolType() {
        assertTrue(eligible(true,"Xiaomi",true,false,InputDevice.SOURCE_MOUSE,MotionEvent.TOOL_TYPE_MOUSE,true));
    }
}
