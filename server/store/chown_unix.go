//go:build unix

package store

import (
	"os"
	"syscall"
)

func matchDirOwnership(dir, target string) {
	info, err := os.Stat(dir)
	if err != nil {
		return
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	_ = os.Chown(target, int(st.Uid), int(st.Gid))
}
