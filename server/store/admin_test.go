package store

import (
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"audesk/protocol"
)

func TestAdminHostPortOperationsAndSwap(t *testing.T) {
	dir := t.TempDir()
	reserved := ReservedPorts{TCP: []int{80, 443, 8080, 48289}, UDP: []int{443, 51820}}
	st, err := OpenWithSubnet(dir, "", netip.MustParsePrefix(DefaultWGSubnet), reserved)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	fpA := strings.Repeat("aa", 32)
	fpB := strings.Repeat("bb", 32)
	hostA, _, err := st.EnrollHost(protocol.EnrollHostRequest{Name: "PC-A", ApolloCertSHA256: fpA, WGPublicKey: testKey("a")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	hostB, _, err := st.EnrollHost(protocol.EnrollHostRequest{Name: "PC-B", ApolloCertSHA256: fpB, WGPublicKey: testKey("b")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if hostA.PortSlot != 0 || hostB.PortSlot != 1 {
		t.Fatalf("expected initial slots 0 and 1, got %d and %d", hostA.PortSlot, hostB.PortSlot)
	}

	// Reject moving A to B's occupied slot.
	slot1 := 1
	if _, err := st.AdminUpdateHost(hostA.HostID, HostUpdate{PortSlot: &slot1}, nil); err == nil {
		t.Fatal("expected conflict moving host A to occupied slot 1")
	}

	// Reject moving A to slot 3 where HTTP port 47989+300 = 48289 is reserved.
	slot3 := 3
	if _, err := st.AdminUpdateHost(hostA.HostID, HostUpdate{PortSlot: &slot3}, nil); err == nil {
		t.Fatal("expected reserved port conflict on slot 3")
	}

	// Move B to slot 2 and rename.
	slot2 := 2
	newName := "PC-B-Moved"
	var appliedSlots []int
	updatedB, err := st.AdminUpdateHost(hostB.HostID, HostUpdate{Name: &newName, PortSlot: &slot2}, func(prev, next *HostRecord) (func() error, error) {
		appliedSlots = append(appliedSlots, next.PortSlot)
		return nil, nil
	})
	if err != nil {
		t.Fatalf("AdminUpdateHost move failed: %v", err)
	}
	if updatedB.PortSlot != 2 || updatedB.Name != "PC-B-Moved" || len(appliedSlots) != 1 || appliedSlots[0] != 2 {
		t.Fatalf("unexpected updatedB: %+v applied=%v", updatedB, appliedSlots)
	}

	// Network failure during AdminUpdateHost must not mutate state.
	slot4 := 4
	if _, err := st.AdminUpdateHost(hostA.HostID, HostUpdate{PortSlot: &slot4}, func(prev, next *HostRecord) (func() error, error) {
		return nil, errors.New("gost busy")
	}); !errors.Is(err, ErrApplyNetwork) {
		t.Fatalf("expected ErrApplyNetwork, got %v", err)
	}
	hosts := st.ListAdminHosts()
	if len(hosts) != 2 || hosts[0].Host.HostID != hostA.HostID || hosts[0].Host.PortSlot != 0 {
		t.Fatalf("host A mutated after network failure: %+v", hosts)
	}

	// Swap slots between A (0) and B (2).
	var synced []HostRecord
	if err := st.AdminSwapHostSlots(hostA.HostID, hostB.HostID, func(all []HostRecord) error {
		synced = append([]HostRecord(nil), all...)
		return nil
	}); err != nil {
		t.Fatalf("AdminSwapHostSlots failed: %v", err)
	}
	if len(synced) != 2 {
		t.Fatalf("expected 2 synced hosts, got %d", len(synced))
	}
	hosts = st.ListAdminHosts()
	// Sorted by PortSlot: B should now be slot 0, A should be slot 2.
	if hosts[0].Host.HostID != hostB.HostID || hosts[0].Host.PortSlot != 0 ||
		hosts[1].Host.HostID != hostA.HostID || hosts[1].Host.PortSlot != 2 {
		t.Fatalf("unexpected slots after swap: %+v", hosts)
	}

	// Swap rollback when disk save fails.
	origState := st.statePath
	st.statePath = filepath.Join(dir, "missing-dir", "state.json")
	syncCalls := 0
	if err := st.AdminSwapHostSlots(hostA.HostID, hostB.HostID, func(all []HostRecord) error {
		syncCalls++
		return nil
	}); !errors.Is(err, ErrApplyNetwork) {
		t.Fatalf("expected ErrApplyNetwork on save failure, got %v", err)
	}
	st.statePath = origState
	if syncCalls != 2 {
		t.Fatalf("expected forward + rollback sync calls (2), got %d", syncCalls)
	}

	// AdminDeleteHost removes host without requiring host token.
	removedCalled := false
	if err := st.AdminDeleteHost(hostA.HostID, func(prev, next *HostRecord) (func() error, error) {
		if prev == nil || prev.HostID != hostA.HostID || next != nil {
			t.Fatalf("unexpected delete network args: prev=%+v next=%+v", prev, next)
		}
		removedCalled = true
		return nil, nil
	}); err != nil {
		t.Fatalf("AdminDeleteHost failed: %v", err)
	}
	if !removedCalled || len(st.ListAdminHosts()) != 1 {
		t.Fatalf("expected host A deleted cleanly")
	}
}

func TestRuntimeConfigAndEnrollTokenRotation(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	origBytes, err := os.ReadFile(st.EnrollTokenFilePath())
	if err != nil {
		t.Fatal(err)
	}
	origTok := strings.TrimSpace(string(origBytes))

	newTok, err := st.RotateEnrollToken()
	if err != nil || newTok == origTok || len(newTok) < 32 {
		t.Fatalf("RotateEnrollToken failed: err=%v newTok=%q", err, newTok)
	}
	if st.VerifyEnrollToken(origTok) || !st.VerifyEnrollToken(newTok) {
		t.Fatal("enroll token rotation did not update verification")
	}

	allow := false
	p2p := true
	updated, err := st.UpdateRuntimeConfig(RuntimeConfig{
		AllowEnroll:    &allow,
		P2PEnabled:     &p2p,
		P2PSTUN:        []string{"stun:stun.cloudflare.com:3478", "stun:global.stun.twilio.com:3478"},
		DefaultPairTTL: 180,
	})
	if err != nil {
		t.Fatalf("UpdateRuntimeConfig failed: %v", err)
	}
	if updated.EnrollAllowed() || updated.DefaultPairTTL != 180 || len(updated.P2PSTUN) != 2 {
		t.Fatalf("unexpected runtime config: %+v", updated)
	}

	// Invalid STUN count rejected.
	if _, err := st.UpdateRuntimeConfig(RuntimeConfig{P2PSTUN: []string{"stun:stun.cloudflare.com:3478"}}); err == nil {
		t.Fatal("expected error for single STUN entry")
	}

	// Reopen and confirm persistence.
	st.Close()
	st2, err := Open(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	rc := st2.RuntimeConfig()
	if rc.EnrollAllowed() || rc.DefaultPairTTL != 180 || rc.P2PEnabled == nil || !*rc.P2PEnabled || len(rc.P2PSTUN) != 2 {
		t.Fatalf("runtime config did not persist: %+v", rc)
	}
	if !st2.VerifyEnrollToken(newTok) {
		t.Fatal("rotated enroll token did not persist")
	}
}

func TestAdminAuthLifecycle(t *testing.T) {
	dir := t.TempDir()
	auth, err := OpenAdminAuth(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if !auth.GeneratedInitialPassword() || !auth.HasInitialPasswordFile() {
		t.Fatal("expected generated initial admin password file")
	}
	raw, err := os.ReadFile(auth.InitialPasswordPath())
	if err != nil {
		t.Fatal(err)
	}
	initial := strings.TrimSpace(string(raw))
	if !auth.Verify(initial) || auth.Verify("wrong-password") {
		t.Fatal("initial admin password verification failed")
	}

	if err := auth.ChangePassword("wrong-password", "new-strong-pass-123"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized, got %v", err)
	}
	if err := auth.ChangePassword(initial, "new-strong-pass-123"); err != nil {
		t.Fatalf("ChangePassword failed: %v", err)
	}
	if auth.HasInitialPasswordFile() {
		t.Fatal("expected initial password file to be removed after password change")
	}
	if auth.Verify(initial) || !auth.Verify("new-strong-pass-123") {
		t.Fatal("changed admin password verification mismatch")
	}

	reopened, err := OpenAdminAuth(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if reopened.GeneratedInitialPassword() || !reopened.Verify("new-strong-pass-123") {
		t.Fatal("reopened admin auth mismatch")
	}

	// Persistent sessions survive restart/reopen.
	now := time.Now()
	sessTok, err := reopened.CreateSession(now, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	sessTok2, err := reopened.CreateSession(now, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	reopened2, err := OpenAdminAuth(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if !reopened2.VerifySession(sessTok, now, 24*time.Hour) || !reopened2.VerifySession(sessTok2, now, 24*time.Hour) {
		t.Fatal("expected sessions persisted across reopen")
	}
	reopened2.RevokeOtherSessions(sessTok)
	if !reopened2.VerifySession(sessTok, now, 24*time.Hour) || reopened2.VerifySession(sessTok2, now, 24*time.Hour) {
		t.Fatal("RevokeOtherSessions did not revoke second session")
	}

	envAuth, err := OpenAdminAuth(dir, "env-override-secret")
	if err != nil {
		t.Fatal(err)
	}
	if !envAuth.EnvOverride() || !envAuth.Verify("env-override-secret") || envAuth.Verify("new-strong-pass-123") {
		t.Fatal("env override admin auth mismatch")
	}
}
