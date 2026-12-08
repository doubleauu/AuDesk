package protocol

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math"
)

const (
	LanCursorVersion = 1

	LanCursorMagicSub       = "LCS1"
	LanCursorMagicChallenge = "LCC1"
	LanCursorMagicConfirm   = "LCK1"
	LanCursorMagicRenew     = "LCR1"
	LanCursorMagicStop      = "LCX1"
	LanCursorMagicSnapshot  = "LCU1"

	// Client->Host control packets and Host->Client CHALLENGE are all strictly 69 bytes
	// (1:1 size ratio eliminates UDP reflection/amplification before return-routability).
	LanCursorControlSize  = 69
	LanCursorSnapshotSize = 64

	lanCursorSalt    = "audesk-lan-cursor-v1"
	lanCursorKeyTag  = "audesk-lan-keyid-v1"
	lanCursorInfoC2H = "c2h"
	lanCursorInfoH2C = "h2c"
)

// IsLanCursorClientHeader performs a fast, allocation-free check for known
// client->host LAN cursor frame magic and version before copying or queuing.
func IsLanCursorClientHeader(raw []byte) bool {
	if len(raw) != LanCursorControlSize || raw[4] != LanCursorVersion || raw[0] != 'L' || raw[1] != 'C' || raw[3] != '1' {
		return false
	}
	switch raw[2] {
	case 'S', 'K', 'R', 'X':
		return true
	default:
		return false
	}
}

var ErrLanCursorPacket = errors.New("invalid LAN cursor packet")

// LanCursorKeys holds directional HKDF-SHA256 subkeys derived from a 32-byte probe_key.
type LanCursorKeys struct {
	KeyID [8]byte
	C2H   [32]byte
	H2C   [32]byte
}

// DeriveLanCursorKeys performs RFC 5869 HKDF-SHA256 (single 32-byte block per direction)
// from the 32-byte LAN probe_key.
func DeriveLanCursorKeys(probeKey []byte) (LanCursorKeys, error) {
	if len(probeKey) != 32 {
		return LanCursorKeys{}, ErrLanCursorPacket
	}
	var out LanCursorKeys
	h := sha256.New()
	h.Write([]byte(lanCursorKeyTag))
	h.Write(probeKey)
	copy(out.KeyID[:], h.Sum(nil)[:8])

	extract := hmac.New(sha256.New, []byte(lanCursorSalt))
	extract.Write(probeKey)
	prk := extract.Sum(nil)

	expand := func(info string, dst *[32]byte) {
		m := hmac.New(sha256.New, prk)
		m.Write([]byte(info))
		m.Write([]byte{0x01})
		copy(dst[:], m.Sum(nil))
	}
	expand(lanCursorInfoC2H, &out.C2H)
	expand(lanCursorInfoH2C, &out.H2C)
	return out, nil
}

func signLanCursor(key []byte, payload []byte, dstMAC []byte) {
	m := hmac.New(sha256.New, key)
	m.Write(payload)
	copy(dstMAC, m.Sum(nil))
}

func verifyLanCursor(key []byte, payload []byte, mac []byte) bool {
	if len(mac) != sha256.Size {
		return false
	}
	m := hmac.New(sha256.New, key)
	m.Write(payload)
	return hmac.Equal(m.Sum(nil), mac)
}

// EncodeLanCursorSub encodes a 69-byte LCS1 subscribe request.
func EncodeLanCursorSub(keys LanCursorKeys, clientNonce [16]byte) [LanCursorControlSize]byte {
	var pkt [LanCursorControlSize]byte
	copy(pkt[0:4], LanCursorMagicSub)
	pkt[4] = LanCursorVersion
	copy(pkt[5:13], keys.KeyID[:])
	copy(pkt[13:29], clientNonce[:])
	// pkt[29:37] reserved zero
	signLanCursor(keys.C2H[:], pkt[:37], pkt[37:69])
	return pkt
}

func DecodeLanCursorSub(raw []byte, keys LanCursorKeys) ([16]byte, error) {
	var nonce [16]byte
	if len(raw) != LanCursorControlSize || string(raw[0:4]) != LanCursorMagicSub || raw[4] != LanCursorVersion {
		return nonce, ErrLanCursorPacket
	}
	if !hmac.Equal(raw[5:13], keys.KeyID[:]) || !verifyLanCursor(keys.C2H[:], raw[:37], raw[37:69]) {
		return nonce, ErrLanCursorPacket
	}
	for _, b := range raw[29:37] {
		if b != 0 {
			return nonce, ErrLanCursorPacket
		}
	}
	copy(nonce[:], raw[13:29])
	return nonce, nil
}

// EncodeLanCursorChallenge encodes a 69-byte LCC1 host challenge (exact 1:1 size with SUB).
func EncodeLanCursorChallenge(keys LanCursorKeys, clientNonce [16]byte, leaseID [8]byte) [LanCursorControlSize]byte {
	var pkt [LanCursorControlSize]byte
	copy(pkt[0:4], LanCursorMagicChallenge)
	pkt[4] = LanCursorVersion
	copy(pkt[5:13], keys.KeyID[:])
	copy(pkt[13:29], clientNonce[:])
	copy(pkt[29:37], leaseID[:])
	signLanCursor(keys.H2C[:], pkt[:37], pkt[37:69])
	return pkt
}

func DecodeLanCursorChallenge(raw []byte, keys LanCursorKeys) ([16]byte, [8]byte, error) {
	var nonce [16]byte
	var leaseID [8]byte
	if len(raw) != LanCursorControlSize || string(raw[0:4]) != LanCursorMagicChallenge || raw[4] != LanCursorVersion {
		return nonce, leaseID, ErrLanCursorPacket
	}
	if !hmac.Equal(raw[5:13], keys.KeyID[:]) || !verifyLanCursor(keys.H2C[:], raw[:37], raw[37:69]) {
		return nonce, leaseID, ErrLanCursorPacket
	}
	copy(nonce[:], raw[13:29])
	copy(leaseID[:], raw[29:37])
	return nonce, leaseID, nil
}

// EncodeLanCursorConfirm encodes a 69-byte LCK1 return-routability confirmation.
func EncodeLanCursorConfirm(keys LanCursorKeys, clientNonce [16]byte, leaseID [8]byte) [LanCursorControlSize]byte {
	var pkt [LanCursorControlSize]byte
	copy(pkt[0:4], LanCursorMagicConfirm)
	pkt[4] = LanCursorVersion
	copy(pkt[5:13], keys.KeyID[:])
	copy(pkt[13:29], clientNonce[:])
	copy(pkt[29:37], leaseID[:])
	signLanCursor(keys.C2H[:], pkt[:37], pkt[37:69])
	return pkt
}

func DecodeLanCursorConfirm(raw []byte, keys LanCursorKeys) ([16]byte, [8]byte, error) {
	var nonce [16]byte
	var leaseID [8]byte
	if len(raw) != LanCursorControlSize || string(raw[0:4]) != LanCursorMagicConfirm || raw[4] != LanCursorVersion {
		return nonce, leaseID, ErrLanCursorPacket
	}
	if !hmac.Equal(raw[5:13], keys.KeyID[:]) || !verifyLanCursor(keys.C2H[:], raw[:37], raw[37:69]) {
		return nonce, leaseID, ErrLanCursorPacket
	}
	copy(nonce[:], raw[13:29])
	copy(leaseID[:], raw[29:37])
	return nonce, leaseID, nil
}

// EncodeLanCursorLeaseControl encodes a 69-byte LCR1 (RENEW) or LCX1 (STOP) packet.
func EncodeLanCursorLeaseControl(magic string, keys LanCursorKeys, leaseID [8]byte, clientSeq uint64) ([LanCursorControlSize]byte, error) {
	var pkt [LanCursorControlSize]byte
	if (magic != LanCursorMagicRenew && magic != LanCursorMagicStop) || clientSeq == 0 || clientSeq > math.MaxInt64 {
		return pkt, ErrLanCursorPacket
	}
	copy(pkt[0:4], magic)
	pkt[4] = LanCursorVersion
	copy(pkt[5:13], keys.KeyID[:])
	copy(pkt[13:21], leaseID[:])
	binary.BigEndian.PutUint64(pkt[21:29], clientSeq)
	// pkt[29:37] reserved zero
	signLanCursor(keys.C2H[:], pkt[:37], pkt[37:69])
	return pkt, nil
}

func DecodeLanCursorLeaseControl(raw []byte, expectedMagic string, keys LanCursorKeys) ([8]byte, uint64, error) {
	var leaseID [8]byte
	if len(raw) != LanCursorControlSize || string(raw[0:4]) != expectedMagic || raw[4] != LanCursorVersion {
		return leaseID, 0, ErrLanCursorPacket
	}
	if !hmac.Equal(raw[5:13], keys.KeyID[:]) || !verifyLanCursor(keys.C2H[:], raw[:37], raw[37:69]) {
		return leaseID, 0, ErrLanCursorPacket
	}
	for _, b := range raw[29:37] {
		if b != 0 {
			return leaseID, 0, ErrLanCursorPacket
		}
	}
	copy(leaseID[:], raw[13:21])
	seq := binary.BigEndian.Uint64(raw[21:29])
	if seq == 0 || seq > math.MaxInt64 {
		return leaseID, 0, ErrLanCursorPacket
	}
	return leaseID, seq, nil
}

// EncodeLanCursorSnapshot encodes a 64-byte LCU1 authenticated cursor snapshot packet.
func EncodeLanCursorSnapshot(keys LanCursorKeys, leaseID [8]byte, snap CursorSnapshot) ([LanCursorSnapshotSize]byte, error) {
	var pkt [LanCursorSnapshotSize]byte
	if snap.Version == 0 {
		snap.Version = CursorVersion
	}
	if !snap.Valid() {
		return pkt, ErrLanCursorPacket
	}
	copy(pkt[0:4], LanCursorMagicSnapshot)
	pkt[4] = LanCursorVersion
	copy(pkt[5:13], leaseID[:])
	binary.BigEndian.PutUint64(pkt[13:21], snap.Generation)
	binary.BigEndian.PutUint64(pkt[21:29], snap.Seq)
	if snap.Visible {
		pkt[29] = 1
	}
	binary.BigEndian.PutUint16(pkt[30:32], snap.ShapeID)
	signLanCursor(keys.H2C[:], pkt[:32], pkt[32:64])
	return pkt, nil
}

func DecodeLanCursorSnapshot(raw []byte, keys LanCursorKeys) ([8]byte, CursorSnapshot, error) {
	var leaseID [8]byte
	if len(raw) != LanCursorSnapshotSize || string(raw[0:4]) != LanCursorMagicSnapshot || raw[4] != LanCursorVersion {
		return leaseID, CursorSnapshot{}, ErrLanCursorPacket
	}
	if !verifyLanCursor(keys.H2C[:], raw[:32], raw[32:64]) {
		return leaseID, CursorSnapshot{}, ErrLanCursorPacket
	}
	if raw[29] > 1 {
		return leaseID, CursorSnapshot{}, ErrLanCursorPacket
	}
	snap := CursorSnapshot{
		Version:    CursorVersion,
		Generation: binary.BigEndian.Uint64(raw[13:21]),
		Seq:        binary.BigEndian.Uint64(raw[21:29]),
		CursorState: CursorState{
			Visible: raw[29] == 1,
			ShapeID: binary.BigEndian.Uint16(raw[30:32]),
		},
	}
	if !snap.Valid() {
		return leaseID, CursorSnapshot{}, ErrLanCursorPacket
	}
	copy(leaseID[:], raw[5:13])
	return leaseID, snap, nil
}
