package wg

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestPeerReconciliationAndHandshakeParsing(t *testing.T) {
	key := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("A", 32)))
	secondKey := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("B", 32)))
	first := PeerSpec{key, "10.78.0.2"}
	second := PeerSpec{secondKey, "10.78.0.3"}
	var wg Memory
	if err := wg.SyncPeers([]PeerSpec{first, second}); err != nil {
		t.Fatal(err)
	}
	if err := wg.RemovePeer(first.PublicKey); err != nil {
		t.Fatal(err)
	}
	if got := wg.Peers(); len(got) != 1 || got[0] != second {
		t.Fatalf("peers: %v", got)
	}
	if err := wg.SyncPeers([]PeerSpec{{key, "10.78.0.2/32"}}); err == nil {
		t.Fatal("accepted non-address")
	}
	stats, err := parseHandshakes(key + "\t12345\n" + secondKey + "\t0\n")
	if err != nil || len(stats) != 1 || stats[key].Unix() != 12345 {
		t.Fatalf("handshakes: %v (%v)", stats, err)
	}
}
