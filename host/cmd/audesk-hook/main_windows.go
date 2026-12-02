//go:build windows

// audesk-hook is a fast, zero-dependency native Win32 CLI invoked by Apollo's
// global_prep_cmd / global_state_cmd for small-cursor switching and auto-lock.
// It replaces PowerShell and Python hook scripts and never blocks stream start.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"audesk/host/core"
	"audesk/host/ipc"
	"audesk/host/syswin"
)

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

	cfg := loadEffectiveSettings(pipeName)
	switch group {
	case "cursor":
		handleCursor(pipeName, action, cfg)
	case "lock":
		handleLock(pipeName, action, cfg)
	case "_lock_worker":
		// Detached delayed lock worker: audesk-hook _lock_worker <token> <mode> <delaySec>
		if len(os.Args) >= 5 {
			runLockWorker(pipeName, os.Args[2], os.Args[3], os.Args[4])
		}
	}
	os.Exit(0) // Cosmetic/hook failures must never abort an Apollo stream.
}

func loadEffectiveSettings(pipeName string) core.PublicConfig {
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	if st, err := ipc.NewClient(pipeName).GetStatus(ctx); err == nil {
		return st.Agent.Config
	}
	cfg, _ := core.LoadConfig(core.DefaultConfigPath())
	return cfg.Public()
}

func reportEvent(pipeName, event, msg string) {
	ctx, cancel := context.WithTimeout(context.Background(), 350*time.Millisecond)
	defer cancel()
	_ = ipc.NewClient(pipeName).ReportHookEvent(ctx, event, msg)
}

func handleCursor(pipeName, action string, cfg core.PublicConfig) {
	switch action {
	case "small":
		if !cfg.EnableSmallCursor {
			reportEvent(pipeName, "cursor_small", "skipped (disabled in settings)")
			return
		}
		if err := syswin.ApplySmallCursor(); err != nil {
			reportEvent(pipeName, "cursor_small", "error: "+err.Error())
		} else {
			reportEvent(pipeName, "cursor_small", "16px DPI-aware cursor applied")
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

func writeLockState(st lockState) {
	p := lockStatePath()
	_ = os.MkdirAll(filepath.Dir(p), 0700)
	raw, _ := json.Marshal(st)
	_ = os.WriteFile(p, raw, 0600)
}

func readLockState() lockState {
	raw, err := os.ReadFile(lockStatePath())
	if err != nil {
		return lockState{}
	}
	var st lockState
	_ = json.Unmarshal(raw, &st)
	return st
}

func handleLock(pipeName, action string, cfg core.PublicConfig) {
	switch action {
	case "cancel":
		writeLockState(lockState{})
		reportEvent(pipeName, "lock_cancel", "cancelled pending auto-lock")
	case "pause", "end":
		if !cfg.EnableAutoLock {
			reportEvent(pipeName, "lock_"+action, "skipped (disabled in settings)")
			return
		}
		token := fmt.Sprintf("%d", time.Now().UnixNano())
		writeLockState(lockState{Token: token, Mode: action, CreatedAt: time.Now().Unix()})
		delay := cfg.AutoLockDelaySec
		if delay < 0 {
			delay = core.DefaultAutoLockDelay
		}
		exe, err := os.Executable()
		if err != nil {
			return
		}
		cmd := exec.Command(exe, "_lock_worker", token, action, fmt.Sprintf("%d", delay))
		cmd.SysProcAttr = &syscall.SysProcAttr{
			HideWindow:    true,
			CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP | 0x00000008, // DETACHED_PROCESS
		}
		if err := cmd.Start(); err == nil {
			reportEvent(pipeName, "lock_"+action, fmt.Sprintf("scheduled lock in %ds", delay))
		}
	}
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
	// Abort if cancelled or superseded by a newer event.
	cur := readLockState()
	if cur.Token != token {
		return
	}
	if ports, err := syswin.ActiveStreamUDPPorts(); err == nil && len(ports) > 0 {
		reportEvent(pipeName, "lock_"+mode, "skipped: active Apollo stream detected")
		return
	}
	if info, err := syswin.QueryCurrentSessionLock(); err == nil && info.Locked {
		reportEvent(pipeName, "lock_"+mode, "skipped: desktop already locked")
		return
	}
	if err := syswin.LockWorkStation(); err != nil {
		reportEvent(pipeName, "lock_"+mode, "LockWorkStation error: "+err.Error())
		return
	}
	writeLockState(lockState{})
	reportEvent(pipeName, "lock_"+mode, "desktop locked")
}
