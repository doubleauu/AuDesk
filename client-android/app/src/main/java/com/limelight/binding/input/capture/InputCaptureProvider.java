package com.limelight.binding.input.capture;

import android.view.MotionEvent;

public abstract class InputCaptureProvider {
    public interface DeviceRemovedListener {
        void onCapturedInputDeviceRemoved(int deviceId);
    }

    protected boolean isCapturing;
    protected boolean isCursorVisible;
    protected DeviceRemovedListener deviceRemovedListener;

    public void setDeviceRemovedListener(DeviceRemovedListener listener) {
        this.deviceRemovedListener = listener;
    }

    public void enableCapture() {
        isCapturing = true;
        hideCursor();
    }
    public void disableCapture() {
        isCapturing = false;
        showCursor();
    }

    public void destroy() {}

    public boolean isCapturingEnabled() {
        return isCapturing;
    }

    public boolean isCapturingActive() {
        return isCapturing;
    }

    public boolean hasConfirmedPointerCapture() {
        return false;
    }

    public void onPointerCaptureChange(boolean hasCapture) {}

    public void showCursor() {
        isCursorVisible = true;
    }

    public void hideCursor() {
        isCursorVisible = false;
    }

    public boolean eventHasRelativeMouseAxes(MotionEvent event) {
        return false;
    }

    public float getRelativeAxisX(MotionEvent event, int pointerIndex) {
        return 0;
    }

    public float getRelativeAxisX(MotionEvent event) {
        return getRelativeAxisX(event, 0);
    }

    public float getRelativeAxisY(MotionEvent event, int pointerIndex) {
        return 0;
    }

    public float getRelativeAxisY(MotionEvent event) {
        return getRelativeAxisY(event, 0);
    }

    public void onWindowFocusChanged(boolean focusActive) {}
}
