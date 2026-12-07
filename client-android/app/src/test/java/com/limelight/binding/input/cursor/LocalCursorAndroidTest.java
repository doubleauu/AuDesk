package com.limelight.binding.input.cursor;

import android.app.Activity;
import android.graphics.Bitmap;
import android.graphics.Canvas;
import android.graphics.Path;
import android.graphics.PathMeasure;
import android.graphics.RectF;
import android.os.Looper;
import android.view.LayoutInflater;
import android.view.View;
import android.widget.FrameLayout;
import androidx.appcompat.view.ContextThemeWrapper;
import androidx.preference.ListPreference;
import androidx.preference.PreferenceManager;
import com.limelight.R;
import com.limelight.binding.input.capture.AndroidNativePointerCaptureProvider;
import com.limelight.preferences.PreferenceConfiguration;
import org.junit.Before;
import org.junit.Test;
import org.junit.runner.RunWith;
import org.mockito.Mockito;
import org.robolectric.Robolectric;
import org.robolectric.RobolectricTestRunner;
import org.robolectric.Shadows;
import org.robolectric.annotation.Config;
import org.robolectric.annotation.GraphicsMode;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.concurrent.TimeUnit;
import static org.junit.Assert.*;

@RunWith(RobolectricTestRunner.class)
@Config(sdk = 33, shadows = {com.limelight.shadows.ShadowMoonBridge.class, com.limelight.shadows.ShadowGameManager.class})
public class LocalCursorAndroidTest {
    private Activity activity;

    @Before
    public void setUp() {
        activity = Robolectric.buildActivity(Activity.class).setup().get();
    }

    @Test
    public void experimentalVirtualCursorDefaultsOffWithSafeParameters() {
        PreferenceConfiguration prefs = PreferenceConfiguration.readPreferences(activity);
        assertFalse(prefs.experimentalVirtualCursor);
        assertEquals(100, prefs.virtualCursorSensitivity);
        assertEquals(100, prefs.virtualCursorSize);
        assertEquals(SoftCursorStyle.WINDOWS, prefs.virtualCursorStyle);
    }

    @Test
    @GraphicsMode(GraphicsMode.Mode.NATIVE)
    public void remotePresentationRestoresArrowAndLatestHotspotAfterHiddenState() {
        LocalCursorOverlayView overlay = new LocalCursorOverlayView(activity);
        RemoteCursorStateTracker tracker = new RemoteCursorStateTracker();
        overlay.snapToPosition(40.25f, 70.5f);
        assertTrue(tracker.accept(1, 1, true, 32649, 0, 0));
        overlay.setCursorPresentation(tracker.getShape(), tracker.isVisible());
        assertEquals(SoftCursorShape.HAND, overlay.getShape());
        assertEquals(40.25f, overlay.getCursorTranslationX() + overlay.getHotspotX(), 0.001f);

        assertTrue(tracker.accept(1, 2, false, 32649, 1, 1));
        overlay.setCursorPresentation(tracker.getShape(), tracker.isVisible());
        assertFalse(overlay.isCursorShown());
        overlay.updateCursorPosition(55.25f, 90.5f);

        tracker.expire(tracker.getHiddenUntil());
        overlay.setCursorPresentation(tracker.getShape(), tracker.isVisible());
        assertTrue(overlay.isCursorShown());
        assertEquals(SoftCursorShape.ARROW, overlay.getShape());
        assertEquals(55.25f, overlay.getCursorTranslationX() + overlay.getHotspotX(), 0.001f);
        assertEquals(90.5f, overlay.getCursorTranslationY() + overlay.getHotspotY(), 0.001f);
    }

    @Test
    public void settingsOfferBothStylesAndPersistTheSelection() {
        ContextThemeWrapper context = new ContextThemeWrapper(activity, R.style.AppTheme);
        PreferenceManager manager = new PreferenceManager(context);
        ListPreference style = manager.inflateFromResource(context, R.xml.preferences, null)
                .findPreference("list_virtual_cursor_style");
        assertNotNull(style);
        assertArrayEquals(new CharSequence[]{"windows", "windows_black", "macos"}, style.getEntryValues());
        style.setValue("windows_black");
        assertEquals(SoftCursorStyle.WINDOWS_BLACK, PreferenceConfiguration.readPreferences(activity).virtualCursorStyle);
        style.setValue("macos");
        assertEquals(SoftCursorStyle.MACOS, PreferenceConfiguration.readPreferences(activity).virtualCursorStyle);
        style.setValue("legacy");
        assertEquals(SoftCursorStyle.WINDOWS, PreferenceConfiguration.readPreferences(activity).virtualCursorStyle);
    }

    @Test
    @GraphicsMode(GraphicsMode.Mode.NATIVE)
    public void bothVectorTipsAlignWithTheSameTargetAtEverySizeInRtl() {
        LocalCursorOverlayView overlay = new LocalCursorOverlayView(activity);
        overlay.setLayoutDirection(View.LAYOUT_DIRECTION_RTL);
        overlay.snapToPosition(100.25f, 80.5f);
        overlay.setCursorVisible(true);
        View sprite = overlay.getChildAt(0);
        int size = View.MeasureSpec.makeMeasureSpec(200, View.MeasureSpec.EXACTLY);

        for (SoftCursorStyle style : SoftCursorStyle.values()) {
            Path outline = new Path();
            Path fill = new Path();
            style.buildPaths(outline, fill);
            float[] tip = new float[2];
            assertTrue(new PathMeasure(outline, true).getPosTan(0f, tip, null));
            assertArrayEquals(new float[]{0f, 0f}, tip, 0.001f);
            RectF bounds = new RectF();
            outline.computeBounds(bounds, true);
            assertEquals(0f, bounds.top, 0f);
            assertEquals(0f, bounds.left, 0f);
            assertTrue(bounds.width() > 0.6f * bounds.height());

            for (int percent : new int[]{60, 100, 200}) {
                overlay.setSizePercent(percent);
                overlay.setStyle(style);
                overlay.measure(size, size);
                overlay.layout(0, 0, 200, 200);
                assertEquals(100.25f, sprite.getX() + overlay.getHotspotX(), 0.001f);
                assertEquals(80.5f, sprite.getY() + overlay.getHotspotY(), 0.001f);

                // Draw the sprite itself to verify inner/outer colors really change.
                float scale = 22f * activity.getResources().getDisplayMetrics().density *
                        percent / 100f / SoftCursorStyle.HEIGHT;
                Bitmap bitmap = Bitmap.createBitmap(sprite.getWidth(), sprite.getHeight(), Bitmap.Config.ARGB_8888);
                sprite.draw(new Canvas(bitmap));
                int x = (int) (overlay.getHotspotX() + 3f * scale);
                int y = (int) (overlay.getHotspotY() + 8f * scale);
                assertEquals(style.fillColor, bitmap.getPixel(x, y));
            }
        }
    }

    @Test
    public void overlayViewAlignsHotspotAndClearsTransparentRegionWhenVisible() {
        LocalCursorOverlayView overlay = new LocalCursorOverlayView(activity);
        assertFalse(overlay.isClickable());
        assertFalse(overlay.isFocusable());
        assertEquals(View.GONE, overlay.getVisibility());

        overlay.setSizePercent(150);
        overlay.snapToPosition(400f, 300f);
        overlay.setCursorVisible(true);
        assertEquals(View.VISIBLE, overlay.getVisibility());
        assertEquals(400f - overlay.getHotspotX(), overlay.getCursorTranslationX(), 0.01f);
        assertEquals(300f - overlay.getHotspotY(), overlay.getCursorTranslationY(), 0.01f);

        android.graphics.Region transparent = Mockito.mock(android.graphics.Region.class);
        assertTrue(overlay.gatherTransparentRegion(transparent));
        Mockito.verify(transparent).setEmpty();

        overlay.setCursorVisible(false);
        assertEquals(View.GONE, overlay.getVisibility());
        assertFalse(overlay.isFrameScheduled());

        android.graphics.Region transparentHidden = Mockito.mock(android.graphics.Region.class);
        overlay.gatherTransparentRegion(transparentHidden);
        Mockito.verify(transparentHidden, Mockito.never()).setEmpty();
    }

    @Test
    public void attachedOverlayCoalescesUpdatesOntoVsyncAndCancelsWhenHidden() {
        LocalCursorOverlayView overlay = new LocalCursorOverlayView(activity);
        activity.setContentView(overlay);
        assertTrue(overlay.isAttachedToWindow());
        overlay.setCursorVisible(true);

        overlay.updateCursorPosition(320.125f, 420.25f);
        assertTrue(overlay.isFrameScheduled());
        overlay.updateCursorPosition(321.375f, 418.75f);
        assertTrue(overlay.isFrameScheduled());
        Shadows.shadowOf(Looper.getMainLooper()).idle();
        assertFalse(overlay.isFrameScheduled());
        assertEquals(321.375f - overlay.getHotspotX(), overlay.getCursorTranslationX(), 0.001f);
        assertEquals(418.75f - overlay.getHotspotY(), overlay.getCursorTranslationY(), 0.001f);

        overlay.setCursorVisible(false);
        assertFalse(overlay.isFrameScheduled());
        overlay.updateCursorPosition(350.5f, 450.75f);
        assertFalse(overlay.isFrameScheduled());
        assertEquals(321.375f - overlay.getHotspotX(), overlay.getCursorTranslationX(), 0.001f);
        overlay.setCursorVisible(true);
        assertEquals(350.5f - overlay.getHotspotX(), overlay.getCursorTranslationX(), 0.001f);
        assertEquals(450.75f - overlay.getHotspotY(), overlay.getCursorTranslationY(), 0.001f);
    }

    @Test
    public void gameLayoutInflatesLocalCursorOverlayGoneByDefault() {
        FrameLayout root = new FrameLayout(activity);
        LayoutInflater.from(activity).inflate(R.layout.activity_game, root, true);
        View overlay = root.findViewById(R.id.localCursorOverlay);
        assertNotNull(overlay);
        assertTrue(overlay instanceof LocalCursorOverlayView);
        assertEquals(View.GONE, overlay.getVisibility());
    }

    @Test
    public void pointerCaptureProviderTracksConfirmedCallbackAndCancelsStaleFocusRetry() {
        View targetView = Mockito.mock(View.class);
        Mockito.when(targetView.getContext()).thenReturn(activity);
        Mockito.when(targetView.hasWindowFocus()).thenReturn(true);
        Mockito.when(targetView.hasPointerCapture()).thenReturn(false);

        AndroidNativePointerCaptureProvider provider = new AndroidNativePointerCaptureProvider(activity, targetView);
        List<Integer> removedDevices = new ArrayList<>();
        provider.setDeviceRemovedListener(removedDevices::add);

        provider.enableCapture();
        assertFalse(provider.hasConfirmedPointerCapture());

        provider.onPointerCaptureChange(true);
        assertTrue(provider.hasConfirmedPointerCapture());

        // Trigger delayed recapture, then cancel via showCursor() before the timer fires
        provider.onPointerCaptureChange(false);
        assertFalse(provider.hasConfirmedPointerCapture());
        provider.onWindowFocusChanged(true);
        provider.showCursor();
        Shadows.shadowOf(Looper.getMainLooper()).idleFor(500, TimeUnit.MILLISECONDS);
        Mockito.verify(targetView, Mockito.never()).requestPointerCapture();

        // Device removal notifies listener cleanly
        provider.onInputDeviceRemoved(42);
        assertEquals(Collections.singletonList(42), removedDevices);
        provider.destroy();
    }

    @Test
    @GraphicsMode(GraphicsMode.Mode.NATIVE)
    public void allFourteenStandardShapesRenderCleanlyWithExactHotspotsAcrossAllThemes() {
        LocalCursorOverlayView overlay = new LocalCursorOverlayView(activity);
        overlay.setLayoutDirection(View.LAYOUT_DIRECTION_RTL);
        overlay.snapToPosition(120.5f, 95.25f);
        overlay.setCursorVisible(true);
        View sprite = overlay.getChildAt(0);
        int spec = View.MeasureSpec.makeMeasureSpec(256, View.MeasureSpec.EXACTLY);

        assertEquals(14, SoftCursorShape.values().length);
        assertEquals(SoftCursorShape.ARROW, SoftCursorShape.fromWindowsCursorId(99999));

        for (SoftCursorShape shape : SoftCursorShape.values()) {
            assertEquals(shape, SoftCursorShape.fromWindowsCursorId(shape.windowsCursorId));
            for (SoftCursorStyle style : SoftCursorStyle.values()) {
                overlay.setStyle(style);
                overlay.setShape(shape);
                assertEquals(shape, overlay.getShape());
                overlay.measure(spec, spec);
                overlay.layout(0, 0, 256, 256);

                // Hotspot alignment must remain invariant across dynamic shape/theme switches
                assertEquals(120.5f, sprite.getX() + overlay.getHotspotX(), 0.001f);
                assertEquals(95.25f, sprite.getY() + overlay.getHotspotY(), 0.001f);
                assertTrue(sprite.getWidth() > 0 && sprite.getHeight() > 0);

                Bitmap bitmap = Bitmap.createBitmap(sprite.getWidth(), sprite.getHeight(), Bitmap.Config.ARGB_8888);
                sprite.draw(new Canvas(bitmap));
                int opaquePixels = 0;
                for (int py = 0; py < bitmap.getHeight(); py++) {
                    for (int px = 0; px < bitmap.getWidth(); px++) {
                        if ((bitmap.getPixel(px, py) >>> 24) == 0xFF) {
                            opaquePixels++;
                        }
                    }
                }
                assertTrue("Expected opaque pixels for " + style + "/" + shape, opaquePixels > 12);

                // WAIT has a transparent inner donut center (shadow alpha stays low, never solid fill)
                if (shape == SoftCursorShape.WAIT) {
                    int centerPixel = bitmap.getPixel(
                            Math.round(overlay.getHotspotX()),
                            Math.round(overlay.getHotspotY()));
                    assertTrue("WAIT center should stay open, got alpha=" + (centerPixel >>> 24),
                            (centerPixel >>> 24) < 0x80);
                }
            }
        }
    }

    @Test
    public void panZoomHandlerNotifiesListenerAndSanitizesSavedScale() {
        FrameLayout parent = new FrameLayout(activity);
        View streamView = new View(activity);
        parent.addView(streamView, new FrameLayout.LayoutParams(1000, 500));
        parent.measure(
                View.MeasureSpec.makeMeasureSpec(1000, View.MeasureSpec.EXACTLY),
                View.MeasureSpec.makeMeasureSpec(600, View.MeasureSpec.EXACTLY));
        parent.layout(0, 0, 1000, 600);
        streamView.layout(0, 50, 1000, 550);

        PreferenceConfiguration prefs = new PreferenceConfiguration();
        com.limelight.utils.PanZoomHandler handler = new com.limelight.utils.PanZoomHandler(
                activity, null, streamView, prefs);
        final int[] notifications = {0};
        handler.setTransformChangeListener(() -> notifications[0]++);

        handler.setInitialZoomAndPan(2.0f, -400f, -200f);
        assertEquals(2.0f, streamView.getScaleX(), 0.001f);
        assertEquals(2.0f, streamView.getScaleY(), 0.001f);
        assertEquals(-400f, streamView.getX(), 0.01f);
        assertEquals(-200f, streamView.getY(), 0.01f);
        assertTrue(notifications[0] >= 1);

        // Corrupted/invalid scale values clamp cleanly to >= 1.0f
        handler.setInitialZoomAndPan(Float.NaN, Float.NaN, -9999f);
        assertEquals(1.0f, handler.getScaleFactor(), 0.001f);
        assertEquals(1.0f, streamView.getScaleX(), 0.001f);
        assertEquals(0f, streamView.getX(), 0.01f);
        assertEquals(50f, streamView.getY(), 0.01f);
    }
}
