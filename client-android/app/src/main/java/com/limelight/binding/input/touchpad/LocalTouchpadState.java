package com.limelight.binding.input.touchpad;

/**
 * Uncaptured physical-touchpad gestures only. No Android dependency so that event sequences
 * can be replayed deterministically without a device or a live streaming connection.
 */
public final class LocalTouchpadState {
    // MotionEvent action values; keeping this class platform independent is intentional.
    public static final int DOWN=0, UP=1, MOVE=2, CANCEL=3, POINTER_DOWN=5, POINTER_UP=6;
    public static final int HOVER_MOVE=7, SCROLL=8, HOVER_ENTER=9, HOVER_EXIT=10;
    public static final int BUTTON_PRESS=11, BUTTON_RELEASE=12;
    public static final int PRIMARY=1, SECONDARY=2, TERTIARY=4, BACK=8, FORWARD=16;
    private static final int LEFT=1, MIDDLE=2, RIGHT=3, X1=4, X2=5;
    private static final long TAP_TIMEOUT=250;

    public interface Output {
        void position();
        void scroll(float horizontal, float vertical);
        void dragStarted();
    }

    public static final class Sample {
        public int action, buttons, actionButton, pointers=1;
        public long time;
        public float x, y;
        // Already converted to protocol scroll units by the Android adapter.
        public float nativeScrollX, nativeScrollY;
        public boolean classifiedScroll, hasNativeScroll, cancelled;
    }

    private final MouseButtonLedger buttons;
    private final Object physicalOwner;
    private final Object syntheticOwner = new Object();
    private final Output output;
    private final float slopSquared;
    private final long dragThreshold;
    private final float scrollScaleX, scrollScaleY;
    private int physical, maxPointers;
    private boolean contact, tapEligible, moved, scrolling, syntheticDrag, nativeButtonUsed;
    private boolean explicitDown;
    private boolean remapPrimary;
    private boolean haveLast;
    private float startX, startY, lastX, lastY;
    private long startTime;
    private float remainderX, remainderY;

    public LocalTouchpadState(MouseButtonLedger buttons, Object physicalOwner, Output output,
                              float slop, long dragThreshold, float scrollScaleX, float scrollScaleY) {
        this.buttons=buttons;
        this.physicalOwner=physicalOwner;
        this.output=output;
        slopSquared=slop*slop;
        this.dragThreshold=Math.max(1,dragThreshold);
        this.scrollScaleX=scrollScaleX;
        this.scrollScaleY=scrollScaleY;
    }

    private static int protocolMask(int androidButtons) {
        int mask=0;
        if ((androidButtons&PRIMARY)!=0) mask|=1<<(LEFT-1);
        if ((androidButtons&SECONDARY)!=0) mask|=1<<(RIGHT-1);
        if ((androidButtons&TERTIARY)!=0) mask|=1<<(MIDDLE-1);
        if ((androidButtons&BACK)!=0) mask|=1<<(X1-1);
        if ((androidButtons&FORWARD)!=0) mask|=1<<(X2-1);
        return mask;
    }

    private void physical(Sample e) {
        int raw=e.buttons;
        if (e.action==BUTTON_PRESS) raw|=e.actionButton;
        if (e.action==BUTTON_RELEASE) raw&=~e.actionButton;
        if (e.action==BUTTON_PRESS && e.actionButton==PRIMARY && e.pointers==2) remapPrimary=true;
        if ((raw&PRIMARY)==0) remapPrimary=false;
        physical=remapPrimary ? (raw&~PRIMARY)|SECONDARY : raw;
        // Install a real hold before clearing a synthetic hold, avoiding an up/down glitch.
        buttons.setMask(physicalOwner,protocolMask(physical));
        if (raw!=0 || e.action==BUTTON_PRESS || e.action==BUTTON_RELEASE) {
            nativeButtonUsed=true;
            tapEligible=false;
            releaseSynthetic();
        }
    }

    private void releaseSynthetic() {
        buttons.setMask(syntheticOwner,0);
        syntheticDrag=false;
    }

    /** Release only our synthesized buttons; actual physical buttons remain owned until observed up. */
    public void cancelGesture() {
        releaseSynthetic();
        contact=tapEligible=moved=scrolling=haveLast=false;
        explicitDown=false;
        maxPointers=0;
        nativeButtonUsed=false;
        remainderX=remainderY=0;
    }

    private void begin(Sample e) {
        releaseSynthetic();
        contact=true;
        explicitDown=e.action==DOWN;
        tapEligible=physical==0;
        nativeButtonUsed=physical!=0;
        moved=scrolling=false;
        maxPointers=e.pointers;
        startX=lastX=e.x;
        startY=lastY=e.y;
        startTime=e.time;
        haveLast=true;
        remainderX=remainderY=0;
    }

    private void scroll(float x,float y) {
        remainderX+=x;
        remainderY+=y;
        int dx=(int)remainderX, dy=(int)remainderY;
        if (dx!=0 || dy!=0) {
            output.scroll(dx,dy);
            remainderX-=dx;
            remainderY-=dy;
        }
    }

    private void beginScroll() {
        releaseSynthetic();
        tapEligible=false;
        scrolling=true;
    }

    private void click(int button) {
        buttons.setButton(syntheticOwner,button,true);
        buttons.setButton(syntheticOwner,button,false);
    }

    public void process(Sample e) {
        if (e.action==CANCEL || e.cancelled) {
            // ACTION_CANCEL is a gesture cancellation, not proof that a real button was released.
            cancelGesture();
            return;
        }

        boolean terminal=e.action==UP || e.action==HOVER_ENTER;
        boolean scrollEvent=e.action==SCROLL || e.classifiedScroll;

        // Keep click coordinates current, but never move the remote pointer to scroll contacts.
        if (!scrollEvent && !scrolling && e.pointers<2 && e.action!=POINTER_UP) output.position();
        physical(e);
        if (scrollEvent) beginScroll();

        if (e.action==BUTTON_PRESS || e.action==BUTTON_RELEASE) return;

        if (e.action==SCROLL) {
            scroll(e.nativeScrollX,e.nativeScrollY);
            haveLast=false;
            return;
        }

        if (terminal) {
            boolean wasDragging=syntheticDrag;
            boolean tap=contact && tapEligible && !moved && !scrolling && !nativeButtonUsed &&
                    !wasDragging && physical==0 && e.time-startTime>=0 &&
                    ((maxPointers==1 && explicitDown) || e.time-startTime<=TAP_TIMEOUT);
            int fingers=maxPointers;
            cancelGesture(); // Always release drag, independent of tap candidacy or scroll state.
            if (tap && (fingers==1 || fingers==2)) click(fingers==2 ? RIGHT : LEFT);
            return;
        }

        if (e.action==DOWN || e.action==HOVER_EXIT) {
            if (scrolling && !e.classifiedScroll) cancelGesture();
            // Some firmware emits HOVER_EXIT and DOWN for the same contact.
            if (!contact && !scrolling) begin(e);
            if (e.action==DOWN) explicitDown=true;
            return;
        }

        if (e.action==POINTER_DOWN) {
            if (!contact && !scrolling) begin(e);
            maxPointers=Math.max(maxPointers,e.pointers);
            if (maxPointers>1) releaseSynthetic();
            if (maxPointers>2) tapEligible=false;
            haveLast=false; // Adding/removing a finger changes the centroid.
            return;
        }

        if (e.action==POINTER_UP) {
            maxPointers=Math.max(maxPointers,e.pointers);
            haveLast=false;
            return; // Final UP, not the first finger lift, decides whether this was a tap.
        }

        if (e.action==HOVER_MOVE && scrolling && !e.classifiedScroll) {
            // Firmware may finish a gesture by returning directly to hover, without an UP.
            cancelGesture();
            output.position();
            return;
        }

        if (e.action!=MOVE && e.action!=HOVER_MOVE && !e.classifiedScroll) return;

        maxPointers=Math.max(maxPointers,e.pointers);
        float dx=haveLast ? e.x-lastX : 0;
        float dy=haveLast ? e.y-lastY : 0;
        float fromStartX=e.x-startX, fromStartY=e.y-startY;
        boolean outsideSlop=fromStartX*fromStartX+fromStartY*fromStartY>slopSquared;

        if (!scrolling && contact && maxPointers==1 && tapEligible && !moved &&
                !nativeButtonUsed && physical==0 && e.time-startTime>=dragThreshold) {
            syntheticDrag=true;
            tapEligible=false;
            buttons.setButton(syntheticOwner,LEFT,true);
            output.dragStarted();
        }
        moved|=contact && outsideSlop;

        if (contact && maxPointers==2 && moved && physical==0) beginScroll();
        if (maxPointers>2) tapEligible=false;

        if (scrolling) {
            if (e.hasNativeScroll) scroll(e.nativeScrollX,e.nativeScrollY);
            else if (e.classifiedScroll || e.pointers>=2) scroll(-dx*scrollScaleX,dy*scrollScaleY);
            // A remaining single finger stays suppressed until UP/HOVER_ENTER/HOVER_MOVE.
        } else if (moved && !syntheticDrag) {
            tapEligible=false;
        }

        lastX=e.x; lastY=e.y; haveLast=true;
    }

    public int getPhysicalButtons() { return physical; }
    public boolean isScrolling() { return scrolling; }
    public boolean isDragging() { return syntheticDrag; }
    public boolean hasContact() { return contact; }
}
