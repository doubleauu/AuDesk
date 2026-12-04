package main

import (
	"strings"
	"testing"
	"time"

	"audesk/protocol"
)

func TestUIInstanceActivation(t *testing.T) {
	id, err := protocol.RandomHex(8)
	if err != nil {
		t.Fatal(err)
	}
	pipe := `\\.\pipe\audesk-ui-instance-test-` + id
	primary, err := claimUIInstance(pipe, true)
	if err != nil || primary == nil {
		t.Fatalf("minimized primary failed to acquire mutex: %v", err)
	}
	defer primary.close()
	other, err := claimUIInstance(pipe+"-sandbox", false)
	if err != nil || other == nil {
		t.Fatalf("different pipe failed to acquire its own mutex: %v", err)
	}
	defer other.close()

	repeat := func(minimized bool) {
		t.Helper()
		instance, err := claimUIInstance(strings.ToUpper(pipe), minimized)
		if err != nil {
			t.Fatal(err)
		}
		if instance != nil {
			instance.close()
			t.Fatal("repeat launch bypassed the case-insensitive pipe lock")
		}
	}

	// Signal before the callback is listening, as during WebView startup.
	repeat(false)
	activations := make(chan struct{}, 4)
	stop, err := primary.watch(func() { activations <- struct{}{} })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	waitForActivation := func() {
		t.Helper()
		select {
		case <-activations:
		case <-time.After(3 * time.Second):
			t.Fatal("primary did not receive manual activation")
		}
	}
	waitForActivation()
	repeat(true)
	select {
	case <-activations:
		t.Fatal("a minimized repeat launch activated the UI")
	case <-time.After(100 * time.Millisecond):
	}
	repeat(false)
	waitForActivation()
}
