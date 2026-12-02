package com.limelight.binding.input.keyboard;

import com.limelight.nvstream.input.KeyboardPacket;
import com.limelight.utils.KeyMapper;

import org.junit.Test;

import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;

import static android.view.KeyEvent.*;
import static org.junit.Assert.*;

public class PhysicalKeyboardEngineTest {
    private static final int SHIFT = KeyboardPacket.MODIFIER_SHIFT;
    private static final int CTRL = KeyboardPacket.MODIFIER_CTRL;
    private static final int ALT = KeyboardPacket.MODIFIER_ALT;
    private static final int META = KeyboardPacket.MODIFIER_META;
    private static final int DEVICE = 7;

    private final List<String> packets = new ArrayList<>();
    private final PhysicalKeyboardEngine.Config config = new PhysicalKeyboardEngine.Config();
    private final KeyboardStateLedger ledger = new KeyboardStateLedger((key, down, modifiers, flags) ->
            packets.add(packet(key & 0xffff, down, modifiers, flags)));
    private final PhysicalKeyboardEngine engine = new PhysicalKeyboardEngine(config, ledger,
            new PhysicalKeyboardEngine.FallbackTranslator() {
                @Override
                public short translate(int keyCode, int scanCode, int deviceId) {
                    if (keyCode >= KEYCODE_A && keyCode <= KEYCODE_Z) {
                        return (short) (0x8041 + keyCode - KEYCODE_A);
                    }
                    if (keyCode == KEYCODE_META_LEFT || keyCode == KEYCODE_META_RIGHT) {
                        return (short) (0x805B + keyCode - KEYCODE_META_LEFT);
                    }
                    return 0;
                }

                @Override
                public boolean hasNormalizedMapping(int keyCode, int deviceId) {
                    return keyCode == KEYCODE_B;
                }
            }, text -> packets.add("text " + text));

    @Test
    public void remappedEscRetainsCtrlShiftAndDeduplicatesRepeatsAcrossSources() {
        down(KEYCODE_CTRL_LEFT, KeyMapper.KEY_LEFTCTRL);
        down(KEYCODE_SHIFT_RIGHT, KeyMapper.KEY_RIGHTSHIFT);
        assertTrue(event(true, KEYCODE_BACK, 1, 0, DEVICE, true, 0, true));
        assertTrue(event(true, KEYCODE_BACK, 1, 2, DEVICE, true, 0, true));
        up(KEYCODE_ESCAPE, 1);
        expect(d(0xA2, CTRL), d(0xA1, CTRL | SHIFT),
                d(0x1B, CTRL | SHIFT), u(0x1B, CTRL | SHIFT));
    }

    @Test
    public void scansRestorePhysicalPositionsAndStandardExtendedKeys() {
        tap(KEYCODE_Q, KeyMapper.KEY_A);
        tap(KEYCODE_UNKNOWN, KeyMapper.KEY_KPENTER);
        tap(KEYCODE_UNKNOWN, KeyMapper.KEY_KPSLASH);
        tap(KEYCODE_UNKNOWN, KeyMapper.KEY_KPEQUAL);
        tap(KEYCODE_UNKNOWN, KeyMapper.KEY_KPCOMMA);
        tap(KEYCODE_UNKNOWN, KeyMapper.KEY_KPJPCOMMA);
        tap(KEYCODE_UNKNOWN, KeyMapper.KEY_COMPOSE);
        tap(KEYCODE_UNKNOWN, KeyMapper.KEY_MENU);
        expect(d(0x41, 0), u(0x41, 0), d(0x0D, 0), u(0x0D, 0), d(0x6F, 0), u(0x6F, 0),
                d(0xBB, 0), u(0xBB, 0), d(0xBC, 0), u(0xBC, 0), d(0xBC, 0), u(0xBC, 0),
                d(0x5D, 0), u(0x5D, 0), d(0x5D, 0), u(0x5D, 0));
    }

    @Test
    public void localFunctionScansAndAndroidAliasesDoNotTranslateOrSendTextOnEitherDeviceType() {
        int[] scans = {KeyMapper.KEY_POWER, KeyMapper.KEY_VOLUMEUP, KeyMapper.KEY_VOLUMEDOWN,
                KeyMapper.KEY_MUTE, KeyMapper.KEY_MICMUTE, KeyMapper.KEY_BRIGHTNESSDOWN,
                KeyMapper.KEY_BRIGHTNESSUP, KeyMapper.KEY_PREVIOUSSONG, KeyMapper.KEY_PLAYPAUSE,
                KeyMapper.KEY_NEXTSONG, KeyMapper.KEY_STOPCD, KeyMapper.KEY_PLAYCD, KeyMapper.KEY_PAUSECD,
                KeyMapper.KEY_REWIND, KeyMapper.KEY_FASTFORWARD, KeyMapper.KEY_SLEEP, KeyMapper.KEY_WAKEUP,
                KeyMapper.KEY_SCREENLOCK, KeyMapper.KEY_DO_NOT_DISTURB, KeyMapper.KEY_SELECTIVE_SCREENSHOT,
                KeyMapper.KEY_ALL_APPLICATIONS};
        int[] aliases = {KEYCODE_POWER, KEYCODE_VOLUME_UP, KEYCODE_VOLUME_DOWN, KEYCODE_VOLUME_MUTE,
                KEYCODE_MUTE, KEYCODE_BRIGHTNESS_DOWN, KEYCODE_BRIGHTNESS_UP, KEYCODE_MEDIA_PREVIOUS,
                KEYCODE_MEDIA_PLAY_PAUSE, KEYCODE_MEDIA_NEXT, KEYCODE_MEDIA_STOP, KEYCODE_MEDIA_PLAY,
                KEYCODE_MEDIA_PAUSE, KEYCODE_MEDIA_REWIND, KEYCODE_MEDIA_FAST_FORWARD,
                KEYCODE_SLEEP, KEYCODE_WAKEUP, KEYCODE_ASSIST, KEYCODE_VOICE_ASSIST};
        for (boolean alphabetic : new boolean[] {true, false}) {
            for (boolean down : new boolean[] {true, false}) {
                for (int scan : scans) {
                    assertFalse("Local scan " + scan,
                            event(down, KEYCODE_UNKNOWN, scan, 0, DEVICE, alphabetic, 'x', true));
                }
                for (int alias : aliases) {
                    assertFalse("Local Android key " + alias,
                            event(down, alias, KeyMapper.KEY_A, 0, DEVICE, alphabetic, 'x', false));
                }
            }
        }
        expect();
    }

    @Test
    public void unsupportedConsumerAndBrowserScansHaveNoWindowsMapping() {
        int[] scans = {KeyMapper.KEY_SELECTIVE_SCREENSHOT, KeyMapper.KEY_SLEEP, KeyMapper.KEY_MUTE,
                KeyMapper.KEY_VOLUMEDOWN, KeyMapper.KEY_VOLUMEUP, KeyMapper.KEY_NEXTSONG,
                KeyMapper.KEY_PREVIOUSSONG, KeyMapper.KEY_STOPCD, KeyMapper.KEY_PLAYPAUSE,
                KeyMapper.KEY_PLAYCD, KeyMapper.KEY_PAUSECD, KeyMapper.KEY_MEDIA, KeyMapper.KEY_MAIL,
                KeyMapper.KEY_CALC, KeyMapper.KEY_WWW, KeyMapper.KEY_HOMEPAGE, KeyMapper.KEY_BACK,
                KeyMapper.KEY_FORWARD, KeyMapper.KEY_REFRESH, KeyMapper.KEY_STOP, KeyMapper.KEY_SEARCH,
                KeyMapper.KEY_BOOKMARKS};
        for (int scan : scans) {
            assertEquals("Removed mapping for scan " + scan, -1, KeyMapper.getWindowsKeyCode(scan));
        }
    }

    @Test
    public void nativeFunctionKeysWorkOnEitherDeviceTypeWithoutScanCodePriority() {
        config.scanCodePriority = false;
        int[] scans = {KeyMapper.KEY_F1, KeyMapper.KEY_F2, KeyMapper.KEY_F3, KeyMapper.KEY_F4,
                KeyMapper.KEY_F5, KeyMapper.KEY_F6, KeyMapper.KEY_F7, KeyMapper.KEY_F8, KeyMapper.KEY_F9,
                KeyMapper.KEY_F10, KeyMapper.KEY_F11, KeyMapper.KEY_F12, KeyMapper.KEY_F13, KeyMapper.KEY_F14,
                KeyMapper.KEY_F15, KeyMapper.KEY_F16, KeyMapper.KEY_F17, KeyMapper.KEY_F18, KeyMapper.KEY_F19,
                KeyMapper.KEY_F20, KeyMapper.KEY_F21, KeyMapper.KEY_F22, KeyMapper.KEY_F23, KeyMapper.KEY_F24};
        for (boolean alphabetic : new boolean[] {true, false}) {
            for (int i = 0; i < scans.length; i++) {
                assertTrue(event(true, KEYCODE_UNKNOWN, scans[i], 0, DEVICE, alphabetic, 0, true));
                assertTrue(event(false, KEYCODE_UNKNOWN, scans[i], 0, DEVICE, alphabetic, 0, false));
                expect(d(0x70 + i, 0), u(0x70 + i, 0));
            }
            for (int code = KEYCODE_F1; code <= KEYCODE_F12; code++) {
                assertTrue(event(true, code, 0, 0, DEVICE, alphabetic, 0, false));
                assertTrue(event(false, code, 0, 0, DEVICE, alphabetic, 0, true));
                expect(d(0x70 + code - KEYCODE_F1, 0), u(0x70 + code - KEYCODE_F1, 0));
            }
            assertTrue(event(true, KEYCODE_F3, KeyMapper.KEY_MICMUTE, 0, DEVICE, alphabetic, 0, true));
            assertTrue(event(false, KEYCODE_F3, KeyMapper.KEY_MICMUTE, 0, DEVICE, alphabetic, 0, false));
            expect(d(0x72, 0), u(0x72, 0));
        }
    }

    @Test
    public void printScreenGoesToTheHostOnlyOnAlphabeticKeyboards() {
        tap(KEYCODE_UNKNOWN, KeyMapper.KEY_SYSRQ);
        tap(KEYCODE_SYSRQ, 0);
        expect(d(0x2C, 0), u(0x2C, 0), d(0x2C, 0), u(0x2C, 0));
        for (boolean down : new boolean[] {true, false}) {
            assertFalse(event(down, KEYCODE_UNKNOWN, KeyMapper.KEY_SYSRQ, 0, DEVICE, false, 'x', true));
            assertFalse(event(down, KEYCODE_SYSRQ, 0, 0, DEVICE, false, 'x', false));
        }
        expect();
    }

    @Test
    public void rightAltMapsNumberRowAndNavigationKeys() {
        rightAltDown();
        for (int i = 0; i < 12; i++) {
            tap(KEYCODE_UNKNOWN, KeyMapper.KEY_1 + i);
            expect(d(0x70 + i, 0), u(0x70 + i, 0));
        }
        tap(KEYCODE_DPAD_LEFT, KeyMapper.KEY_LEFT);
        tap(KEYCODE_DPAD_RIGHT, KeyMapper.KEY_RIGHT);
        tap(KEYCODE_DPAD_UP, KeyMapper.KEY_UP);
        tap(KEYCODE_DPAD_DOWN, KeyMapper.KEY_DOWN);
        rightAltUp();
        expect(d(0x24, 0), u(0x24, 0), d(0x23, 0), u(0x23, 0), d(0x21, 0), u(0x21, 0),
                d(0x22, 0), u(0x22, 0));
    }

    @Test
    public void rightAltNavigationKeepsOtherModifiersEvenWhenPressedAfterAlt() {
        down(KEYCODE_CTRL_LEFT, KeyMapper.KEY_LEFTCTRL);
        rightAltDown();
        down(KEYCODE_SHIFT_LEFT, KeyMapper.KEY_LEFTSHIFT);
        tap(KEYCODE_DPAD_LEFT, KeyMapper.KEY_LEFT);
        tap(KEYCODE_DEL, KeyMapper.KEY_BACKSPACE);
        rightAltUp();
        expect(d(0xA2, CTRL), d(0xA0, CTRL | SHIFT), d(0x24, CTRL | SHIFT), u(0x24, CTRL | SHIFT),
                d(0x2E, CTRL | SHIFT), u(0x2E, CTRL | SHIFT));
    }

    @Test
    public void rightAltMapsRemainingKeysAndKeepsBindingAfterAltComesUp() {
        rightAltDown();
        tap(KEYCODE_BACKSLASH, KeyMapper.KEY_BACKSLASH);
        tap(KEYCODE_P, KeyMapper.KEY_P);
        tap(KEYCODE_M, KeyMapper.KEY_M);
        tap(KEYCODE_BACK, KeyMapper.KEY_ESC);
        tap(KEYCODE_B, KeyMapper.KEY_B);
        down(KEYCODE_SPACE, KeyMapper.KEY_SPACE);
        rightAltUp();
        up(KEYCODE_SPACE, KeyMapper.KEY_SPACE);
        expect(d(0x2D, 0), u(0x2D, 0), d(0x2C, 0), u(0x2C, 0), d(0x5D, 0), u(0x5D, 0),
                d(0xC0, 0), u(0xC0, 0), d(0x13, 0), u(0x13, 0), d(0x5B, META), u(0x5B, 0));
    }

    @Test
    public void windowSwitchingKeepsLeftAltAcrossTabsShiftAndArrowsAndSendsRealEscape() {
        rightAltDown();
        tap(KEYCODE_TAB, KeyMapper.KEY_TAB);
        tap(KEYCODE_TAB, KeyMapper.KEY_TAB);
        down(KEYCODE_SHIFT_LEFT, KeyMapper.KEY_LEFTSHIFT);
        tap(KEYCODE_TAB, KeyMapper.KEY_TAB);
        up(KEYCODE_SHIFT_LEFT, KeyMapper.KEY_LEFTSHIFT);
        tap(KEYCODE_DPAD_LEFT, KeyMapper.KEY_LEFT);
        tap(KEYCODE_DPAD_RIGHT, KeyMapper.KEY_RIGHT);
        tap(KEYCODE_DPAD_UP, KeyMapper.KEY_UP);
        tap(KEYCODE_DPAD_DOWN, KeyMapper.KEY_DOWN);
        tap(KEYCODE_ESCAPE, KeyMapper.KEY_ESC);
        assertTrue(ledger.isKeyDown((short) 0x80A4));
        rightAltUp();
        expect(d(0xA4, ALT), d(0x09, ALT), u(0x09, ALT), d(0x09, ALT), u(0x09, ALT),
                d(0xA0, ALT | SHIFT), d(0x09, ALT | SHIFT), u(0x09, ALT | SHIFT), u(0xA0, ALT),
                d(0x25, ALT), u(0x25, ALT), d(0x27, ALT), u(0x27, ALT),
                d(0x26, ALT), u(0x26, ALT), d(0x28, ALT), u(0x28, ALT),
                d(0x1B, ALT), u(0x1B, ALT), u(0xA4, 0));
    }

    @Test
    public void windowSwitchingDoesNotReleasePhysicalLeftAlt() {
        down(KEYCODE_ALT_LEFT, KeyMapper.KEY_LEFTALT);
        rightAltDown();
        tap(KEYCODE_TAB, KeyMapper.KEY_TAB);
        rightAltUp();
        assertTrue(ledger.isKeyDown((short) 0x80A4));
        up(KEYCODE_ALT_LEFT, KeyMapper.KEY_LEFTALT);
        expect(d(0xA4, ALT), d(0x09, ALT), u(0x09, ALT), u(0xA4, 0));

        rightAltDown();
        tap(KEYCODE_TAB, KeyMapper.KEY_TAB);
        down(KEYCODE_ALT_LEFT, KeyMapper.KEY_LEFTALT);
        rightAltUp();
        up(KEYCODE_ALT_LEFT, KeyMapper.KEY_LEFTALT);
        expect(d(0xA4, ALT), d(0x09, ALT), u(0x09, ALT), u(0xA4, 0));
    }

    @Test
    public void soloRightAltTapSendsOnlyWinDownAndUp() {
        rightAltDown();
        assertTrue(event(true, KEYCODE_ALT_RIGHT, KeyMapper.KEY_RIGHTALT, 2, DEVICE, true, 0, false));
        expect();
        assertFalse(ledger.hasHeldKeys());
        rightAltUp();
        expect(d(0x5B, META), u(0x5B, 0));
        tap(KEYCODE_ALT_RIGHT, 0);
        expect(d(0x5B, META), u(0x5B, 0));
    }

    @Test
    public void plainRightAltChordFlushesAndReleasesAltWithoutWin() {
        rightAltDown();
        tap(KEYCODE_A, KeyMapper.KEY_A);
        tap(KEYCODE_ENTER, KeyMapper.KEY_ENTER);
        rightAltUp();
        expect(d(0xA5, ALT), d(0x41, ALT), u(0x41, ALT), d(0x0D, ALT), u(0x0D, ALT),
                u(0xA5, 0));
    }

    @Test
    public void abortedRightAltChordsSendNeitherWinNorRightAlt() {
        rightAltDown();
        tap(KEYCODE_SHIFT_LEFT, KeyMapper.KEY_LEFTSHIFT);
        rightAltUp();
        expect(d(0xA0, SHIFT), u(0xA0, 0));

        down(KEYCODE_CTRL_LEFT, KeyMapper.KEY_LEFTCTRL);
        tap(KEYCODE_ALT_RIGHT, KeyMapper.KEY_RIGHTALT);
        up(KEYCODE_CTRL_LEFT, KeyMapper.KEY_LEFTCTRL);
        expect(d(0xA2, CTRL), u(0xA2, 0));

        down(KEYCODE_A, KeyMapper.KEY_A);
        rightAltDown();
        up(KEYCODE_A, KeyMapper.KEY_A);
        rightAltUp();
        expect(d(0x41, 0), u(0x41, 0));
    }

    @Test
    public void spaceHoldsWinAndDisablesLayerMappingsUntilSpaceComesUp() {
        rightAltDown();
        down(KEYCODE_SPACE, KeyMapper.KEY_SPACE);
        expect(d(0x5B, META));
        tap(KEYCODE_E, KeyMapper.KEY_E);
        tap(KEYCODE_D, KeyMapper.KEY_D);
        tap(KEYCODE_TAB, KeyMapper.KEY_TAB);
        tap(KEYCODE_DPAD_LEFT, KeyMapper.KEY_LEFT);
        tap(KEYCODE_DPAD_RIGHT, KeyMapper.KEY_RIGHT);
        tap(KEYCODE_DPAD_UP, KeyMapper.KEY_UP);
        tap(KEYCODE_DPAD_DOWN, KeyMapper.KEY_DOWN);
        expect(d(0x45, META), u(0x45, META), d(0x44, META), u(0x44, META), d(0x09, META), u(0x09, META),
                d(0x25, META), u(0x25, META), d(0x27, META), u(0x27, META), d(0x26, META), u(0x26, META),
                d(0x28, META), u(0x28, META));
        for (int i = 0; i < 9; i++) {
            tap(KEYCODE_1 + i, KeyMapper.KEY_1 + i);
            expect(d(0x31 + i, META), u(0x31 + i, META));
        }
        down(KEYCODE_SHIFT_LEFT, KeyMapper.KEY_LEFTSHIFT);
        tap(KEYCODE_S, KeyMapper.KEY_S);
        up(KEYCODE_SHIFT_LEFT, KeyMapper.KEY_LEFTSHIFT);
        up(KEYCODE_SPACE, KeyMapper.KEY_SPACE);
        tap(KEYCODE_1, KeyMapper.KEY_1);
        rightAltUp();
        expect(d(0xA0, META | SHIFT), d(0x53, META | SHIFT), u(0x53, META | SHIFT), u(0xA0, META),
                u(0x5B, 0), d(0x70, 0), u(0x70, 0));
    }

    @Test
    public void spaceKeepsWinHeldAcrossRightAltReleaseAndRepress() {
        rightAltDown();
        down(KEYCODE_SPACE, KeyMapper.KEY_SPACE);
        rightAltUp();
        rightAltDown();
        tap(KEYCODE_E, KeyMapper.KEY_E);
        rightAltUp();
        up(KEYCODE_SPACE, KeyMapper.KEY_SPACE);
        expect(d(0x5B, META), d(0x45, META), u(0x45, META), u(0x5B, 0));
    }

    @Test
    public void soloPhysicalMetaAndPendingMetaCancellationSendNothing() {
        tap(KEYCODE_META_LEFT, KeyMapper.KEY_LEFTMETA);
        tap(KEYCODE_META_RIGHT, KeyMapper.KEY_RIGHTMETA);
        tap(KEYCODE_META_RIGHT, 0);
        tap(KEYCODE_UNKNOWN, KeyMapper.KEY_LEFTMETA);
        down(KEYCODE_META_LEFT, KeyMapper.KEY_LEFTMETA);
        assertTrue(event(true, KEYCODE_META_LEFT, KeyMapper.KEY_LEFTMETA, 1, DEVICE, true, 0, true));
        engine.cancelAll();
        up(KEYCODE_META_LEFT, KeyMapper.KEY_LEFTMETA);
        expect();
        assertFalse(ledger.hasHeldKeys());
        tap(KEYCODE_E, KeyMapper.KEY_E);
        expect(d(0x45, 0), u(0x45, 0));
    }

    @Test
    public void physicalMetaFlushesBeforeLettersAndOtherModifiers() {
        down(KEYCODE_META_LEFT, KeyMapper.KEY_LEFTMETA);
        expect();
        tap(KEYCODE_E, KeyMapper.KEY_E);
        up(KEYCODE_META_LEFT, KeyMapper.KEY_LEFTMETA);
        expect(d(0x5B, META), d(0x45, META), u(0x45, META), u(0x5B, 0));

        down(KEYCODE_META_LEFT, KeyMapper.KEY_LEFTMETA);
        down(KEYCODE_SHIFT_LEFT, KeyMapper.KEY_LEFTSHIFT);
        tap(KEYCODE_S, KeyMapper.KEY_S);
        up(KEYCODE_SHIFT_LEFT, KeyMapper.KEY_LEFTSHIFT);
        up(KEYCODE_META_LEFT, KeyMapper.KEY_LEFTMETA);
        expect(d(0x5B, META), d(0xA0, META | SHIFT), d(0x53, META | SHIFT), u(0x53, META | SHIFT),
                u(0xA0, META), u(0x5B, 0));
    }

    @Test
    public void pendingMetaSidesFlushInPressOrderAndKeepSeparateReleases() {
        down(KEYCODE_META_RIGHT, KeyMapper.KEY_RIGHTMETA);
        down(KEYCODE_META_LEFT, KeyMapper.KEY_LEFTMETA);
        expect();
        down(KEYCODE_E, KeyMapper.KEY_E);
        up(KEYCODE_META_RIGHT, KeyMapper.KEY_RIGHTMETA);
        up(KEYCODE_E, KeyMapper.KEY_E);
        up(KEYCODE_META_LEFT, KeyMapper.KEY_LEFTMETA);
        expect(d(0x5C, META), d(0x5B, META), d(0x45, META), u(0x5C, META), u(0x45, META), u(0x5B, 0));
    }

    @Test
    public void physicalMetaWaitsForAnActualRightAltLayerKey() {
        down(KEYCODE_META_LEFT, KeyMapper.KEY_LEFTMETA);
        rightAltDown();
        rightAltUp();
        up(KEYCODE_META_LEFT, KeyMapper.KEY_LEFTMETA);
        expect();

        rightAltDown();
        tap(KEYCODE_META_LEFT, KeyMapper.KEY_LEFTMETA);
        rightAltUp();
        expect();

        down(KEYCODE_META_LEFT, KeyMapper.KEY_LEFTMETA);
        rightAltDown();
        expect();
        tap(KEYCODE_1, KeyMapper.KEY_1);
        rightAltUp();
        up(KEYCODE_META_LEFT, KeyMapper.KEY_LEFTMETA);
        expect(d(0x5B, META), d(0x70, META), u(0x70, META), u(0x5B, 0));
    }

    @Test
    public void physicalMetaFlushesBeforeUtf8Text() {
        down(KEYCODE_META_LEFT, KeyMapper.KEY_LEFTMETA);
        assertTrue(event(true, KEYCODE_UNKNOWN, 0, 0, DEVICE, true, 0x00E9, true));
        assertTrue(event(false, KEYCODE_UNKNOWN, 0, 0, DEVICE, true, 0x00E9, false));
        up(KEYCODE_META_LEFT, KeyMapper.KEY_LEFTMETA);
        expect(d(0x5B, META), "text é", u(0x5B, 0));
    }

    @Test
    public void backMappedToWinPressesImmediatelyAndKeepsItsOwnBinding() {
        config.backAsMeta = true;
        down(KEYCODE_BACK, 0);
        expect(d(0x5B, META));
        rightAltDown();
        down(KEYCODE_SPACE, KeyMapper.KEY_SPACE);
        up(KEYCODE_SPACE, KeyMapper.KEY_SPACE);
        rightAltUp();
        expect();
        up(KEYCODE_BACK, 0);
        expect(u(0x5B, 0));
    }

    @Test
    public void disablingSoloMetaSuppressionRestoresBothImmediateMetaTaps() {
        config.suppressSoloPhysicalMeta = false;
        down(KEYCODE_META_LEFT, KeyMapper.KEY_LEFTMETA);
        expect(d(0x5B, META));
        up(KEYCODE_META_LEFT, KeyMapper.KEY_LEFTMETA);
        down(KEYCODE_META_RIGHT, KeyMapper.KEY_RIGHTMETA);
        expect(u(0x5B, 0), d(0x5C, META));
        up(KEYCODE_META_RIGHT, KeyMapper.KEY_RIGHTMETA);
        expect(u(0x5C, 0));
    }

    @Test
    public void usingLayerAfterPlainChordReleasesRightAltBeforeSendingTheMappedKey() {
        rightAltDown();
        tap(KEYCODE_A, KeyMapper.KEY_A);
        tap(KEYCODE_DPAD_LEFT, KeyMapper.KEY_LEFT);
        rightAltUp();
        expect(d(0xA5, ALT), d(0x41, ALT), u(0x41, ALT), u(0xA5, 0), d(0x24, 0), u(0x24, 0));
    }

    @Test
    public void cancellationReleasesWindowSwitcherAndAllKeysWithoutTappingPendingAlt() {
        rightAltDown();
        engine.cancelAll();
        rightAltUp();
        expect();

        down(KEYCODE_CTRL_LEFT, KeyMapper.KEY_LEFTCTRL);
        rightAltDown();
        down(KEYCODE_TAB, KeyMapper.KEY_TAB);
        down(KEYCODE_SPACE, KeyMapper.KEY_SPACE);
        engine.cancelAll();
        engine.cancelAll();
        up(KEYCODE_SPACE, KeyMapper.KEY_SPACE);
        up(KEYCODE_TAB, KeyMapper.KEY_TAB);
        rightAltUp();
        expect(d(0xA2, CTRL), d(0xA4, CTRL | ALT), d(0x09, CTRL | ALT), d(0x5B, CTRL | ALT | META),
                u(0x09, CTRL | ALT | META), u(0x5B, CTRL | ALT), u(0xA4, CTRL), u(0xA2, 0));
        assertFalse(ledger.hasHeldKeys());
    }

    @Test
    public void twoPhysicalKeysMappedToTheSameVkReleaseOnLastUp() {
        down(KEYCODE_ENTER, KeyMapper.KEY_ENTER);
        down(KEYCODE_NUMPAD_ENTER, KeyMapper.KEY_KPENTER);
        assertTrue(event(true, KEYCODE_ENTER, KeyMapper.KEY_ENTER, 0, DEVICE + 1, true, 0, false));
        up(KEYCODE_ENTER, KeyMapper.KEY_ENTER);
        up(KEYCODE_NUMPAD_ENTER, KeyMapper.KEY_KPENTER);
        expect(d(0x0D, 0));
        assertTrue(event(false, KEYCODE_ENTER, KeyMapper.KEY_ENTER, 0, DEVICE + 1, true, 0, true));
        expect(u(0x0D, 0));
    }

    @Test
    public void fallbackFlagsAndUnicodeRepeatMatchTheirDifferentHostSemantics() {
        config.scanCodePriority = false;
        tap(KEYCODE_A, KeyMapper.KEY_Q);
        tap(KEYCODE_B, KeyMapper.KEY_Q);
        assertTrue(event(true, KEYCODE_UNKNOWN, 0, 0, DEVICE, true, 0x1F600, false));
        assertTrue(event(true, KEYCODE_UNKNOWN, 0, 1, DEVICE, true, 0x1F600, false));
        assertTrue(event(false, KEYCODE_UNKNOWN, 0, 0, DEVICE, true, 0x1F600, true));
        assertFalse(event(true, KEYCODE_UNKNOWN, 0, 0, DEVICE, true, 0x80000060, false));
        expect(packet(0x8041, true, 0, 1), packet(0x8041, false, 0, 1), d(0x42, 0), u(0x42, 0),
                "text 😀", "text 😀");
    }

    @Test
    public void disablingLayerOrCompatibilityReturnsControlToTheExpectedPath() {
        config.compactNavLayer = false;
        rightAltDown();
        expect(d(0xA5, ALT));
        rightAltUp();
        expect(u(0xA5, 0));
        rightAltDown();
        tap(KEYCODE_DPAD_LEFT, KeyMapper.KEY_LEFT);
        rightAltUp();
        expect(d(0xA5, ALT), d(0x25, ALT), u(0x25, ALT), u(0xA5, 0));

        config.fullKeyboardCompat = false;
        assertFalse(event(true, KEYCODE_BACK, 1, 0, DEVICE, true, 0, true));
        assertFalse(event(false, KEYCODE_A, 30, 0, DEVICE, true, 0, false));
        expect();
    }

    private void rightAltDown() {
        down(KEYCODE_ALT_RIGHT, KeyMapper.KEY_RIGHTALT);
    }

    private void rightAltUp() {
        up(KEYCODE_ALT_RIGHT, KeyMapper.KEY_RIGHTALT);
    }

    private void tap(int keyCode, int scanCode) {
        down(keyCode, scanCode);
        up(keyCode, scanCode);
    }

    private void down(int keyCode, int scanCode) {
        assertTrue(event(true, keyCode, scanCode, 0, DEVICE, true, 0, false));
    }

    private void up(int keyCode, int scanCode) {
        assertTrue(event(false, keyCode, scanCode, 0, DEVICE, true, 0, false));
    }

    private boolean event(boolean down, int keyCode, int scanCode, int repeatCount, int deviceId,
                          boolean alphabetic, int unicode, boolean accessibility) {
        return engine.handle(new PhysicalKeyboardEngine.KeySample(down, keyCode, scanCode, 0,
                repeatCount, deviceId, alphabetic, unicode, accessibility));
    }

    private void expect(String... expected) {
        assertEquals(Arrays.asList(expected), packets);
        packets.clear();
    }

    private static String d(int vk, int modifiers) {
        return packet(0x8000 | vk, true, modifiers, 0);
    }

    private static String u(int vk, int modifiers) {
        return packet(0x8000 | vk, false, modifiers, 0);
    }

    private static String packet(int wire, boolean down, int modifiers, int flags) {
        return Integer.toHexString(wire) + (down ? " down " : " up ") + modifiers + " " + flags;
    }
}
