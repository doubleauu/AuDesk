package protocol

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
)

const (
	CursorVersion    = 1
	CursorStreamID   = 0x0001
	MaxCursorFrame   = 32
	cursorSubscribe  = 1
	cursorSnapshot   = 2
	cursorReceipt    = 3
	cursorHeaderSize = 2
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

// Keep positions representable as positive signed longs in the mobile binding.
func (s CursorSnapshot) validPosition() bool {
	return s.Generation > 0 && s.Generation <= math.MaxInt64 && s.Seq > 0 && s.Seq <= math.MaxInt64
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
