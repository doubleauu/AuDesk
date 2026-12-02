package com.limelight.binding.input.keyboard;

import android.view.InputDevice;
import android.view.KeyEvent;

import com.limelight.binding.input.KeyboardTranslator;
import com.limelight.nvstream.NvConnection;
import com.limelight.nvstream.input.KeyboardPacket;
import com.limelight.preferences.PreferenceConfiguration;

/** Adapts Android events and the streaming connection to the physical keyboard engine. */
public final class PhysicalKeyboardHandler {
    private final KeyboardStateLedger ledger;
    private final PhysicalKeyboardEngine engine;

    public PhysicalKeyboardHandler(NvConnection connection, KeyboardTranslator translator,
                                   PreferenceConfiguration preferences) {
        ledger = new KeyboardStateLedger((key, down, modifiers, flags) ->
                connection.sendKeyboardInput(key, down ? KeyboardPacket.KEY_DOWN : KeyboardPacket.KEY_UP,
                        modifiers, flags));

        PhysicalKeyboardEngine.Config config = new PhysicalKeyboardEngine.Config();
        config.fullKeyboardCompat = preferences.fullKeyboardCompat;
        config.compactNavLayer = preferences.compactKeyboardNavLayer;
        config.suppressSoloPhysicalMeta = preferences.suppressSoloPhysicalMeta;
        config.backAsMeta = preferences.backAsMeta;

        engine = new PhysicalKeyboardEngine(config, ledger, new PhysicalKeyboardEngine.FallbackTranslator() {
            @Override
            public short translate(int keyCode, int scanCode, int deviceId) {
                return translator.translate(keyCode, scanCode, deviceId);
            }

            @Override
            public boolean hasNormalizedMapping(int keyCode, int deviceId) {
                return translator.hasNormalizedMapping(keyCode, deviceId);
            }
        }, connection::sendUtf8Text);
    }

    public boolean handle(KeyEvent event, boolean fromAccessibility) {
        int action = event.getAction();
        return (action == KeyEvent.ACTION_DOWN || action == KeyEvent.ACTION_UP)
                && engine.handle(toSample(event, fromAccessibility));
    }

    public static boolean isLocalFunctionKey(KeyEvent event, InputDevice device) {
        return PhysicalKeyboardEngine.isLocalFunctionKey(event.getKeyCode(), event.getScanCode(),
                isAlphabeticKeyboard(device));
    }

    public static boolean isFunctionKey(KeyEvent event) {
        return PhysicalKeyboardEngine.getFunctionKey(event.getKeyCode(), event.getScanCode()) > 0;
    }

    public void noteKeyDown(KeyEvent event) {
        engine.noteKeyDown(event.getDeviceId(), event.getKeyCode(), event.getScanCode());
    }

    private static boolean isAlphabeticKeyboard(InputDevice device) {
        return device != null && device.getKeyboardType() == InputDevice.KEYBOARD_TYPE_ALPHABETIC;
    }

    public static InputDevice getInputDevice(KeyEvent event, boolean fromAccessibility) {
        InputDevice device = event.getDevice();
        if (device == null && fromAccessibility && event.getDeviceId() > 0) {
            return InputDevice.getDevice(event.getDeviceId());
        }
        return device;
    }

    private static PhysicalKeyboardEngine.KeySample toSample(KeyEvent event, boolean fromAccessibility) {
        InputDevice device = getInputDevice(event, fromAccessibility);
        return new PhysicalKeyboardEngine.KeySample(event.getAction() == KeyEvent.ACTION_DOWN,
                event.getKeyCode(), event.getScanCode(), event.getMetaState(), event.getRepeatCount(),
                event.getDeviceId(), isAlphabeticKeyboard(device), event.getUnicodeChar(), fromAccessibility);
    }

    public void consumePendingRightAlt() {
        engine.consumePendingRightAlt();
    }

    public void releaseAll(String reason) {
        engine.cancelAll();
    }
}
