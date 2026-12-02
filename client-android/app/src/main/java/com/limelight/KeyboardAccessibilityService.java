package com.limelight;

import android.accessibilityservice.AccessibilityService;
import android.accessibilityservice.AccessibilityServiceInfo;
import android.content.ComponentName;
import android.content.Context;
import android.content.Intent;
import android.os.Looper;
import android.provider.Settings;
import android.text.TextUtils;
import android.view.KeyEvent;
import android.view.accessibility.AccessibilityEvent;

public class KeyboardAccessibilityService extends AccessibilityService {
    @Override
    public boolean onKeyEvent(KeyEvent event) {
        Game game = Game.instance;
        return game != null && game.handleAccessibilityKeyEvent(event);
    }

    @Override
    public void onServiceConnected() {
        LimeLog.info("Keyboard service is connected");
        AccessibilityServiceInfo info = new AccessibilityServiceInfo();
        info.packageNames = new String[] { getPackageName() };
        info.eventTypes = AccessibilityEvent.TYPES_ALL_MASK;
        info.notificationTimeout = 100;
        info.flags = AccessibilityServiceInfo.FLAG_REQUEST_FILTER_KEY_EVENTS;
        info.feedbackType = AccessibilityServiceInfo.FEEDBACK_SPOKEN;
        setServiceInfo(info);
    }

    @Override
    public void onAccessibilityEvent(AccessibilityEvent event) {
    }

    @Override
    public void onInterrupt() {
        releaseRemoteKeys("accessibility-interrupt");
    }

    @Override
    public boolean onUnbind(Intent intent) {
        releaseRemoteKeys("accessibility-unbind");
        return super.onUnbind(intent);
    }

    @Override
    public void onDestroy() {
        releaseRemoteKeys("accessibility-destroy");
        super.onDestroy();
    }

    private static void releaseRemoteKeys(String reason) {
        Game game = Game.instance;
        if (game != null) {
            Runnable release = () -> {
                if (Game.instance == game) {
                    game.releaseAllRemoteKeys(reason);
                }
            };
            if (Looper.myLooper() == Looper.getMainLooper()) {
                release.run();
            } else {
                game.runOnUiThread(release);
            }
        }
    }

    public static boolean isEnabled(Context context) {
        if (Settings.Secure.getInt(context.getContentResolver(), Settings.Secure.ACCESSIBILITY_ENABLED, 0) != 1) {
            return false;
        }
        String services = Settings.Secure.getString(context.getContentResolver(),
                Settings.Secure.ENABLED_ACCESSIBILITY_SERVICES);
        if (services == null || services.isEmpty()) {
            return false;
        }

        ComponentName target = new ComponentName(context, KeyboardAccessibilityService.class);
        TextUtils.SimpleStringSplitter splitter = new TextUtils.SimpleStringSplitter(':');
        splitter.setString(services);
        for (String service : splitter) {
            if (target.equals(ComponentName.unflattenFromString(service))) {
                return true;
            }
        }
        return false;
    }
}
