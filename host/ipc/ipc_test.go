//go:build windows

package ipc

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"audesk/host/core"
	"audesk/protocol"
)

func TestNamedPipeIPCRoundTrip(t *testing.T) {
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
	pipeName := `\\.\pipe\audesk-host-ipc-test-` + suffix
	srv, err := StartServer(pipeName, agent)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	cli := NewClient(pipeName)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	st, err := cli.GetStatus(ctx)
	if err != nil {
		t.Fatalf("GetStatus failed: %v", err)
	}
	if st.PipeName != pipeName || !st.Agent.SandboxMode {
		t.Fatalf("unexpected status: %+v", st)
	}

	pub, err := cli.UpdateSettings(ctx, SettingsPayload{
		WlanAlias:         "WLAN",
		EnableSmallCursor: false,
		EnableAutoLock:    true,
		AutoLockDelaySec:  7,
	})
	if err != nil {
		t.Fatalf("UpdateSettings failed: %v", err)
	}
	if pub.EnableSmallCursor || !pub.EnableAutoLock || pub.AutoLockDelaySec != 7 {
		t.Fatalf("unexpected updated settings: %+v", pub)
	}

	if err := cli.ReportHookEvent(ctx, "cursor_small", "16px applied"); err != nil {
		t.Fatalf("ReportHookEvent failed: %v", err)
	}
	logs, err := cli.GetLogs(ctx)
	if err != nil || len(logs) == 0 {
		t.Fatalf("GetLogs failed: err=%v count=%d", err, len(logs))
	}
}
