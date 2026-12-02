package protocol

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
)

const (
	RelayRoleHost   byte = 0
	RelayRoleClient byte = 1

	RelaySessionIDLen  = 16
	RelayTokenLen      = 16
	RelayBindPrefixLen = 4 + 1 + RelaySessionIDLen + 8            // 29 bytes ("ADR1"+role+sid+seq)
	RelayBindFrameLen  = RelayBindPrefixLen + sha256.Size         // 61 bytes (HMAC-SHA256 authenticated)
	RelayAckFrameLen   = 4 + RelaySessionIDLen + 8                // 28 bytes ("ADRK"+sid+seq)
	RelayDataHeaderLen = 4 + RelaySessionIDLen                    // 20 bytes ("ADRD"+sid)
	RelayMaxPayloadLen = 1400                                     // Unified outer payload limit
	RelayMaxFrameLen   = RelayDataHeaderLen + RelayMaxPayloadLen  // 1420 bytes
)

var (
	RelayMagicBind = [4]byte{'A', 'D', 'R', '1'}
	RelayMagicAck  = [4]byte{'A', 'D', 'R', 'K'}
	RelayMagicData = [4]byte{'A', 'D', 'R', 'D'}
)

type RelaySessionID [RelaySessionIDLen]byte
type RelayToken [RelayTokenLen]byte

func ParseRelaySessionID(hexStr string) (RelaySessionID, error) {
	var id RelaySessionID
	if len(hexStr) != RelaySessionIDLen*2 {
		return id, errors.New("invalid relay session id length")
	}
	raw, err := hex.DecodeString(hexStr)
	if err != nil {
		return id, errors.New("invalid relay session id hex")
	}
	copy(id[:], raw)
	return id, nil
}

func ParseRelayToken(hexStr string) (RelayToken, error) {
	var tok RelayToken
	if len(hexStr) != RelayTokenLen*2 {
		return tok, errors.New("invalid relay token length")
	}
	raw, err := hex.DecodeString(hexStr)
	if err != nil {
		return tok, errors.New("invalid relay token hex")
	}
	copy(tok[:], raw)
	return tok, nil
}

// EncodeBindFrame produces a replay-resistant 61-byte bind frame carrying a
// strictly increasing sequence number authenticated with HMAC-SHA256(roleToken).
func EncodeBindFrame(role byte, id RelaySessionID, seq uint64, token RelayToken) [RelayBindFrameLen]byte {
	var frame [RelayBindFrameLen]byte
	copy(frame[0:4], RelayMagicBind[:])
	frame[4] = role
	copy(frame[5:21], id[:])
	binary.BigEndian.PutUint64(frame[21:29], seq)
	mac := hmac.New(sha256.New, token[:])
	mac.Write(frame[:RelayBindPrefixLen])
	copy(frame[RelayBindPrefixLen:], mac.Sum(nil))
	return frame
}

// DecodeBindHeader parses an unverified 61-byte bind frame's routing header.
func DecodeBindHeader(data []byte) (role byte, id RelaySessionID, seq uint64, ok bool) {
	if len(data) != RelayBindFrameLen || !bytes.Equal(data[0:4], RelayMagicBind[:]) {
		return 0, id, 0, false
	}
	role = data[4]
	if role != RelayRoleHost && role != RelayRoleClient {
		return 0, id, 0, false
	}
	copy(id[:], data[5:21])
	seq = binary.BigEndian.Uint64(data[21:29])
	return role, id, seq, seq > 0
}

// VerifyBindMAC verifies the bind frame's HMAC-SHA256 against the expected role token.
func VerifyBindMAC(data []byte, token RelayToken) bool {
	if len(data) != RelayBindFrameLen {
		return false
	}
	mac := hmac.New(sha256.New, token[:])
	mac.Write(data[:RelayBindPrefixLen])
	return hmac.Equal(mac.Sum(nil), data[RelayBindPrefixLen:])
}

func EncodeAckFrame(id RelaySessionID, seq uint64) [RelayAckFrameLen]byte {
	var frame [RelayAckFrameLen]byte
	copy(frame[0:4], RelayMagicAck[:])
	copy(frame[4:20], id[:])
	binary.BigEndian.PutUint64(frame[20:28], seq)
	return frame
}

func DecodeAckFrame(data []byte) (id RelaySessionID, seq uint64, ok bool) {
	if len(data) != RelayAckFrameLen || !bytes.Equal(data[0:4], RelayMagicAck[:]) {
		return id, 0, false
	}
	copy(id[:], data[4:20])
	seq = binary.BigEndian.Uint64(data[20:28])
	return id, seq, seq > 0
}

func WriteDataHeader(dst []byte, id RelaySessionID) {
	copy(dst[0:4], RelayMagicData[:])
	copy(dst[4:20], id[:])
}

// DecodeDataFrame enforces both minimum and maximum unified relay frame bounds.
func DecodeDataFrame(data []byte) (id RelaySessionID, payload []byte, ok bool) {
	if len(data) <= RelayDataHeaderLen || len(data) > RelayMaxFrameLen || !bytes.Equal(data[0:4], RelayMagicData[:]) {
		return id, nil, false
	}
	copy(id[:], data[4:20])
	return id, data[RelayDataHeaderLen:], true
}
