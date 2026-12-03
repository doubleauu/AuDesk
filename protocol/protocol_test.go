package protocol

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"
)

func generateTestRSACert(t *testing.T) (*rsa.PrivateKey, string) {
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
	return key, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func generateTestECDSACert(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return key, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestRequestSigningRSAAndECDSA(t *testing.T) {
	rsaKey, rsaPEM := generateTestRSACert(t)
	rsaCert, fp, err := ParseCertificatePEM(rsaPEM)
	if err != nil || len(fp) != 64 {
		t.Fatalf("ParseCertificatePEM RSA: %v, fp=%q", err, fp)
	}
	nonce, _ := RandomToken(16)
	ts := "1700000000"
	body := []byte(`{"mode":"relay"}`)
	sig, err := SignRequest(rsaKey, "POST", "/api/v2/hosts/0123456789abcdef/sessions", ts, nonce, body)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyRequest(rsaCert, "POST", "/api/v2/hosts/0123456789abcdef/sessions", ts, nonce, sig, body); err != nil {
		t.Fatalf("RSA verify failed: %v", err)
	}
	if err := VerifyRequest(rsaCert, "POST", "/api/v2/hosts/0123456789abcdef/sessions", ts, nonce, sig, []byte(`{"mode":"ice"}`)); err == nil {
		t.Fatal("tampered body was accepted")
	}

	ecKey, ecPEM := generateTestECDSACert(t)
	ecCert, _, err := ParseCertificatePEM(ecPEM)
	if err != nil {
		t.Fatal(err)
	}
	ecSig, err := SignRequest(ecKey, "GET", "/api/v2/hosts/0123456789abcdef/lan", ts, nonce, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyRequest(ecCert, "GET", "/api/v2/hosts/0123456789abcdef/lan", ts, nonce, ecSig, nil); err != nil {
		t.Fatalf("ECDSA verify failed: %v", err)
	}
}

func TestValidateHTTPSURLStrictOrigin(t *testing.T) {
	if clean, err := ValidateHTTPSURL("https://audesk.example.com/"); err != nil || clean != "https://audesk.example.com" {
		t.Fatalf("valid origin rejected: %q %v", clean, err)
	}
	for _, bad := range []string{
		"http://audesk.example.com",
		"https://audesk.example.com/subpath",
		"https://audesk.example.com/a/b",
		"https://user:pass@audesk.example.com",
		"https://audesk.example.com?x=1",
		"https://audesk.example.com?",
		"https://audesk.example.com#frag",
		"https://audesk.example.com#",
	} {
		if _, err := ValidateHTTPSURL(bad); err == nil {
			t.Fatalf("invalid origin accepted: %q", bad)
		}
	}
}

func TestPairURIRoundTrip(t *testing.T) {
	code, _ := RandomToken(32)
	in := PairURI{
		ServerURL:        "https://relay.example.com/",
		HostID:           "0123456789abcdef",
		HostName:         "My Gaming PC",
		ApolloCertSHA256: strings.Repeat("AB", 32),
		PairCode:         code,
	}
	encoded, err := FormatPairURI(in)
	if err != nil {
		t.Fatal(err)
	}
	out, err := ParsePairURI(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if out.ServerURL != "https://relay.example.com" || out.HostID != in.HostID || out.HostName != in.HostName || out.PairCode != code || out.ApolloCertSHA256 != strings.Repeat("ab", 32) {
		t.Fatalf("unexpected round-trip: %+v", out)
	}
}

func TestReplayCacheNeverEvictsUnexpired(t *testing.T) {
	cache := NewReplayCache(3, 10)
	base := time.Unix(1700000000, 0)
	if cache.CheckAndMarkForOwner("u1", "k1", base) != ReplayAccepted {
		t.Fatal("k1 failed")
	}
	if cache.CheckAndMarkForOwner("u1", "k2", base.Add(1*time.Second)) != ReplayAccepted {
		t.Fatal("k2 failed")
	}
	if cache.CheckAndMarkForOwner("u1", "k3", base.Add(2*time.Second)) != ReplayAccepted {
		t.Fatal("k3 failed")
	}
	// Cache full with unexpired entries -> new key must be rejected instead of evicting k1.
	if cache.CheckAndMarkForOwner("u1", "k4", base.Add(3*time.Second)) != ReplayCapacityFull {
		t.Fatal("expected ReplayCapacityFull")
	}
	if cache.CheckAndMarkForOwner("u1", "k1", base.Add(4*time.Second)) != ReplayDuplicate {
		t.Fatal("k1 was forgotten before TTL expired")
	}
	// After k1 expires, k4 is accepted cleanly.
	if cache.CheckAndMarkForOwner("u1", "k4", base.Add(11*time.Second)) != ReplayAccepted {
		t.Fatal("k4 should succeed after k1 expired")
	}
}

func TestRelayWireCodecAndFrameLimit(t *testing.T) {
	idHex, _ := RandomHex(RelaySessionIDLen)
	tokHex, _ := RandomHex(RelayTokenLen)
	id, err := ParseRelaySessionID(idHex)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := ParseRelayToken(tokHex)
	if err != nil {
		t.Fatal(err)
	}
	bind := EncodeBindFrame(RelayRoleClient, id, 42, tok)
	role, gotID, seq, ok := DecodeBindHeader(bind[:])
	if !ok || role != RelayRoleClient || gotID != id || seq != 42 {
		t.Fatalf("bind header mismatch: ok=%v role=%d seq=%d", ok, role, seq)
	}
	if !VerifyBindMAC(bind[:], tok) {
		t.Fatal("valid bind MAC rejected")
	}
	badTok := tok
	badTok[0] ^= 0xff
	if VerifyBindMAC(bind[:], badTok) {
		t.Fatal("wrong token accepted")
	}

	ack := EncodeAckFrame(id, 42)
	gotAckID, gotAckSeq, ok := DecodeAckFrame(ack[:])
	if !ok || gotAckID != id || gotAckSeq != 42 {
		t.Fatal("ack decode mismatch")
	}

	closeFrame := EncodeCloseFrame(RelayRoleClient, id, 43, tok)
	cRole, cID, cSeq, cOk := DecodeCloseHeader(closeFrame[:])
	if !cOk || cRole != RelayRoleClient || cID != id || cSeq != 43 || !VerifyBindMAC(closeFrame[:], tok) {
		t.Fatal("close frame codec/MAC mismatch")
	}

	buf := make([]byte, RelayDataHeaderLen+5)
	WriteDataHeader(buf, id)
	copy(buf[RelayDataHeaderLen:], []byte("hello"))
	gotDataID, payload, ok := DecodeDataFrame(buf)
	if !ok || gotDataID != id || string(payload) != "hello" {
		t.Fatal("data decode mismatch")
	}

	// Oversized frame > RelayMaxFrameLen must be rejected.
	oversized := make([]byte, RelayMaxFrameLen+1)
	WriteDataHeader(oversized, id)
	if _, _, ok := DecodeDataFrame(oversized); ok {
		t.Fatal("oversized relay frame was accepted")
	}
}

func TestRelayHintCodec(t *testing.T) {
	id := RelaySessionID{0: 0x01, 15: 0xff}
	frame := EncodeHintFrame(id)
	if len(frame) != 20 || string(frame[:4]) != "ADRN" {
		t.Fatalf("invalid hint wire header: %x", frame)
	}
	if got, ok := DecodeHintFrame(frame[:]); !ok || got != id {
		t.Fatalf("DecodeHintFrame = %x, %v", got, ok)
	}
	for n := range len(frame) {
		if _, ok := DecodeHintFrame(frame[:n]); ok {
			t.Fatalf("accepted %d-byte hint", n)
		}
	}
	if _, ok := DecodeHintFrame(append(frame[:], 0)); ok {
		t.Fatal("accepted oversized hint")
	}
	frame[3] = 'D'
	if _, ok := DecodeHintFrame(frame[:]); ok {
		t.Fatal("accepted wrong hint magic")
	}
}
