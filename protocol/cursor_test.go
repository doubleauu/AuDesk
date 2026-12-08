package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"testing"
)

func TestCursorSnapshotRoundTripAndReceipts(t *testing.T) {
	ids := []uint16{0, 32512, 32513, 32514, 32515, 32516, 32642, 32643, 32644, 32645, 32646, 32648, 32649, 32650, 32651}
	var wire bytes.Buffer
	for i, id := range ids {
		want := CursorSnapshot{CursorVersion, 1, uint64(i + 1), CursorState{i%2 == 0, id}}
		if err := WriteCursorSnapshot(&wire, want); err != nil {
			t.Fatal(err)
		}
		got, err := ReadCursorSnapshot(&wire)
		if err != nil || got != want {
			t.Fatalf("snapshot %v, %v, want %v", got, err, want)
		}
		if err := WriteCursorReceipt(&wire, got); err != nil {
			t.Fatal(err)
		}
		if err := ReadCursorReceipt(&wire, want); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCursorFrameBoundaries(t *testing.T) {
	var wire bytes.Buffer
	snapshot := CursorSnapshot{CursorVersion, 1, 1, UnknownCursor()}
	if err := WriteCursorSnapshot(&wire, snapshot); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		edit func([]byte)
	}{
		{"oversized", func(p []byte) { p[0] = MaxCursorFrame + 1 }},
		{"unsupported version", func(p []byte) { p[1]++ }},
		{"wrong message type", func(p []byte) { p[2] = cursorSubscribe }},
		{"signed overflow", func(p []byte) { p[3] = 0x80 }},
		{"zero generation", func(p []byte) { p[10] = 0 }},
		{"zero sequence", func(p []byte) { p[18] = 0 }},
		{"unknown hidden", func(p []byte) { p[19] = 0 }},
		{"invalid visible", func(p []byte) { p[19] = 2 }},
		{"non-standard id", func(p []byte) { p[20], p[21] = 0x7f, 0x87 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := bytes.Clone(wire.Bytes())
			tc.edit(data)
			if _, err := ReadCursorSnapshot(bytes.NewReader(data)); !errors.Is(err, ErrCursorFrame) {
				t.Fatalf("accepted invalid frame: %v", err)
			}
		})
	}
	if _, err := ReadCursorSnapshot(bytes.NewReader(wire.Bytes()[:3])); err == nil {
		t.Fatal("accepted truncated frame")
	}
	wire.Reset()
	if err := WriteCursorSubscribe(&wire); err != nil || ReadCursorSubscribe(&wire) != nil {
		t.Fatal("valid subscribe handshake failed")
	}
	if err := ReadCursorSubscribe(bytes.NewReader([]byte{4, CursorVersion, cursorSubscribe, 0, 1})); !errors.Is(err, ErrCursorFrame) {
		t.Fatal("v1 accepted reserved capability")
	}
	if err := WriteCursorReceipt(&wire, snapshot); err != nil {
		t.Fatal(err)
	}
	snapshot.Seq++
	if err := ReadCursorReceipt(&wire, snapshot); !errors.Is(err, ErrCursorFrame) {
		t.Fatal("receipt acknowledged the wrong snapshot")
	}
}

func TestCursorOrdering(t *testing.T) {
	previous := CursorSnapshot{Generation: 5, Seq: 10}
	for _, stale := range []CursorSnapshot{{Generation: 4, Seq: 99}, {Generation: 5, Seq: 9}, previous} {
		if stale.NewerThan(previous) {
			t.Fatalf("accepted stale position: %v", stale)
		}
	}
	if !(CursorSnapshot{Generation: 5, Seq: 11}).NewerThan(previous) ||
		!(CursorSnapshot{Generation: 6, Seq: 1}).NewerThan(previous) {
		t.Fatal("rejected a newer position")
	}
}

func TestRelayCursorSnapshotJSONValidation(t *testing.T) {
	ids := []uint16{0, 32512, 32513, 32514, 32515, 32516, 32642, 32643, 32644, 32645, 32646, 32648, 32649, 32650, 32651}
	for i, id := range ids {
		visible := true
		if id != 0 && i%2 == 1 {
			visible = false
		}
		orig := CursorSnapshot{
			Version:     CursorVersion,
			Generation:  uint64(i + 1),
			Seq:         math.MaxInt64,
			CursorState: CursorState{Visible: visible, ShapeID: id},
		}
		wire, err := RelayCursorSnapshotFrom(orig)
		if err != nil {
			t.Fatalf("RelayCursorSnapshotFrom(%v) failed: %v", orig, err)
		}
		raw, err := json.Marshal(wire)
		if err != nil {
			t.Fatal(err)
		}
		var decoded RelayCursorSnapshot
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		got, err := decoded.ToCursorSnapshot()
		if err != nil || got != orig {
			t.Fatalf("roundtrip got (%v, %v), want %v", got, err, orig)
		}
	}

	maxPlusOne := strconv.FormatUint(uint64(math.MaxInt64)+1, 10)
	invalidPayloads := []struct {
		name string
		raw  string
	}{
		{"missing visible", `{"generation":"1","seq":"1","shape_id":32512}`},
		{"unknown hidden", `{"generation":"1","seq":"1","visible":false,"shape_id":0}`},
		{"non-standard shape", `{"generation":"1","seq":"1","visible":true,"shape_id":32647}`},
		{"zero generation", `{"generation":"0","seq":"1","visible":true,"shape_id":32512}`},
		{"zero seq", `{"generation":"1","seq":"0","visible":true,"shape_id":32512}`},
		{"leading zero", `{"generation":"01","seq":"1","visible":true,"shape_id":32512}`},
		{"negative", `{"generation":"-1","seq":"1","visible":true,"shape_id":32512}`},
		{"plus prefix", `{"generation":"+1","seq":"1","visible":true,"shape_id":32512}`},
		{"overflow maxint64", `{"generation":"` + maxPlusOne + `","seq":"1","visible":true,"shape_id":32512}`},
		{"seq overflow", `{"generation":"1","seq":"` + maxPlusOne + `","visible":true,"shape_id":32512}`},
	}
	for _, tc := range invalidPayloads {
		t.Run(tc.name, func(t *testing.T) {
			var wire RelayCursorSnapshot
			if err := json.Unmarshal([]byte(tc.raw), &wire); err != nil {
				t.Fatal(err)
			}
			if _, err := wire.ToCursorSnapshot(); !errors.Is(err, ErrCursorFrame) {
				t.Fatalf("expected ErrCursorFrame for %s, got %v", tc.name, err)
			}
		})
	}
	if !IsRelayRoute("relay_ipv4") || !IsRelayRoute("relay_ipv6") || IsRelayRoute("p2p") || IsRelayRoute("direct") || IsRelayRoute("relay_v4") {
		t.Fatal("IsRelayRoute accepted or rejected unexpected route")
	}
	if !IsRelayCursorID("0123456789abcdef") || IsRelayCursorID("short") || IsRelayCursorID("bad/char+0123456789") {
		t.Fatal("IsRelayCursorID validation failed")
	}
}
