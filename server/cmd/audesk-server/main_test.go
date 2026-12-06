package main

import (
	"runtime/debug"
	"slices"
	"testing"

	"audesk/server/store"
)

func TestP2PSTUNFromEnv(t *testing.T) {
	for _, tc := range []struct {
		name, enabled, configured string
		want                      []string
		wantError                 bool
	}{
		{name: "default", want: []string{"stun:stun.cloudflare.com:3478", "stun:global.stun.twilio.com:3478"}},
		{name: "custom", configured: "stun:a.example:3478,stun:b.example:3478",
			want: []string{"stun:a.example:3478", "stun:b.example:3478"}},
		{name: "disabled", enabled: "0", configured: "invalid"},
		{name: "invalid", configured: "stun:a.example:3478", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AUDESK_P2P", tc.enabled)
			t.Setenv("AUDESK_P2P_STUN", tc.configured)
			got, err := p2pSTUNFromEnv()
			if (err != nil) != tc.wantError || !slices.Equal(got, tc.want) {
				t.Fatalf("STUN configuration = %v, %v; want %v, error=%t", got, err, tc.want, tc.wantError)
			}
		})
	}
}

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
