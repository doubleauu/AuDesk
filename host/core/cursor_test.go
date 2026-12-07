package core

import (
	"testing"

	"audesk/protocol"
)

func TestCursorHubCoalescesForIndependentSubscribers(t *testing.T) {
	hub := NewCursorHub()
	active, start := hub.CursorDemand()
	if active || hub.BeginCursorSampling() != 0 {
		t.Fatal("sampling started without subscribers")
	}
	first, closeFirst := hub.SubscribeCursor()
	defer closeFirst()
	second, closeSecond := hub.SubscribeCursor()
	defer closeSecond()
	select {
	case <-start:
	default:
		t.Fatal("start of demand not signalled")
	}
	initial := <-first
	if initial.CursorState != protocol.UnknownCursor() || initial.Version != protocol.CursorVersion {
		t.Fatal("new subscriber needs a full safe snapshot")
	}
	generation := hub.BeginCursorSampling()
	ibeam := protocol.CursorState{Visible: true, ShapeID: 32513}
	hand := protocol.CursorState{Visible: true, ShapeID: 32649}
	if !hub.ReportCursor(generation, ibeam) || !hub.ReportCursor(generation, hand) {
		t.Fatal("valid sampler reports rejected")
	}
	latest := <-first
	if latest != <-second || latest.CursorState != hand || !latest.NewerThan(initial) {
		t.Fatalf("subscribers did not converge on latest snapshot: %v", latest)
	}
	if !hub.ReportCursor(generation, hand) || len(first) != 0 || len(second) != 0 {
		t.Fatal("unchanged state produced an update")
	}
	closeFirst()
	if active, _ := hub.CursorDemand(); !active {
		t.Fatal("closing one client stopped sampling for the other")
	}
	hub.EndCursorSampling(generation)
	unknown := <-second
	if unknown.CursorState != protocol.UnknownCursor() || unknown.Generation <= generation ||
		hub.ReportCursor(generation, hand) {
		t.Fatal("revoked sampler state remained usable")
	}
	_, stop := hub.CursorDemand()
	closeSecond()
	select {
	case <-stop:
	default:
		t.Fatal("end of demand not signalled")
	}
	third, closeThird := hub.SubscribeCursor()
	defer closeThird()
	if snapshot := <-third; !snapshot.NewerThan(unknown) || snapshot.CursorState != protocol.UnknownCursor() {
		t.Fatal("new connection inherited a previous sampling generation")
	}
}
