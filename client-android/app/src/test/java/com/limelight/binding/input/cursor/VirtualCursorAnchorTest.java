package com.limelight.binding.input.cursor;

import android.view.MotionEvent;

import com.limelight.Game;
import com.limelight.nvstream.NvConnection;
import com.limelight.preferences.PreferenceConfiguration;
import com.limelight.shadows.ShadowGameManager;
import com.limelight.shadows.ShadowMoonBridge;
import com.limelight.ui.StreamView;

import org.junit.Test;
import org.junit.runner.RunWith;
import org.mockito.InOrder;
import org.robolectric.Robolectric;
import org.robolectric.RobolectricTestRunner;
import org.robolectric.annotation.Config;

import static org.mockito.Mockito.*;
import static org.robolectric.util.ReflectionHelpers.*;
import static org.robolectric.util.ReflectionHelpers.ClassParameter.from;

@RunWith(RobolectricTestRunner.class)
@Config(sdk = 33, shadows = {ShadowMoonBridge.class, ShadowGameManager.class})
public class VirtualCursorAnchorTest {
    @Test
    public void touchMovesRequireOneAnchorBeforeStationaryButtonsOrWheel() {
        Game game = Robolectric.buildActivity(Game.class).get();
        StreamView view = new StreamView(game);
        view.layout(0, 0, 800, 600);
        setField(game, "streamView", view);
        setField(game, "prefConfig", PreferenceConfiguration.readPreferences(game));
        setField(game, "virtualCursorActive", true);
        game.connected = true;
        NvConnection conn = spy(new NvConnection(game, null, 0, null, null, null, null));
        game.conn = conn;
        InOrder order = inOrder(conn);
        conn.sendMousePosition((short) 5, (short) 6, (short) 800, (short) 600);
        callInstanceMethod(game, "sendTrackedMouseButton", from(int.class, 1), from(boolean.class, true));
        callInstanceMethod(game, "sendTrackedMouseButton", from(int.class, 1), from(boolean.class, false));
        order.verify(conn).sendVirtualCursorPosition((short) 400, (short) 300, (short) 800, (short) 600);
        order.verify(conn).sendMouseButtonDown((byte) 1);
        order.verify(conn).sendMouseButtonUp((byte) 1);

        conn.sendMouseMove((short) 10, (short) 5);
        MotionEvent wheel = MotionEvent.obtain(0, 0, MotionEvent.ACTION_SCROLL, 0f, 0f, 0);
        callInstanceMethod(game, "handleCapturedVirtualMouseEvent",
                from(MotionEvent.class, wheel), from(int.class, 1));
        wheel.recycle();
        order.verify(conn).sendVirtualCursorPosition((short) 400, (short) 300, (short) 800, (short) 600);
        order.verify(conn).sendMouseHighResScroll(anyShort());
        verify(conn, times(2)).sendVirtualCursorPosition(anyShort(), anyShort(), anyShort(), anyShort());
    }
}
