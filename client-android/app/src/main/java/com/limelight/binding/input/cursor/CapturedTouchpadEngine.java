package com.limelight.binding.input.cursor;

import com.limelight.binding.input.touchpad.MouseButtonLedger;

/** Gesture, pointer acceleration, axis-locked scrolling, and kinetic fling state for captured touchpads. */
public final class CapturedTouchpadEngine {
    public static final int DOWN = 0, UP = 1, MOVE = 2, CANCEL = 3, POINTER_DOWN = 5, POINTER_UP = 6;
    public static final int BUTTON_PRESS = 11, BUTTON_RELEASE = 12;
    public static final int PRIMARY = 1, SECONDARY = 2, TERTIARY = 4, BACK = 8, FORWARD = 16;

    private static final int LEFT = 1, MIDDLE = 2, RIGHT = 3, X1 = 4, X2 = 5;
    private static final long ONE_FINGER_TAP_TIMEOUT_MS = 220L;
    private static final long TWO_FINGER_TAP_TIMEOUT_MS = 260L;

    // Distances are expressed on a reference plane 3048 units wide.
    static final float REFERENCE_WIDTH = 3048f;
    private static final float TAP_SLOP = 36f;
    private static final float HOLD_SLOP = 10f;
    private static final float SCROLL_START_SLOP = 14f;
    private static final float POINTER_JITTER_RADIUS = 2.5f;
    private static final float MAX_SPAN_TO_TRANSLATION = 1.65f;
    private static final float ACTIVE_PINCH_SPAN_RATIO = 2.4f;
    private static final float ACTIVE_PINCH_SPAN_BIAS = 14f;
    // Snap within about 30 degrees of either axis. Keep the choice until the gesture ends.
    private static final float SNAP_SLOPE = 0.58f;

    // Kinetic momentum scroll tuning (protocol high-res scroll units per ms).
    private static final long FLING_RELEASE_WINDOW_MS = 55L;
    private static final float FLING_MIN_START_VELOCITY = 1.5f;
    private static final float FLING_MAX_START_VELOCITY = 16.0f;
    private static final float FLING_STOP_VELOCITY = 0.08f;
    private static final float FLING_FRICTION_PER_MS = 0.0052f;
    private static final float FLING_MAX_DURATION_MS = 1100f;

    private enum ScrollAxis { UNDECIDED, HORIZONTAL, VERTICAL, DIAGONAL }

    public interface Output {
        void moveCursor(float dx, float dy);
        void scroll(short horizontal, short vertical);
        void dragStarted();
        default void onFlingStarted() {}
    }

    public static final class Sample {
        public int action;
        public int buttons;
        public int actionButton;
        public int pointers = 1;
        public long eventTime;
        public float dx;
        public float dy;
        public float centroidX;
        public float centroidY;
        public float spanX;
        public float spanY;
        public boolean cancelled;
    }

    private final MouseButtonLedger ledger;
    private final Object physicalOwner;
    private final Object syntheticOwner = new Object();
    private final Output output;
    private final float pointerScaleX;
    private final float pointerScaleY;
    private final float scrollScaleX;
    private final float scrollScaleY;
    private final boolean naturalScrolling;
    private final boolean reverseVertical;
    private final boolean swapAxis;
    private final long holdDragThresholdMs;

    private int physicalButtons;
    private boolean remapPrimaryToSecondary;
    private boolean contact;
    private boolean tapEligible;
    private boolean holdEligible;
    private boolean syntheticDrag;
    private boolean nativeButtonUsed;
    private boolean multiTouchEnded;
    private int maxPointers;
    private long startTime;
    private long lastMotionTime;
    private float startX, startY;
    private float startSpanX, startSpanY;
    private float lastX, lastY;
    private float lastSpanX, lastSpanY;
    private float pointerRemainderX, pointerRemainderY;
    private float trailingX, trailingY;
    private ScrollAxis scrollAxis = ScrollAxis.UNDECIDED;
    private float scrollStartX, scrollStartY;
    private float scrollRemainderX, scrollRemainderY;
    private float smoothedScrollSpeed;
    private float releaseVelX, releaseVelY;
    private long lastScrollEmitTime;
    private boolean flinging;
    private float flingVelX, flingVelY;
    private float flingElapsedMs;

    public CapturedTouchpadEngine(MouseButtonLedger ledger, Object physicalOwner, Output output,
                                  float pointerScaleX, float pointerScaleY,
                                  float scrollScaleX, float scrollScaleY,
                                  boolean naturalScrolling, boolean reverseVertical, boolean swapAxis,
                                  long holdDragThresholdMs) {
        this.ledger = ledger;
        this.physicalOwner = physicalOwner;
        this.output = output;
        this.pointerScaleX = pointerScaleX;
        this.pointerScaleY = pointerScaleY;
        this.scrollScaleX = scrollScaleX;
        this.scrollScaleY = scrollScaleY;
        this.naturalScrolling = naturalScrolling;
        this.reverseVertical = reverseVertical;
        this.swapAxis = swapAxis;
        this.holdDragThresholdMs = Math.max(ONE_FINGER_TAP_TIMEOUT_MS, holdDragThresholdMs);
    }

    private static int protocolMask(int androidButtons) {
        int mask = 0;
        if ((androidButtons & PRIMARY) != 0) mask |= 1 << (LEFT - 1);
        if ((androidButtons & SECONDARY) != 0) mask |= 1 << (RIGHT - 1);
        if ((androidButtons & TERTIARY) != 0) mask |= 1 << (MIDDLE - 1);
        if ((androidButtons & BACK) != 0) mask |= 1 << (X1 - 1);
        if ((androidButtons & FORWARD) != 0) mask |= 1 << (X2 - 1);
        return mask;
    }

    private void updatePhysicalButtons(Sample e) {
        int raw = e.buttons;
        if (e.action == BUTTON_PRESS) raw |= e.actionButton;
        if (e.action == BUTTON_RELEASE) raw &= ~e.actionButton;
        // The button mask may already be set on DOWN before the explicit BUTTON_PRESS.
        if (e.pointers == 2 && (raw & PRIMARY) != 0 &&
                (physicalButtons & (PRIMARY | SECONDARY)) == 0) {
            remapPrimaryToSecondary = true;
        }
        if ((raw & PRIMARY) == 0) remapPrimaryToSecondary = false;
        int next = remapPrimaryToSecondary ? (raw & ~PRIMARY) | SECONDARY : raw;
        if (next != physicalButtons) {
            physicalButtons = next;
            // Install a real hold before releasing a synthetic hold of the same button.
            ledger.setMask(physicalOwner, protocolMask(next));
            resetPointerMotion(e.eventTime);
            stopScroll();
            cancelFling();
        }
        if (raw != 0 || e.actionButton != 0) {
            nativeButtonUsed = true;
            tapEligible = holdEligible = false;
            releaseSynthetic();
        }
    }

    private void releaseSynthetic() {
        if (syntheticDrag) {
            syntheticDrag = false;
            ledger.clearOwner(syntheticOwner);
        }
    }

    private void click(int button) {
        ledger.setButton(syntheticOwner, button, true);
        ledger.setButton(syntheticOwner, button, false);
    }

    private void stopScroll() {
        scrollAxis = ScrollAxis.UNDECIDED;
        scrollRemainderX = scrollRemainderY = 0f;
        smoothedScrollSpeed = 0f;
        releaseVelX = releaseVelY = 0f;
        lastScrollEmitTime = 0L;
    }

    public void cancelFling() {
        if (!flinging) {
            return;
        }
        flinging = false;
        flingVelX = flingVelY = 0f;
        flingElapsedMs = 0f;
        scrollRemainderX = scrollRemainderY = 0f;
    }

    public boolean isFlinging() {
        return flinging;
    }

    /** Advances active kinetic scroll momentum by one frame (dtMs). Returns true while still gliding. */
    public boolean advanceFling(float dtMs) {
        if (!flinging) return false;
        float dt = Math.max(1f, Math.min(33f, dtMs));
        flingElapsedMs += dt;
        float decay = (float) Math.exp(-FLING_FRICTION_PER_MS * dt);
        float integralFactor = (1f - decay) / FLING_FRICTION_PER_MS;
        emitScroll(flingVelX * integralFactor, flingVelY * integralFactor);
        flingVelX *= decay;
        flingVelY *= decay;
        if (magnitude(flingVelX, flingVelY) < FLING_STOP_VELOCITY || flingElapsedMs >= FLING_MAX_DURATION_MS) {
            cancelFling();
            return false;
        }
        return true;
    }

    private void maybeStartFling(long eventTime) {
        if (scrollAxis == ScrollAxis.UNDECIDED || physicalButtons != 0) {
            return;
        }
        long idle = eventTime - lastScrollEmitTime;
        if (lastScrollEmitTime <= 0L || idle < 0L || idle > FLING_RELEASE_WINDOW_MS) {
            return;
        }
        float speed = magnitude(releaseVelX, releaseVelY);
        if (speed < FLING_MIN_START_VELOCITY) {
            return;
        }
        float clampScale = speed > FLING_MAX_START_VELOCITY ? (FLING_MAX_START_VELOCITY / speed) : 1f;
        flingVelX = releaseVelX * clampScale;
        flingVelY = releaseVelY * clampScale;
        flingElapsedMs = 0f;
        flinging = true;
        output.onFlingStarted();
    }

    private void resetPointerMotion(long time) {
        pointerRemainderX = pointerRemainderY = 0f;
        lastMotionTime = time;
    }

    private void cancelGesture() {
        releaseSynthetic();
        contact = tapEligible = holdEligible = nativeButtonUsed = multiTouchEnded = false;
        maxPointers = 0;
        trailingX = trailingY = 0f;
        stopScroll();
        resetPointerMotion(0);
    }

    public void resetAll() {
        cancelGesture();
        cancelFling();
        physicalButtons = 0;
        remapPrimaryToSecondary = false;
        ledger.clearOwner(physicalOwner);
    }

    void interruptTap() {
        tapEligible = holdEligible = false;
        cancelFling();
    }

    private void beginContact(Sample e, boolean explicitDown) {
        cancelFling();
        cancelGesture();
        contact = true;
        tapEligible = holdEligible = explicitDown && physicalButtons == 0;
        nativeButtonUsed = physicalButtons != 0;
        maxPointers = e.pointers;
        startTime = e.eventTime;
        anchor(e);
    }

    private void anchor(Sample e) {
        startX = scrollStartX = lastX = e.centroidX;
        startY = scrollStartY = lastY = e.centroidY;
        startSpanX = lastSpanX = e.spanX;
        startSpanY = lastSpanY = e.spanY;
        resetPointerMotion(e.eventTime);
    }

    private void updateFingerCount(Sample e) {
        if (e.pointers <= maxPointers) return;
        maxPointers = e.pointers;
        releaseSynthetic();
        holdEligible = false;
        if (maxPointers == 2) {
            // The second finger changes the centroid without either finger moving.
            anchor(e);
        } else {
            tapEligible = false;
            multiTouchEnded = true;
            stopScroll();
            cancelFling();
        }
    }

    private static float magnitude(float x, float y) {
        return (float) Math.sqrt(x * x + y * y);
    }

    private float motionInterval(long time) {
        long elapsed = time - lastMotionTime;
        lastMotionTime = time;
        return elapsed <= 0 ? 8f : Math.max(4f, Math.min(32f, elapsed));
    }

    private void movePointer(Sample e, boolean allowHoldDrag) {
        float speed = magnitude(e.dx, e.dy) / motionInterval(e.eventTime);
        float travel = magnitude(e.centroidX - startX, e.centroidY - startY);
        if (travel > TAP_SLOP) tapEligible = false;

        // Keep a small bounded residual so slow deliberate movement accumulates,
        // while alternating micro-movements around a stationary contact cancel.
        float jitterRadius = physicalButtons != 0 || syntheticDrag ? 0.75f : POINTER_JITTER_RADIUS;
        pointerRemainderX += e.dx;
        pointerRemainderY += e.dy;
        float distance = magnitude(pointerRemainderX, pointerRemainderY);
        boolean startDrag = allowHoldDrag && holdEligible && physicalButtons == 0 &&
                e.eventTime - startTime >= holdDragThresholdMs;
        if (travel > HOLD_SLOP) holdEligible = false;
        if (distance <= jitterRadius) return;

        float keep = jitterRadius / distance;
        float dx = pointerRemainderX * (1f - keep);
        float dy = pointerRemainderY * (1f - keep);
        pointerRemainderX *= keep;
        pointerRemainderY *= keep;

        // Continuous S-curve: a light touch can make subpixel corrections, while a
        // quick stroke can cross the display with one touchpad pass.
        float t = Math.max(0f, Math.min(1f, (speed - 0.75f) / 15f));
        float gain = 0.45f + 1.35f * t * t * (3f - 2f * t);
        if (startDrag) {
            tapEligible = holdEligible = false;
            syntheticDrag = true;
            ledger.setButton(syntheticOwner, LEFT, true);
            output.dragStarted();
        }
        output.moveCursor((swapAxis ? dy : dx) * pointerScaleX * gain,
                (swapAxis ? dx : dy) * pointerScaleY * gain);
    }

    private static ScrollAxis chooseScrollAxis(float x, float y) {
        float absX = Math.abs(x);
        float absY = Math.abs(y);
        if (absY <= SNAP_SLOPE * absX) return ScrollAxis.HORIZONTAL;
        if (absX <= SNAP_SLOPE * absY) return ScrollAxis.VERTICAL;
        return ScrollAxis.DIAGONAL;
    }

    /** Progressive scroll acceleration: precise at slow speeds, strong smooth acceleration on fast swipes. */
    static float computeScrollAccelerationGain(float speedUnitsPerMs) {
        if (speedUnitsPerMs <= 1.2f) {
            return 0.65f;
        }
        double boosted = 0.65 + 0.16 * Math.pow(speedUnitsPerMs - 1.2f, 1.38);
        return (float) Math.min(5.0, boosted);
    }

    private void moveScroll(Sample e) {
        float dx = e.centroidX - lastX;
        float dy = e.centroidY - lastY;
        float dSpanX = e.spanX - lastSpanX;
        float dSpanY = e.spanY - lastSpanY;
        float motion = magnitude(dx, dy);
        float spanDelta = magnitude(dSpanX, dSpanY);
        lastX = e.centroidX;
        lastY = e.centroidY;
        lastSpanX = e.spanX;
        lastSpanY = e.spanY;
        float interval = motionInterval(e.eventTime);
        float rawDx = dx;
        float rawDy = dy;

        if (scrollAxis == ScrollAxis.UNDECIDED) {
            float fromStartX = e.centroidX - startX;
            float fromStartY = e.centroidY - startY;
            float halfSpanX = (e.spanX - startSpanX) * 0.5f;
            float halfSpanY = (e.spanY - startSpanY) * 0.5f;
            if (magnitude(fromStartX + halfSpanX, fromStartY + halfSpanY) > TAP_SLOP ||
                    magnitude(fromStartX - halfSpanX, fromStartY - halfSpanY) > TAP_SLOP) {
                tapEligible = false;
            }
            boolean staggeredOrPinch = spanDelta > MAX_SPAN_TO_TRANSLATION * motion + POINTER_JITTER_RADIUS;
            if (staggeredOrPinch) {
                // Ignore isolated single-finger start or pinch until both fingers move together.
                scrollStartX = e.centroidX;
                scrollStartY = e.centroidY;
                return;
            }
            float scrollX = e.centroidX - scrollStartX;
            float scrollY = e.centroidY - scrollStartY;
            float travel = magnitude(scrollX, scrollY);
            if (travel <= SCROLL_START_SLOP) return;
            scrollAxis = swapAxis ? chooseScrollAxis(scrollY, scrollX) : chooseScrollAxis(scrollX, scrollY);
            tapEligible = false;
            smoothedScrollSpeed = 0f;
            releaseVelX = releaseVelY = 0f;
            // Remove any part still inside the start slop.
            float outsideSlop = Math.min(1f, (travel - SCROLL_START_SLOP) / Math.max(1f, motion));
            dx *= outsideSlop;
            dy *= outsideSlop;
        } else {
            // Once actively scrolling, only ignore a genuine opposite-direction pinch/spread.
            // Never drop frames or clear remainder merely because one finger moved faster than the other.
            float dp0x = dx - dSpanX * 0.5f;
            float dp0y = dy - dSpanY * 0.5f;
            float dp1x = dx + dSpanX * 0.5f;
            float dp1y = dy + dSpanY * 0.5f;
            float m0 = magnitude(dp0x, dp0y);
            float m1 = magnitude(dp1x, dp1y);
            float dot = dp0x * dp1x + dp0y * dp1y;
            boolean activePinch = m0 > 4f && m1 > 4f
                    && dot < -0.25f * m0 * m1
                    && spanDelta > ACTIVE_PINCH_SPAN_RATIO * motion + ACTIVE_PINCH_SPAN_BIAS;
            if (activePinch) {
                releaseVelX = releaseVelY = 0f;
                return;
            }
        }

        float rawX = swapAxis ? rawDy : rawDx;
        float rawY = swapAxis ? rawDx : rawDy;
        float x = swapAxis ? dy : dx;
        float y = swapAxis ? dx : dy;
        if (scrollAxis == ScrollAxis.VERTICAL) {
            rawX = 0f;
            x = 0f;
        }
        if (scrollAxis == ScrollAxis.HORIZONTAL) {
            rawY = 0f;
            y = 0f;
        }
        if (x == 0f && y == 0f) {
            return;
        }

        float instantSpeed = magnitude(rawX, rawY) / interval;
        // Reset EMA immediately on direction reversal so acceleration responds crisply.
        float axisSign = naturalScrolling ? -1f : 1f;
        float dirX = -x * axisSign;
        float dirY = y * axisSign * (reverseVertical ? -1f : 1f);
        boolean reversed = (releaseVelX * dirX < 0f) || (releaseVelY * dirY < 0f);
        if (reversed || smoothedScrollSpeed <= 0f) {
            smoothedScrollSpeed = instantSpeed;
            releaseVelX = releaseVelY = 0f;
        } else {
            // Fast ramp-up on swipe acceleration, smoother hold through minor frame jitter.
            float alpha = instantSpeed > smoothedScrollSpeed ? 0.72f : 0.45f;
            smoothedScrollSpeed = alpha * instantSpeed + (1f - alpha) * smoothedScrollSpeed;
        }

        float gain = computeScrollAccelerationGain(smoothedScrollSpeed);
        float outX = dirX * scrollScaleX * gain;
        float outY = dirY * scrollScaleY * gain;

        float instVelX = outX / interval;
        float instVelY = outY / interval;
        if (lastScrollEmitTime == 0L || (e.eventTime - lastScrollEmitTime) > FLING_RELEASE_WINDOW_MS) {
            releaseVelX = instVelX;
            releaseVelY = instVelY;
        } else {
            releaseVelX = 0.55f * instVelX + 0.45f * releaseVelX;
            releaseVelY = 0.55f * instVelY + 0.45f * releaseVelY;
        }
        lastScrollEmitTime = e.eventTime;
        emitScroll(outX, outY);
    }

    private static float accumulateScroll(float remainder, float delta) {
        return remainder * delta < 0f ? delta : remainder + delta;
    }

    private void emitScroll(float x, float y) {
        scrollRemainderX = accumulateScroll(scrollRemainderX, x);
        scrollRemainderY = accumulateScroll(scrollRemainderY, y);
        int outX = (int) scrollRemainderX;
        int outY = (int) scrollRemainderY;
        scrollRemainderX -= outX;
        scrollRemainderY -= outY;
        if (outX != 0 || outY != 0) {
            output.scroll((short) Math.max(Short.MIN_VALUE, Math.min(Short.MAX_VALUE, outX)),
                    (short) Math.max(Short.MIN_VALUE, Math.min(Short.MAX_VALUE, outY)));
        }
    }

    public void process(Sample e) {
        if (e.action == CANCEL || e.cancelled) {
            // Cancellation ends gestures. Only a button event or device reset releases a real hold.
            cancelFling();
            cancelGesture();
            if (e.action == BUTTON_RELEASE) updatePhysicalButtons(e);
            return;
        }

        updatePhysicalButtons(e);
        switch (e.action) {
            case DOWN:
                beginContact(e, true);
                break;
            case POINTER_DOWN:
                if (!contact) beginContact(e, false);
                updateFingerCount(e);
                break;
            case POINTER_UP:
                updateFingerCount(e);
                if (scrollAxis != ScrollAxis.UNDECIDED && !multiTouchEnded && !nativeButtonUsed) {
                    maybeStartFling(e.eventTime);
                }
                multiTouchEnded = true;
                stopScroll();
                resetPointerMotion(e.eventTime);
                break;
            case UP:
                if (scrollAxis != ScrollAxis.UNDECIDED && !multiTouchEnded && !nativeButtonUsed) {
                    maybeStartFling(e.eventTime);
                }
                long elapsed = e.eventTime - startTime;
                int fingers = maxPointers;
                long limit = fingers == 2 ? TWO_FINGER_TAP_TIMEOUT_MS : ONE_FINGER_TAP_TIMEOUT_MS;
                boolean tap = contact && tapEligible && physicalButtons == 0 && elapsed >= 0 &&
                        elapsed <= limit && (fingers == 1 || fingers == 2);
                cancelGesture();
                if (tap) click(fingers == 2 ? RIGHT : LEFT);
                break;
            case MOVE:
                if (!contact) beginContact(e, false);
                updateFingerCount(e);
                if (maxPointers == 1) {
                    movePointer(e, true);
                } else if (maxPointers == 2) {
                    if (physicalButtons == PRIMARY || (physicalButtons != 0 && !multiTouchEnded)) {
                        movePointer(e, false);
                    } else if (e.pointers == 2 && !multiTouchEnded && !nativeButtonUsed) {
                        moveScroll(e);
                    } else if (e.pointers == 1) {
                        // A trailing finger never moves the cursor or starts another scroll.
                        multiTouchEnded = true;
                        stopScroll();
                        trailingX += e.dx;
                        trailingY += e.dy;
                        if (magnitude(trailingX, trailingY) > TAP_SLOP) tapEligible = false;
                    }
                }
                break;
            default:
                break;
        }
    }
}
