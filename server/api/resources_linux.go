package api

import (
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

type cpuTimes struct{ total, idle uint64 }

func usage(total, free uint64) *float64 {
	if total == 0 || free > total {
		return nil
	}
	x := 100 * float64(total-free) / float64(total)
	return &x
}

func readResources(dir string, prev *cpuTimes) resources {
	var r resources
	if raw, err := os.ReadFile("/proc/stat"); err == nil {
		var user, nice, sys, idle, wait, irq, soft, steal uint64
		if n, _ := fmt.Sscanf(string(raw), "cpu %d %d %d %d %d %d %d %d", &user, &nice, &sys, &idle, &wait, &irq, &soft, &steal); n == 8 {
			cur := cpuTimes{user + nice + sys + idle + wait + irq + soft + steal, idle + wait}
			if prev.total > 0 && cur.total >= prev.total && cur.idle >= prev.idle {
				r.CPU = usage(cur.total-prev.total, cur.idle-prev.idle)
			}
			*prev = cur
		}
	}
	if raw, err := os.ReadFile("/proc/meminfo"); err == nil {
		var total, avail uint64
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(line, "MemTotal:") {
				fmt.Sscanf(line, "MemTotal: %d", &total)
			}
			if strings.HasPrefix(line, "MemAvailable:") {
				if _, err := fmt.Sscanf(line, "MemAvailable: %d", &avail); err == nil {
					r.Memory = usage(total, avail)
				}
				break
			}
		}
	}
	var fs unix.Statfs_t
	if unix.Statfs(dir, &fs) == nil {
		// Match df by excluding blocks reserved for privileged users.
		if fs.Blocks >= fs.Bfree {
			r.Disk = usage(uint64(fs.Blocks-fs.Bfree)+uint64(fs.Bavail), uint64(fs.Bavail))
		}
	}
	return r
}
