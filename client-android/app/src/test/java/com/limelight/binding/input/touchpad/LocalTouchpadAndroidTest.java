package com.limelight.binding.input.touchpad;

import android.app.Activity;
import android.view.InputDevice;
import android.view.MotionEvent;
import android.view.View;
import com.limelight.preferences.PreferenceConfiguration;
import org.junit.Before;
import org.junit.Test;
import org.junit.runner.RunWith;
import org.robolectric.Robolectric;
import org.robolectric.RobolectricTestRunner;
import org.robolectric.annotation.Config;
import org.robolectric.shadows.ShadowBuild;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;
import static org.junit.Assert.*;

@RunWith(RobolectricTestRunner.class)
@Config(sdk=33,shadows={com.limelight.shadows.ShadowMoonBridge.class,com.limelight.shadows.ShadowGameManager.class})
public class LocalTouchpadAndroidTest {
    private Activity activity;
    private LocalTouchpadHandler handler;
    private List<String> buttons;
    private List<short[]> scrolls;
    private PreferenceConfiguration prefs;
    @Before public void setUp() {
        ShadowBuild.setManufacturer("Xiaomi");
        activity=Robolectric.buildActivity(Activity.class).setup().get();
        View view=new View(activity);view.layout(0,0,1000,700);
        prefs=PreferenceConfiguration.readPreferences(activity);
        prefs.xiaomiTouchpadCompat=true;
        buttons=new ArrayList<>();
        scrolls=new ArrayList<>();
        handler=new LocalTouchpadHandler(new MouseButtonLedger((b,d)->buttons.add(b+(d?"D":"U"))),
                view,prefs,(v,e)->{},(x,y)->scrolls.add(new short[]{x,y}),()->{});
        TouchpadDiagnostics.setEnabled(false);
    }
    private MotionEvent event(int action,long time,int count,int buttonState,int tool,int source) {
        return eventAtY(action,time,count,buttonState,tool,source,100);
    }
    private MotionEvent eventAtY(int action,long time,int count,int buttonState,int tool,int source,float y) {
        MotionEvent.PointerProperties[] props=new MotionEvent.PointerProperties[count];
        MotionEvent.PointerCoords[] coords=new MotionEvent.PointerCoords[count];
        for(int i=0;i<count;i++){
            props[i]=new MotionEvent.PointerProperties();props[i].id=i;props[i].toolType=tool;
            coords[i]=new MotionEvent.PointerCoords();coords[i].x=100;coords[i].y=y;coords[i].pressure=1;
        }
        return MotionEvent.obtain(0,time,action,count,props,coords,0,buttonState,1,1,10,0,source,0);
    }
    private void handle(MotionEvent e) {try {assertTrue(handler.handle(null,e,true));}finally{e.recycle();}}
    @Test public void physicalPrimaryButtonReachesSenderOnce() {
        handle(event(MotionEvent.ACTION_DOWN,0,1,MotionEvent.BUTTON_PRIMARY,MotionEvent.TOOL_TYPE_FINGER,InputDevice.SOURCE_MOUSE));
        handle(event(MotionEvent.ACTION_UP,80,1,0,MotionEvent.TOOL_TYPE_FINGER,InputDevice.SOURCE_MOUSE));
        assertEquals(Arrays.asList("1D","1U"),buttons);
    }
    @Test public void pointerIndexedTwoFingerTapReachesRightButton() {
        int finger=MotionEvent.TOOL_TYPE_FINGER, source=InputDevice.SOURCE_TOUCHPAD;
        handle(event(MotionEvent.ACTION_DOWN,0,1,0,finger,source));
        handle(event(MotionEvent.ACTION_POINTER_DOWN|(1<<MotionEvent.ACTION_POINTER_INDEX_SHIFT),20,2,0,finger,source));
        handle(event(MotionEvent.ACTION_POINTER_UP|(1<<MotionEvent.ACTION_POINTER_INDEX_SHIFT),50,2,0,finger,source));
        handle(event(MotionEvent.ACTION_UP,80,1,0,finger,source));
        assertEquals(Arrays.asList("3D","3U"),buttons);
    }
    @Test public void realMouseDoesNotEnterNewTouchpadPath() {
        MotionEvent e=event(MotionEvent.ACTION_DOWN,0,1,MotionEvent.BUTTON_PRIMARY,MotionEvent.TOOL_TYPE_MOUSE,InputDevice.SOURCE_MOUSE);
        try {assertFalse(handler.handle(null,e,true));}finally{e.recycle();}
        assertTrue(buttons.isEmpty());
    }
    @Test public void originalEscRelatedDefaultIsStillOff() {
        PreferenceConfiguration prefs=PreferenceConfiguration.readPreferences(activity);
        assertFalse(prefs.ignoreSynthEvents);
        assertTrue(prefs.xiaomiTouchpadCompat);
        assertFalse(prefs.touchpadDiagnostics);
        assertTrue(prefs.xiaomiTouchpadReverseVertical);
    }
    @Test public void diagnosticsSnapshotStaysLocalAndContainsMetadataOnly() throws Exception {
        TouchpadDiagnostics.setEnabled(true);
        TouchpadDiagnostics.record("action=1 source=0x2002 pointers=1 buttons=0");
        java.io.File snapshot=TouchpadDiagnostics.writeSnapshot(activity);
        assertEquals(activity.getCacheDir().getCanonicalFile(),snapshot.getParentFile().getCanonicalFile());
        java.nio.file.Path file=snapshot.toPath();
        String contents=new String(java.nio.file.Files.readAllBytes(file),java.nio.charset.StandardCharsets.UTF_8);
        assertTrue(contents.contains("pointers=1"));
        assertFalse(contents.contains("PrivateKey"));
        assertFalse(contents.contains("coordinate="));
        TouchpadDiagnostics.setEnabled(false);
    }
    @Test public void diagnosticsProviderUsesIndependentPackageAuthority() {
        android.content.pm.ProviderInfo info=activity.getPackageManager().resolveContentProvider(
                com.limelight.BuildConfig.APPLICATION_ID+".fileprovider",android.content.pm.PackageManager.GET_META_DATA);
        assertNotNull(info);
        assertTrue(info.metaData.getInt("android.support.FILE_PROVIDER_PATHS")!=0);
    }
    @Test public void applicationAllowsNormalInstallationWithoutTestOnlyFlag() {
        assertEquals(0,activity.getApplicationInfo().flags & android.content.pm.ApplicationInfo.FLAG_TEST_ONLY);
    }
    private MotionEvent wheel(int tool) {
        MotionEvent e=event(MotionEvent.ACTION_SCROLL,30,1,0,tool,InputDevice.SOURCE_MOUSE);
        MotionEvent.PointerCoords coords=new MotionEvent.PointerCoords();
        e.getPointerCoords(0,coords);
        coords.setAxisValue(MotionEvent.AXIS_VSCROLL,1);
        coords.setAxisValue(MotionEvent.AXIS_HSCROLL,0.25f);
        MotionEvent.PointerProperties props=new MotionEvent.PointerProperties();
        e.getPointerProperties(0,props);e.recycle();
        return MotionEvent.obtain(0,30,MotionEvent.ACTION_SCROLL,1,new MotionEvent.PointerProperties[]{props},
                new MotionEvent.PointerCoords[]{coords},0,0,1,1,10,0,InputDevice.SOURCE_MOUSE,0);
    }
    @Test public void touchpadVerticalScrollIsReversedButHorizontalIsNot() {
        handle(wheel(MotionEvent.TOOL_TYPE_FINGER));
        assertEquals(1,scrolls.size());assertArrayEquals(new short[]{30,-120},scrolls.get(0));
    }
    @Test public void reverseVerticalCanBeDisabledWithoutChangingHorizontal() {
        prefs.xiaomiTouchpadReverseVertical=false;
        handle(wheel(MotionEvent.TOOL_TYPE_FINGER));
        assertArrayEquals(new short[]{30,120},scrolls.get(0));
    }
    @Test public void rawTwoFingerScrollUsesTheSameVerticalDirectionCorrection() {
        int finger=MotionEvent.TOOL_TYPE_FINGER,source=InputDevice.SOURCE_TOUCHPAD;
        handle(event(MotionEvent.ACTION_DOWN,0,1,0,finger,source));
        handle(event(MotionEvent.ACTION_POINTER_DOWN|(1<<MotionEvent.ACTION_POINTER_INDEX_SHIFT),10,2,0,finger,source));
        handle(eventAtY(MotionEvent.ACTION_MOVE,20,2,0,finger,source,105));
        float targetY=105+Math.max(12,android.view.ViewConfiguration.get(activity).getScaledTouchSlop())*4;
        MotionEvent second=eventAtY(MotionEvent.ACTION_MOVE,40,2,0,finger,source,targetY);
        assertEquals(targetY,second.getY(0),0.01f);handle(second);
        assertFalse(scrolls.isEmpty());assertEquals(0,scrolls.get(0)[0]);assertTrue(scrolls.get(0)[1]<0);
        assertTrue(buttons.isEmpty());
    }
    @Test public void ordinaryMouseWheelIsNotReversedByTouchpadPatch() {
        MotionEvent e=wheel(MotionEvent.TOOL_TYPE_MOUSE);
        try {assertFalse(handler.handle(null,e,true));}finally{e.recycle();}
        assertTrue(scrolls.isEmpty());
    }
    @Test public void newDirectionPreferenceDoesNotResetExistingStreamingSettings() {
        android.content.SharedPreferences saved=activity.getSharedPreferences("settings-preservation-fixture",0);
        saved.edit().putString("list_resolution","3048x2032").putString("list_fps","60")
                .putInt("seekbar_bitrate_kbps",12000).putBoolean("checkbox_mouse_local_cursor",true)
                .putBoolean("checkbox_ignore_synth_events",false).putString("existing-custom-setting","keep-me").commit();
        java.util.Map<String,?> before=new java.util.HashMap<>(saved.getAll());
        PreferenceConfiguration current=PreferenceConfiguration.readPreferences(activity,saved);
        assertEquals(3048,current.width);assertEquals(2032,current.height);assertEquals(60,current.fps,0.01);
        assertEquals(12000,current.bitrate);assertTrue(current.enableMouseLocalCursor);assertFalse(current.ignoreSynthEvents);
        assertTrue(current.xiaomiTouchpadReverseVertical);
        for(String key:before.keySet())assertEquals(key,before.get(key),saved.getAll().get(key));
    }
    @Test public void capturedInputDiagnosticsLogsAxesHistoryPointersAndCaptureChange() throws Exception {
        TouchpadDiagnostics.setEnabled(true);
        try {
            TouchpadDiagnostics.pointerCaptureChanged(true,false,true);
            MotionEvent.PointerProperties[] props=new MotionEvent.PointerProperties[2];
            MotionEvent.PointerCoords[] c0=new MotionEvent.PointerCoords[2];
            MotionEvent.PointerCoords[] c1=new MotionEvent.PointerCoords[2];
            for(int i=0;i<2;i++) {
                props[i]=new MotionEvent.PointerProperties();
                props[i].id=i+5;
                props[i].toolType=MotionEvent.TOOL_TYPE_FINGER;
                c0[i]=new MotionEvent.PointerCoords();
                c1[i]=new MotionEvent.PointerCoords();
            }
            c0[0].x=10f;c0[0].y=20f;c0[0].setAxisValue(MotionEvent.AXIS_RELATIVE_X,1.5f);c0[0].setAxisValue(MotionEvent.AXIS_RELATIVE_Y,-2.0f);
            c0[1].x=30f;c0[1].y=40f;
            c1[0].x=12f;c1[0].y=25f;c1[0].setAxisValue(MotionEvent.AXIS_RELATIVE_X,2.5f);c1[0].setAxisValue(MotionEvent.AXIS_RELATIVE_Y,-3.0f);
            c1[1].x=31f;c1[1].y=41f;
            MotionEvent ev=MotionEvent.obtain(100,110,MotionEvent.ACTION_MOVE,2,props,c0,0,0,1,1,10,0,InputDevice.SOURCE_TOUCHPAD,0);
            try {
                ev.addBatch(115,c1,0);
                TouchpadDiagnostics.inputPath("captured",ev,true,false);
            } finally {
                ev.recycle();
            }
            java.io.File snapshot=TouchpadDiagnostics.writeSnapshot(activity);
            String contents=new String(java.nio.file.Files.readAllBytes(snapshot.toPath()),java.nio.charset.StandardCharsets.UTF_8);
            assertTrue("actual:\n"+contents,contents.contains("captureChange hasCapture=true cursorVis=false grabbed=true"));
            assertTrue("actual:\n"+contents,contents.contains("path=captured"));
            assertTrue("actual:\n"+contents,contents.contains("captured=true"));
            assertTrue("actual:\n"+contents,contents.contains("pointers=2 hist=1"));
            assertTrue("actual:\n"+contents,contents.contains("p0={id:5,tool:1,x:12.00,y:25.00,"));
            assertTrue("actual:\n"+contents,contents.contains("p1={id:6,tool:1,x:31.00,y:41.00,"));
            assertTrue("actual:\n"+contents,contents.contains("sumX=22.00 sumY=45.00"));
            assertFalse("actual:\n"+contents,contents.contains("coordinate="));
        } finally {
            TouchpadDiagnostics.setEnabled(false);
        }
    }
    @Test public void capturedInputDiagnosticsSumsHistoricalRelativeAxesAndScroll() throws Exception {
        TouchpadDiagnostics.setEnabled(true);
        try {
            MotionEvent ev=org.mockito.Mockito.mock(MotionEvent.class);
            org.mockito.Mockito.when(ev.getEventTime()).thenReturn(210L);
            org.mockito.Mockito.when(ev.getDownTime()).thenReturn(200L);
            org.mockito.Mockito.when(ev.getActionMasked()).thenReturn(MotionEvent.ACTION_SCROLL);
            org.mockito.Mockito.when(ev.getSource()).thenReturn(InputDevice.SOURCE_MOUSE_RELATIVE);
            org.mockito.Mockito.when(ev.getDeviceId()).thenReturn(11);
            org.mockito.Mockito.when(ev.getPointerCount()).thenReturn(1);
            org.mockito.Mockito.when(ev.getHistorySize()).thenReturn(1);
            org.mockito.Mockito.when(ev.getPointerId(0)).thenReturn(0);
            org.mockito.Mockito.when(ev.getToolType(0)).thenReturn(MotionEvent.TOOL_TYPE_MOUSE);
            org.mockito.Mockito.when(ev.getX(0)).thenReturn(3.0f);
            org.mockito.Mockito.when(ev.getY(0)).thenReturn(-4.0f);
            org.mockito.Mockito.when(ev.getAxisValue(MotionEvent.AXIS_X,0)).thenReturn(3.0f);
            org.mockito.Mockito.when(ev.getAxisValue(MotionEvent.AXIS_Y,0)).thenReturn(-4.0f);
            org.mockito.Mockito.when(ev.getHistoricalAxisValue(MotionEvent.AXIS_X,0,0)).thenReturn(1.0f);
            org.mockito.Mockito.when(ev.getHistoricalAxisValue(MotionEvent.AXIS_Y,0,0)).thenReturn(-2.0f);
            org.mockito.Mockito.when(ev.getAxisValue(MotionEvent.AXIS_RELATIVE_X,0)).thenReturn(2.5f);
            org.mockito.Mockito.when(ev.getAxisValue(MotionEvent.AXIS_RELATIVE_Y,0)).thenReturn(-3.0f);
            org.mockito.Mockito.when(ev.getHistoricalAxisValue(MotionEvent.AXIS_RELATIVE_X,0,0)).thenReturn(1.5f);
            org.mockito.Mockito.when(ev.getHistoricalAxisValue(MotionEvent.AXIS_RELATIVE_Y,0,0)).thenReturn(-2.0f);
            org.mockito.Mockito.when(ev.getAxisValue(MotionEvent.AXIS_VSCROLL)).thenReturn(-1.0f);
            org.mockito.Mockito.when(ev.getAxisValue(MotionEvent.AXIS_HSCROLL)).thenReturn(0.5f);
            TouchpadDiagnostics.inputPath("captured",ev,true,false);
            java.io.File snapshot=TouchpadDiagnostics.writeSnapshot(activity);
            String contents=new String(java.nio.file.Files.readAllBytes(snapshot.toPath()),java.nio.charset.StandardCharsets.UTF_8);
            assertTrue("actual:\n"+contents,contents.contains("p0={id:0,tool:3,x:3.00,y:-4.00,rx:2.50,ry:-3.00}"));
            assertTrue("actual:\n"+contents,contents.contains("sumX=4.00 sumY=-6.00 sumRX=4.00 sumRY=-5.00"));
            assertTrue("actual:\n"+contents,contents.contains("vscroll=-1.00 hscroll=0.50"));
        } finally {
            TouchpadDiagnostics.setEnabled(false);
        }
    }
    @Test public void disabledDiagnosticsRecordsNothing() throws Exception {
        TouchpadDiagnostics.setEnabled(false);
        TouchpadDiagnostics.pointerCaptureChanged(true,false,true);
        MotionEvent e=event(MotionEvent.ACTION_MOVE,10,1,0,MotionEvent.TOOL_TYPE_MOUSE,InputDevice.SOURCE_MOUSE_RELATIVE);
        try {
            TouchpadDiagnostics.inputPath("captured",e,true,false);
        } finally {
            e.recycle();
        }
        java.io.File snapshot=TouchpadDiagnostics.writeSnapshot(activity);
        String contents=new String(java.nio.file.Files.readAllBytes(snapshot.toPath()),java.nio.charset.StandardCharsets.UTF_8);
        assertTrue(contents.contains("No events."));
        assertFalse(contents.contains("path=captured"));
    }
    @Test public void streamViewForwardsPointerCaptureChangeCallback() {
        com.limelight.ui.StreamView view=new com.limelight.ui.StreamView(activity);
        List<Boolean> observed=new ArrayList<>();
        view.setInputCallbacks(new com.limelight.ui.StreamView.InputCallbacks() {
            @Override public boolean handleKeyUp(android.view.KeyEvent event) { return false; }
            @Override public boolean handleKeyDown(android.view.KeyEvent event) { return false; }
            @Override public boolean handleCommitText(CharSequence text) { return false; }
            @Override public boolean handleDeleteSurroundingText(int beforeLength, int afterLength) { return false; }
            @Override public boolean handleFocusChange(boolean hasWindowFocus) { return false; }
            @Override public boolean isOnExternalDisplay() { return false; }
            @Override public void handlePointerCaptureChange(boolean hasCapture) { observed.add(hasCapture); }
        });
        view.onPointerCaptureChange(true);
        view.onPointerCaptureChange(false);
        assertEquals(Arrays.asList(Boolean.TRUE,Boolean.FALSE),observed);
    }
}
