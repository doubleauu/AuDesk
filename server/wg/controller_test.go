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
	dump := "priv\tpub\t51820\toff\n" +
		key + "\t(none)\t198.51.100.2:41234\t10.78.0.2/32\t12345\t4096\t8192\t25\n" +
		secondKey + "\t(none)\t(none)\t10.78.0.3/32\t0\t0\t0\toff\n"
	parsed, err := parseDumpPeers(dump)
	if err != nil || len(parsed) != 2 {
		t.Fatalf("dump peers: %v (%v)", parsed, err)
	}
	if parsed[key].RxBytes != 4096 || parsed[key].TxBytes != 8192 || parsed[key].LatestHandshake.Unix() != 12345 || parsed[key].Endpoint != "198.51.100.2:41234" {
		t.Fatalf("unexpected first peer dump: %+v", parsed[key])
	}
	if !parsed[secondKey].LatestHandshake.IsZero() || parsed[secondKey].Endpoint != "" {
		t.Fatalf("unexpected second peer dump: %+v", parsed[secondKey])
	}
}
