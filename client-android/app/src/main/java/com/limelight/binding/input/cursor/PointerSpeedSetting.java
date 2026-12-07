package com.limelight.binding.input.cursor;

import android.content.ContentResolver;
import android.database.ContentObserver;
import android.os.Handler;
import android.os.Looper;
import android.provider.Settings;

/** Caches the optional Android mouse speed setting outside the input hot path. */
public final class PointerSpeedSetting extends ContentObserver {
    private static final String KEY = "pointer_speed";
    private static final int MAX_SPEED = 7;

    private final ContentResolver resolver;
    private boolean observing;
    private float multiplier = 1f;

    public PointerSpeedSetting(ContentResolver resolver) {
        super(new Handler(Looper.getMainLooper()));
        this.resolver = resolver;
    }

    public void start() {
        if (!observing) {
            try {
                resolver.registerContentObserver(Settings.System.getUriFor(KEY), false, this);
                observing = true;
            } catch (RuntimeException ignored) {
                // Some devices restrict access to this setting. Lifecycle refresh still works.
            }
        }
        refresh();
    }

    public void stop() {
        if (observing) {
            resolver.unregisterContentObserver(this);
            observing = false;
        }
    }

    @Override
    public void onChange(boolean selfChange) {
        if (observing) {
            refresh();
        }
    }

    public void refresh() {
        int speed;
        try {
            speed = Settings.System.getInt(resolver, KEY, 0);
        } catch (RuntimeException ignored) {
            speed = 0;
        }
        speed = Math.max(-MAX_SPEED, Math.min(MAX_SPEED, speed));
        multiplier = (float) Math.pow(2.0, speed / (double) MAX_SPEED);
    }

    public float getMultiplier() {
        return multiplier;
    }
}
