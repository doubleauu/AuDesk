package syswin

import (
	"testing"

	"audesk/protocol"
)

func TestClassifyCursorShowingHiddenAndSuppressed(t *testing.T) {
	for _, role := range standardCursorRoles {
		id := uint16(role.id)
		if shown := classifyCursor(cursorShowing, id); shown.ShapeID != id || !shown.Visible {
			t.Fatalf("showing cursor %d: %v", id, shown)
		}
		if hidden := classifyCursor(0, id); hidden.ShapeID != id || hidden.Visible {
			t.Fatalf("hidden cursor %d: %v", id, hidden)
		}
		if suppressed := classifyCursor(cursorSuppressed|cursorShowing, id); suppressed != protocol.UnknownCursor() {
			t.Fatalf("suppressed cursor %d: %v", id, suppressed)
		}
	}
	for _, invalid := range []protocol.CursorState{
		classifyCursor(0, 0), classifyCursor(cursorShowing, 32647), classifyCursor(4, 32512),
	} {
		if invalid != protocol.UnknownCursor() {
			t.Fatalf("invalid cursor was not safely downgraded: %v", invalid)
		}
	}
}
