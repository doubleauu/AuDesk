package api

import "testing"

func TestLinuxResources(t *testing.T) {
	if usage(0, 0) != nil || usage(10, 11) != nil || *usage(100, 25) != 75 {
		t.Fatal("bad resource fraction")
	}
	var prev cpuTimes
	dir := t.TempDir()
	first := readResources(dir, &prev)
	if first.CPU != nil || first.Memory == nil || first.Disk == nil {
		t.Fatal("expected CPU baseline, memory and disk")
	}
	if *first.Memory < 0 || *first.Memory > 100 || *first.Disk < 0 || *first.Disk > 100 {
		t.Fatal("invalid usage")
	}
	if bad := readResources(dir+"/missing", &prev); bad.Disk != nil {
		t.Fatal("missing disk reported as healthy")
	}
}
