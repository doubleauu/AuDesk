package com.limelight.binding.input.touchpad;

import android.content.Context;
import android.content.Intent;
import android.os.Build;
import android.os.SystemClock;
import android.view.InputDevice;
import android.view.MotionEvent;
import androidx.core.content.FileProvider;
import com.limelight.BuildConfig;
import com.limelight.binding.input.cursor.SoftCursorShape;
import java.io.File;
import java.io.FileOutputStream;
import java.nio.charset.StandardCharsets;
import java.util.ArrayDeque;
import java.util.HashSet;
import java.util.Locale;
import java.util.Set;

/** Opt-in, bounded, in-memory input diagnostics for touchpad & pointer capture debugging. */
public final class TouchpadDiagnostics {
    private static final int MAX_LINES = 2048;
    private static final int MAX_POINTERS_PER_LINE = 3;
    private static final ArrayDeque<String> lines = new ArrayDeque<>();
    private static final Set<String> seenDeviceSources = new HashSet<>();
    private static boolean enabled;
    private TouchpadDiagnostics() {}

    public static synchronized void setEnabled(boolean value) {
        enabled = value;
        if (!value) {
            lines.clear();
            seenDeviceSources.clear();
        }
    }

    public static synchronized boolean isEnabled() {
        return enabled;
    }

    public static synchronized void record(String value) {
        if (!enabled) return;
        while (lines.size() >= MAX_LINES) lines.removeFirst();
        lines.addLast(SystemClock.uptimeMillis() + " " + value);
    }

    public static void pointerCaptureChanged(boolean hasCapture, boolean cursorVisible, boolean grabbedInput) {
        if (!isEnabled()) return;
        record("captureChange hasCapture=" + hasCapture + " cursorVis=" + cursorVisible + " grabbed=" + grabbedInput);
    }

    public static void remoteCursorPresentation(SoftCursorShape shape, boolean visible) {
        if (!isEnabled()) return;
        record("remoteCursor shape=" + shape.name() + " visible=" + visible);
    }

    public static void inputPath(String path, MotionEvent event, boolean hasPointerCapture, boolean cursorVisible) {
        if (!isEnabled() || event == null) return;
        recordDeviceCapabilitiesOnce(event);
        int count = event.getPointerCount();
        int history = event.getHistorySize();
        int classification = Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q ? event.getClassification() : 0;
        int actionButton = Build.VERSION.SDK_INT >= Build.VERSION_CODES.M ? event.getActionButton() : 0;
        StringBuilder sb = new StringBuilder(192);
        sb.append("path=").append(path)
                .append(" evTime=").append(event.getEventTime())
                .append(" downTime=").append(event.getDownTime())
                .append(" action=").append(event.getActionMasked())
                .append(" idx=").append(event.getActionIndex())
                .append(" source=0x").append(Integer.toHexString(event.getSource()))
                .append(" device=").append(event.getDeviceId())
                .append(" captured=").append(hasPointerCapture)
                .append(" cursorVis=").append(cursorVisible)
                .append(" pointers=").append(count)
                .append(" hist=").append(history)
                .append(" class=").append(classification)
                .append(" flags=0x").append(Integer.toHexString(event.getFlags()))
                .append(" buttons=0x").append(Integer.toHexString(event.getButtonState()))
                .append(" actionBtn=0x").append(Integer.toHexString(actionButton));

        int loggedPointers = Math.min(count, MAX_POINTERS_PER_LINE);
        for (int i = 0; i < loggedPointers; i++) {
            float px = event.getX(i);
            float py = event.getY(i);
            float rx = event.getAxisValue(MotionEvent.AXIS_RELATIVE_X, i);
            float ry = event.getAxisValue(MotionEvent.AXIS_RELATIVE_Y, i);
            sb.append(" p").append(i).append("={id:").append(event.getPointerId(i))
                    .append(",tool:").append(event.getToolType(i))
                    .append(",x:").append(fmt(px))
                    .append(",y:").append(fmt(py))
                    .append(",rx:").append(fmt(rx))
                    .append(",ry:").append(fmt(ry))
                    .append('}');
        }

        if (count > 0) {
            float sumX = event.getAxisValue(MotionEvent.AXIS_X, 0);
            float sumY = event.getAxisValue(MotionEvent.AXIS_Y, 0);
            float sumRX = event.getAxisValue(MotionEvent.AXIS_RELATIVE_X, 0);
            float sumRY = event.getAxisValue(MotionEvent.AXIS_RELATIVE_Y, 0);
            for (int h = 0; h < history; h++) {
                sumX += event.getHistoricalAxisValue(MotionEvent.AXIS_X, 0, h);
                sumY += event.getHistoricalAxisValue(MotionEvent.AXIS_Y, 0, h);
                sumRX += event.getHistoricalAxisValue(MotionEvent.AXIS_RELATIVE_X, 0, h);
                sumRY += event.getHistoricalAxisValue(MotionEvent.AXIS_RELATIVE_Y, 0, h);
            }
            sb.append(" sumX=").append(fmt(sumX))
                    .append(" sumY=").append(fmt(sumY))
                    .append(" sumRX=").append(fmt(sumRX))
                    .append(" sumRY=").append(fmt(sumRY));
        }

        float vscroll = event.getAxisValue(MotionEvent.AXIS_VSCROLL);
        float hscroll = event.getAxisValue(MotionEvent.AXIS_HSCROLL);
        boolean isScrollEvent = event.getActionMasked() == MotionEvent.ACTION_SCROLL ||
                (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q && classification == MotionEvent.CLASSIFICATION_TWO_FINGER_SWIPE);
        if (isScrollEvent || vscroll != 0f || hscroll != 0f) {
            sb.append(" vscroll=").append(fmt(vscroll)).append(" hscroll=").append(fmt(hscroll));
        }
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.UPSIDE_DOWN_CAKE) {
            float gsx = event.getAxisValue(MotionEvent.AXIS_GESTURE_SCROLL_X_DISTANCE);
            float gsy = event.getAxisValue(MotionEvent.AXIS_GESTURE_SCROLL_Y_DISTANCE);
            if (isScrollEvent || gsx != 0f || gsy != 0f) {
                sb.append(" gscrollX=").append(fmt(gsx)).append(" gscrollY=").append(fmt(gsy));
            }
        }
        record(sb.toString());
    }

    private static void recordDeviceCapabilitiesOnce(MotionEvent event) {
        int deviceId = event.getDeviceId();
        int source = event.getSource();
        String key = deviceId + ":" + source;
        synchronized (TouchpadDiagnostics.class) {
            if (!enabled || !seenDeviceSources.add(key)) return;
        }
        InputDevice device = event.getDevice();
        if (device == null) {
            record("deviceCaps id=" + deviceId + " source=0x" + Integer.toHexString(source) + " device=null");
            return;
        }
        String cleanName = sanitizeName(device.getName());
        InputDevice.MotionRange xr = device.getMotionRange(MotionEvent.AXIS_X, source);
        InputDevice.MotionRange yr = device.getMotionRange(MotionEvent.AXIS_Y, source);
        InputDevice.MotionRange rxr = device.getMotionRange(MotionEvent.AXIS_RELATIVE_X, source);
        InputDevice.MotionRange ryr = device.getMotionRange(MotionEvent.AXIS_RELATIVE_Y, source);
        StringBuilder sb = new StringBuilder(160);
        sb.append("deviceCaps id=").append(deviceId)
                .append(" source=0x").append(Integer.toHexString(source))
                .append(" name=\"").append(cleanName).append('"')
                .append(" sources=0x").append(Integer.toHexString(device.getSources()))
                .append(" xRange=").append(formatRange(xr))
                .append(" yRange=").append(formatRange(yr))
                .append(" relX=").append(rxr != null)
                .append(" relY=").append(ryr != null);
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.UPSIDE_DOWN_CAKE) {
            sb.append(" gScrollX=").append(device.getMotionRange(MotionEvent.AXIS_GESTURE_SCROLL_X_DISTANCE, source) != null)
                    .append(" gScrollY=").append(device.getMotionRange(MotionEvent.AXIS_GESTURE_SCROLL_Y_DISTANCE, source) != null);
        }
        record(sb.toString());
    }

    private static String sanitizeName(String name) {
        if (name == null) return "unknown";
        String cleaned = name.replace('\n', ' ').replace('\r', ' ').replace('"', '\'').trim();
        return cleaned.length() > 64 ? cleaned.substring(0, 64) : cleaned;
    }

    private static String formatRange(InputDevice.MotionRange range) {
        if (range == null) return "none";
        return "[" + fmt(range.getMin()) + ".." + fmt(range.getMax()) + "]";
    }

    private static String fmt(float value) {
        return String.format(Locale.US, "%.2f", value);
    }

    public static void motion(MotionEvent event, boolean routed, boolean scrolling, boolean dragging) {
        synchronized (TouchpadDiagnostics.class) { if (!enabled) return; }
        int classification = Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q ? event.getClassification() : 0;
        record("action=" + event.getActionMasked() + " source=0x" + Integer.toHexString(event.getSource()) +
                " device=" + event.getDeviceId() + " tool=" + (event.getPointerCount() > 0 ? event.getToolType(0) : -1) +
                " pointers=" + event.getPointerCount() + " class=" + classification +
                " buttons=" + event.getButtonState() + " actionButton=" +
                (Build.VERSION.SDK_INT >= Build.VERSION_CODES.M ? event.getActionButton() : 0) +
                " patched=" + routed + " scrolling=" + scrolling + " syntheticDrag=" + dragging);
    }

    public static File writeSnapshot(Context context) throws java.io.IOException {
        StringBuilder text = new StringBuilder("Artemis input diagnostics (M0 pointer capture & touchpad); ")
                .append("manufacturer=").append(Build.MANUFACTURER)
                .append(" model=").append(Build.MODEL)
                .append(" sdk=").append(Build.VERSION.SDK_INT)
                .append('\n');
        synchronized (TouchpadDiagnostics.class) {
            if (lines.isEmpty()) text.append("No events. Enable touchpad diagnostics, reconnect, reproduce, then export without closing the app.\n");
            for (String line : lines) text.append(line).append('\n');
        }
        File file = new File(context.getCacheDir(), "artemis-touchpad-events.txt");
        try (FileOutputStream out = new FileOutputStream(file)) {
            out.write(text.toString().getBytes(StandardCharsets.UTF_8));
        }
        return file;
    }

    public static void share(Context context) throws java.io.IOException {
        File file = writeSnapshot(context);
        Intent intent = new Intent(Intent.ACTION_SEND).setType("text/plain")
                .putExtra(Intent.EXTRA_STREAM, FileProvider.getUriForFile(context, BuildConfig.APPLICATION_ID + ".fileprovider", file))
                .addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION);
        context.startActivity(Intent.createChooser(intent, "Touchpad diagnostic metadata"));
    }
}
