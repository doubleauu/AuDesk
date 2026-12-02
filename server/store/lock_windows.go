//go:build windows

package store

import (
	"fmt"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

func acquireDirLock(dataDir string) (*os.File, error) {
	lockPath := filepath.Join(dataDir, "state.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("open state lock: %w", err)
	}
	var ol windows.Overlapped
	if err := windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &ol,
	); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("data directory is locked by another audesk-server instance: %w", err)
	}
	_ = unsafe.Sizeof(ol)
	return f, nil
}

func releaseDirLock(f *os.File) {
	if f == nil {
		return
	}
	var ol windows.Overlapped
	_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
	_ = f.Close()
}

func syncDir(_ string) error {
	return nil
}
