package store

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"os"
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

func TestStoreLifecyclePersistenceAndRevocation(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir, "")
	if err != nil {
		t.Fatal(err)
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
	host, hostTok, err := st.EnrollHost("", "Main-PC", apolloFP)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st.AuthenticateHost(host.HostID, hostTok); !ok {
		t.Fatal("host auth failed")
	}
	if _, ok := st.AuthenticateHost(host.HostID, "bad-token"); ok {
		t.Fatal("invalid host token accepted")
	}

	pairCode, _, _, err := st.CreatePairCode(host.HostID, 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	clientPEM := makeRSAPEM(t)
	claimedHost, clientRec, err := st.ClaimPairCode(pairCode, "My-Tablet", clientPEM)
	if err != nil {
		t.Fatal(err)
	}
	if claimedHost.HostID != host.HostID {
		t.Fatalf("host mismatch")
	}
	// Single-use pair code cannot be claimed twice.
	if _, _, err := st.ClaimPairCode(pairCode, "Evil", clientPEM); err == nil {
		t.Fatal("reused pair code was accepted")
	}

	// Reopen from disk and verify persistence.
	st2, err := Open(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if st2.GeneratedEnrollToken() {
		t.Fatal("should reuse existing enroll-token.txt")
	}
	if !st2.VerifyEnrollToken(enrollTok) {
		t.Fatal("reopened store failed enroll token check")
	}
	if _, _, ok := st2.GetAuthorizedClient(host.HostID, clientRec.CertSHA256); !ok {
		t.Fatal("persisted client missing after reopen")
	}

	// Revoke and verify.
	removed, err := st2.RevokeClient(host.HostID, clientRec.CertSHA256)
	if err != nil || !removed {
		t.Fatalf("revoke failed: removed=%v err=%v", removed, err)
	}
	if _, _, ok := st2.GetAuthorizedClient(host.HostID, clientRec.CertSHA256); ok {
		t.Fatal("revoked client still authorized")
	}
}
