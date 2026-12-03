//go:build windows

package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image/png"
	"net/http"
	"net/http/httptest"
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

func TestGeneratePairQRWithIPHTTPS(t *testing.T) {
	const hostID = "0123456789abcdef"
	const token = "test-only-local-host-token"
	for _, origin := range []string{
		"https://203.0.113.10", "https://203.0.113.10:8443",
		"https://[2001:db8::1]", "https://[2001:db8::1]:8443",
	} {
		t.Run(origin, func(t *testing.T) {
			code := strings.Repeat("a", 32)
			pairURI, err := protocol.FormatPairURI(protocol.PairURI{ServerURL: origin, HostID: hostID,
				ApolloCertSHA256: strings.Repeat("ab", 32), PairCode: code})
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/api/v2/hosts/"+hostID+"/pair-codes" {
					http.NotFound(w, r)
					return
				}
				_ = json.NewEncoder(w).Encode(protocol.CreatePairCodeResponse{PairCode: code, PairURI: pairURI})
			}))
			defer server.Close()
			path := filepath.Join(t.TempDir(), "settings.json")
			if err := core.SaveConfig(path, core.HostConfig{ServerURL: server.URL, HostID: hostID, HostToken: token}); err != nil {
				t.Fatal(err)
			}
			agent, err := core.NewAgent(core.AgentOptions{ConfigPath: path, SandboxMode: true, AllowHTTPForTest: true})
			if err != nil {
				t.Fatal(err)
			}
			defer agent.Stop()
			suffix, err := protocol.RandomHex(6)
			if err != nil {
				t.Fatal(err)
			}
			pipe := `\\.\pipe\audesk-ui-test-` + suffix
			ipcServer, err := ipc.StartServer(pipe, agent)
			if err != nil {
				t.Fatal(err)
			}
			defer ipcServer.Close()
			result, err := NewApp(pipe).GeneratePairQR(60)
			if err != nil || result.PairURI != pairURI {
				t.Fatalf("QR did not preserve the pair URI: %v", err)
			}
			encoded, ok := strings.CutPrefix(result.QRDataURL, "data:image/png;base64,")
			data, err := base64.StdEncoding.DecodeString(encoded)
			if !ok || err != nil {
				t.Fatal("invalid QR data URL")
			}
			if image, err := png.Decode(bytes.NewReader(data)); err != nil || image.Bounds().Dx() != 256 {
				t.Fatalf("invalid QR PNG: %v", err)
			}
		})
	}
}
