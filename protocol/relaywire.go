package protocol

import (
	"bytes"
	"encoding/hex"
	"errors"
)

const (
	RelayRoleHost   byte = 0
	RelayRoleClient byte = 1

	RelaySessionIDLen  = 16
	RelayTokenLen      = 16
	RelayBindFrameLen  = 4 + 1 + RelaySessionIDLen + RelayTokenLen // 37 bytes
	RelayAckFrameLen   = 4 + RelaySessionIDLen                     // 20 bytes
	RelayDataHeaderLen = 4 + RelaySessionIDLen                     // 20 bytes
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

func EncodeBindFrame(role byte, id RelaySessionID, token RelayToken) [RelayBindFrameLen]byte {
	var frame [RelayBindFrameLen]byte
	copy(frame[0:4], RelayMagicBind[:])
	frame[4] = role
	copy(frame[5:21], id[:])
	copy(frame[21:37], token[:])
	return frame
}

func DecodeBindFrame(data []byte) (role byte, id RelaySessionID, token RelayToken, ok bool) {
	if len(data) != RelayBindFrameLen || !bytes.Equal(data[0:4], RelayMagicBind[:]) {
		return 0, id, token, false
	}
	role = data[4]
	if role != RelayRoleHost && role != RelayRoleClient {
		return 0, id, token, false
	}
	copy(id[:], data[5:21])
	copy(token[:], data[21:37])
	return role, id, token, true
}

func EncodeAckFrame(id RelaySessionID) [RelayAckFrameLen]byte {
	var frame [RelayAckFrameLen]byte
	copy(frame[0:4], RelayMagicAck[:])
	copy(frame[4:20], id[:])
	return frame
}

func DecodeAckFrame(data []byte) (id RelaySessionID, ok bool) {
	if len(data) != RelayAckFrameLen || !bytes.Equal(data[0:4], RelayMagicAck[:]) {
		return id, false
	}
	copy(id[:], data[4:20])
	return id, true
}

func WriteDataHeader(dst []byte, id RelaySessionID) {
	copy(dst[0:4], RelayMagicData[:])
	copy(dst[4:20], id[:])
}

func DecodeDataFrame(data []byte) (id RelaySessionID, payload []byte, ok bool) {
	if len(data) <= RelayDataHeaderLen || !bytes.Equal(data[0:4], RelayMagicData[:]) {
		return id, nil, false
	}
	copy(id[:], data[4:20])
	return id, data[RelayDataHeaderLen:], true
}
