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

func TestHTTPSOriginHostBoundaries(t *testing.T) {
	label := strings.Repeat("a", 63)
	longHost := strings.Repeat(label+".", 3)
	for _, valid := range []string{
		"https://A-1.example", "https://localhost", "https://1.example", "https://a.1a",
		"https://0.0.0.0", "https://255.255.255.255:65535", "https://[::1]:1",
		"https://" + longHost + strings.Repeat("b", 61),
	} {
		if _, err := ValidateHTTPSURL(valid); err != nil {
			t.Errorf("rejected %q: %v", valid, err)
		}
	}
	for _, invalid := range []string{
		"https://a..b.com", "https://.example.com", "https://example.com.",
		"https://-a.example", "https://a-.example", "https://a_b.example", "https://é.example",
		"https://a.1", "https://123", "https://203.0.113.256", "https://999.1.2.3",
		"https://203.0.113.01", "https://[::ffff:203.0.113.1]", "https://[::ffff:cb00:7101]",
		"https://[::1%25zone]", "https://example.com/.", "https://example.com:",
		"https://" + label + "a.example", "https://" + longHost + strings.Repeat("b", 62),
	} {
		if _, err := ValidateHTTPSURL(invalid); err == nil {
			t.Errorf("accepted %q", invalid)
		}
	}
}

func TestIPHTTPSPairURI(t *testing.T) {
	for _, origin := range []string{
		"https://203.0.113.10", "https://203.0.113.10:8443",
		"https://[2001:db8::1]", "https://[2001:db8::1]:8443",
	} {
		t.Run(origin, func(t *testing.T) {
			raw := " " + origin + "/ "
			if clean, err := ValidateHTTPSURL(raw); err != nil || clean != origin {
				t.Fatalf("ValidateHTTPSURL = %q, %v", clean, err)
			}
			encoded, err := FormatPairURI(PairURI{
				ServerURL: raw, HostID: "0123456789abcdef", HostName: "Test Host",
				ApolloCertSHA256: strings.Repeat("ab", 32), PairCode: strings.Repeat("X", 32),
			})
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := ParsePairURI(encoded)
			if err != nil || parsed.ServerURL != origin {
				t.Fatalf("PairURI server = %q, %v", parsed.ServerURL, err)
			}
		})
	}
	for _, invalid := range []string{
		"https://2001:db8::1", "https://[203.0.113.10]", "https://[2001:db8::1%25zone]",
		"https://203.0.113.10:0", "https://[2001:db8::1]:65536", "https://[2001:db8::1]:",
	} {
		if _, err := ValidateHTTPSURL(invalid); err == nil {
			t.Errorf("accepted malformed origin %q", invalid)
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
