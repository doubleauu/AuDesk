package main

import (
	"runtime/debug"
	"slices"
	"testing"

	"audesk/server/store"
)

func TestResolveRevision(t *testing.T) {
	info := &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "source-revision"}}}
	if got := resolveRevision("image-revision", info); got != "image-revision" {
		t.Errorf("linked revision = %q", got)
	}
	if got := resolveRevision("", info); got != "source-revision" {
		t.Errorf("VCS revision = %q", got)
	}
	if got := resolveRevision("", nil); got != "dev" {
		t.Errorf("default revision = %q", got)
	}
}

func TestReservePublicHTTPSPort(t *testing.T) {
	for _, tc := range []struct {
		origin string
		http3  bool
		tcp    []int
		udp    []int
	}{
		{"https://203.0.113.10", true, []int{80, 443}, []int{443}},
		{"https://[2001:db8::1]:443", true, []int{80, 443}, []int{443}},
		{"https://203.0.113.10:8443", true, []int{80, 443, 8443}, []int{443, 8443}},
		{"https://[2001:db8::1]:8443", false, []int{80, 443, 8443}, []int{443}},
	} {
		t.Run(tc.origin, func(t *testing.T) {
			ports := store.ReservedPorts{TCP: []int{80, 443}, UDP: []int{443}}
			reservePublicHTTPSPort(&ports, tc.origin, tc.http3)
			if !slices.Equal(ports.TCP, tc.tcp) || !slices.Equal(ports.UDP, tc.udp) {
				t.Fatalf("reserved ports = %+v", ports)
			}
		})
	}
}
