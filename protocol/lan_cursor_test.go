package protocol

import (
	"encoding/hex"
	"math"
	"testing"
)

func TestLanCursorHKDFAndPacketRoundTrip(t *testing.T) {
	var probeKey [32]byte
	for i := range probeKey {
		probeKey[i] = byte(i + 1)
	}
	keys, err := DeriveLanCursorKeys(probeKey[:])
	if err != nil {
		t.Fatal(err)
	}
	if keys.C2H == keys.H2C {
		t.Fatal("directional subkeys must differ")
	}

	var nonce [16]byte
	for i := range nonce {
		nonce[i] = byte(0xa0 + i)
	}
	var leaseID [8]byte
	for i := range leaseID {
		leaseID[i] = byte(0x10 + i)
	}

	// Deterministic golden vector verified identically in Android AuDeskLanCursorProtocolTest.
	sub := EncodeLanCursorSub(keys, nonce)
	if gotNonce, err := DecodeLanCursorSub(sub[:], keys); err != nil || gotNonce != nonce {
		t.Fatalf("sub decode failed: %v %x", err, gotNonce)
	}
	// Tampering MAC fails.
	badSub := sub
	badSub[68] ^= 0x01
	if _, err := DecodeLanCursorSub(badSub[:], keys); err == nil {
		t.Fatal("accepted tampered SUB")
	}
	// Reserved non-zero fails.
	badSub = sub
	badSub[30] = 1
	if _, err := DecodeLanCursorSub(badSub[:], keys); err == nil {
		t.Fatal("accepted non-zero reserved byte")
	}

	challenge := EncodeLanCursorChallenge(keys, nonce, leaseID)
	if len(challenge) > len(sub) {
		t.Fatalf("challenge size %d exceeds sub size %d", len(challenge), len(sub))
	}
	if gotN, gotL, err := DecodeLanCursorChallenge(challenge[:], keys); err != nil || gotN != nonce || gotL != leaseID {
		t.Fatalf("challenge decode failed: %v", err)
	}

	confirm := EncodeLanCursorConfirm(keys, nonce, leaseID)
	if gotN, gotL, err := DecodeLanCursorConfirm(confirm[:], keys); err != nil || gotN != nonce || gotL != leaseID {
		t.Fatalf("confirm decode failed: %v", err)
	}
	// Cross-direction reflection MUST fail (challenge signed with H2C cannot decode as confirm signed with C2H).
	reflected := challenge
	copy(reflected[0:4], LanCursorMagicConfirm)
	if _, _, err := DecodeLanCursorConfirm(reflected[:], keys); err == nil {
		t.Fatal("accepted cross-direction reflected packet")
	}

	renew, err := EncodeLanCursorLeaseControl(LanCursorMagicRenew, keys, leaseID, 42)
	if err != nil {
		t.Fatal(err)
	}
	if gotL, gotSeq, err := DecodeLanCursorLeaseControl(renew[:], LanCursorMagicRenew, keys); err != nil || gotL != leaseID || gotSeq != 42 {
		t.Fatalf("renew decode failed: %v", err)
	}
	if _, err := EncodeLanCursorLeaseControl(LanCursorMagicRenew, keys, leaseID, 0); err == nil {
		t.Fatal("accepted zero clientSeq")
	}
	if _, err := EncodeLanCursorLeaseControl(LanCursorMagicStop, keys, leaseID, uint64(math.MaxInt64)+1); err == nil {
		t.Fatal("accepted overflow clientSeq")
	}

	snap := CursorSnapshot{Version: CursorVersion, Generation: 3, Seq: 99, CursorState: CursorState{Visible: true, ShapeID: 32649}}
	wireSnap, err := EncodeLanCursorSnapshot(keys, leaseID, snap)
	if err != nil {
		t.Fatal(err)
	}
	if gotL, gotS, err := DecodeLanCursorSnapshot(wireSnap[:], keys); err != nil || gotL != leaseID || gotS != snap {
		t.Fatalf("snapshot decode failed: %v %+v", err, gotS)
	}
	// Print golden values in verbose logs for cross-language Java verification.
	t.Logf("KEYID=%s C2H=%s H2C=%s SUB=%s SNAP=%s",
		hex.EncodeToString(keys.KeyID[:]),
		hex.EncodeToString(keys.C2H[:]),
		hex.EncodeToString(keys.H2C[:]),
		hex.EncodeToString(sub[:]),
		hex.EncodeToString(wireSnap[:]),
	)
}
