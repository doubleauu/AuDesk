package com.limelight.binding.input.cursor;

import android.content.ContentResolver;
import android.os.Build;
import android.provider.Settings;
import android.view.Choreographer;
import android.view.InputDevice;
import android.view.MotionEvent;

import com.limelight.binding.input.touchpad.MouseButtonLedger;
import com.limelight.preferences.PreferenceConfiguration;

import java.util.HashMap;
import java.util.Map;

/** Converts raw Android Pointer Capture samples into touchpad gestures with smooth VSync momentum scrolling. */
public final class CapturedTouchpadHandler {
    private static final float BASE_SCROLL_SCALE_X = 0.36f;
    private static final float BASE_SCROLL_SCALE_Y = 0.48f;

    private static final class DeviceState {
        final CapturedTouchpadEngine engine;
        final float planeScale;
        final CapturedTouchpadEngine.Sample sample = new CapturedTouchpadEngine.Sample();

        boolean hasRelativeAxes;
        int lastPointerId = -1;
        float lastX, lastY;

        DeviceState(CapturedTouchpadEngine engine, float planeScale, boolean hasRelativeAxes) {
            this.engine = engine;
            this.planeScale = planeScale;
            this.hasRelativeAxes = hasRelativeAxes;
        }
    }

    private final Map<Integer, DeviceState> devices = new HashMap<>();
    private final MouseButtonLedger ledger;
    private final PreferenceConfiguration prefs;
    private final ContentResolver resolver;
    private final CapturedTouchpadEngine.Output output;

    // Coalesce historical scroll outputs within a single MotionEvent into one smooth packet.
    private boolean batchingScroll;
    private int batchedScrollX;
    private int batchedScrollY;

    // Single Choreographer loop driving active kinetic momentum scrolling.
    private boolean flingScheduled;
    private long lastFlingFrameNanos;
    private final Choreographer.FrameCallback flingCallback = new Choreographer.FrameCallback() {
        @Override
        public void doFrame(long frameTimeNanos) {
            flingScheduled = false;
            float dtMs = lastFlingFrameNanos == 0L
                    ? 8.33f
                    : (frameTimeNanos - lastFlingFrameNanos) / 1_000_000f;
            lastFlingFrameNanos = frameTimeNanos;

            boolean anyActive = false;
            for (DeviceState state : devices.values()) {
                if (state.engine.advanceFling(dtMs)) {
                    anyActive = true;
                }
            }
            if (anyActive) {
                scheduleFlingFrame();
            } else {
                lastFlingFrameNanos = 0L;
            }
        }
    };

    private final CapturedTouchpadEngine.Output coalescingOutput = new CapturedTouchpadEngine.Output() {
        @Override
        public void moveCursor(float dx, float dy) {
            output.moveCursor(dx, dy);
        }

        @Override
        public void scroll(short horizontal, short vertical) {
            if (batchingScroll) {
                batchedScrollX += horizontal;
                batchedScrollY += vertical;
            } else {
                output.scroll(horizontal, vertical);
            }
        }

        @Override
        public void dragStarted() {
            output.dragStarted();
        }

        @Override
        public void onFlingStarted() {
            lastFlingFrameNanos = 0L;
            scheduleFlingFrame();
        }
    };

    public CapturedTouchpadHandler(MouseButtonLedger ledger, PreferenceConfiguration prefs,
                                   ContentResolver resolver, CapturedTouchpadEngine.Output output) {
        this.ledger = ledger;
        this.prefs = prefs;
        this.resolver = resolver;
        this.output = output;
    }

    private void scheduleFlingFrame() {
        if (!flingScheduled) {
            flingScheduled = true;
            Choreographer.getInstance().postFrameCallback(flingCallback);
        }
    }

    private void cancelFlingCallback() {
        if (flingScheduled) {
            flingScheduled = false;
            Choreographer.getInstance().removeFrameCallback(flingCallback);
        }
        lastFlingFrameNanos = 0L;
    }

    public boolean handle(MotionEvent event) {
        if (event.getPointerCount() == 0) return false;
        int deviceId = event.getDeviceId();
        DeviceState state = devices.get(deviceId);
        if (state == null) {
            state = createDeviceState(event, deviceId);
            devices.put(deviceId, state);
        }

        CapturedTouchpadEngine.Sample sample = state.sample;
        sample.action = event.getActionMasked();
        sample.pointers = event.getPointerCount();
        int allowedButtons = prefs.mouseNavButtons ? 31 : 7;
        sample.buttons = event.getButtonState() & allowedButtons;
        sample.actionButton = event.getActionButton() & allowedButtons;
        sample.cancelled = Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU &&
                (event.getFlags() & MotionEvent.FLAG_CANCELED) != 0;

        batchingScroll = true;
        batchedScrollX = 0;
        batchedScrollY = 0;
        try {
            if (sample.action == MotionEvent.ACTION_MOVE && !sample.cancelled) {
                // Gain uses the time and displacement of each sensor sample even when Android batches them.
                for (int h = 0; h < event.getHistorySize(); h++) {
                    processFrame(state, event, h);
                    if (devices.get(deviceId) != state) return true;
                }
            }
            processFrame(state, event, -1);
        } finally {
            batchingScroll = false;
            if (batchedScrollX != 0 || batchedScrollY != 0) {
                short outX = (short) Math.max(Short.MIN_VALUE, Math.min(Short.MAX_VALUE, batchedScrollX));
                short outY = (short) Math.max(Short.MIN_VALUE, Math.min(Short.MAX_VALUE, batchedScrollY));
                batchedScrollX = 0;
                batchedScrollY = 0;
                output.scroll(outX, outY);
            }
        }
        return true;
    }

    private static void processFrame(DeviceState state, MotionEvent event, int history) {
        boolean historical = history >= 0;
        CapturedTouchpadEngine.Sample s = state.sample;
        s.eventTime = historical ? event.getHistoricalEventTime(history) : event.getEventTime();
        float x = historical ? event.getHistoricalX(0, history) : event.getX(0);
        float y = historical ? event.getHistoricalY(0, history) : event.getY(0);
        s.centroidX = x * state.planeScale;
        s.centroidY = y * state.planeScale;
        s.spanX = s.spanY = s.dx = s.dy = 0f;
        if (s.pointers == 2) {
            float x2 = historical ? event.getHistoricalX(1, history) : event.getX(1);
            float y2 = historical ? event.getHistoricalY(1, history) : event.getY(1);
            s.centroidX = (x + x2) * 0.5f * state.planeScale;
            s.centroidY = (y + y2) * 0.5f * state.planeScale;
            float order = event.getPointerId(0) < event.getPointerId(1) ? 1f : -1f;
            s.spanX = (x2 - x) * order * state.planeScale;
            s.spanY = (y2 - y) * order * state.planeScale;
        }

        int id = event.getPointerId(0);
        if (s.action == MotionEvent.ACTION_MOVE && s.pointers <= 2) {
            float relativeX = axis(event, MotionEvent.AXIS_RELATIVE_X, history);
            float relativeY = axis(event, MotionEvent.AXIS_RELATIVE_Y, history);
            // Some vendor devices send relative axes without advertising their ranges.
            state.hasRelativeAxes |= relativeX != 0f || relativeY != 0f;
            if (state.hasRelativeAxes) {
                // For a held button, follow the leading contact when a second finger is parked.
                s.dx = relativeX * state.planeScale;
                s.dy = relativeY * state.planeScale;
            } else if (state.lastPointerId == id) {
                s.dx = (x - state.lastX) * state.planeScale;
                s.dy = (y - state.lastY) * state.planeScale;
            }
        }

        // Button-only and topology events do not establish a displacement sample.
        if (s.cancelled || s.action == MotionEvent.ACTION_UP || s.action == MotionEvent.ACTION_CANCEL ||
                s.action == MotionEvent.ACTION_POINTER_DOWN || s.action == MotionEvent.ACTION_POINTER_UP) {
            state.lastPointerId = -1;
        } else if (s.action == MotionEvent.ACTION_DOWN || s.action == MotionEvent.ACTION_MOVE) {
            state.lastPointerId = id;
            state.lastX = x;
            state.lastY = y;
        }
        state.engine.process(s);
    }

    private static float axis(MotionEvent event, int axis, int history) {
        return history < 0 ? event.getAxisValue(axis, 0)
                : event.getHistoricalAxisValue(axis, 0, history);
    }

    static boolean readNaturalScrolling(ContentResolver resolver) {
        try {
            int xiaomi = Settings.Secure.getInt(resolver, "touchpad_gesture_naturalscroll", -1);
            if (xiaomi == 0 || xiaomi == 1) return xiaomi == 1;
        } catch (SecurityException ignored) {
            // Try the Android setting when the vendor key is private.
        }
        // AOSP defaults natural scroll on. Some releases restrict reads of hidden settings.
        try {
            return Settings.System.getInt(resolver, "touchpad_natural_scrolling", 1) == 1;
        } catch (SecurityException ignored) {
            return true;
        }
    }

    private DeviceState createDeviceState(MotionEvent event, int deviceId) {
        InputDevice device = event.getDevice();
        int source = event.getSource();
        InputDevice.MotionRange range = device == null ? null : device.getMotionRange(MotionEvent.AXIS_X, source);
        float planeScale = range == null || range.getRange() <= 0f ? 1f
                : CapturedTouchpadEngine.REFERENCE_WIDTH / range.getRange();
        boolean hasRelativeAxes = device != null &&
                (device.getMotionRange(MotionEvent.AXIS_RELATIVE_X, source) != null ||
                        device.getMotionRange(MotionEvent.AXIS_RELATIVE_Y, source) != null);
        CapturedTouchpadEngine engine = new CapturedTouchpadEngine(
                ledger, Integer.valueOf(deviceId), coalescingOutput,
                Math.max(0.2f, prefs.touchPadSensitivity / 100f),
                Math.max(0.2f, prefs.touchPadYSensitity / 100f),
                prefs.trackpadSensitivityX / 100f * BASE_SCROLL_SCALE_X,
                prefs.trackpadSensitivityY / 100f * BASE_SCROLL_SCALE_Y,
                readNaturalScrolling(resolver), prefs.xiaomiTouchpadReverseVertical, prefs.trackpadSwapAxis,
                prefs.trackpadDragDropThreshold);
        return new DeviceState(engine, planeScale, hasRelativeAxes);
    }

    public void interruptTaps() {
        cancelFlingCallback();
        for (DeviceState state : devices.values()) state.engine.interruptTap();
    }

    public void resetDevice(int deviceId) {
        DeviceState state = devices.remove(deviceId);
        if (state != null) state.engine.resetAll();
        boolean anyFlinging = false;
        for (DeviceState remaining : devices.values()) {
            if (remaining.engine.isFlinging()) {
                anyFlinging = true;
                break;
            }
        }
        if (!anyFlinging) {
            cancelFlingCallback();
        }
    }

    public void resetAll() {
        cancelFlingCallback();
        for (DeviceState state : devices.values()) state.engine.resetAll();
        devices.clear();
    }
}
