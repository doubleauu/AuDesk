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
}
