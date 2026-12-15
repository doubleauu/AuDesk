//go:build windows

package syswin

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"audesk/host/core"
	"golang.org/x/sys/windows"
)

// The hook and the UI share this session-local lock. A worker may sample
// outside the lock but must check its generation inside it before any write.
func withCursorLock(fn func() error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	name, err := windows.UTF16PtrFromString("Local\\AuDeskCursor-v1")
	if err != nil {
		return err
	}
	h, err := windows.CreateMutex(nil, false, name)
	if h == 0 {
		return err
	}
	defer windows.CloseHandle(h)
	result, err := windows.WaitForSingleObject(h, 3000)
	if err != nil {
		return err
	}
	if result != windows.WAIT_OBJECT_0 && result != windows.WAIT_ABANDONED {
		return errors.New("cursor lock timed out")
	}
	defer windows.ReleaseMutex(h)
	return fn()
}

func cursorGenerationPath() (string, error) {
	var session uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session); err != nil {
		return "", err
	}
	root := os.Getenv("LOCALAPPDATA")
	if root == "" || session == 0 {
		return "", errors.New("missing interactive cursor session")
	}
	return filepath.Join(root, "AuDeskHost", fmt.Sprintf("cursor-%d.generation", session)), nil
}

func ownsCursor(path, generation string) (bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil && generation != "" && string(data) == generation, err
}

func retireCursor(path string, restore func() error) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return restore()
}

// Manual testing is a one-shot operation. It cannot arm a new worker.
func ApplySmallCursor() error {
	return withCursorLock(func() error {
		_, err := applyCursorRoles(allCursors)
		if err != nil {
			return errors.Join(err, restoreCursorScheme())
		}
		return nil
	})
}

func RestoreCursor() error { return stopCursorGuard(true) }

func StopCursorGuard() error { return stopCursorGuard(false) }

func stopCursorGuard(manual bool) error {
	return withCursorLock(func() error {
		path, err := cursorGenerationPath()
		if err != nil {
			return err
		}
		if !manual {
			if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
				return nil
			}
		}
		return retireCursor(path, restoreCursorScheme)
	})
}

// Called from the Apollo state hook, or on an actual off -> on transition
// in the UI. Only the hook may run before the media sockets become active.
func StartCursorGuard(hook string, checkUI func() []uint16) error {
	return withCursorLock(func() error {
		path, err := cursorGenerationPath()
		if err != nil {
			return err
		}
		cfg, err := core.LoadPublicSettings(core.DefaultConfigPath())
		if err != nil {
			return err
		}
		if !cfg.EnableSmallCursor {
			return nil
		}
		if checkUI != nil {
			probe := cursorStreamProbe{confirm: checkUI}
			if probe.activity() != StreamActive {
				return nil
			}
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		generation := rand.Text()
		cmd := exec.Command(hook, "_cursor_worker", generation)
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP | 0x00000008}
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("launch cursor worker: %w", err)
		}
		defer cmd.Process.Release()
		// The child must acquire our lock before it can observe this file.
		// Do not invalidate a healthy worker if creating its successor fails.
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, []byte(generation), 0600); err != nil {
			return err
		}
		return os.Rename(tmp, path)
	})
}

// This fallback is scoped to cursor maintenance. It never authorizes
// service actions. Cache only an owner, never a streaming/idle decision.
type cursorStreamProbe struct {
	confirm func() []uint16
	owner   uint32
}

func cursorOwner(ports map[uint16]uint32, ambiguous bool, err error) uint32 {
	if ambiguous || err != nil {
		return 0
	}
	var pid uint32
	for _, owner := range ports {
		if owner == 0 || (pid != 0 && pid != owner) {
			return 0
		}
		pid = owner
	}
	return pid
}

func (p *cursorStreamProbe) activity() StreamActivity {
	port := ApolloHTTPPort(ApolloInstallDir())
	state, _, err := probeStreamActivity(port)
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) || p.confirm == nil {
		p.owner = 0
		return state
	}
	// Verify that the same unique process owns the sockets on both sides
	// of the service query. Recheck the local owner before every repair.
	owners, ambiguous, readErr := apolloMediaOwners(port)
	pid := cursorOwner(owners, ambiguous, readErr)
	if pid == 0 {
		p.owner = 0
		return StreamUnknown
	}
	if p.owner == pid {
		return StreamActive
	}
	p.owner = 0
	confirmed := p.confirm()
	if len(confirmed) != len(owners) {
		return StreamUnknown
	}
	after, ambiguous, readErr := apolloMediaOwners(port)
	if cursorOwner(after, ambiguous, readErr) != pid || len(after) != len(owners) {
		return StreamUnknown
	}
	for _, n := range confirmed {
		if owners[n] != pid || after[n] != pid {
			return StreamUnknown
		}
		delete(owners, n)
	}
	p.owner = pid
	return StreamActive
}

func cursorDesktopReady() bool {
	lock, err := QueryCurrentSessionLock()
	return err == nil && lock.Known && !lock.Locked && canReadInputDesktop()
}

type cursorWorker struct {
	stream           cursorStreamProbe
	path, generation string
	managed          cursorRoles
	schedule         cursorSchedule
	idleSince        time.Time
	active, done     bool
}

// Only uninterrupted idle time counts towards fallback cleanup. A lost
// probe, a lock screen or a reconnect must never trigger a stale restore.
func (w *cursorWorker) observe(now time.Time, enabled, ready bool, activity StreamActivity) {
	w.active = enabled && ready && activity == StreamActive
	if activity != StreamIdle {
		w.idleSince = time.Time{}
	} else if w.idleSince.IsZero() {
		w.idleSince = now
	}
	// Apollo can invoke the state hook before its media sockets are bound.
	idle := !w.idleSince.IsZero() && now.Sub(w.idleSince) >= 3*time.Second
	w.done = (!enabled || idle) && (ready || w.managed == 0)
}

// Slow checks run once per second and again just before a repair. Never
// issue a dashboard IPC request on the 16/38ms path.
func (w *cursorWorker) check(now time.Time, repair bool) error {
	return withCursorLock(func() error {
		owned, err := ownsCursor(w.path, w.generation)
		if err != nil {
			return err
		}
		if !owned {
			w.done = true
			return nil
		}
		cfg, err := core.LoadPublicSettings(core.DefaultConfigPath())
		if err != nil {
			w.active = false
			w.idleSince = time.Time{}
			return nil
		}
		activity := w.stream.activity()
		w.observe(now, cfg.EnableSmallCursor, cursorDesktopReady(), activity)
		if w.done {
			return retireCursor(w.path, func() error {
				if w.managed != 0 {
					return restoreCursorScheme()
				}
				return nil
			})
		}
		if !w.active {
			return nil
		}
		if w.managed == 0 {
			w.managed, err = applyCursorRoles(allCursors)
			if err != nil {
				w.done = true
				return errors.Join(err, retireCursor(w.path, restoreCursorScheme))
			}
			initial := scanCursors(allCursors)
			w.schedule = cursorSchedule{pending: (initial.wrong|initial.unknown)&w.managed != 0}
		} else if repair {
			clean := repairCursorDrift(w.managed, scanCursors, applyCursorRoles)
			w.schedule.verified(time.Now(), clean)
		}
		return nil
	})
}

func RunCursorGuard(generation string, confirm func() []uint16) error {
	path, err := cursorGenerationPath()
	if err != nil {
		return err
	}
	defer cursorDPI()()
	w := cursorWorker{path: path, generation: generation, stream: cursorStreamProbe{confirm: confirm}}
	var checkAt time.Time
	for {
		now := time.Now()
		if !now.Before(checkAt) {
			if err := w.check(now, false); err != nil || w.done {
				return err
			}
			checkAt = now.Add(time.Second)
			if !w.active && w.managed == 0 {
				checkAt = now.Add(cursorBitmapPeriod)
			}
		}
		next := checkAt
		if w.active {
			s := &w.schedule
			if !now.Before(s.nextState) {
				suppressed, known := cursorTouchState()
				s.state(now, suppressed, known)
			}
			if !now.Before(s.nextBitmap) {
				scan := scanCursors(watchedCursors & w.managed)
				if s.bitmap(now, scan.wrong != 0) {
					if err := w.check(now, true); err != nil || w.done {
						return err
					}
				}
			}
			if s.nextState.Before(next) {
				next = s.nextState
			}
			if s.nextBitmap.Before(next) {
				next = s.nextBitmap
			}
		}
		time.Sleep(time.Until(next))
	}
}
