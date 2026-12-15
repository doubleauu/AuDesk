//go:build windows

// audesk-hook is a fast, zero-dependency native Win32 CLI invoked by Apollo's
// global_prep_cmd / global_state_cmd for small-cursor switching and auto-lock.
// It uses a Windows named mutex to serialize auto-lock generations (#38) and
// reads only non-secret settings.json in degraded mode (#35).
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"audesk/host/core"
	"audesk/host/ipc"
	"audesk/host/syswin"

	"golang.org/x/sys/windows"
)

const autoLockMutexName = `Local\AuDeskAutoLock-v1`

type lockState struct {
	Token     string `json:"token"`
	Mode      string `json:"mode"`
	CreatedAt int64  `json:"created_at"`
}

func main() {
	if len(os.Args) < 3 {
		os.Exit(0)
	}
	group, action := os.Args[1], os.Args[2]
	pipeName := os.Getenv("AUDESK_IPC_PIPE")
	if pipeName == "" {
		pipeName = ipc.DefaultPipeName
	}

	exitCode := 0
	switch group {
	case "_cursor_worker":
		if err := syswin.RunCursorGuard(action, ipc.NewClient(pipeName).CursorStreamPorts); err != nil {
			reportEvent(pipeName, "cursor_small", "guard failed: "+err.Error())
			exitCode = 1
		}
	case "cursor":
		handleCursor(pipeName, action)
	case "lock":
		if !handleLock(pipeName, action, loadEffectiveSettings(pipeName)) {
			exitCode = 1
		}
	case "_lock_worker":
		if len(os.Args) >= 5 {
			runLockWorker(pipeName, os.Args[2], os.Args[3], os.Args[4])
		}
	}
	os.Exit(exitCode)
}

func loadEffectiveSettings(pipeName string) core.PublicConfig {
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	if st, err := ipc.NewClient(pipeName).GetStatus(ctx); err == nil {
		return st.Agent.Config
	}
	// Never reads credentials.json — reads only non-secret settings.json (#35).
	pub, _ := core.LoadPublicSettings(core.DefaultConfigPath())
	return pub
}

func reportEvent(pipeName, event, msg string) {
	ctx, cancel := context.WithTimeout(context.Background(), 350*time.Millisecond)
	defer cancel()
	_ = ipc.NewClient(pipeName).ReportHookEvent(ctx, event, msg)
}

func handleCursor(pipeName, action string) {
	switch action {
	case "small":
		exe, err := os.Executable()
		if err == nil {
			err = syswin.StartCursorGuard(exe, nil)
		}
		if err != nil {
			reportEvent(pipeName, "cursor_small", "error: "+err.Error())
		} else {
			reportEvent(pipeName, "cursor_small", "processed stream cursor settings")
		}
	case "restore":
		if err := syswin.RestoreCursor(); err != nil {
			reportEvent(pipeName, "cursor_restore", "error: "+err.Error())
		} else {
			reportEvent(pipeName, "cursor_restore", "system cursor scheme restored")
		}
	}
}

func lockStatePath() string {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "AuDeskHost", "autolock-state.json")
}

// withLockMutex serializes lock-state mutations across processes on a pinned OS thread
// (required because Windows Mutex ownership is thread-affine, #38). Never falls back to lockless execution.
func withLockMutex(fn func()) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	namePtr, err := windows.UTF16PtrFromString(autoLockMutexName)
	if err != nil {
		return fmt.Errorf("mutex name: %w", err)
	}
	handle, err := windows.CreateMutex(nil, false, namePtr)
	if handle == 0 {
		return fmt.Errorf("CreateMutex: %w", err)
	}
	defer windows.CloseHandle(handle)

	waitRes, err := windows.WaitForSingleObject(handle, 3000)
	if err != nil || (waitRes != windows.WAIT_OBJECT_0 && waitRes != uint32(windows.WAIT_ABANDONED)) {
		return fmt.Errorf("WaitForSingleObject failed (res=%d err=%v)", waitRes, err)
	}
	defer windows.ReleaseMutex(handle)
	fn()
	return nil
}

func writeLockStateLocked(st lockState) {
	p := lockStatePath()
	_ = os.MkdirAll(filepath.Dir(p), 0700)
	raw, _ := json.Marshal(st)
	tmp := p + ".tmp"
	if os.WriteFile(tmp, raw, 0600) == nil {
		_ = os.Rename(tmp, p)
	}
}

func readLockStateLocked() lockState {
	raw, err := os.ReadFile(lockStatePath())
	if err != nil {
		return lockState{}
	}
	var st lockState
	_ = json.Unmarshal(raw, &st)
	return st
}

func handleLock(pipeName, action string, cfg core.PublicConfig) bool {
	switch action {
	case "cancel":
		if err := withLockMutex(func() {
			writeLockStateLocked(lockState{})
		}); err != nil {
			reportEvent(pipeName, "lock_cancel", "error: "+err.Error())
			return false
		}
		reportEvent(pipeName, "lock_cancel", "cancelled pending auto-lock")
		return true
	case "pause", "end":
		if !cfg.EnableAutoLock {
			reportEvent(pipeName, "lock_"+action, "skipped (disabled)")
			return true
		}
		token := fmt.Sprintf("%d-%d", time.Now().UnixNano(), os.Getpid())
		if err := withLockMutex(func() {
			writeLockStateLocked(lockState{Token: token, Mode: action, CreatedAt: time.Now().Unix()})
		}); err != nil {
			reportEvent(pipeName, "lock_"+action, "error: "+err.Error())
			return false
		}
		delay := cfg.AutoLockDelaySec
		if delay < 0 {
			delay = core.DefaultAutoLockDelay
		}
		exe, err := os.Executable()
		if err != nil {
			return false
		}
		cmd := exec.Command(exe, "_lock_worker", token, action, fmt.Sprintf("%d", delay))
		cmd.SysProcAttr = &syscall.SysProcAttr{
			HideWindow:    true,
			CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP | 0x00000008, // DETACHED_PROCESS
		}
		if err := cmd.Start(); err == nil {
			reportEvent(pipeName, "lock_"+action, fmt.Sprintf("scheduled lock in %ds", delay))
			return true
		}
		return false
	}
	return true
}

func runLockWorker(pipeName, token, mode, delayStr string) {
	var delaySec int
	_, _ = fmt.Sscanf(delayStr, "%d", &delaySec)
	if delaySec < 0 || delaySec > 300 {
		delaySec = core.DefaultAutoLockDelay
	}
	if delaySec > 0 {
		time.Sleep(time.Duration(delaySec) * time.Second)
	}

	var outcome string
	if err := withLockMutex(func() {
		cur := readLockStateLocked()
		if cur.Token != token {
			return // Cancelled or superseded by a newer generation (#38).
		}
		if state, _, _ := syswin.ProbeStreamActivity(); state != syswin.StreamIdle {
			outcome = "skipped: Apollo stream state=" + string(state)
			return
		}
		if info, err := syswin.QueryCurrentSessionLock(); err == nil && info.Known && info.Locked {
			outcome = "skipped: desktop already locked"
			writeLockStateLocked(lockState{})
			return
		}
		if err := syswin.LockWorkStation(); err != nil {
			outcome = "LockWorkStation error: " + err.Error()
			return
		}
		// Still holding mutex + matching token -> clear atomically without clobbering newer generations!
		writeLockStateLocked(lockState{})
		outcome = "desktop locked"
	}); err != nil {
		outcome = "mutex error: " + err.Error()
	}
	if outcome != "" {
		reportEvent(pipeName, "lock_"+mode, outcome)
	}
}
