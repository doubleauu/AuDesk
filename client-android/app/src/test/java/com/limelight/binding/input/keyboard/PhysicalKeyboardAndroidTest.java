package com.limelight.binding.input.keyboard;

import android.content.ComponentName;
import android.content.Context;
import android.content.Intent;
import android.content.SharedPreferences;
import android.hardware.input.InputManager;
import android.provider.Settings;
import android.util.SparseArray;
import android.view.InputDevice;
import android.view.KeyCharacterMap;
import android.view.KeyEvent;

import com.limelight.BuildConfig;
import com.limelight.Game;
import com.limelight.KeyboardAccessibilityService;
import com.limelight.binding.input.KeyboardTranslator;
import com.limelight.nvstream.NvConnection;
import com.limelight.preferences.PreferenceConfiguration;
import com.limelight.shadows.ShadowGameManager;
import com.limelight.shadows.ShadowMoonBridge;
import com.limelight.utils.KeyMapper;

import org.junit.After;
import org.junit.Before;
import org.junit.Test;
import org.junit.runner.RunWith;
import org.robolectric.Robolectric;
import org.robolectric.RobolectricTestRunner;
import org.robolectric.RuntimeEnvironment;
import org.robolectric.annotation.Config;
import org.robolectric.shadow.api.Shadow;
import org.robolectric.shadows.ShadowInputDevice;
import org.robolectric.shadows.ShadowInputEvent;
import org.robolectric.util.ReflectionHelpers;

import java.util.ArrayList;
import java.util.Arrays;
import java.util.HashMap;
import java.util.List;
import java.util.Map;

import static android.view.KeyEvent.*;
import static org.junit.Assert.*;

@RunWith(RobolectricTestRunner.class)
@Config(sdk = 33, shadows = {ShadowMoonBridge.class, ShadowGameManager.class})
public class PhysicalKeyboardAndroidTest {
    private static final int KEYBOARD_ID = 9;
    private static final int TABLET_KEYS_ID = 10;

    private Context context;
    private TestGame game;
    private KeyboardAccessibilityService service;
    private PreferenceConfiguration prefs;
    private KeyboardTranslator translator;
    private RecordingConnection connection;

    @Before
    public void setUp() {
        context = RuntimeEnvironment.getApplication();
        game = Robolectric.buildActivity(TestGame.class).get();
        service = Robolectric.buildService(KeyboardAccessibilityService.class).create().get();
        prefs = PreferenceConfiguration.readPreferences(game);
        translator = new KeyboardTranslator(prefs);
        connection = new RecordingConnection(context);
        installDevices();
        ReflectionHelpers.setField(game, "prefConfig", prefs);
        ReflectionHelpers.setField(game, "keyboardTranslator", translator);
        ReflectionHelpers.setField(game, "physicalKeyboardHandler",
                new PhysicalKeyboardHandler(connection, translator, prefs));
        game.conn = connection;
        game.connected = true;
        Game.instance = game;
    }

    @After
    public void tearDown() {
        Game.instance = null;
    }

    @Test
    public void translatorHasCorrectPrintScreenAndKeypadMappings() {
        assertEquals((short) 0x802C, translator.translate(KEYCODE_SYSRQ, 0, -1));
        assertEquals((short) 0x800D, translator.translate(KEYCODE_NUMPAD_ENTER, 0, -1));
        assertEquals((short) 0x80BC, translator.translate(KEYCODE_NUMPAD_COMMA, 0, -1));
        assertEquals((short) 0x80BB, translator.translate(KEYCODE_NUMPAD_EQUALS, 0, -1));
    }

    @Test
    public void tabletFunctionKeysPassThroughAccessibilityAndActivityOnBothDeviceTypes() {
        int[][] keys = {
                {KEYCODE_POWER, KeyMapper.KEY_POWER},
                {KEYCODE_VOLUME_UP, KeyMapper.KEY_VOLUMEUP},
                {KEYCODE_VOLUME_DOWN, KeyMapper.KEY_VOLUMEDOWN},
                {KEYCODE_VOLUME_MUTE, KeyMapper.KEY_MUTE},
                {KEYCODE_MUTE, KeyMapper.KEY_MICMUTE},
                {KEYCODE_BRIGHTNESS_DOWN, KeyMapper.KEY_BRIGHTNESSDOWN},
                {KEYCODE_BRIGHTNESS_UP, KeyMapper.KEY_BRIGHTNESSUP},
                {KEYCODE_MEDIA_PREVIOUS, KeyMapper.KEY_PREVIOUSSONG},
                {KEYCODE_MEDIA_PLAY_PAUSE, KeyMapper.KEY_PLAYPAUSE},
                {KEYCODE_MEDIA_NEXT, KeyMapper.KEY_NEXTSONG},
                {KEYCODE_MEDIA_STOP, KeyMapper.KEY_STOPCD},
                {KEYCODE_MEDIA_PLAY, KeyMapper.KEY_PLAYCD},
                {KEYCODE_MEDIA_PAUSE, KeyMapper.KEY_PAUSECD},
                {KEYCODE_MEDIA_REWIND, KeyMapper.KEY_REWIND},
                {KEYCODE_MEDIA_FAST_FORWARD, KeyMapper.KEY_FASTFORWARD},
                {KEYCODE_SLEEP, KeyMapper.KEY_SLEEP},
                {KEYCODE_WAKEUP, KeyMapper.KEY_WAKEUP},
                {KEYCODE_ASSIST, 0},
                {KEYCODE_VOICE_ASSIST, 0},
                {KEYCODE_UNKNOWN, KeyMapper.KEY_SCREENLOCK},
                {KEYCODE_UNKNOWN, KeyMapper.KEY_DO_NOT_DISTURB},
                {KEYCODE_UNKNOWN, KeyMapper.KEY_SELECTIVE_SCREENSHOT},
                {KEYCODE_UNKNOWN, KeyMapper.KEY_ALL_APPLICATIONS}
        };
        for (boolean compatibility : new boolean[] {true, false}) {
            prefs.fullKeyboardCompat = compatibility;
            for (int deviceId : new int[] {KEYBOARD_ID, TABLET_KEYS_ID}) {
                for (int[] codes : keys) {
                    assertPassesThrough(codes[0], codes[1], deviceId);
                    if (codes[0] != KEYCODE_UNKNOWN && codes[1] != 0) {
                        assertPassesThrough(codes[0], 0, deviceId);
                        assertPassesThrough(KEYCODE_UNKNOWN, codes[1], deviceId);
                    }
                }
            }
        }
        assertTrue(connection.packets.isEmpty());
    }

    @Test
    public void nativeFunctionKeysAndPcPrintScreenRouteWhileTabletScreenshotStaysLocal() {
        assertPassesThrough(KEYCODE_SYSRQ, KeyMapper.KEY_SYSRQ, TABLET_KEYS_ID);
        assertPassesThrough(KEYCODE_UNKNOWN, KeyMapper.KEY_SYSRQ, TABLET_KEYS_ID);
        assertPassesThrough(KEYCODE_SYSRQ, 0, TABLET_KEYS_ID);
        assertTrue(connection.packets.isEmpty());

        assertTrue(service.onKeyEvent(key(ACTION_DOWN, KEYCODE_SYSRQ, 0, KEYBOARD_ID)));
        assertTrue(game.handleKeyUp(withDevice(key(ACTION_UP, KEYCODE_SYSRQ, 0, KEYBOARD_ID))));
        for (int deviceId : new int[] {KEYBOARD_ID, TABLET_KEYS_ID}) {
            assertTrue(service.onKeyEvent(key(ACTION_DOWN, KEYCODE_F6, KeyMapper.KEY_F6, deviceId)));
            assertTrue(game.handleKeyUp(withDevice(key(ACTION_UP, KEYCODE_F6, KeyMapper.KEY_F6, deviceId))));
            assertTrue(game.handleKeyDown(withDevice(key(ACTION_DOWN, KEYCODE_UNKNOWN, KeyMapper.KEY_F24, deviceId))));
            assertTrue(service.onKeyEvent(key(ACTION_UP, KEYCODE_UNKNOWN, KeyMapper.KEY_F24, deviceId)));
        }
        assertEquals(Arrays.asList("802c:3:0:0", "802c:4:0:0", "8075:3:0:0", "8075:4:0:0",
                "8087:3:0:0", "8087:4:0:0", "8075:3:0:0", "8075:4:0:0", "8087:3:0:0", "8087:4:0:0"),
                connection.packets);
    }

    @Test
    public void localTabletKeyInterruptsRightAltSoloTapWithoutGoingToTheHost() {
        assertTrue(service.onKeyEvent(key(ACTION_DOWN, KEYCODE_ALT_RIGHT, KeyMapper.KEY_RIGHTALT, KEYBOARD_ID)));
        assertPassesThrough(KEYCODE_MEDIA_PLAY_PAUSE, KeyMapper.KEY_PLAYPAUSE, TABLET_KEYS_ID);
        assertTrue(service.onKeyEvent(key(ACTION_UP, KEYCODE_ALT_RIGHT, KeyMapper.KEY_RIGHTALT, KEYBOARD_ID)));
        assertTrue(connection.packets.isEmpty());
    }

    @Test
    public void physicalMetaAndRightAltSendTheExpectedWinPacketsThroughAndroid() {
        assertTrue(service.onKeyEvent(key(ACTION_DOWN, KEYCODE_META_LEFT, KeyMapper.KEY_LEFTMETA, KEYBOARD_ID)));
        assertTrue(game.handleKeyUp(withDevice(key(ACTION_UP, KEYCODE_META_LEFT, KeyMapper.KEY_LEFTMETA, KEYBOARD_ID))));
        assertTrue(service.onKeyEvent(key(ACTION_DOWN, KEYCODE_ALT_RIGHT, KeyMapper.KEY_RIGHTALT, KEYBOARD_ID)));
        assertTrue(connection.packets.isEmpty());
        assertTrue(game.handleKeyUp(withDevice(key(ACTION_UP, KEYCODE_ALT_RIGHT, KeyMapper.KEY_RIGHTALT, KEYBOARD_ID))));
        assertEquals(Arrays.asList("805b:3:8:0", "805b:4:0:0"), connection.packets);
        connection.packets.clear();

        assertTrue(service.onKeyEvent(key(ACTION_DOWN, KEYCODE_META_LEFT, KeyMapper.KEY_LEFTMETA, KEYBOARD_ID)));
        assertTrue(connection.packets.isEmpty());
        assertTrue(game.handleKeyDown(withDevice(key(ACTION_DOWN, KEYCODE_E, KeyMapper.KEY_E, KEYBOARD_ID))));
        assertTrue(service.onKeyEvent(key(ACTION_UP, KEYCODE_E, KeyMapper.KEY_E, KEYBOARD_ID)));
        assertTrue(service.onKeyEvent(key(ACTION_UP, KEYCODE_META_LEFT, KeyMapper.KEY_LEFTMETA, KEYBOARD_ID)));
        assertEquals(Arrays.asList("805b:3:8:0", "8045:3:8:0", "8045:4:8:0", "805b:4:0:0"), connection.packets);
    }

    @Test
    public void accessibilityPassesUnconsumedKeysAndChecksTheStreamingWindow() {
        KeyEvent escape = key(ACTION_DOWN, KEYCODE_BACK, 1, KEYBOARD_ID);
        assertFalse(service.onKeyEvent(key(ACTION_DOWN, KEYCODE_UNKNOWN, 0, KEYBOARD_ID)));
        assertFalse(service.onKeyEvent(key(ACTION_MULTIPLE, KEYCODE_BACK, 1, KEYBOARD_ID)));

        game.focused = false;
        assertFalse(service.onKeyEvent(escape));
        game.focused = true;
        game.connected = false;
        assertFalse(service.onKeyEvent(escape));
        game.connected = true;
        ReflectionHelpers.setField(game, "grabbedInput", false);
        assertFalse(service.onKeyEvent(escape));
        ReflectionHelpers.setField(game, "grabbedInput", true);
        game.finishing = true;
        assertFalse(service.onKeyEvent(escape));
        game.finishing = false;
        game.destroyed = true;
        assertFalse(service.onKeyEvent(escape));
        assertTrue(connection.packets.isEmpty());
    }

    @Test
    public void routesOriginalAndroidEventAndSharesHeldKeysWithActivity() {
        assertTrue(game.handleKeyDown(withDevice(key(ACTION_DOWN, KEYCODE_CTRL_LEFT, 29, KEYBOARD_ID))));
        assertTrue(service.onKeyEvent(key(ACTION_DOWN, KEYCODE_SHIFT_RIGHT, 54, KEYBOARD_ID)));
        assertTrue(service.onKeyEvent(new KeyEvent(0, 2, ACTION_DOWN, KEYCODE_BACK, 0,
                META_CTRL_ON | META_SHIFT_ON, KEYBOARD_ID, 1, 0, InputDevice.SOURCE_KEYBOARD)));
        assertTrue(service.onKeyEvent(new KeyEvent(0, 3, ACTION_DOWN, KEYCODE_BACK, 2,
                META_CTRL_ON | META_SHIFT_ON, KEYBOARD_ID, 1, 0, InputDevice.SOURCE_KEYBOARD)));
        assertTrue(game.handleKeyUp(withDevice(key(ACTION_UP, KEYCODE_ESCAPE, 1, KEYBOARD_ID))));
        game.onWindowFocusChanged(false);
        assertEquals(Arrays.asList("80a2:3:2:0", "80a1:3:3:0", "801b:3:3:0", "801b:4:3:0",
                "80a1:4:2:0", "80a2:4:0:0"), connection.packets);
    }

    @Test
    public void accessibilityLifecycleReleasesHeldHostKeysOncePerStroke() {
        KeyEvent key = key(ACTION_DOWN, KEYCODE_A, 30, KEYBOARD_ID);
        assertTrue(service.onKeyEvent(key));
        service.onInterrupt();
        assertTrue(service.onKeyEvent(key));
        service.onUnbind(new Intent());
        assertTrue(service.onKeyEvent(key));
        service.onDestroy();
        service.onInterrupt();
        assertEquals(Arrays.asList("8041:3:0:0", "8041:4:0:0", "8041:3:0:0", "8041:4:0:0",
                "8041:3:0:0", "8041:4:0:0"), connection.packets);
    }

    @Test
    public void localModifierShortcutStillWorksWithPendingRightAlt() {
        assertTrue(service.onKeyEvent(key(ACTION_DOWN, KEYCODE_CTRL_LEFT, 29, KEYBOARD_ID)));
        assertTrue(service.onKeyEvent(key(ACTION_DOWN, KEYCODE_SHIFT_LEFT, 42, KEYBOARD_ID)));
        assertTrue(service.onKeyEvent(key(ACTION_DOWN, KEYCODE_ALT_RIGHT, 100, KEYBOARD_ID)));
        assertTrue(service.onKeyEvent(key(ACTION_DOWN, KEYCODE_Q, 16, KEYBOARD_ID)));
        assertTrue(service.onKeyEvent(key(ACTION_UP, KEYCODE_Q, 16, KEYBOARD_ID)));
        assertTrue(service.onKeyEvent(key(ACTION_UP, KEYCODE_CTRL_LEFT, 29, KEYBOARD_ID)));
        assertTrue(service.onKeyEvent(key(ACTION_UP, KEYCODE_SHIFT_LEFT, 42, KEYBOARD_ID)));
        assertTrue(service.onKeyEvent(key(ACTION_UP, KEYCODE_ALT_RIGHT, 100, KEYBOARD_ID)));
        assertTrue(game.isFinishing());
        assertEquals(Arrays.asList("80a2:3:2:0", "80a0:3:3:0", "80a2:4:1:0", "80a0:4:0:0"),
                connection.packets);
    }

    @Test
    public void virtualKeyboardAndCompatibilityOffUseLegacyTranslation() {
        assertTrue(game.handleKeyDown(withDevice(key(ACTION_DOWN, KEYCODE_Q, 30, -1))));
        assertTrue(game.handleKeyUp(withDevice(key(ACTION_UP, KEYCODE_Q, 30, -1))));
        prefs.fullKeyboardCompat = false;
        assertTrue(service.onKeyEvent(withDevice(key(ACTION_DOWN, KEYCODE_Q, 30, KEYBOARD_ID))));
        assertTrue(service.onKeyEvent(withDevice(key(ACTION_UP, KEYCODE_Q, 30, KEYBOARD_ID))));
        assertFalse(service.onKeyEvent(key(ACTION_DOWN, KEYCODE_VOLUME_UP, 115, KEYBOARD_ID)));
        assertFalse(game.handleKeyDown(key(ACTION_DOWN, KEYCODE_VOLUME_UP, 115, KEYBOARD_ID)));
        assertFalse(game.handleKeyUp(key(ACTION_UP, KEYCODE_VOLUME_UP, 115, KEYBOARD_ID)));
        assertEquals(Arrays.asList("8051:3:0:1", "8051:4:0:1", "8051:3:0:1", "8051:4:0:1"),
                connection.packets);
    }

    @Test
    public void accessibilityStatusMatchesThisPackageAndTheExactService() {
        ComponentName component = new ComponentName(context, KeyboardAccessibilityService.class);
        assertEquals(BuildConfig.APPLICATION_ID, component.getPackageName());
        String other = "other.artemis/" + component.getClassName() + ":"
                + component.getPackageName() + "/" + component.getClassName() + "Other";
        Settings.Secure.putInt(context.getContentResolver(), Settings.Secure.ACCESSIBILITY_ENABLED, 1);
        Settings.Secure.putString(context.getContentResolver(),
                Settings.Secure.ENABLED_ACCESSIBILITY_SERVICES, other);
        assertFalse(KeyboardAccessibilityService.isEnabled(context));

        Settings.Secure.putInt(context.getContentResolver(), Settings.Secure.ACCESSIBILITY_ENABLED, 0);
        Settings.Secure.putString(context.getContentResolver(),
                Settings.Secure.ENABLED_ACCESSIBILITY_SERVICES, other + ":" + component.flattenToString());
        assertFalse(KeyboardAccessibilityService.isEnabled(context));
        Settings.Secure.putInt(context.getContentResolver(), Settings.Secure.ACCESSIBILITY_ENABLED, 1);
        assertTrue(KeyboardAccessibilityService.isEnabled(context));
    }

    @Test
    public void keyboardDefaultsAndOverridesDoNotRewriteExistingPreferences() {
        SharedPreferences saved = context.getSharedPreferences("keyboard-settings-test", Context.MODE_PRIVATE);
        saved.edit().putString("list_resolution", "3048x2032").putString("list_fps", "60")
                .putInt("seekbar_bitrate_kbps", 12000).putInt("seekbar_metered_bitrate_kbps", 4000)
                .putBoolean("checkbox_small_icon_mode", true).putBoolean("checkbox_mouse_local_cursor", true)
                .putBoolean("checkbox_ignore_synth_events", false).putString("existing-setting", "keep").apply();
        Map<String, ?> before = new HashMap<>(saved.getAll());
        PreferenceConfiguration current = PreferenceConfiguration.readPreferences(game, saved);
        assertTrue(current.fullKeyboardCompat);
        assertTrue(current.compactKeyboardNavLayer);
        assertTrue(current.suppressSoloPhysicalMeta);
        assertEquals(3048, current.width);
        assertEquals(2032, current.height);
        assertEquals(60, current.fps, 0.01);
        assertEquals(12000, current.bitrate);
        assertTrue(current.enableMouseLocalCursor);
        assertEquals(before, saved.getAll());

        saved.edit().putBoolean("checkbox_full_keyboard_compat", false)
                .putBoolean("checkbox_compact_keyboard_nav_layer", false)
                .putBoolean("checkbox_suppress_solo_physical_meta", false).apply();
        before = new HashMap<>(saved.getAll());
        current = PreferenceConfiguration.readPreferences(game, saved);
        assertFalse(current.fullKeyboardCompat);
        assertFalse(current.compactKeyboardNavLayer);
        assertFalse(current.suppressSoloPhysicalMeta);
        assertEquals(before, saved.getAll());
    }

    private void assertPassesThrough(int keyCode, int scanCode, int deviceId) {
        String description = "keyCode=" + keyCode + ", scanCode=" + scanCode + ", deviceId=" + deviceId;
        KeyEvent down = key(ACTION_DOWN, keyCode, scanCode, deviceId);
        KeyEvent up = key(ACTION_UP, keyCode, scanCode, deviceId);
        assertFalse(description, service.onKeyEvent(down));
        assertFalse(description, service.onKeyEvent(up));
        assertFalse(description, game.handleKeyDown(withDevice(down)));
        assertFalse(description, game.handleKeyUp(withDevice(up)));
    }

    private void installDevices() {
        InputManager inputManager = (InputManager) context.getSystemService(Context.INPUT_SERVICE);
        KeyCharacterMap characterMap = KeyCharacterMap.load(KeyCharacterMap.VIRTUAL_KEYBOARD);
        inputManager.getInputDevice(KEYBOARD_ID);
        SparseArray<InputDevice> devices = ReflectionHelpers.getField(inputManager, "mInputDevices");
        devices.put(KEYBOARD_ID, device(KEYBOARD_ID, InputDevice.KEYBOARD_TYPE_ALPHABETIC, characterMap));
        devices.put(TABLET_KEYS_ID, device(TABLET_KEYS_ID, InputDevice.KEYBOARD_TYPE_NON_ALPHABETIC, characterMap));
        devices.put(-1, device(-1, InputDevice.KEYBOARD_TYPE_ALPHABETIC, characterMap));
    }

    private static InputDevice device(int id, int type, KeyCharacterMap characterMap) {
        InputDevice device = ShadowInputDevice.makeInputDeviceNamed("Keyboard test input " + id);
        ReflectionHelpers.setField(device, "mId", id);
        ReflectionHelpers.setField(device, "mKeyboardType", type);
        ReflectionHelpers.setField(device, "mKeyCharacterMap", characterMap);
        return device;
    }

    private static KeyEvent key(int action, int keyCode, int scanCode, int deviceId) {
        return new KeyEvent(0, 1, action, keyCode, 0, 0, deviceId, scanCode, 0, InputDevice.SOURCE_KEYBOARD);
    }

    private static KeyEvent withDevice(KeyEvent event) {
        Shadow.<ShadowInputEvent>extract(event).setDevice(InputDevice.getDevice(event.getDeviceId()));
        return event;
    }

    public static class TestGame extends Game {
        boolean focused = true;
        boolean finishing;
        boolean destroyed;

        @Override
        public boolean hasWindowFocus() {
            return focused;
        }

        @Override
        public boolean isFinishing() {
            return finishing;
        }

        @Override
        public boolean isDestroyed() {
            return destroyed;
        }

        @Override
        public void finish() {
            finishing = true;
        }
    }

    private static class RecordingConnection extends NvConnection {
        final List<String> packets = new ArrayList<>();

        RecordingConnection(Context context) {
            super(context, null, 0, null, null, null, null);
        }

        @Override
        public void sendKeyboardInput(short keyMap, byte direction, byte modifiers, byte flags) {
            packets.add(Integer.toHexString(keyMap & 0xffff) + ":" + direction + ":" + modifiers + ":" + flags);
        }
    }
}
