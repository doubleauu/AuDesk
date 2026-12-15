//go:build windows

package syswin

import "time"

const (
	cursorStatePeriod      = 38 * time.Millisecond
	cursorFastStatePeriod  = 16 * time.Millisecond
	cursorBitmapPeriod     = 250 * time.Millisecond
	cursorFastBitmapPeriod = 20 * time.Millisecond
	cursorFastWindow       = time.Second
	cursorCooldown         = 150 * time.Millisecond
	cursorRetryLimit       = 3
	cursorBackoff          = 2 * time.Second
)

// Keep independent deadlines. Checking a 20ms bitmap deadline only on a
// 16ms state tick would turn fast polling into a 32ms interval.
type cursorSchedule struct {
	nextState, nextBitmap, fastUntil, writeAfter time.Time
	suppressed, pending                          bool
	failures                                     int
}

func (s *cursorSchedule) state(now time.Time, suppressed, known bool) {
	if known && s.suppressed != suppressed {
		s.suppressed = suppressed
		s.fastUntil = now.Add(cursorFastWindow)
		s.nextBitmap = now
	}
	period := cursorStatePeriod
	if s.suppressed || now.Before(s.fastUntil) {
		period = cursorFastStatePeriod
	}
	s.nextState = now.Add(period)
}

func (s *cursorSchedule) bitmap(now time.Time, abnormal bool) bool {
	if abnormal {
		s.pending = true
		if s.failures == 0 {
			s.fastUntil = now.Add(cursorFastWindow)
		}
	}
	period := cursorBitmapPeriod
	if s.suppressed || now.Before(s.fastUntil) {
		period = cursorFastBitmapPeriod
		if s.nextState.After(now.Add(cursorFastStatePeriod)) {
			s.nextState = now.Add(cursorFastStatePeriod)
		}
	}
	s.nextBitmap = now.Add(period)
	if s.pending && now.Before(s.writeAfter) && s.writeAfter.Before(s.nextBitmap) {
		s.nextBitmap = s.writeAfter
	}
	return s.pending && !now.Before(s.writeAfter)
}

func (s *cursorSchedule) verified(now time.Time, clean bool) {
	s.pending = !clean
	s.writeAfter = now.Add(cursorCooldown)
	if clean {
		s.failures = 0
		return
	}
	s.failures++
	if s.failures >= cursorRetryLimit {
		s.failures = 0
		s.writeAfter = now.Add(cursorBackoff)
	}
}

// A failed read never authorizes a write. A failed verification keeps a
// full rescan pending, including roles outside the four frequent checks.
func repairCursorDrift(managed cursorRoles, scan func(cursorRoles) cursorScan, apply func(cursorRoles) (cursorRoles, error)) bool {
	before := scan(allCursors)
	if wrong := before.wrong & managed; wrong != 0 {
		_, _ = apply(wrong)
		before = scan(allCursors)
	}
	return (before.wrong|before.unknown)&managed == 0
}
