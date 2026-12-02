//go:build windows

package main

import (
	"path/filepath"
	"strings"
	"testing"

	"audesk/host/core"
	"audesk/host/ipc"
	"audesk/protocol"
)

func TestAppDashboardAndDegradedMode(t *testing.T) {
	// 1. Degraded mode (service pipe absent) still returns local read-only Apollo status cleanly.
	appOffline := NewApp(`\\.\pipe\audesk-nonexistent-test-pipe`)
	degraded := appOffline.GetDashboard()
	if degraded.ServiceConnected {
		t.Fatal("expected ServiceConnected=false for absent pipe")
	}
	if degraded.Status.Apollo.WebUIURL == "" {
		t.Fatal("expected local Apollo status populated in degraded mode")
	}

	// 2. Connected mode against sandbox Named Pipe service.
	tmp := t.TempDir()
	agent, err := core.NewAgent(core.AgentOptions{
		ConfigPath:   filepath.Join(tmp, "config.json"),
		LogPath:      filepath.Join(tmp, "host.log"),
		LANProbePort: 0,
		SandboxMode:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	agent.Start()
	defer agent.Stop()

	suffix, _ := protocol.RandomHex(6)
	pipe := `\\.\pipe\audesk-ui-test-` + suffix
	srv, err := ipc.StartServer(pipe, agent)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	app := NewApp(pipe)
	dash := app.GetDashboard()
	if !dash.ServiceConnected || !dash.Status.Agent.SandboxMode {
		t.Fatalf("expected connected sandbox dashboard, got %+v", dash)
	}
	cfg, err := app.SaveSettings("WLAN", true, false, 10)
	if err != nil || !cfg.EnableSmallCursor || cfg.EnableAutoLock || cfg.AutoLockDelaySec != 10 {
		t.Fatalf("SaveSettings mismatch: err=%v cfg=%+v", err, cfg)
	}
	if !strings.HasPrefix(dash.Status.PipeName, `\\.\pipe\audesk-ui-test-`) {
		t.Fatalf("unexpected pipe name: %q", dash.Status.PipeName)
	}
}
