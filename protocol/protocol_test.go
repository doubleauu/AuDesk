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

func TestReplayCache(t *testing.T) {
	cache := NewReplayCache(4, 10)
	base := time.Unix(1700000000, 0)
	if !cache.CheckAndMark("k1", base) {
		t.Fatal("first mark failed")
	}
	if cache.CheckAndMark("k1", base.Add(5*time.Second)) {
		t.Fatal("replay within TTL was accepted")
	}
	if !cache.CheckAndMark("k1", base.Add(11*time.Second)) {
		t.Fatal("key after TTL expiry should be accepted")
	}
}

func TestRelayWireCodec(t *testing.T) {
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
	bind := EncodeBindFrame(RelayRoleClient, id, tok)
	role, gotID, gotTok, ok := DecodeBindFrame(bind[:])
	if !ok || role != RelayRoleClient || gotID != id || gotTok != tok {
		t.Fatalf("bind decode mismatch: ok=%v role=%d", ok, role)
	}
	ack := EncodeAckFrame(id)
	gotAckID, ok := DecodeAckFrame(ack[:])
	if !ok || gotAckID != id {
		t.Fatal("ack decode mismatch")
	}
	buf := make([]byte, RelayDataHeaderLen+5)
	WriteDataHeader(buf, id)
	copy(buf[RelayDataHeaderLen:], []byte("hello"))
	gotDataID, payload, ok := DecodeDataFrame(buf)
	if !ok || gotDataID != id || string(payload) != "hello" {
		t.Fatal("data decode mismatch")
	}
}
