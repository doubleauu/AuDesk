//go:build windows

package ipc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"audesk/host/core"
	"audesk/host/syswin"
	"audesk/host/wg"
	"audesk/protocol"
)

func TestDeviceSyncKeepsVPSAuthorizationSeparate(t *testing.T) {
	auth := []protocol.ClientSummary{
		{ClientCertSHA256: "AA", DeviceName: "VPS name", PairedAt: 1, Stream: &protocol.ClientStreamReport{Route: "direct"}},
		{ClientCertSHA256: "cc", DeviceName: "VPS only"},
	}
	pairs := []syswin.ApolloPairing{
		{Fingerprint: "aa", Name: "Apollo remark"},
		{Fingerprint: "bb", Name: "Direct client"},
		{Fingerprint: "bb", Name: ""},
	}
	rows := mergeDevices(auth, pairs, "ready", "ready")
	if len(rows) != 3 {
		t.Fatalf("expected 3 distinct devices, got %d", len(rows))
	}
	if row := rows[0]; row.DeviceName != "Apollo remark" || row.ApolloPairing != "paired" || row.VPSAuthorization != "authorized" || row.Stream == nil {
		t.Fatalf("matched row lost its remark, authorization or telemetry: %+v", row)
	}
	if row := rows[1]; row.DeviceName != "Direct client" || row.VPSAuthorization != "none" || row.ApolloPairing != "paired" {
		t.Fatalf("direct client is not correctly marked: %+v", row)
	}
	if row := rows[2]; row.DeviceName != "VPS only" || row.ApolloPairing != "unpaired" || row.VPSAuthorization != "authorized" {
		t.Fatalf("VPS-only row changed: %+v", row)
	}
	offline := mergeDevices(nil, pairs, "ready", "unavailable")
	if len(offline) != 2 || offline[0].VPSAuthorization != "unknown" {
		t.Fatal("VPS failure should keep local records and mark authorization unknown")
	}
	if row := mergeDevices(nil, pairs, "ready", "not_enrolled")[0]; row.VPSAuthorization != "none" {
		t.Fatal("local pairing on an unenrolled host acquired VPS authorization")
	}
	if row := mergeDevices(auth, nil, "unavailable", "ready")[0]; row.ApolloPairing != "unknown" {
		t.Fatal("unreadable Apollo state was reported as an absent pairing")
	}
}

func TestPendingApolloRestartIsReusedAndCancellable(t *testing.T) {
	temp := t.TempDir()
	agent, err := core.NewAgent(core.AgentOptions{
		ConfigPath: filepath.Join(temp, "config.json"), TunnelManager: wg.NewDryRun(temp),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer agent.Stop()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := &Server{agent: agent, restart: RestartStatus{ID: 7, State: "waiting"}, cancelRestart: cancel}

	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/actions/restart-apollo", strings.NewReader(`{"wait_idle":true}`))
	server.handleRestartApollo(response, request)
	var job RestartStatus
	if response.Code != http.StatusAccepted || json.NewDecoder(response.Body).Decode(&job) != nil || job.ID != 7 {
		t.Fatalf("duplicate request did not reuse the waiting job: status %d, job %+v", response.Code, job)
	}
	if !server.cancelPendingRestart() || ctx.Err() != context.Canceled || server.restartSnapshot().State != "cancelled" {
		t.Fatal("waiting job was not cancelled")
	}
	server.restart.State = "running"
	if server.cancelPendingRestart() {
		t.Fatal("running restart was cancelled instead of completing")
	}
}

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
