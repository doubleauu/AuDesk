//go:build windows

package syswin

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestCursorGuardTiming(t *testing.T) {
	var s cursorSchedule
	start := time.Now()
	for _, tc := range []struct {
		ms                 int
		touch, known, fast bool
	}{
		{0, false, true, false}, {38, true, true, true}, {54, false, false, true},
		{1200, true, true, true}, {1216, false, true, true}, {2000, true, true, true},
		{2100, false, true, true}, {3099, false, true, true}, {3100, false, true, false},
	} {
		now := start.Add(time.Duration(tc.ms) * time.Millisecond)
		changed := tc.known && s.suppressed != tc.touch
		s.state(now, tc.touch, tc.known)
		if changed && !s.nextBitmap.Equal(now) {
			t.Fatalf("%dms: delayed edge", tc.ms)
		}
		if s.bitmap(now, false) {
			t.Fatal("healthy bitmap requested a repair")
		}
		state, bitmap := 38*time.Millisecond, 250*time.Millisecond
		if tc.fast {
			state, bitmap = 16*time.Millisecond, 20*time.Millisecond
		}
		if s.nextState.Sub(now) != state || s.nextBitmap.Sub(now) != bitmap {
			t.Fatalf("%dms: incorrect schedule %+v", tc.ms, s)
		}
	}
}

func TestCursorGuardMissedTouchAndCooldown(t *testing.T) {
	var s cursorSchedule
	now := time.Now()
	s.state(now, false, true)
	if !s.bitmap(now, true) || s.nextBitmap.Sub(now) != 20*time.Millisecond {
		t.Fatal("missed short touch")
	}
	s.verified(now, true)
	if s.bitmap(now.Add(140*time.Millisecond), true) || s.nextBitmap.Sub(now) != 150*time.Millisecond {
		t.Fatal("cooldown not respected")
	}
	if !s.bitmap(s.nextBitmap, false) {
		t.Fatal("lost new drift during cooldown")
	}
}

func TestCursorGuardRetryLimit(t *testing.T) {
	var s cursorSchedule
	now := time.Now()
	for i, d := range []time.Duration{150 * time.Millisecond, 150 * time.Millisecond, 2 * time.Second} {
		if !s.bitmap(now, i == 0) {
			t.Fatalf("lost pending retry %d", i)
		}
		s.verified(now, false)
		if s.bitmap(now.Add(d-time.Millisecond), true) {
			t.Fatalf("early retry %d", i)
		}
		now = now.Add(d)
	}
	if !s.bitmap(now, false) {
		t.Fatal("did not retry after backoff")
	}
	s.verified(now, true)
	if s.bitmap(now.Add(time.Second), false) || s.failures != 0 {
		t.Fatal("success did not clear retries")
	}
}

func TestCursorGuardSelectiveRepair(t *testing.T) {
	var arrow, help, hand cursorRoles
	for i, r := range standardCursorRoles {
		watched := watchedCursors&(1<<i) != 0
		want := r.regName == "Arrow" || r.regName == "Wait" || r.regName == "AppStarting" || r.regName == "Help"
		if watched != want {
			t.Fatalf("watch %s = %v", r.regName, watched)
		}
		switch r.regName {
		case "Arrow":
			arrow = 1 << i
		case "Help":
			help = 1 << i
		case "Hand":
			hand = 1 << i
		}
	}
	if len(standardCursorRoles) != 14 || arrow == 0 || help == 0 || hand == 0 {
		t.Fatal("incomplete cursor set")
	}
	current := cursorScan{wrong: arrow | help | hand}
	scan := func(roles cursorRoles) cursorScan {
		if roles != allCursors {
			t.Fatal("expected a full verification")
		}
		return current
	}
	calls := 0
	apply := func(roles cursorRoles) (cursorRoles, error) {
		calls++
		if calls == 1 {
			if roles != arrow|help {
				t.Fatalf("unexpected roles %x", roles)
			}
			current.wrong &^= arrow
			return arrow, errors.New("simulated partial failure")
		}
		if roles != help {
			t.Fatalf("expected only Help, got %x", roles)
		}
		current.wrong &^= help
		return help, nil
	}
	managed := allCursors &^ hand
	if repairCursorDrift(managed, scan, apply) {
		t.Fatal("missed residual Help")
	}
	if !repairCursorDrift(managed, scan, apply) || calls != 2 {
		t.Fatal("retry did not recover")
	}
	current.unknown = arrow
	if repairCursorDrift(managed, scan, apply) || calls != 2 {
		t.Fatal("unknown bitmap treated as clean or rewritten")
	}
}

func TestCursorGuardGeneration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "generation")
	if err := os.WriteFile(path, []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	old := cursorWorker{path: path, generation: "old"}
	if err := old.check(time.Now(), true); err != nil || !old.done {
		t.Fatalf("old worker still active: %v", err)
	}
	if owned, err := ownsCursor(path, "new"); !owned || err != nil {
		t.Fatal("reconnect lost ownership")
	}
	restored := false
	if err := retireCursor(path, func() error {
		if owns, err := ownsCursor(path, "new"); owns || err != nil {
			t.Fatal("restore preceded cancellation")
		}
		restored = true
		return nil
	}); err != nil || !restored {
		t.Fatal("manual restore failed")
	}
	cancelled := cursorWorker{path: path, generation: "new"}
	if err := cancelled.check(time.Now(), true); err != nil || !cancelled.done {
		t.Fatal("worker ran after manual restore")
	}
}

func TestCursorGuardLifecycle(t *testing.T) {
	var w cursorWorker
	start := time.Now()
	for _, tc := range []struct {
		second              int
		stream              StreamActivity
		ready, active, done bool
	}{
		{0, StreamIdle, true, false, false},
		{2, StreamActive, true, true, false},
		{3, StreamActive, false, false, false},
		{4, StreamActive, true, true, false},
		{5, StreamIdle, true, false, false},
		{7, StreamUnknown, true, false, false},
		{8, StreamIdle, true, false, false},
		{10, StreamIdle, true, false, false},
		{11, StreamIdle, false, false, false},
		{12, StreamIdle, true, false, true},
	} {
		w.observe(start.Add(time.Duration(tc.second)*time.Second), true, tc.ready, tc.stream)
		if w.active != tc.active || w.done != tc.done {
			t.Fatalf("second %d: active=%t, done=%t", tc.second, w.active, w.done)
		}
		if w.active {
			w.managed = allCursors
		}
	}
	w = cursorWorker{managed: allCursors}
	w.observe(start, false, true, StreamActive)
	if w.active || !w.done {
		t.Fatal("disabling must stop active guard")
	}
}

func TestCursorGuardDisabledAndFailedLaunch(t *testing.T) {
	root := t.TempDir()
	t.Setenv("LOCALAPPDATA", root)
	conf := filepath.Join(root, "settings.json")
	t.Setenv("AUDESK_HOST_CONFIG", conf)
	path, err := cursorGenerationPath()
	if err != nil {
		t.Skip("requires interactive session")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("previous"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, enabled := range []bool{false, true} {
		data := []byte(`{"enable_small_cursor":false}`)
		if enabled {
			data = []byte(`{"enable_small_cursor":true}`)
		}
		if err := os.WriteFile(conf, data, 0600); err != nil {
			t.Fatal(err)
		}
		err := StartCursorGuard(filepath.Join(root, "absent.exe"), nil)
		if (err != nil) != enabled {
			t.Fatalf("enabled=%t error=%v", enabled, err)
		}
		if owned, err := ownsCursor(path, "previous"); err != nil || !owned {
			t.Fatal("invalidated existing guard")
		}
	}
}

func TestCursorGuardRequiresUniqueOwner(t *testing.T) {
	ports := map[uint16]uint32{47998: 17, 47999: 17, 48000: 17}
	if cursorOwner(ports, false, nil) != 17 {
		t.Fatal("missing single owner")
	}
	if cursorOwner(ports, true, nil) != 0 || cursorOwner(ports, false, os.ErrPermission) != 0 || cursorOwner(nil, false, nil) != 0 {
		t.Fatal("uncertain owner accepted")
	}
	for _, pid := range []uint32{0, 19} {
		ports[48000] = pid
		if cursorOwner(ports, false, nil) != 0 {
			t.Fatal("mixed ownership accepted")
		}
	}
}

func TestCursorGuardRestrictedSessionReadOnly(t *testing.T) {
	_, _, err := ProbeStreamActivity()
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Skip("requires restricted session with active media ports")
	}
	owners, ambiguous, err := apolloMediaOwners(ApolloHTTPPort(ApolloInstallDir()))
	if cursorOwner(owners, ambiguous, err) == 0 {
		t.Skip("requires stable single media owner")
	}
	var ports []uint16
	for n := range owners {
		ports = append(ports, n)
	}
	calls := 0
	var confirmed []uint16
	p := cursorStreamProbe{confirm: func() []uint16 { calls++; return confirmed }}
	if p.activity() != StreamUnknown || p.owner != 0 {
		t.Fatal("accepted unavailable service")
	}
	confirmed = make([]uint16, len(ports))
	if p.activity() != StreamUnknown || p.owner != 0 {
		t.Fatal("accepted mismatched service ports")
	}
	confirmed = ports
	if p.activity() != StreamActive || p.activity() != StreamActive || calls != 3 {
		t.Fatalf("expected one confirmation for stable owner, calls=%d", calls)
	}
	p.owner++
	confirmed = nil
	if p.activity() != StreamUnknown || p.owner != 0 {
		t.Fatal("accepted changed owner")
	}
}

func TestCursorGuardReadOnlyGDI(t *testing.T) {
	defer cursorDPI()()
	if !canReadInputDesktop() {
		t.Skip("requires interactive desktop")
	}
	resources := modUser32.NewProc("GetGuiResources")
	count := func() uintptr {
		n, _, _ := resources.Call(uintptr(windows.CurrentProcess()), 0)
		return n
	}
	if scan := scanCursors(allCursors); scan.unknown != 0 {
		t.Fatalf("unreadable roles %x", scan.unknown)
	}
	before := count()
	start := time.Now()
	for range 1000 {
		scanCursors(watchedCursors)
	}
	after := count()
	t.Logf("1000 four-role scans: %s, GDI before=%d after=%d", time.Since(start), before, after)
	if after > before+2 {
		t.Fatalf("possible GDI leak: %d -> %d", before, after)
	}
}
