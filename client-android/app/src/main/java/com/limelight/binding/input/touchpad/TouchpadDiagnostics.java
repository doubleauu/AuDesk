package com.limelight.binding.input.touchpad;

import android.content.Context;
import android.content.Intent;
import android.os.SystemClock;
import android.view.MotionEvent;
import androidx.core.content.FileProvider;
import com.limelight.BuildConfig;
import java.io.File;
import java.io.FileOutputStream;
import java.nio.charset.StandardCharsets;
import java.util.ArrayDeque;

/** Opt-in, bounded, in-memory metadata only. No coordinates, keys, text, screenshots or network data. */
public final class TouchpadDiagnostics {
    private static final ArrayDeque<String> lines=new ArrayDeque<>();
    private static boolean enabled;
    private TouchpadDiagnostics() {}

    public static synchronized void setEnabled(boolean value) {
        enabled=value;
        if (!value) lines.clear();
    }

    public static synchronized void record(String value) {
        if (!enabled) return;
        while (lines.size()>=1024) lines.removeFirst();
        lines.addLast(SystemClock.uptimeMillis()+" "+value);
    }

    public static void motion(MotionEvent event, boolean routed, boolean scrolling, boolean dragging) {
        synchronized (TouchpadDiagnostics.class) { if (!enabled) return; }
        int classification=android.os.Build.VERSION.SDK_INT>=29 ? event.getClassification() : 0;
        record("action="+event.getActionMasked()+" source=0x"+Integer.toHexString(event.getSource())+
                " device="+event.getDeviceId()+" tool="+(event.getPointerCount()>0 ? event.getToolType(0) : -1)+
                " pointers="+event.getPointerCount()+" class="+classification+
                " buttons="+event.getButtonState()+" actionButton="+
                (android.os.Build.VERSION.SDK_INT>=23 ? event.getActionButton() : 0)+
                " patched="+routed+" scrolling="+scrolling+" syntheticDrag="+dragging);
    }

    public static File writeSnapshot(Context context) throws java.io.IOException {
        StringBuilder text=new StringBuilder("Artemis 20.2.6 touchpad-test2; metadata only; device testing pending\n");
        synchronized (TouchpadDiagnostics.class) {
            if (lines.isEmpty()) text.append("No events. Enable touchpad diagnostics, reconnect, reproduce, then export without closing the app.\n");
            for (String line:lines) text.append(line).append('\n');
        }
        File file=new File(context.getCacheDir(),"artemis-touchpad-events.txt");
        try (FileOutputStream out=new FileOutputStream(file)) {
            out.write(text.toString().getBytes(StandardCharsets.UTF_8));
        }
        return file;
    }

    public static void share(Context context) throws java.io.IOException {
        File file=writeSnapshot(context);
        Intent intent=new Intent(Intent.ACTION_SEND).setType("text/plain")
                .putExtra(Intent.EXTRA_STREAM,FileProvider.getUriForFile(context,BuildConfig.APPLICATION_ID+".fileprovider",file))
                .addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION);
        context.startActivity(Intent.createChooser(intent,"Touchpad diagnostic metadata"));
    }
}
