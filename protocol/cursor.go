package protocol

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"strconv"
)

const (
	CursorVersion    = 1
	CursorStreamID   = 0x0001
	MaxCursorFrame   = 32
	cursorSubscribe  = 1
	cursorSnapshot   = 2
	cursorReceipt    = 3
	cursorHeaderSize = 2

	HeaderRelayCursorCap       = "X-Audesk-Relay-Cursor"
	RelayCursorMaxBodyBytes    = 512
	RelayCursorStatePending    = "pending"
	RelayCursorStateActive     = "active"
	RelayCursorStateUnavailable = "unavailable"
)

var ErrCursorFrame = errors.New("invalid cursor frame")

type CursorState struct {
	Visible bool
	ShapeID uint16 // Zero means unknown and always falls back to a visible arrow.
}

func UnknownCursor() CursorState { return CursorState{Visible: true} }

func (s CursorState) Valid() bool {
	switch s.ShapeID {
	case 0:
		return s.Visible
	case 32512, 32513, 32514, 32515, 32516, 32642, 32643, 32644, 32645, 32646, 32648, 32649, 32650, 32651:
		return true
	default:
		return false
	}
}

type CursorSnapshot struct {
	Version    uint8
	Generation uint64
	Seq        uint64
	CursorState
}

func (s CursorSnapshot) NewerThan(previous CursorSnapshot) bool {
	return s.Generation > previous.Generation || s.Generation == previous.Generation && s.Seq > previous.Seq
}

// ValidPosition keeps positions representable as positive signed longs in the mobile binding.
func (s CursorSnapshot) ValidPosition() bool {
	return s.Generation > 0 && s.Generation <= math.MaxInt64 && s.Seq > 0 && s.Seq <= math.MaxInt64
}

func (s CursorSnapshot) validPosition() bool {
	return s.ValidPosition()
}

func (s CursorSnapshot) Valid() bool {
	return s.Version == CursorVersion && s.ValidPosition() && s.CursorState.Valid()
}

// RelayCursorSnapshot is the JSON representation of a CursorSnapshot exchanged
// over the HTTPS relay cursor control plane.
type RelayCursorSnapshot struct {
	Generation string `json:"generation"`
	Seq        string `json:"seq"`
	Visible    *bool  `json:"visible"`
	ShapeID    uint16 `json:"shape_id"`
}

type RelayCursorIntent struct {
	IntentID         string `json:"intent_id"`
	ClientCertSHA256 string `json:"client_cert_sha256"`
	StreamID         string `json:"stream_id"`
	Route            string `json:"route"`
	RemainingMS      int64  `json:"remaining_ms"`
}

type RelayCursorDemand struct {
	ServerEpoch string              `json:"server_epoch"`
	Intents     []RelayCursorIntent `json:"intents,omitempty"`
}

type RelayCursorPollRequest struct {
	StreamID string `json:"stream_id"`
	After    string `json:"after,omitempty"`
}

type RelayCursorPollResponse struct {
	State       string               `json:"state"`
	After       string               `json:"after,omitempty"`
	SourceEpoch string               `json:"source_epoch,omitempty"`
	Snapshot    *RelayCursorSnapshot `json:"snapshot,omitempty"`
}

type RelayCursorGrant struct {
	IntentID      string `json:"intent_id"`
	HostSessionID string `json:"host_session_id"`
}

type RelayCursorProducerRequest struct {
	ServerEpoch string               `json:"server_epoch"`
	ProducerID  string               `json:"producer_id"`
	OpSeq       uint64               `json:"op_seq"`
	Grants      []RelayCursorGrant   `json:"grants"`
	Snapshot    *RelayCursorSnapshot `json:"snapshot,omitempty"`
}

type RelayCursorProducerResponse struct {
	ServerEpoch string              `json:"server_epoch"`
	LeaseMS     int64               `json:"lease_ms"`
	Intents     []RelayCursorIntent `json:"intents,omitempty"`
}

func IsRelayRoute(route string) bool {
	return route == "relay_ipv4" || route == "relay_ipv6"
}

func IsRelayCursorID(s string) bool {
	return IsBase64URL(s, 16, 64)
}

func parsePositiveDecimalInt64(raw string) (uint64, error) {
	if len(raw) == 0 || len(raw) > 19 || raw[0] < '1' || raw[0] > '9' {
		return 0, ErrCursorFrame
	}
	for i := 1; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, ErrCursorFrame
		}
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || v == 0 || v > math.MaxInt64 {
		return 0, ErrCursorFrame
	}
	return v, nil
}

func (s RelayCursorSnapshot) ToCursorSnapshot() (CursorSnapshot, error) {
	if s.Visible == nil {
		return CursorSnapshot{}, ErrCursorFrame
	}
	gen, err := parsePositiveDecimalInt64(s.Generation)
	if err != nil {
		return CursorSnapshot{}, ErrCursorFrame
	}
	seq, err := parsePositiveDecimalInt64(s.Seq)
	if err != nil {
		return CursorSnapshot{}, ErrCursorFrame
	}
	snap := CursorSnapshot{
		Version:     CursorVersion,
		Generation:  gen,
		Seq:         seq,
		CursorState: CursorState{Visible: *s.Visible, ShapeID: s.ShapeID},
	}
	if !snap.Valid() {
		return CursorSnapshot{}, ErrCursorFrame
	}
	return snap, nil
}

func RelayCursorSnapshotFrom(s CursorSnapshot) (RelayCursorSnapshot, error) {
	if s.Version == 0 {
		s.Version = CursorVersion
	}
	if !s.Valid() {
		return RelayCursorSnapshot{}, ErrCursorFrame
	}
	visible := s.Visible
	return RelayCursorSnapshot{
		Generation: strconv.FormatUint(s.Generation, 10),
		Seq:        strconv.FormatUint(s.Seq, 10),
		Visible:    &visible,
		ShapeID:    s.ShapeID,
	}, nil
}

// The subscribe frame reserves two capability bytes. V1 requires them to be
// zero and grants a read-only subscription when the first snapshot arrives.
func WriteCursorSubscribe(w io.Writer) error {
	return writeCursorFrame(w, []byte{CursorVersion, cursorSubscribe, 0, 0})
}

func ReadCursorSubscribe(r io.Reader) error {
	data, err := readCursorFrame(r, cursorSubscribe, 4)
	if err == nil && (data[2] != 0 || data[3] != 0) {
		return ErrCursorFrame
	}
	return err
}

// Receipts give one frame of application-level flow control. They allow the
// sender to overwrite pending updates while a receiver is stalled.
func WriteCursorReceipt(w io.Writer, s CursorSnapshot) error {
	if !s.validPosition() {
		return ErrCursorFrame
	}
	var frame [18]byte
	encodeCursorPosition(frame[:], cursorReceipt, s)
	return writeCursorFrame(w, frame[:])
}

func ReadCursorReceipt(r io.Reader, expected CursorSnapshot) error {
	data, err := readCursorFrame(r, cursorReceipt, 18)
	if err != nil {
		return err
	}
	s := decodeCursorPosition(data)
	if !s.validPosition() || s.Generation != expected.Generation || s.Seq != expected.Seq {
		return ErrCursorFrame
	}
	return nil
}

func WriteCursorSnapshot(w io.Writer, s CursorSnapshot) error {
	if s.Version != CursorVersion || !s.validPosition() || !s.CursorState.Valid() {
		return ErrCursorFrame
	}
	var frame [21]byte
	encodeCursorPosition(frame[:], cursorSnapshot, s)
	if s.Visible {
		frame[18] = 1
	}
	binary.BigEndian.PutUint16(frame[19:], s.ShapeID)
	return writeCursorFrame(w, frame[:])
}

func ReadCursorSnapshot(r io.Reader) (CursorSnapshot, error) {
	data, err := readCursorFrame(r, cursorSnapshot, 21)
	if err != nil {
		return CursorSnapshot{}, err
	}
	s := decodeCursorPosition(data)
	s.CursorState = CursorState{Visible: data[18] == 1, ShapeID: binary.BigEndian.Uint16(data[19:])}
	if data[18] > 1 || !s.validPosition() || !s.CursorState.Valid() {
		return CursorSnapshot{}, ErrCursorFrame
	}
	return s, nil
}

func encodeCursorPosition(data []byte, kind byte, s CursorSnapshot) {
	data[0], data[1] = CursorVersion, kind
	binary.BigEndian.PutUint64(data[2:10], s.Generation)
	binary.BigEndian.PutUint64(data[10:18], s.Seq)
}

func decodeCursorPosition(data []byte) CursorSnapshot {
	return CursorSnapshot{
		Version: data[0], Generation: binary.BigEndian.Uint64(data[2:10]), Seq: binary.BigEndian.Uint64(data[10:18]),
	}
}

func writeCursorFrame(w io.Writer, frame []byte) error {
	var data [1 + MaxCursorFrame]byte
	data[0] = byte(len(frame))
	copy(data[1:], frame)
	n, err := w.Write(data[:1+len(frame)])
	if err == nil && n != 1+len(frame) {
		return io.ErrShortWrite
	}
	return err
}

func readCursorFrame(r io.Reader, kind byte, size byte) ([]byte, error) {
	var sizeByte [1]byte
	if _, err := io.ReadFull(r, sizeByte[:]); err != nil {
		return nil, err
	}
	if n := sizeByte[0]; n < cursorHeaderSize || n > MaxCursorFrame || n != size {
		return nil, ErrCursorFrame
	}
	var data [MaxCursorFrame]byte
	if _, err := io.ReadFull(r, data[:size]); err != nil {
		return nil, err
	}
	if data[0] != CursorVersion || data[1] != kind {
		return nil, ErrCursorFrame
	}
	return data[:size], nil
}
