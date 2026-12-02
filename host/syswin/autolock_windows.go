//go:build windows

package syswin

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	wtsSessionInfoEx       = 25
	wtsSessionStateLock    = 0 // Windows 8 / 10 / 11 locked state
	wtsSessionStateUnlock  = 1
)

var (
	modWtsapi32                      = windows.NewLazySystemDLL("wtsapi32.dll")
	procWTSQuerySessionInformationW  = modWtsapi32.NewProc("WTSQuerySessionInformationW")
	procWTSFreeMemory                = modWtsapi32.NewProc("WTSFreeMemory")
	procProcessIdToSessionId         = modKernel32.NewProc("ProcessIdToSessionId")
)

type SessionLockInfo struct {
	Known     bool   `json:"known"`
	SessionID uint32 `json:"session_id"`
	LockFlag  int32  `json:"lock_flag"`
	Locked    bool   `json:"locked"`
}

func QueryCurrentSessionLock() (SessionLockInfo, error) {
	var sid uint32
	ok, _, err := procProcessIdToSessionId.Call(uintptr(os.Getpid()), uintptr(unsafe.Pointer(&sid)))
	if ok == 0 {
		return SessionLockInfo{}, fmt.Errorf("ProcessIdToSessionId: %w", err)
	}
	var ptr *byte
	var bytesReturned uint32
	ok, _, err = procWTSQuerySessionInformationW.Call(
		0, // WTS_CURRENT_SERVER_HANDLE
		uintptr(sid),
		wtsSessionInfoEx,
		uintptr(unsafe.Pointer(&ptr)),
		uintptr(unsafe.Pointer(&bytesReturned)),
	)
	if ok == 0 {
		return SessionLockInfo{}, fmt.Errorf("WTSQuerySessionInformationW: %w", err)
	}
	defer procWTSFreeMemory.Call(uintptr(unsafe.Pointer(ptr)))

	if bytesReturned < 20 || ptr == nil {
		return SessionLockInfo{}, errors.New("WTSINFOEX payload too short")
	}
	raw := unsafe.Slice(ptr, bytesReturned)
	level := binary.LittleEndian.Uint32(raw[0:4])
	sessionID := binary.LittleEndian.Uint32(raw[8:12])
	flags := int32(binary.LittleEndian.Uint32(raw[16:20]))
	if level != 1 || sessionID != sid {
		return SessionLockInfo{}, errors.New("unexpected WTSINFOEX header")
	}
	known := flags == wtsSessionStateLock || flags == wtsSessionStateUnlock
	return SessionLockInfo{
		Known:     known,
		SessionID: sessionID,
		LockFlag:  flags,
		Locked:    flags == wtsSessionStateLock,
	}, nil
}

func LockWorkStation() error {
	ok, _, err := procLockWorkStation.Call()
	if ok == 0 {
		return fmt.Errorf("LockWorkStation: %w", err)
	}
	return nil
}

// AutoLockManager schedules delayed desktop locks on stream pause/end and
// cancels them cleanly if a stream resumes or reconnects.
type AutoLockManager struct {
	mu      sync.Mutex
	timer   *time.Timer
	gen     uint64
	logFunc func(msg string)
}

func NewAutoLockManager(logFunc func(msg string)) *AutoLockManager {
	return &AutoLockManager{logFunc: logFunc}
}

func (m *AutoLockManager) Cancel(reason string) {
	m.mu.Lock()
	m.gen++
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
		if m.logFunc != nil {
			m.logFunc("auto-lock cancelled: " + reason)
		}
	}
	m.mu.Unlock()
}

func (m *AutoLockManager) Schedule(mode string, delay time.Duration) {
	if delay < 0 {
		delay = 0
	}
	m.mu.Lock()
	m.gen++
	myGen := m.gen
	if m.timer != nil {
		m.timer.Stop()
	}
	if m.logFunc != nil {
		m.logFunc(fmt.Sprintf("auto-lock scheduled (%s) in %s", mode, delay))
	}
	m.timer = time.AfterFunc(delay, func() {
		m.execute(myGen, mode)
	})
	m.mu.Unlock()
}

func (m *AutoLockManager) execute(gen uint64, mode string) {
	m.mu.Lock()
	if m.gen != gen {
		m.mu.Unlock()
		return
	}
	m.timer = nil
	m.mu.Unlock()

	if state, _, _ := ProbeStreamActivity(); state != StreamIdle {
		if m.logFunc != nil {
			m.logFunc(fmt.Sprintf("auto-lock skipped (%s): Apollo stream state=%s", mode, state))
		}
		return
	}
	if info, err := QueryCurrentSessionLock(); err == nil && info.Locked {
		if m.logFunc != nil {
			m.logFunc(fmt.Sprintf("auto-lock skipped (%s): desktop already locked", mode))
		}
		return
	}
	if err := LockWorkStation(); err != nil {
		if m.logFunc != nil {
			m.logFunc(fmt.Sprintf("auto-lock failed (%s): %v", mode, err))
		}
		return
	}
	if m.logFunc != nil {
		m.logFunc(fmt.Sprintf("auto-lock triggered (%s)", mode))
	}
}
