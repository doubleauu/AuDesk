package com.limelight.binding.input.touchpad;

import java.util.HashMap;
import java.util.Map;

/** Keeps synthetic releases from releasing a button still held by another input owner. */
public final class MouseButtonLedger {
    public interface Sender { void send(int button, boolean down); }
    private final Map<Object, Integer> owners = new HashMap<>();
    private final Sender sender;
    private int reported;

    public MouseButtonLedger(Sender sender) { this.sender = sender; }

    public void setButton(Object owner, int button, boolean down) {
        if (button < 1 || button > 5) throw new IllegalArgumentException("button");
        int mask = owners.containsKey(owner) ? owners.get(owner) : 0;
        int bit = 1 << (button - 1);
        setMask(owner, down ? mask | bit : mask & ~bit);
    }

    public void setMask(Object owner, int mask) {
        if (mask == 0) owners.remove(owner);
        else owners.put(owner, mask);
        int combined = 0;
        for (int value : owners.values()) combined |= value;
        int changed = combined ^ reported;
        reported = combined;
        for (int button = 1; button <= 5; button++) {
            int bit = 1 << (button - 1);
            if ((changed & bit) != 0) sender.send(button, (combined & bit) != 0);
        }
    }

    public boolean isDown(int button) { return (reported & (1 << (button - 1))) != 0; }

    public void clearOwner(Object owner) {
        if (owners.containsKey(owner)) {
            setMask(owner, 0);
        }
    }

    public void clearAll() {
        if (owners.isEmpty()) {
            return;
        }
        for (Object owner : new java.util.ArrayList<>(owners.keySet())) {
            setMask(owner, 0);
        }
    }
}
