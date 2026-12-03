package protocol

import (
	"encoding/base64"
	"slices"
	"testing"
)

func TestWireGuardPublicKeyAndApolloPorts(t *testing.T) {
	key := make([]byte, 32)
	key[31] = 1
	valid := base64.StdEncoding.EncodeToString(key)
	if err := ValidateWGPublicKey(valid); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", valid + "\n", valid[:43], base64.StdEncoding.EncodeToString(make([]byte, 32))} {
		if ValidateWGPublicKey(bad) == nil {
			t.Fatal("accepted invalid WireGuard key")
		}
	}
	for slot, expected := range [][]int{{47984, 47989, 48010, 47998, 47999, 48000}, {48084, 48089, 48110, 48098, 48099, 48100}} {
		ports, err := RelayPorts(DefaultApolloHTTPPort, slot)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]int, 0, len(ports))
		for _, p := range ports {
			got = append(got, p.Port)
		}
		if !slices.Equal(got, expected) {
			t.Fatalf("slot %d: %v", slot, got)
		}
	}
	for _, item := range []struct{ http, slot int }{
		{47990, 0}, {47995, 0}, {47890, 1}, {47989, 170}, {5, 0}, {27, 0}, {1028, 0}, {65535, 0}, {47989, -1},
	} {
		if _, err := RelayPorts(item.http, item.slot); err == nil {
			t.Fatalf("reserved/out-of-range ports: %+v", item)
		}
	}
}
