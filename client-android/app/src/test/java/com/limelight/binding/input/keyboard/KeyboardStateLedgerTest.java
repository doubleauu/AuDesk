package com.limelight.binding.input.keyboard;

import com.limelight.nvstream.input.KeyboardPacket;

import org.junit.Test;

import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

public class KeyboardStateLedgerTest {
    private final List<String> events = new ArrayList<>();
    private final KeyboardStateLedger ledger = new KeyboardStateLedger((key, down, modifiers, flags) ->
            events.add(Integer.toHexString(key & 0xffff) + (down ? " down " : " up ")
                    + modifiers + " " + flags));

    @Test
    public void eachSideKeepsItsModifierSetUntilBothSidesAreUp() {
        int[][] modifiers = {
                {0xA0, 0xA1, KeyboardPacket.MODIFIER_SHIFT},
                {0xA2, 0xA3, KeyboardPacket.MODIFIER_CTRL},
                {0xA4, 0xA5, KeyboardPacket.MODIFIER_ALT},
                {0x5B, 0x5C, KeyboardPacket.MODIFIER_META}
        };
        for (int[] pair : modifiers) {
            short left = wire(pair[0]);
            short right = wire(pair[1]);
            ledger.press(left, (byte) 0);
            ledger.press(right, (byte) 0);
            ledger.release(right);
            assertTrue(ledger.isKeyDown(left));
            assertFalse(ledger.isKeyDown(right));
            assertEquals(pair[2], ledger.getModifierMask());
            ledger.release(left);
            assertEquals(0, ledger.getModifierMask());
        }
    }

    @Test
    public void winTapReportsMetaOnlyOnDownAndLeavesNoHeldKeys() {
        ledger.press(wire(0x5B), (byte) 0);
        assertTrue(ledger.hasHeldKeys());
        ledger.release(wire(0x5B));
        assertFalse(ledger.hasHeldKeys());
        assertEquals(Arrays.asList("805b down " + KeyboardPacket.MODIFIER_META + " 0", "805b up 0 0"),
                events);
    }

    @Test
    public void duplicatePressAndOrphanReleaseDoNotSendPackets() {
        short key = wire(0x41);
        ledger.release(key);
        ledger.press(key, (byte) 1);
        ledger.press(key, (byte) 0);
        assertTrue(ledger.hasHeldKeys());
        ledger.release(key);
        ledger.release(key);
        assertEquals(Arrays.asList("8041 down 0 1", "8041 up 0 1"), events);
        assertFalse(ledger.hasHeldKeys());
    }

    @Test
    public void releaseAllReversesEachGroupAndUpdatesModifiersForEveryPacket() {
        ledger.press(wire(0xA2), (byte) 0);
        ledger.press(wire(0x41), (byte) 1);
        ledger.press(wire(0xA0), (byte) 0);
        ledger.press(wire(0x42), (byte) 0);
        ledger.press(wire(0xA1), (byte) 1);
        events.clear();

        ledger.releaseAll();
        ledger.releaseAll();
        assertEquals(Arrays.asList("8042 up 3 0", "8041 up 3 1", "80a1 up 3 1",
                "80a0 up 2 0", "80a2 up 0 0"), events);
        assertEquals(0, ledger.getModifierMask());
        assertFalse(ledger.hasHeldKeys());
    }

    private static short wire(int virtualKey) {
        return (short) (0x8000 | virtualKey);
    }
}
