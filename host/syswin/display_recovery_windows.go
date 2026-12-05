//go:build windows

package syswin

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32Display             = windows.NewLazySystemDLL("user32.dll")
	getDisplayConfigSizes     = user32Display.NewProc("GetDisplayConfigBufferSizes")
	queryDisplayConfiguration = user32Display.NewProc("QueryDisplayConfig")
)

const (
	activeDisplayPaths   = 2
	databaseDisplayPaths = 4
	internalTopology     = 1
)

type displayTarget struct {
	Adapter uint64
	ID      uint32
}

// DISPLAYCONFIG_PATH_INFO has a 20-byte source and a 48-byte target.
// LUIDs are represented as two DWORDs to preserve Windows' four-byte alignment.
type displayPath struct {
	Source [5]uint32
	Target [12]uint32
	Flags  uint32
}

func (p displayPath) displayTarget() displayTarget {
	return displayTarget{Adapter: uint64(p.Target[0]) | uint64(p.Target[1])<<32, ID: p.Target[2]}
}

func windowsDisplayPaths(flags uintptr, topology *uint32) ([]displayPath, error) {
	for range 3 {
		var numPaths, numModes uint32
		result, _, _ := getDisplayConfigSizes.Call(flags, uintptr(unsafe.Pointer(&numPaths)), uintptr(unsafe.Pointer(&numModes)))
		if result != 0 {
			return nil, syscall.Errno(result)
		}
		if numPaths == 0 || numModes == 0 || numPaths > 4096 || numModes > 8192 {
			return nil, errors.New("Windows did not report a usable display layout")
		}
		paths := make([]displayPath, numPaths)
		modes := make([][16]uint32, numModes)
		result, _, _ = queryDisplayConfiguration.Call(flags,
			uintptr(unsafe.Pointer(&numPaths)), uintptr(unsafe.Pointer(&paths[0])),
			uintptr(unsafe.Pointer(&numModes)), uintptr(unsafe.Pointer(&modes[0])),
			uintptr(unsafe.Pointer(topology)))
		if result == 0 {
			return paths[:numPaths], nil
		}
		if result != uintptr(windows.ERROR_INSUFFICIENT_BUFFER) {
			return nil, syscall.Errno(result)
		}
	}
	return nil, errors.New("Windows display layout kept changing")
}

func internalLayoutActive() bool {
	var topology uint32
	selected, err := windowsDisplayPaths(databaseDisplayPaths, &topology)
	if err != nil || topology != internalTopology || len(selected) == 0 {
		return false
	}
	live, err := windowsDisplayPaths(activeDisplayPaths, nil)
	if err != nil || len(live) != len(selected) {
		return false
	}
	targets := make(map[displayTarget]bool, len(selected))
	for _, path := range selected {
		targets[path.displayTarget()] = true
	}
	for _, path := range live {
		if !targets[path.displayTarget()] {
			return false
		}
	}
	return true
}

// SwitchToInternalDisplay must run in the interactive desktop session.
func SwitchToInternalDisplay(ctx context.Context) error {
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(system, "DisplaySwitch.exe"), "/internal")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if err := cmd.Run(); err != nil {
		return err
	}
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		if internalLayoutActive() {
			return nil
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return errors.New("Windows did not confirm the PC-screen-only layout")
		}
	}
}
