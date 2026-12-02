package com.limelight.binding.input.keyboard;

import com.limelight.nvstream.input.KeyboardPacket;

import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/** Tracks the keys currently held on the host. */
public final class KeyboardStateLedger {
    public interface Sender {
        void sendKey(short wireKeyCode, boolean down, byte modifiers, byte flags);
    }

    private final Sender sender;
    private final Map<Short, Byte> heldKeys = new LinkedHashMap<>();

    public KeyboardStateLedger(Sender sender) {
        this.sender = sender;
    }

    public void press(short wireKeyCode, byte flags) {
        if (isKeyDown(wireKeyCode)) {
            return;
        }
        heldKeys.put(wireKeyCode, flags);
        sender.sendKey(wireKeyCode, true, getModifierMask(), flags);
    }

    public void release(short wireKeyCode) {
        Byte flags = heldKeys.remove(wireKeyCode);
        if (flags != null) {
            sender.sendKey(wireKeyCode, false, getModifierMask(), flags);
        }
    }

    public void releaseAll() {
        List<Short> keys = new ArrayList<>(heldKeys.keySet());
        releaseInReverseOrder(keys, false);
        releaseInReverseOrder(keys, true);
    }

    private void releaseInReverseOrder(List<Short> keys, boolean modifiers) {
        for (int i = keys.size() - 1; i >= 0; i--) {
            short key = keys.get(i);
            if ((getModifier(key) != 0) == modifiers) {
                release(key);
            }
        }
    }

    public byte getModifierMask() {
        byte mask = 0;
        for (short key : heldKeys.keySet()) {
            mask |= getModifier(key);
        }
        return mask;
    }

    static byte getModifier(short wireKeyCode) {
        switch (wireKeyCode & 0xff) {
            case 0xA0: // Left Shift
            case 0xA1: // Right Shift
                return KeyboardPacket.MODIFIER_SHIFT;
            case 0xA2: // Left Ctrl
            case 0xA3: // Right Ctrl
                return KeyboardPacket.MODIFIER_CTRL;
            case 0xA4: // Left Alt
            case 0xA5: // Right Alt
                return KeyboardPacket.MODIFIER_ALT;
            case 0x5B: // Left Win
            case 0x5C: // Right Win
                return KeyboardPacket.MODIFIER_META;
            default:
                return 0;
        }
    }

    public boolean isKeyDown(short wireKeyCode) {
        return heldKeys.containsKey(wireKeyCode);
    }

    public boolean hasHeldKeys() {
        return !heldKeys.isEmpty();
    }
}
