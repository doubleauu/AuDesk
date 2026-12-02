package lan

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"net/netip"
	"testing"
)

func TestProbeHMACCompatibility(t *testing.T) {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	nonce := make([]byte, 16)
	_, _ = rand.Read(nonce)

	req := BuildProbeRequest(nonce, key)
	reply, ok := ComputeProbeReply(req, key)
	if !ok || len(reply) != ProbeMessageSize || string(reply[:4]) != ReplyTag {
		t.Fatalf("unexpected probe reply: ok=%v len=%d", ok, len(reply))
	}
	// Verify reply HMAC matches ApolloRouteSelector expectation.
	mac := hmac.New(sha256.New, key)
	mac.Write(reply[:ProbePrefixSize])
	if !hmac.Equal(mac.Sum(nil), reply[ProbePrefixSize:]) {
		t.Fatal("reply HMAC mismatch")
	}

	// Tampered request must be rejected.
	req[10] ^= 0x01
	if _, ok := ComputeProbeReply(req, key); ok {
		t.Fatal("tampered probe accepted")
	}
}

func TestInterfaceFiltersAndRFC1918(t *testing.T) {
	if !IsRFC1918(netip.MustParseAddr("10.1.2.3")) || !IsRFC1918(netip.MustParseAddr("192.168.1.5")) || !IsRFC1918(netip.MustParseAddr("172.16.0.1")) {
		t.Fatal("RFC1918 rejected")
	}
	if IsRFC1918(netip.MustParseAddr("8.8.8.8")) || IsRFC1918(netip.MustParseAddr("100.64.0.1")) {
		t.Fatal("non-RFC1918 accepted")
	}
	if !isExcludedInterface("apollo-new") || !isExcludedInterface("WireGuard Tunnel") || !isExcludedInterface("vEthernet (WSL)") {
		t.Fatal("virtual adapter not excluded")
	}
	if isExcludedInterface("WLAN") || isExcludedInterface("Ethernet") {
		t.Fatal("physical adapter wrongly excluded")
	}
}
