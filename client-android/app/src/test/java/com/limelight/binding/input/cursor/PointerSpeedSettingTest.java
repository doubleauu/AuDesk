package com.limelight.binding.input.cursor;

import android.content.ContentResolver;
import android.os.Looper;
import android.provider.Settings;

import org.junit.Test;
import org.junit.runner.RunWith;
import org.robolectric.RobolectricTestRunner;
import org.robolectric.RuntimeEnvironment;
import org.robolectric.Shadows;
import org.robolectric.annotation.Config;
import org.robolectric.annotation.Implementation;
import org.robolectric.annotation.Implements;

import static org.junit.Assert.assertEquals;

@RunWith(RobolectricTestRunner.class)
@Config(sdk = 33)
public class PointerSpeedSettingTest {
    private static final String KEY = "pointer_speed";
    private final ContentResolver resolver = RuntimeEnvironment.getApplication().getContentResolver();
    private final PointerSpeedSetting speed = new PointerSpeedSetting(resolver);

    @Test
    public void readsSettingsAndBoundsSpeedToAndroidRange() {
        Settings.System.putInt(resolver, KEY, 3);
        speed.refresh();
        assertEquals(Math.pow(2.0, 3.0 / 7.0), speed.getMultiplier(), 0.000001);

        Settings.System.putInt(resolver, KEY, Integer.MAX_VALUE);
        speed.refresh();
        assertEquals(2f, speed.getMultiplier(), 0f);
        Settings.System.putInt(resolver, KEY, Integer.MIN_VALUE);
        speed.refresh();
        assertEquals(0.5f, speed.getMultiplier(), 0f);
    }

    @Test
    public void missingAndMalformedReadsFallBackToDefault() {
        Settings.System.putString(resolver, KEY, null);
        speed.refresh();
        assertEquals(1f, speed.getMultiplier(), 0f);
        Settings.System.putString(resolver, KEY, "invalid");
        speed.refresh();
        assertEquals(1f, speed.getMultiplier(), 0f);
    }

    @Test
    @Config(shadows = PointerSpeedSettingTest.ShadowRestrictedSystemSettings.class)
    public void deniedReadReplacesCachedSpeedWithDefault() {
        speed.refresh();
        assertEquals(2f, speed.getMultiplier(), 0f);
        ShadowRestrictedSystemSettings.denied = true;
        try {
            speed.refresh();
            assertEquals(1f, speed.getMultiplier(), 0f);
        } finally {
            ShadowRestrictedSystemSettings.denied = false;
        }
    }

    @Test
    public void observesWhileStartedAndRefreshesWhenResumed() {
        Settings.System.putInt(resolver, KEY, 0);
        speed.start();
        try {
            changeSystemSpeed(7);
            assertEquals(2f, speed.getMultiplier(), 0f);
        } finally {
            speed.stop();
        }

        changeSystemSpeed(-7);
        assertEquals(2f, speed.getMultiplier(), 0f);
        speed.start();
        try {
            assertEquals(0.5f, speed.getMultiplier(), 0f);
        } finally {
            speed.stop();
        }
    }

    private void changeSystemSpeed(int value) {
        Settings.System.putInt(resolver, KEY, value);
        resolver.notifyChange(Settings.System.getUriFor(KEY), null);
        Shadows.shadowOf(Looper.getMainLooper()).idle();
    }

    @Implements(Settings.System.class)
    public static class ShadowRestrictedSystemSettings {
        static boolean denied;

        @Implementation
        protected static int getInt(ContentResolver resolver, String key, int defaultValue) {
            if (!KEY.equals(key)) {
                return defaultValue;
            }
            if (denied) {
                throw new SecurityException();
            }
            return 7;
        }
    }
}
