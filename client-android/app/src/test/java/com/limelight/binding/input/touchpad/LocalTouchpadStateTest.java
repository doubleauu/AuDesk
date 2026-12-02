package com.limelight.binding.input.touchpad;

import org.junit.Test;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;
import static org.junit.Assert.*;
import static com.limelight.binding.input.touchpad.LocalTouchpadState.*;

public class LocalTouchpadStateTest {
    private final List<String> transitions=new ArrayList<>();
    private final List<String> scrolls=new ArrayList<>();
    private final MouseButtonLedger ledger=new MouseButtonLedger((button,down)->transitions.add(button+(down?"D":"U")));
    private final LocalTouchpadState state=create(10);
    private LocalTouchpadState create(int device) {
        return new LocalTouchpadState(ledger,Integer.valueOf(device),new LocalTouchpadState.Output() {
            public void position() {}
            public void scroll(float x,float y) { scrolls.add(x+","+y); }
            public void dragStarted() {}
        },12,250,2,3);
    }
    private Sample e(int action,long time,int pointers,float x,int physical) {
        Sample e=new Sample();e.action=action;e.time=time;e.pointers=pointers;e.x=x;e.y=100;e.buttons=physical;return e;
    }
    private void send(int action,long time,int pointers,float x,int physical) {state.process(e(action,time,pointers,x,physical));}
    private void down() {send(DOWN,0,1,100,0);}
    private void drag() {down();send(MOVE,300,1,101,0);assertTrue(ledger.isDown(1));}
    private void assertButtons(String... expected) {assertEquals(Arrays.asList(expected),transitions);}
    private void assertReleased() {for(int b=1;b<=5;b++)assertFalse("button "+b,ledger.isDown(b));}

    @Test public void eightyMillisecondPhysicalPressIsLeftNotRight() {
        send(DOWN,0,1,100,PRIMARY);send(UP,80,1,100,0);
        assertButtons("1D","1U");assertReleased();
    }
    @Test public void tapDurationDoesNotSelectRightButton() {
        for(int duration:new int[]{10,40,100,120}) {
            transitions.clear();down();send(UP,duration,1,100,0);assertButtons("1D","1U");
        }
    }
    @Test public void explicitButtonsDoNotAlsoGenerateATap() {
        down();Sample p=e(BUTTON_PRESS,20,1,100,PRIMARY);p.actionButton=PRIMARY;state.process(p);
        Sample r=e(BUTTON_RELEASE,80,1,100,0);r.actionButton=PRIMARY;state.process(r);
        send(UP,90,1,100,0);send(HOVER_ENTER,91,1,100,0);
        assertButtons("1D","1U");assertReleased();
    }
    @Test public void secondaryButtonIsForwardedAsRight() {
        Sample p=e(BUTTON_PRESS,0,1,100,SECONDARY);p.actionButton=SECONDARY;state.process(p);
        Sample r=e(BUTTON_RELEASE,80,1,100,0);r.actionButton=SECONDARY;state.process(r);
        assertButtons("3D","3U");
    }
    @Test public void twoFingerTapWaitsForLastFingerAndClicksRightOnce() {
        down();send(POINTER_DOWN,20,2,100,0);send(POINTER_UP,50,2,100,0);assertButtons();
        send(UP,70,1,100,0);send(HOVER_ENTER,80,1,100,0);
        assertButtons("3D","3U");assertReleased();
    }
    @Test public void threeFingerLifecycleNeverBecomesATwoFingerRightClick() {
        down();send(POINTER_DOWN,20,2,100,0);send(POINTER_DOWN,30,3,100,0);
        send(POINTER_UP,40,3,100,0);send(POINTER_UP,50,2,100,0);send(UP,70,1,100,0);
        assertButtons();assertReleased();
    }
    @Test public void scrollThenSingleFingerMoveDoesNotSelectText() {
        down();send(POINTER_DOWN,20,2,100,0);send(MOVE,30,2,105,0);send(MOVE,60,2,140,0);
        send(POINTER_UP,80,2,140,0);send(MOVE,400,1,145,0);send(UP,450,1,145,0);
        send(HOVER_MOVE,500,1,160,0);assertFalse(scrolls.isEmpty());assertButtons();assertReleased();
    }
    @Test public void classificationTransitionReleasesSyntheticDragEvenWhenUpStillClassified() {
        drag();Sample scroll=e(MOVE,320,1,102,0);scroll.classifiedScroll=true;state.process(scroll);
        Sample up=e(UP,350,1,110,0);up.classifiedScroll=true;state.process(up);
        assertButtons("1D","1U");assertFalse(state.isDragging());assertFalse(state.isScrolling());assertReleased();
    }
    @Test public void actionScrollAlsoEndsSyntheticDrag() {
        drag();Sample scroll=e(SCROLL,320,1,101,0);scroll.nativeScrollY=120;state.process(scroll);
        send(UP,400,1,101,0);assertButtons("1D","1U");assertEquals(Arrays.asList("0.0,120.0"),scrolls);
    }
    @Test public void cancellationReleasesSyntheticHold() {
        drag();send(CANCEL,400,1,101,0);assertButtons("1D","1U");assertReleased();
    }
    @Test public void cancelledUpCannotGenerateClick() {
        down();Sample up=e(UP,70,1,100,0);up.cancelled=true;state.process(up);
        assertButtons();assertReleased();
    }
    @Test public void focusLossClearsOnlySyntheticOwner() {
        drag();ledger.setButton("actual-other-mouse",1,true);state.cancelGesture();
        assertTrue(ledger.isDown(1));assertButtons("1D");
        ledger.setButton("actual-other-mouse",1,false);assertButtons("1D","1U");
    }
    @Test public void scrollCancellationDoesNotReleaseActualPhysicalHold() {
        send(DOWN,0,1,100,PRIMARY);
        Sample scroll=e(MOVE,30,1,110,PRIMARY);scroll.classifiedScroll=true;state.process(scroll);
        send(UP,60,1,110,PRIMARY);state.cancelGesture();assertTrue(ledger.isDown(1));assertButtons("1D");
        Sample release=e(BUTTON_RELEASE,80,1,110,0);release.actionButton=PRIMARY;state.process(release);
        assertButtons("1D","1U");
    }
    @Test public void syntheticToPhysicalTransferDoesNotSendSpuriousUp() {
        drag();Sample scroll=e(MOVE,320,1,102,PRIMARY);scroll.classifiedScroll=true;state.process(scroll);
        assertButtons("1D");assertTrue(ledger.isDown(1));state.cancelGesture();assertButtons("1D");
        send(HOVER_MOVE,450,1,102,0);assertButtons("1D","1U");
    }
    @Test public void finalUpAlwaysEndsLongDragWithoutClick() {
        drag();send(UP,900,1,300,0);assertButtons("1D","1U");assertReleased();
    }
    @Test public void duplicateHoverExitAndDownDoNotRestartHoldTimer() {
        send(HOVER_EXIT,0,1,100,0);send(DOWN,100,1,100,0);send(MOVE,270,1,101,0);
        assertTrue(state.isDragging());send(UP,280,1,101,0);assertButtons("1D","1U");
    }
    @Test public void earlyPointerMovementMustNotTurnIntoDelayedDrag() {
        down();send(MOVE,80,1,150,0);send(MOVE,500,1,160,0);send(UP,550,1,160,0);
        assertButtons();assertReleased();
    }
    @Test public void hoverWithoutUpClearsStaleScrollState() {
        Sample scroll=e(MOVE,0,1,100,0);scroll.classifiedScroll=true;state.process(scroll);
        send(HOVER_MOVE,100,1,110,0);assertFalse(state.isScrolling());
        send(DOWN,200,1,110,0);send(UP,250,1,110,0);assertButtons("1D","1U");
    }
    @Test public void newDownRecoversWhenFirmwareOmittedScrollUp() {
        Sample scroll=e(MOVE,0,1,100,0);scroll.classifiedScroll=true;state.process(scroll);
        send(DOWN,100,1,100,0);send(UP,150,1,100,0);assertButtons("1D","1U");
    }
    @Test public void fractionalNativeScrollIsAccumulated() {
        for(int i=0;i<3;i++){Sample s=e(SCROLL,i*10,1,100,0);s.nativeScrollY=0.4f;state.process(s);}
        assertEquals(Arrays.asList("0.0,1.0"),scrolls);assertButtons();
    }
    @Test public void twoFingerPhysicalClickRemainsRightAfterFingerCountDrops() {
        Sample p=e(BUTTON_PRESS,0,2,100,PRIMARY);p.actionButton=PRIMARY;state.process(p);
        send(MOVE,20,1,105,PRIMARY);Sample r=e(BUTTON_RELEASE,80,1,105,0);r.actionButton=PRIMARY;state.process(r);
        assertButtons("3D","3U");assertReleased();
    }
    @Test public void cancelWithZeroMetadataIsNotProofOfPhysicalButtonRelease() {
        send(DOWN,0,1,100,PRIMARY);send(CANCEL,40,1,100,0);
        assertButtons("1D");assertTrue(ledger.isDown(1));send(HOVER_MOVE,100,1,100,0);assertButtons("1D","1U");
    }
    @Test public void twoOwnersHoldingSameButtonAreReleasedIndependently() {
        LocalTouchpadState second=create(11);
        drag();second.process(e(DOWN,0,1,100,PRIMARY));
        state.cancelGesture();assertButtons("1D");second.process(e(UP,100,1,100,0));assertButtons("1D","1U");
    }
    @Test public void returningToStartAfterScrollingIsNotATap() {
        down();send(POINTER_DOWN,10,2,100,0);send(MOVE,30,2,150,0);send(MOVE,50,2,100,0);
        send(POINTER_UP,60,2,100,0);send(UP,80,1,100,0);assertButtons();
    }
    @Test public void hoverMoveDuringSingleContactMustNotDiscardClick() {
        send(HOVER_EXIT,0,1,100,0);send(HOVER_MOVE,40,1,101,0);send(HOVER_ENTER,90,1,101,0);
        assertButtons("1D","1U");assertReleased();
    }
    @Test public void stationarySinglePressIsNotDroppedBecauseItLastedLongerThanTapTimeout() {
        down();send(UP,450,1,100,0);assertButtons("1D","1U");assertReleased();
    }
    @Test public void hoverMoveCanStartAndThenReleaseHoldDrag() {
        send(HOVER_EXIT,0,1,100,0);send(HOVER_MOVE,300,1,101,0);
        assertTrue(state.isDragging());send(HOVER_ENTER,400,1,120,0);assertButtons("1D","1U");assertReleased();
    }
    @Test public void leavingAndReturningToViewAfterLongDelayDoesNotInventClick() {
        send(HOVER_EXIT,0,1,100,0);send(HOVER_ENTER,900,1,100,0);assertButtons();assertReleased();
    }
}
