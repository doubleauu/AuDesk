//go:build !unix

package ops

import (
	"errors"
	"os"
	"sync"
)

var (
	winLockMu   sync.Mutex
	winLockHeld = map[string]bool{}
)

func matchGroupReadable(_, _ string) {}

type winLockHandle struct{ path string }

func acquireOpsLock(path string) (*winLockHandle, error) {
	winLockMu.Lock()
	defer winLockMu.Unlock()
	if winLockHeld[path] {
		return nil, errors.New("another ops task is already running")
	}
	winLockHeld[path] = true
	return &winLockHandle{path: path}, nil
}

func releaseOpsLock(h *winLockHandle) {
	if h == nil {
		return
	}
	winLockMu.Lock()
	delete(winLockHeld, h.path)
	winLockMu.Unlock()
	_ = os.Remove(h.path)
}

func isOpsLockHeld(path string) bool {
	winLockMu.Lock()
	defer winLockMu.Unlock()
	return winLockHeld[path]
}
