package com.limelight.binding.input.touchpad;

import android.os.Build;
import android.view.InputDevice;
import android.view.MotionEvent;
import android.view.View;
import android.view.ViewConfiguration;
import com.limelight.preferences.PreferenceConfiguration;
import java.util.HashMap;
import java.util.Map;

/** Narrow Android adapter for Xiaomi uncaptured physical touchpads; other input uses upstream code. */
public final class LocalTouchpadHandler {
    public interface PositionSender { void send(View view, MotionEvent event); }
    public interface ScrollSender { void send(short horizontal, short vertical); }
    private final Map<Integer,LocalTouchpadState> states=new HashMap<>();
    private final MouseButtonLedger buttons;
    private final View streamView;
    private final PreferenceConfiguration prefs;
    private final PositionSender position;
    private final ScrollSender scroll;
    private final Runnable vibrate;
    private View currentView;
    private MotionEvent currentEvent;

    public LocalTouchpadHandler(MouseButtonLedger buttons, View streamView,
            PreferenceConfiguration prefs, PositionSender position, ScrollSender scroll, Runnable vibrate) {
        this.buttons=buttons;this.streamView=streamView;this.prefs=prefs;
        this.position=position;this.scroll=scroll;this.vibrate=vibrate;
    }

    public static boolean isEligible(boolean enabled, String manufacturer, boolean visible,
                                     boolean captured, int source, int tool, boolean knownDevice) {
        if (!enabled || !visible || captured || !"xiaomi".equalsIgnoreCase(manufacturer) || source==12290) return false;
        if (tool==MotionEvent.TOOL_TYPE_STYLUS || tool==MotionEvent.TOOL_TYPE_ERASER) return false;
        boolean touchpad=(source&InputDevice.SOURCE_TOUCHPAD)==InputDevice.SOURCE_TOUCHPAD;
        boolean mouse=(source&InputDevice.SOURCE_MOUSE)==InputDevice.SOURCE_MOUSE;
        return (touchpad || mouse) && (tool==MotionEvent.TOOL_TYPE_FINGER || knownDevice);
    }

    public boolean handle(View view, MotionEvent event, boolean cursorVisible) {
        int id=event.getDeviceId();
        boolean eligible=isEligible(prefs.xiaomiTouchpadCompat,Build.MANUFACTURER,cursorVisible,
                streamView.hasPointerCapture(),event.getSource(),
                event.getPointerCount()>0 ? event.getToolType(0) : MotionEvent.TOOL_TYPE_UNKNOWN,
                id>0 && states.containsKey(id));
        if (!eligible) {
            TouchpadDiagnostics.motion(event,false,false,false);
            return false;
        }
        currentView=view!=null ? view : streamView;
        currentEvent=event;
        LocalTouchpadState state=states.get(id);
        if (state==null) {
            state=new LocalTouchpadState(buttons,Integer.valueOf(id),new LocalTouchpadState.Output() {
                @Override public void position() { position.send(currentView,currentEvent); }
                @Override public void scroll(float x,float y) {
                    float vertical=prefs.xiaomiTouchpadReverseVertical ? -y : y;
                    scroll.send((short)Math.max(Short.MIN_VALUE,Math.min(Short.MAX_VALUE,x)),
                            (short)Math.max(Short.MIN_VALUE,Math.min(Short.MAX_VALUE,vertical)));
                }
                @Override public void dragStarted() { vibrate.run(); }
            },Math.max(12,ViewConfiguration.get(streamView.getContext()).getScaledTouchSlop()),
                    prefs.trackpadDragDropThreshold,prefs.trackpadSensitivityX/100f*2,
                    prefs.trackpadSensitivityY/100f*3);
            states.put(id,state);
        }
        LocalTouchpadState.Sample sample=new LocalTouchpadState.Sample();
        sample.action=event.getActionMasked();
        sample.time=event.getEventTime();
        sample.pointers=event.getPointerCount();
        int allowed=prefs.mouseNavButtons ? 31 : 7;
        sample.buttons=event.getButtonState()&allowed;
        sample.actionButton=Build.VERSION.SDK_INT>=23 ? event.getActionButton()&allowed : 0;
        sample.cancelled=Build.VERSION.SDK_INT>=33 && (event.getFlags()&MotionEvent.FLAG_CANCELED)!=0;
        sample.classifiedScroll=Build.VERSION.SDK_INT>=29 &&
                event.getClassification()==MotionEvent.CLASSIFICATION_TWO_FINGER_SWIPE;
        for(int i=0;i<sample.pointers;i++) {
            sample.x+=event.getX(i)/sample.pointers;
            sample.y+=event.getY(i)/sample.pointers;
        }
        if(prefs.trackpadSwapAxis) { float x=sample.x;sample.x=sample.y;sample.y=x; }
        if(sample.action==MotionEvent.ACTION_SCROLL) {
            sample.hasNativeScroll=true;
            sample.nativeScrollX=event.getAxisValue(MotionEvent.AXIS_HSCROLL)*120;
            sample.nativeScrollY=event.getAxisValue(MotionEvent.AXIS_VSCROLL)*120;
        } else if(Build.VERSION.SDK_INT>=34 && sample.classifiedScroll) {
            float x=event.getAxisValue(MotionEvent.AXIS_GESTURE_SCROLL_X_DISTANCE);
            float y=event.getAxisValue(MotionEvent.AXIS_GESTURE_SCROLL_Y_DISTANCE);
            InputDevice device=event.getDevice();
            sample.hasNativeScroll=x!=0 || y!=0 || (device!=null &&
                    (device.getMotionRange(MotionEvent.AXIS_GESTURE_SCROLL_X_DISTANCE,event.getSource())!=null ||
                     device.getMotionRange(MotionEvent.AXIS_GESTURE_SCROLL_Y_DISTANCE,event.getSource())!=null));
            if(prefs.trackpadSwapAxis) { float temp=x;x=y;y=temp; }
            sample.nativeScrollX=-x*prefs.trackpadSensitivityX/100f*2;
            sample.nativeScrollY=y*prefs.trackpadSensitivityY/100f*3;
        }
        state.process(sample);
        TouchpadDiagnostics.motion(event,true,state.isScrolling(),state.isDragging());
        currentView=null;
        currentEvent=null;
        return true;
    }

    public void cancelSynthetic(String reason) {
        for(LocalTouchpadState state:states.values()) state.cancelGesture();
        TouchpadDiagnostics.record("cancelSynthetic reason="+reason);
    }
}
