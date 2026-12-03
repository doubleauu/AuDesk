package store

import (
	"audesk/protocol"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func makeRSAPEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestStoreLifecycleRotateLockRollbackAndCorruption(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Exclusive lock must block a second simultaneous Store opening the same dir (#39).
	if stDup, err := Open(dir, ""); err == nil {
		stDup.Close()
		t.Fatal("second concurrent Store open on same dataDir should have been rejected")
	}

	if !st.GeneratedEnrollToken() {
		t.Fatal("expected generated enroll token on fresh dir")
	}
	tokRaw, err := os.ReadFile(st.EnrollTokenFilePath())
	if err != nil {
		t.Fatal(err)
	}
	enrollTok := strings.TrimSpace(string(tokRaw))
	if !st.VerifyEnrollToken(enrollTok) || st.VerifyEnrollToken("wrong-token-value-123456") {
		t.Fatal("enroll token verification mismatch")
	}

	apolloFP := strings.Repeat("ab", 32)
	host, hostTok, err := st.EnrollHost(protocol.EnrollHostRequest{Name: "Main-PC", ApolloCertSHA256: apolloFP, WGPublicKey: testKey("a")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st.AuthenticateHost(host.HostID, hostTok); !ok {
		t.Fatal("host auth failed")
	}
	// Rotate requires proving current host_token (#06).
	if _, _, err := st.RotateHost(host.HostID, "wrong-token", protocol.RotateHostRequest{Name: "Hijack"}, nil); err == nil {
		t.Fatal("RotateHost accepted invalid current token")
	}
	rotatedHost, newTok, err := st.RotateHost(host.HostID, hostTok, protocol.RotateHostRequest{Name: "Main-PC-Renamed", WGPublicKey: testKey("b")}, nil)
	if err != nil || rotatedHost.Name != "Main-PC-Renamed" || newTok == hostTok {
		t.Fatalf("RotateHost failed: err=%v host=%+v", err, rotatedHost)
	}
	if _, ok := st.AuthenticateHost(host.HostID, hostTok); ok {
		t.Fatal("old host token still valid after rotation")
	}
	hostTok = newTok

	pairCode, _, _, err := st.CreatePairCode(host.HostID, 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	clientPEM := makeRSAPEM(t)

	// Simulate disk write failure during ClaimPairCode (#08): pair code must NOT be consumed
	// and memory must NOT authorize client!
	origPath := st.statePath
	st.statePath = filepath.Join(dir, "missing-subdir", "state.json")
	if _, _, err := st.ClaimPairCode(pairCode, "Fail-Tablet", clientPEM); err == nil {
		t.Fatal("expected ClaimPairCode to fail on unwritable state path")
	}
	st.statePath = origPath
	// Because rollback preserved the pair code, legitimate claim immediately succeeds!
	claimedHost, clientRec, err := st.ClaimPairCode(pairCode, "My-Tablet", clientPEM)
	if err != nil {
		t.Fatalf("claim after disk-failure rollback failed: %v", err)
	}
	if claimedHost.HostID != host.HostID {
		t.Fatalf("host mismatch")
	}
	if _, _, err := st.ClaimPairCode(pairCode, "Evil", clientPEM); err == nil {
		t.Fatal("reused pair code was accepted")
	}

	// Reopen from disk and verify persistence.
	st.Close()
	st2, err := Open(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if _, _, ok := st2.GetAuthorizedClient(host.HostID, clientRec.CertSHA256); !ok {
		t.Fatal("persisted client missing after reopen")
	}
	removed, err := st2.RevokeClient(host.HostID, clientRec.CertSHA256)
	if err != nil || !removed {
		t.Fatalf("revoke failed: removed=%v err=%v", removed, err)
	}
	if _, _, ok := st2.GetAuthorizedClient(host.HostID, clientRec.CertSHA256); ok {
		t.Fatal("revoked client still authorized")
	}

	// Corrupt state file (nil host record, missing hosts key, invalid token_sha256) must fail loudly (#39).
	for name, raw := range map[string]string{
		"nil-host":       `{"version":2,"hosts":{"0123456789abcdef":null}}`,
		"missing-hosts":  `{"version":2}`,
		"bad-token-hash": `{"version":2,"hosts":{"0123456789abcdef":{"host_id":"0123456789abcdef","name":"PC","apollo_cert_sha256":"` + strings.Repeat("aa", 32) + `","token_sha256":"short"}}}`,
	} {
		corruptDir := t.TempDir()
		_ = os.WriteFile(filepath.Join(corruptDir, "state.json"), []byte(raw), 0600)
		if badSt, err := Open(corruptDir, "1234567890123456"); err == nil {
			badSt.Close()
			t.Fatalf("corrupt state %s was accepted", name)
		}
	}

	// Closed store MUST reject writes after releasing its file lock (#39).
	st2.Close()
	if _, _, err := st2.EnrollHost(protocol.EnrollHostRequest{Name: "AfterClose", ApolloCertSHA256: strings.Repeat("cc", 32), WGPublicKey: testKey("c")}, nil); err == nil {
		t.Fatal("closed store allowed EnrollHost mutation")
	}
}

func testKey(char string) string {
	return base64.StdEncoding.EncodeToString([]byte(strings.Repeat(char, 32)))
}

func TestSlotAllocationSkipsReservedPorts(t *testing.T) {
	st, err := OpenWithSubnet(t.TempDir(), "test-only-enroll-token", netip.MustParsePrefix(DefaultWGSubnet),
		ReservedPorts{TCP: []int{47984}, UDP: []int{48098}})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	req := protocol.EnrollHostRequest{Name: "PC", ApolloCertSHA256: strings.Repeat("ab", 32), WGPublicKey: testKey("a")}
	host, _, err := st.EnrollHost(req, nil)
	if err != nil || host.PortSlot != 2 {
		t.Fatalf("want slot 2 after skipping TCP and UDP conflicts: %v %v", host, err)
	}
}

func TestSlotAllocationReuseAndDiskRollback(t *testing.T) {
	st, err := Open(t.TempDir(), "test-only-enroll-token")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	req := protocol.EnrollHostRequest{Name: "PC", ApolloCertSHA256: strings.Repeat("ab", 32), WGPublicKey: testKey("a")}
	first, token, err := st.EnrollHost(req, nil)
	if err != nil || first.PortSlot != 0 || first.WGIP != "10.78.0.2" {
		t.Fatalf("enroll 1: %+v %v", first, err)
	}
	if _, _, err := st.EnrollHost(req, nil); err == nil {
		t.Fatal("duplicate key accepted")
	}
	req.WGPublicKey = testKey("b")
	second, _, err := st.EnrollHost(req, nil)
	if err != nil || second.WGIP != "10.78.0.3" || second.PortSlot != 1 {
		t.Fatalf("enroll 2: %+v %v", second, err)
	}
	before := st.statePath
	st.statePath = filepath.Join(t.TempDir(), "nonexistent", "state.json")
	var nextKeys []string
	_, _, err = st.RotateHost(first.HostID, token, protocol.RotateHostRequest{WGPublicKey: testKey("c")}, func(previous, next *HostRecord) (func() error, error) {
		nextKeys = append(nextKeys, next.WGPublicKey)
		return func() error {
			nextKeys = append(nextKeys, previous.WGPublicKey)
			return nil
		}, nil
	})
	if err == nil || len(nextKeys) != 2 || nextKeys[0] != testKey("c") || nextKeys[1] != testKey("a") {
		t.Fatal("store did not compensate failed write")
	}
	if _, ok := st.AuthenticateHost(first.HostID, token); !ok {
		t.Fatal("failed rotation invalidated token")
	}
	st.statePath = before
	if err := st.DeleteHost(first.HostID, token, nil); err != nil {
		t.Fatal(err)
	}
	req.WGPublicKey = testKey("c")
	reused, _, err := st.EnrollHost(req, nil)
	if err != nil || reused.WGIP != first.WGIP || reused.PortSlot != first.PortSlot {
		t.Fatalf("slot was not reused: %+v %v", reused, err)
	}
}
