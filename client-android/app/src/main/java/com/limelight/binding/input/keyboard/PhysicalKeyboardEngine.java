package com.limelight.binding.input.keyboard;

import com.limelight.nvstream.jni.MoonBridge;
import com.limelight.utils.KeyMapper;

import java.util.HashMap;
import java.util.LinkedHashMap;
import java.util.Map;

import static android.view.KeyEvent.*;

/** Resolves physical key strokes and retains their host bindings until release. */
public final class PhysicalKeyboardEngine {
    private static final short PENDING_RIGHT_ALT = 0;
    private static final short PENDING_LWIN = 1;
    private static final short PENDING_RWIN = 2;
    private static final short LAYER_WIN = 3;

    public static final class KeySample {
        public final boolean down;
        public final int keyCode;
        public final int scanCode;
        public final int metaState;
        public final int repeatCount;
        public final int deviceId;
        public final boolean alphabeticKeyboard;
        public final int unicodeChar;
        public final boolean fromAccessibility;

        public KeySample(boolean down, int keyCode, int scanCode, int metaState, int repeatCount,
                         int deviceId, boolean alphabeticKeyboard, int unicodeChar,
                         boolean fromAccessibility) {
            this.down = down;
            this.keyCode = keyCode;
            this.scanCode = scanCode;
            this.metaState = metaState;
            this.repeatCount = repeatCount;
            this.deviceId = deviceId;
            this.alphabeticKeyboard = alphabeticKeyboard;
            this.unicodeChar = unicodeChar;
            this.fromAccessibility = fromAccessibility;
        }

        private long physicalId() {
            return PhysicalKeyboardEngine.physicalId(deviceId, keyCode, scanCode);
        }
    }

    public static final class Config {
        public boolean fullKeyboardCompat = true;
        public boolean scanCodePriority = true;
        public boolean compactNavLayer = true;
        public boolean suppressSoloPhysicalMeta = true;
        public boolean backAsMeta;
    }

    public interface FallbackTranslator {
        short translate(int keyCode, int scanCode, int deviceId);
        boolean hasNormalizedMapping(int keyCode, int deviceId);
    }

    public interface TextSender {
        void sendText(String text);
    }

    private final Config config;
    private final KeyboardStateLedger ledger;
    private final FallbackTranslator translator;
    private final TextSender textSender;
    private final Map<Long, Short> bindings = new LinkedHashMap<>();
    private final Map<Short, Integer> keyOwners = new HashMap<>();
    private int pendingRightAltCount;
    private int pendingPhysicalMetaCount;
    private int layerWinCount;
    private boolean rightAltOtherKeySeen;
    private boolean layerConsumed;
    private boolean altFlushed;
    private boolean layerSwitchingWindows;
    private boolean layerHoldingLeftAlt;

    public PhysicalKeyboardEngine(Config config, KeyboardStateLedger ledger,
                                  FallbackTranslator translator, TextSender textSender) {
        this.config = config;
        this.ledger = ledger;
        this.translator = translator;
        this.textSender = textSender;
    }

    private static long physicalId(int deviceId, int keyCode, int scanCode) {
        int token = scanCode > 0 ? scanCode : -keyCode;
        return ((long) deviceId << 32) | (token & 0xffffffffL);
    }

    void noteKeyDown(int deviceId, int keyCode, int scanCode) {
        if (pendingRightAltCount > 0
                && !Short.valueOf(PENDING_RIGHT_ALT).equals(bindings.get(physicalId(deviceId, keyCode, scanCode)))) {
            rightAltOtherKeySeen = true;
        }
    }

    void consumePendingRightAlt() {
        if (pendingRightAltCount > 0 && !altFlushed) {
            layerConsumed = true;
        }
    }

    static boolean isLocalFunctionKey(int keyCode, int scanCode, boolean alphabeticKeyboard) {
        switch (keyCode) {
            case KEYCODE_POWER:
            case KEYCODE_VOLUME_UP:
            case KEYCODE_VOLUME_DOWN:
            case KEYCODE_VOLUME_MUTE:
            case KEYCODE_MUTE:
            case KEYCODE_BRIGHTNESS_DOWN:
            case KEYCODE_BRIGHTNESS_UP:
            case KEYCODE_MEDIA_PREVIOUS:
            case KEYCODE_MEDIA_PLAY_PAUSE:
            case KEYCODE_MEDIA_NEXT:
            case KEYCODE_MEDIA_STOP:
            case KEYCODE_MEDIA_PLAY:
            case KEYCODE_MEDIA_PAUSE:
            case KEYCODE_MEDIA_REWIND:
            case KEYCODE_MEDIA_FAST_FORWARD:
            case KEYCODE_SLEEP:
            case KEYCODE_WAKEUP:
            case KEYCODE_ASSIST:
            case KEYCODE_VOICE_ASSIST:
                return true;
            default:
                break;
        }
        // An explicit F-key code also covers Fn chords with a consumer scan code.
        if (isAndroidFunctionKey(keyCode)) {
            return false;
        }
        switch (scanCode) {
            case KeyMapper.KEY_POWER:
            case KeyMapper.KEY_VOLUMEUP:
            case KeyMapper.KEY_VOLUMEDOWN:
            case KeyMapper.KEY_MUTE:
            case KeyMapper.KEY_MICMUTE:
            case KeyMapper.KEY_BRIGHTNESSDOWN:
            case KeyMapper.KEY_BRIGHTNESSUP:
            case KeyMapper.KEY_PREVIOUSSONG:
            case KeyMapper.KEY_PLAYPAUSE:
            case KeyMapper.KEY_NEXTSONG:
            case KeyMapper.KEY_STOPCD:
            case KeyMapper.KEY_PLAYCD:
            case KeyMapper.KEY_PAUSECD:
            case KeyMapper.KEY_REWIND:
            case KeyMapper.KEY_FASTFORWARD:
            case KeyMapper.KEY_SLEEP:
            case KeyMapper.KEY_WAKEUP:
            case KeyMapper.KEY_SCREENLOCK:
            case KeyMapper.KEY_DO_NOT_DISTURB:
            case KeyMapper.KEY_SELECTIVE_SCREENSHOT:
            case KeyMapper.KEY_ALL_APPLICATIONS:
                return true;
            default:
                return !alphabeticKeyboard && (keyCode == KEYCODE_SYSRQ || scanCode == KeyMapper.KEY_SYSRQ);
        }
    }

    public boolean handle(KeySample key) {
        if (!config.fullKeyboardCompat) {
            return false;
        }

        if (key.down) {
            noteKeyDown(key.deviceId, key.keyCode, key.scanCode);
        }
        if (isLocalFunctionKey(key.keyCode, key.scanCode, key.alphabeticKeyboard)) {
            return false;
        }

        long physicalId = key.physicalId();
        Short boundKey = bindings.get(physicalId);
        if (boundKey != null) {
            if (!key.down) {
                bindings.remove(physicalId);
                if (boundKey == PENDING_RIGHT_ALT) {
                    releaseRightAlt();
                } else if (isPendingPhysicalMeta(boundKey)) {
                    pendingPhysicalMetaCount--;
                } else if (boundKey == LAYER_WIN) {
                    layerWinCount--;
                    releaseRemoteKey(wire(KeyMapper.VK_LWIN));
                } else {
                    releaseRemoteKey(boundKey);
                }
            }
            return true;
        }

        int directKey = getDirectKey(key);
        short wireKey = directKey > 0 ? wire(directKey)
                : translator.translate(key.keyCode, key.scanCode, key.deviceId);
        byte flags = 0;
        if (directKey <= 0) {
            if (wireKey == 0 && config.backAsMeta && key.keyCode == KEYCODE_BACK) {
                wireKey = wire(KeyMapper.VK_LWIN);
            } else if (wireKey != 0 && !translator.hasNormalizedMapping(key.keyCode, key.deviceId)) {
                flags = MoonBridge.SS_KBE_FLAG_NON_NORMALIZED;
            }
        }

        if (wireKey == 0) {
            return handleText(key);
        }
        if (!key.down || key.repeatCount > 0) {
            return true;
        }

        if (config.compactNavLayer && wireKey == wire(KeyMapper.VK_RMENU)) {
            rightAltOtherKeySeen |= ledger.hasHeldKeys() || hasPendingPhysicalMeta();
            bindings.put(physicalId, PENDING_RIGHT_ALT);
            pendingRightAltCount++;
            return true;
        }

        if (isPhysicalMeta(key, wireKey)) {
            if (config.suppressSoloPhysicalMeta) {
                bindings.put(physicalId, wireKey == wire(KeyMapper.VK_LWIN) ? PENDING_LWIN : PENDING_RWIN);
                pendingPhysicalMetaCount++;
                return true;
            }
        } else {
            flushPhysicalMeta();
        }

        int layerKey = getLayerKey(wireKey & 0xff);
        if (layerKey != 0) {
            if (altFlushed) {
                releaseRemoteKey(wire(KeyMapper.VK_RMENU));
                altFlushed = false;
            }
            layerConsumed = true;
            if (layerKey == KeyMapper.VK_TAB) {
                layerSwitchingWindows = true;
                if (!ledger.isKeyDown(wire(KeyMapper.VK_LMENU))) {
                    pressRemoteKey(wire(KeyMapper.VK_LMENU), (byte) 0);
                    layerHoldingLeftAlt = true;
                }
            }
            wireKey = wire(layerKey);
            flags = 0;
        } else if (KeyboardStateLedger.getModifier(wireKey) == 0) {
            flushRightAlt();
        }

        if (layerKey == KeyMapper.VK_LWIN) {
            bindings.put(physicalId, LAYER_WIN);
            layerWinCount++;
        } else {
            bindings.put(physicalId, wireKey);
        }
        pressRemoteKey(wireKey, flags);
        return true;
    }

    private boolean handleText(KeySample key) {
        int codePoint = key.unicodeChar;
        // Android encodes dead accents with the high bit set.
        if (codePoint <= 0 || !Character.isValidCodePoint(codePoint)
                || Character.isISOControl(codePoint)) {
            return false;
        }
        if (key.down) {
            flushPhysicalMeta();
            flushRightAlt();
            textSender.sendText(new String(Character.toChars(codePoint)));
        }
        return true;
    }

    private int getDirectKey(KeySample key) {
        int functionKey = getFunctionKey(key.keyCode, key.scanCode);
        if (functionKey != 0) {
            return functionKey;
        }
        if (key.scanCode == KeyMapper.KEY_ESC || key.keyCode == KEYCODE_ESCAPE) {
            return KeyMapper.VK_ESCAPE;
        }
        if (key.scanCode == KeyMapper.KEY_SYSRQ || key.keyCode == KEYCODE_SYSRQ) {
            return KeyMapper.VK_SNAPSHOT;
        }
        if (config.compactNavLayer
                && (key.scanCode == KeyMapper.KEY_RIGHTALT || key.keyCode == KEYCODE_ALT_RIGHT)) {
            return KeyMapper.VK_RMENU;
        }
        return config.scanCodePriority && key.deviceId > 0 && key.scanCode > 0
                ? KeyMapper.getWindowsKeyCode(key.scanCode) : -1;
    }

    private static boolean isAndroidFunctionKey(int keyCode) {
        return keyCode >= KEYCODE_F1 && keyCode <= KEYCODE_F12;
    }

    static int getFunctionKey(int keyCode, int scanCode) {
        if (isAndroidFunctionKey(keyCode)) {
            return KeyMapper.VK_F1 + keyCode - KEYCODE_F1;
        }
        if ((scanCode >= KeyMapper.KEY_F1 && scanCode <= KeyMapper.KEY_F10)
                || (scanCode >= KeyMapper.KEY_F11 && scanCode <= KeyMapper.KEY_F12)
                || (scanCode >= KeyMapper.KEY_F13 && scanCode <= KeyMapper.KEY_F24)) {
            return KeyMapper.getWindowsKeyCode(scanCode);
        }
        return 0;
    }

    private static boolean isPhysicalMeta(KeySample key, short wireKey) {
        return (wireKey == wire(KeyMapper.VK_LWIN) || wireKey == wire(KeyMapper.VK_RWIN))
                && (key.scanCode == KeyMapper.KEY_LEFTMETA || key.scanCode == KeyMapper.KEY_RIGHTMETA
                    || key.keyCode == KEYCODE_META_LEFT || key.keyCode == KEYCODE_META_RIGHT);
    }

    private static boolean isPendingPhysicalMeta(short binding) {
        return binding == PENDING_LWIN || binding == PENDING_RWIN;
    }

    private boolean hasPendingPhysicalMeta() {
        return pendingPhysicalMetaCount > 0;
    }

    private void flushPhysicalMeta() {
        if (!hasPendingPhysicalMeta()) {
            return;
        }
        // Bindings are kept in press order so both Meta sides flush in the order they went down.
        for (Map.Entry<Long, Short> binding : bindings.entrySet()) {
            short pending = binding.getValue();
            if (isPendingPhysicalMeta(pending)) {
                short wireKey = wire(pending == PENDING_LWIN ? KeyMapper.VK_LWIN : KeyMapper.VK_RWIN);
                binding.setValue(wireKey);
                pressRemoteKey(wireKey, (byte) 0);
            }
        }
        pendingPhysicalMetaCount = 0;
    }

    private int getLayerKey(int key) {
        if (pendingRightAltCount == 0 || layerWinCount > 0) {
            return 0;
        }
        if (key >= KeyMapper.VK_1 && key <= KeyMapper.VK_9) {
            return KeyMapper.VK_F1 + key - KeyMapper.VK_1;
        }
        if (key == KeyMapper.VK_0) return KeyMapper.VK_F10;
        if (key == KeyMapper.VK_OEM_MINUS) return KeyMapper.VK_F11;
        if (key == KeyMapper.VK_OEM_PLUS) return KeyMapper.VK_F12;
        if (key == KeyMapper.VK_LEFT) return layerSwitchingWindows ? 0 : KeyMapper.VK_HOME;
        if (key == KeyMapper.VK_RIGHT) return layerSwitchingWindows ? 0 : KeyMapper.VK_END;
        if (key == KeyMapper.VK_UP) return layerSwitchingWindows ? 0 : KeyMapper.VK_PRIOR;
        if (key == KeyMapper.VK_DOWN) return layerSwitchingWindows ? 0 : KeyMapper.VK_NEXT;
        if (key == KeyMapper.VK_BACK) return KeyMapper.VK_DELETE;
        if (key == KeyMapper.VK_OEM_5) return KeyMapper.VK_INSERT;
        if (key == KeyMapper.VK_P) return KeyMapper.VK_SNAPSHOT;
        if (key == KeyMapper.VK_M) return KeyMapper.VK_APPS;
        if (key == KeyMapper.VK_ESCAPE) return layerSwitchingWindows ? 0 : KeyMapper.VK_OEM_3;
        if (key == KeyMapper.VK_B) return KeyMapper.VK_PAUSE;
        if (key == KeyMapper.VK_TAB) return KeyMapper.VK_TAB;
        if (key == KeyMapper.VK_SPACE) return KeyMapper.VK_LWIN;
        return 0;
    }

    private void flushRightAlt() {
        if (pendingRightAltCount > 0 && !layerConsumed && !altFlushed && layerWinCount == 0) {
            pressRemoteKey(wire(KeyMapper.VK_RMENU), (byte) 0);
            altFlushed = true;
        }
    }

    private void releaseRightAlt() {
        if (--pendingRightAltCount != 0) {
            return;
        }
        if (layerHoldingLeftAlt) {
            releaseRemoteKey(wire(KeyMapper.VK_LMENU));
        }
        if (altFlushed) {
            releaseRemoteKey(wire(KeyMapper.VK_RMENU));
        } else if (!layerConsumed && !rightAltOtherKeySeen && !ledger.hasHeldKeys() && !hasPendingPhysicalMeta()) {
            short win = wire(KeyMapper.VK_LWIN);
            pressRemoteKey(win, (byte) 0);
            releaseRemoteKey(win);
        }
        clearLayer();
    }

    private void clearLayer() {
        pendingRightAltCount = 0;
        rightAltOtherKeySeen = false;
        layerConsumed = false;
        altFlushed = false;
        layerSwitchingWindows = false;
        layerHoldingLeftAlt = false;
    }

    private void pressRemoteKey(short key, byte flags) {
        Integer owners = keyOwners.get(key);
        keyOwners.put(key, owners == null ? 1 : owners + 1);
        if (owners == null) {
            ledger.press(key, flags);
        }
    }

    private void releaseRemoteKey(short key) {
        int owners = keyOwners.get(key);
        if (owners == 1) {
            keyOwners.remove(key);
            ledger.release(key);
        } else {
            keyOwners.put(key, owners - 1);
        }
    }

    public void cancelAll() {
        clearLayer();
        layerWinCount = 0;
        pendingPhysicalMetaCount = 0;
        bindings.clear();
        keyOwners.clear();
        ledger.releaseAll();
    }

    private static short wire(int virtualKey) {
        return (short) (0x8000 | virtualKey);
    }
}
