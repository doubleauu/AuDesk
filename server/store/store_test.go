package store

import (
	"audesk/protocol"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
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
	if _, err := st.AuthenticateHost(host.HostID, hostTok); err != nil {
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
	if _, err := st.AuthenticateHost(host.HostID, hostTok); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("pending old token authorized a non-rotation request")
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

func TestHostRotationConfirmationSurvivesStoreRestart(t *testing.T) {
	dir := t.TempDir()
	const enrollToken = "test-only-local-enroll-token"
	st, err := Open(dir, enrollToken)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	host, original, err := st.EnrollHost(protocol.EnrollHostRequest{
		Name: "Host", ApolloCertSHA256: strings.Repeat("ab", 32), WGPublicKey: testKey("a"),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, pending, err := st.RotateHost(host.HostID, original, protocol.RotateHostRequest{}, nil)
	if err != nil {
		t.Fatal(err)
	}

	statePath := st.statePath
	st.statePath = filepath.Join(dir, "missing", "state.json")
	if _, err := st.AuthenticateHost(host.HostID, pending); err == nil || errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected a confirmation write failure, got %v", err)
	}
	if st.hosts[host.HostID].PreviousTokenHash == "" {
		t.Fatal("failed confirmation cleared the in-memory fallback")
	}
	st.statePath = statePath
	st.Close()

	reopened, err := Open(dir, enrollToken)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	_, replacement, err := reopened.RotateHost(host.HostID, original, protocol.RotateHostRequest{}, nil)
	if err != nil {
		t.Fatalf("rotation retry after restart failed: %v", err)
	}
	if _, err := reopened.AuthenticateHost(host.HostID, pending); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("superseded pending token was not rejected: %v", err)
	}
	if _, err := reopened.AuthenticateHost(host.HostID, replacement); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reopened.RotateHost(host.HostID, original, protocol.RotateHostRequest{}, nil); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("confirmed rotation did not reject the original token: %v", err)
	}
}

func TestHostRotationRetryPreservesStagedParametersAndDeadline(t *testing.T) {
	st, err := Open(t.TempDir(), "test-only-local-enroll-token")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Unix(1_000_000, 0)
	st.nowFunc = func() time.Time { return now }
	host, original, err := st.EnrollHost(protocol.EnrollHostRequest{
		Name: "Host", ApolloCertSHA256: strings.Repeat("ab", 32), WGPublicKey: testKey("a"),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	req := protocol.RotateHostRequest{
		Name: "Staged", ApolloCertSHA256: strings.Repeat("de", 32), WGPublicKey: testKey("b"), ApolloHTTPPort: 47000,
	}
	staged, _, err := st.RotateHost(host.HostID, original, req, nil)
	if err != nil {
		t.Fatal(err)
	}
	deadline := now.Add(hostRotationRetryTTL)
	if staged.PreviousTokenExpiresAt != deadline.Unix() {
		t.Fatal("initial rotation did not set the expected deadline")
	}
	before, err := os.ReadFile(st.statePath)
	if err != nil {
		t.Fatal(err)
	}
	for field, edit := range map[string]func(*protocol.RotateHostRequest){
		"name":        func(req *protocol.RotateHostRequest) { req.Name = "Another name" },
		"certificate": func(req *protocol.RotateHostRequest) { req.ApolloCertSHA256 = strings.Repeat("ac", 32) },
		"WireGuard":   func(req *protocol.RotateHostRequest) { req.WGPublicKey = testKey("c") },
		"port":        func(req *protocol.RotateHostRequest) { req.ApolloHTTPPort = 47100 },
	} {
		t.Run(field, func(t *testing.T) {
			changed := req
			edit(&changed)
			if _, _, err := st.RotateHost(host.HostID, original, changed, nil); !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("modified retry returned %v", err)
			}
			after, err := os.ReadFile(st.statePath)
			if err != nil || string(after) != string(before) {
				t.Fatal("modified retry changed persisted state")
			}
			if st.hosts[host.HostID].TokenSHA256 != staged.TokenSHA256 {
				t.Fatal("modified retry changed in-memory credentials")
			}
		})
	}
	now = deadline.Add(-time.Second)
	retried, replacement, err := st.RotateHost(host.HostID, original, req, func(_, _ *HostRecord) (func() error, error) {
		t.Fatal("retry reapplied network state")
		return nil, nil
	})
	if err != nil || retried.PreviousTokenExpiresAt != deadline.Unix() {
		t.Fatalf("valid retry failed or extended the deadline: %v", err)
	}
	now = deadline
	if _, _, err := st.RotateHost(host.HostID, original, req, nil); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expired retry returned %v", err)
	}
	confirmed, err := st.AuthenticateHost(host.HostID, replacement)
	if err != nil || confirmed.PreviousTokenHash != "" || confirmed.PreviousTokenExpiresAt != 0 {
		t.Fatalf("confirmation did not clear both fallback fields: %v", err)
	}
}

func TestLoadRejectsIncompleteRotationFallback(t *testing.T) {
	fingerprint := strings.Repeat("ab", 32)
	hash := strings.Repeat("de", 32)
	record := `{"version":2,"hosts":{"0123456789abcdef":{"host_id":"0123456789abcdef","name":"PC","apollo_http_port":47989,"apollo_cert_sha256":"` +
		fingerprint + `","token_sha256":"` + hash + `"`
	for _, fields := range []string{
		`,"previous_token_sha256":"` + fingerprint + `"`,
		`,"previous_token_expires_at":100`,
		`,"previous_token_sha256":"` + fingerprint + `","previous_token_expires_at":-1`,
		`,"previous_token_sha256":"bad","previous_token_expires_at":100`,
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(record+fields+"}}}"), 0600); err != nil {
			t.Fatal(err)
		}
		s, err := Open(dir, "test-only-local-enroll-token")
		if err == nil {
			s.Close()
			t.Fatal("accepted incomplete or malformed previous credential")
		}
		if !strings.Contains(err.Error(), "previous") {
			t.Fatalf("unexpected load failure: %v", err)
		}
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
	if _, err := st.AuthenticateHost(first.HostID, token); err != nil {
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
