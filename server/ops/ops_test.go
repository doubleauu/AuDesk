package ops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"audesk/server/version"
)

func TestDeployEnvParseMergeAndArgs(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, "deploy.env")
	raw := `HTTPS_MODE=proxy
PUBLIC_URL=https://remote.example.com:8443
HTTP_PORT=18081
MIRROR=cnb
IPV4=203.0.113.10
IPV6=none
WG_CIDR=10.78.0.1/16
WG_PORT=3479
RELEASE_REPO=doubleauu/AuDesk
CNB_REPO=doubleauu/AuDesk
`
	if err := os.WriteFile(envPath, []byte(raw), 0640); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadDeployEnv(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HTTPSMode != "proxy" || cfg.HTTPPort != 18081 || cfg.WGPort != 3479 || cfg.IPv6 != "none" {
		t.Fatalf("unexpected parsed deploy env: %+v", cfg)
	}

	// Reject switching HTTPS mode or changing HTTP port in proxy mode via Web UI.
	if _, err := MergeEditableDeployConfig(cfg, DeployConfig{
		HTTPSMode: "caddy", PublicURL: "https://new.example.com", HTTPPort: 18081, IPv4: "203.0.113.10", IPv6: "none",
	}); err == nil {
		t.Fatal("expected error switching HTTPS mode in MergeEditableDeployConfig")
	}
	if _, err := MergeEditableDeployConfig(cfg, DeployConfig{
		HTTPSMode: "proxy", PublicURL: "https://new.example.com", HTTPPort: 18082, IPv4: "203.0.113.10", IPv6: "none",
	}); err == nil {
		t.Fatal("expected error changing HTTP port in proxy mode")
	}

	// Merging editable config preserves WG_CIDR, WG_PORT, ReleaseRepo, and CNBRepo even if input tries to change them.
	merged, err := MergeEditableDeployConfig(cfg, DeployConfig{
		HTTPSMode:   "proxy",
		PublicURL:   "https://new.example.com",
		HTTPPort:    18081,
		Mirror:      "auto",
		IPv4:        "203.0.113.10",
		IPv6:        "2001:db8::10",
		BindIPv6:    "2001:db8::10",
		WGCIDR:      "10.99.0.1/16",
		WGPort:      9999,
		ReleaseRepo: "evil/fork",
		CNBRepo:     "evil/fork",
	})
	if err != nil {
		t.Fatal(err)
	}
	if merged.WGCIDR != "10.78.0.1/16" || merged.WGPort != 3479 || merged.ReleaseRepo != "doubleauu/AuDesk" || merged.CNBRepo != "doubleauu/AuDesk" {
		t.Fatalf("WG and repo settings should remain preserved: %+v", merged)
	}

	args := BuildDeployArgs(merged, "/tmp/audesk-server", strings.Repeat("a", 64))
	if slices.Contains(args, "--https-port") || slices.Contains(args, "--ip-https") {
		t.Fatalf("proxy mode must not pass caddy-only flags: %v", args)
	}
	if !slices.Contains(args, "--bind-ipv6") || !slices.Contains(args, "2001:db8::10") {
		t.Fatalf("expected bind-ipv6 in args: %v", args)
	}
}

func TestReleaseCheckDownloadAndOpsRunner(t *testing.T) {
	payload := []byte("fake-audesk-server-binary-v9.0.7")
	sum := sha256.Sum256(payload)
	sumHex := hex.EncodeToString(sum[:])

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cnb/latest":
			http.Redirect(w, r, srv.URL+"/cnb/tag/v9.0.7", http.StatusFound)
		case "/gh-api-latest":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"tag_name":"v9.0.7","draft":false,"prerelease":false}`))
		case "/cnb/download/v9.0.7/SHA256SUMS.txt", "/gh/download/v9.0.7/SHA256SUMS.txt":
			_, _ = fmt.Fprintf(w, "%s  audesk-server-linux-amd64\n", sumHex)
		case "/cnb/download/v9.0.7/audesk-server-linux-amd64":
			_, _ = w.Write([]byte("corrupted-bytes"))
		case "/gh/download/v9.0.7/audesk-server-linux-amd64":
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	rc := NewReleaseClient()
	rc.CNBBaseURL = srv.URL + "/cnb"
	rc.GitHubBaseURL = srv.URL + "/gh"
	rc.GitHubAPIURL = srv.URL + "/gh-api-latest"

	info, err := rc.CheckUpdate(context.Background(), "0.2.6", "cnb", DefaultReleaseRepo, DefaultCNBRepo)
	if err != nil {
		t.Fatalf("CheckUpdate failed: %v", err)
	}
	if !info.Available || info.Tag != "v9.0.7" || info.SHA256 != sumHex {
		t.Fatalf("unexpected UpdateInfo: %+v", info)
	}

	// Test full ops enqueue + RunPending (CNB corrupt binary falls back to GitHub verified binary!).
	dir := t.TempDir()
	envPath := filepath.Join(dir, "deploy.env")
	unitPath := filepath.Join(dir, "audesk-ops.path")
	if err := os.WriteFile(envPath, []byte("HTTPS_MODE=caddy\nPUBLIC_URL=https://203.0.113.10\nHTTP_PORT=8080\nMIRROR=cnb\nIPV4=203.0.113.10\nIPV6=none\nWG_CIDR=10.78.0.1/16\nWG_PORT=51820\n"), 0640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unitPath, []byte("[Path]\n"), 0644); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(dir, envPath, unitPath, DeployConfig{})
	mgr.Release = rc
	if !mgr.Available() {
		t.Fatal("expected ops manager available")
	}

	queued, err := mgr.EnqueueUpgrade(info.Tag, "cnb")
	if err != nil || queued.State != "pending" {
		t.Fatalf("EnqueueUpgrade failed: err=%v status=%+v", err, queued)
	}

	// Reject duplicate enqueue while pending.
	if _, err := mgr.EnqueueUpgrade("v9.0.7", "cnb"); err == nil {
		t.Fatal("expected duplicate enqueue rejected")
	}

	var capturedBashArgs []string
	var extractedInvoked bool
	err = RunPending(context.Background(), RunnerConfig{
		DataDir:        dir,
		DeployEnvPath:  envPath,
		Release:        rc,
		FallbackScript: []byte("#!/usr/bin/env bash\necho fallback\n"),
		ExecCommand: func(ctx context.Context, name string, args ...string) *exec.Cmd {
			if len(args) == 1 && args[0] == "-print-deploy-script" {
				extractedInvoked = true
				return exec.CommandContext(ctx, os.Args[0], "-test.run=TestOpsHelperProcess", "--", "print-script")
			}
			if name == "bash" {
				capturedBashArgs = append([]string(nil), args...)
				return exec.CommandContext(ctx, os.Args[0], "-test.run=TestOpsHelperProcess", "--", "run-deploy")
			}
			return exec.CommandContext(ctx, name, args...)
		},
	})
	if err != nil {
		t.Fatalf("RunPending failed: %v", err)
	}
	if !extractedInvoked {
		t.Fatal("expected -print-deploy-script to be called on downloaded binary")
	}
	if !slices.Contains(capturedBashArgs, "--server-sha256") || !slices.Contains(capturedBashArgs, sumHex) {
		t.Fatalf("expected verified sha256 in deploy args: %v", capturedBashArgs)
	}

	final := mgr.Status()
	if final.State != "succeeded" || final.TargetTag != "v9.0.7" || strings.Contains(final.LogTail, "mock-deploy-ok") || strings.Contains(final.LogTail, "--public-url") || !strings.Contains(final.LogTail, "completed successfully") {
		t.Fatalf("unexpected final status: %+v", final)
	}

	// Refuse upgrading to a legacy binary that does not export deploy-vps.sh.
	if _, err := mgr.EnqueueUpgrade("v9.0.7", "cnb"); err != nil {
		t.Fatalf("enqueue legacy check failed: %v", err)
	}
	bashRan := false
	err = RunPending(context.Background(), RunnerConfig{
		DataDir:        dir,
		DeployEnvPath:  envPath,
		Release:        rc,
		FallbackScript: []byte("#!/usr/bin/env bash\necho fallback\n"),
		ExecCommand: func(ctx context.Context, name string, args ...string) *exec.Cmd {
			if len(args) == 1 && args[0] == "-print-deploy-script" {
				return exec.CommandContext(ctx, os.Args[0], "-test.run=TestOpsHelperProcess", "--", "legacy-fail")
			}
			if name == "bash" {
				bashRan = true
			}
			return exec.CommandContext(ctx, name, args...)
		},
	})
	if err == nil || bashRan {
		t.Fatalf("expected legacy binary upgrade rejected without running bash (err=%v bashRan=%v)", err, bashRan)
	}
	if st := mgr.Status(); st.State != "failed" {
		t.Fatalf("expected failed status after rejected legacy upgrade: %+v", st)
	}
}

func TestOpsHelperProcess(t *testing.T) {
	idx := slices.Index(os.Args, "--")
	if idx < 0 || idx+1 >= len(os.Args) {
		return
	}
	switch os.Args[idx+1] {
	case "print-script":
		fmt.Print("#!/usr/bin/env bash\necho upgraded-script\n")
		os.Exit(0)
	case "legacy-fail":
		os.Exit(2)
	case "rollback-fail":
		fmt.Fprintln(os.Stderr, "private-data-must-not-appear")
		fmt.Fprintln(os.Stderr, "AuDesk deployment failed while waiting for the control plane health check. Restoring the previous installation.")
		fmt.Fprintln(os.Stderr, "AuDesk rollback was incomplete. Protected backups are in private-data-must-not-appear/rollback.")
		os.Exit(17)
	case "run-deploy":
		fmt.Println("mock-deploy-ok")
		os.Exit(0)
	}
}

func TestUpgradeGuardsAndExplicitHTTPSPort(t *testing.T) {
	old := version.Current
	version.Current = "0.3.0-rc.2"
	defer func() { version.Current = old }()
	if isUpgrade("v0.2.9") || isUpgrade("v0.3.0-rc.3") || !isUpgrade("v0.3.0") {
		t.Fatal("candidate downgrade guard")
	}
	for _, tag := range []string{"v0.0.1", "v9.0.0-rc.1", "v1.2.3.4", "v99999999999999999999.1.1"} {
		if isUpgrade(tag) {
			t.Fatalf("accepted %s", tag)
		}
	}
	cfg := DeployConfig{HTTPSMode: "caddy", PublicURL: "https://panel.example.com:8443", Domain: "panel.example.com", HTTPSPort: 443, HTTPPort: 8080, IPv4: "auto", IPv6: "none", Mirror: "auto", WGPort: 51820}
	out, err := MergeEditableDeployConfig(cfg, cfg)
	if err != nil || out.PublicURL != "https://panel.example.com" || !strings.Contains(strings.Join(BuildDeployArgs(out, "server", "sum"), " "), "--https-port 443") {
		t.Fatalf("explicit 443 failed %v", err)
	}
}

func TestMaskedRollbackFailure(t *testing.T) {
	dir := t.TempDir()
	env := filepath.Join(dir, "deploy.env")
	if err := os.WriteFile(env, []byte("HTTPS_MODE=proxy\nHTTP_PORT=8080\nPUBLIC_URL=https://example.org\nIPV4=auto\nIPV6=none\nMIRROR=auto\nWG_PORT=51820\n"), 0600); err != nil {
		t.Fatal(err)
	}
	m := NewManager(dir, env, env, DeployConfig{})
	if err := os.MkdirAll(filepath.Dir(m.statusPath()), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.statusPath(), []byte(`{"state":"failed","log_tail":"legacy","error":"legacy"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if st := m.Status(); st.LogTail != "" || st.Error != "" {
		t.Fatal("old status leaked")
	}
	cfg, _, err := m.ReadDeployConfig()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.EnqueueApplyConfig(cfg); err != nil {
		t.Fatal(err)
	}
	err = RunPending(t.Context(), RunnerConfig{DataDir: dir, DeployEnvPath: env, ServerBinaryPath: os.Args[0], ExecCommand: func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		return exec.CommandContext(ctx, os.Args[0], "-test.run=TestOpsHelperProcess", "--", "rollback-fail")
	}})
	st := m.Status()
	if err == nil || st.State != "failed" || !strings.Contains(st.Error, "回滚未完成") || !strings.Contains(st.Error, "17") || !strings.Contains(st.Error, "健康检查") || strings.Contains(st.LogTail+st.Error+FailureSummary(err), "private-data") {
		t.Fatal("unexpected rollback diagnostics")
	}
}

func TestCaddyConsistency(t *testing.T) {
	cfg := DeployConfig{HTTPSMode: "caddy", PublicURL: "https://[2001:db8::10]:8443", Domain: "2001:db8::10", HTTPSPort: 443, HTTPPort: 8080, IPv4: "auto", IPv6: "none", Mirror: "auto", WGPort: 51820}
	out, err := MergeEditableDeployConfig(cfg, cfg)
	if err != nil || out.PublicURL != "https://[2001:db8::10]" {
		t.Fatal("IPv6 HTTPS normalization", err)
	}
	cfg.HTTPPort = 443
	if ValidateDeployConfig(cfg) == nil {
		t.Fatal("accepted HTTP collision")
	}
	cfg.HTTPPort = 8080
	cfg.Domain = "other.example.org"
	if ValidateDeployConfig(cfg) == nil {
		t.Fatal("accepted conflicting host")
	}
}

func TestRunnerRejectsStaleLegacyLatestRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest":
			fmt.Fprint(w, `{"tag_name":"v0.2.8"}`)
		case "/download/v0.2.8/SHA256SUMS.txt":
			fmt.Fprintf(w, "%s  audesk-server-linux-amd64\n", strings.Repeat("0", 64))
		default:
			t.Error("unexpected download")
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	env := filepath.Join(dir, "deploy.env")
	if err := os.WriteFile(env, []byte("MIRROR=github\n"), 0600); err != nil {
		t.Fatal(err)
	}
	m := NewManager(dir, env, env, DeployConfig{})
	m.Release.GitHubAPIURL = srv.URL + "/latest"
	m.Release.GitHubBaseURL = srv.URL
	if _, err := m.enqueue(OpsRequest{Action: "upgrade", TargetTag: "latest", Mirror: "github"}, "pending"); err != nil {
		t.Fatal(err)
	}
	err := RunPending(t.Context(), RunnerConfig{DataDir: dir, DeployEnvPath: env, Release: m.Release})
	st := m.Status()
	if err == nil || !strings.Contains(st.Error, "未执行部署") || strings.Contains(st.Message, "回滚") {
		t.Fatalf("stale update reported as rollback %v", err)
	}
}

func TestReportChunkingAndRedaction(t *testing.T) {
	var r deployReport
	for _, chunk := range []string{strings.Repeat("s", 3000) + "\n", "Control-plane port ", "validation failed.\nAuDesk rollback completed."} {
		_, _ = r.Write([]byte(chunk))
	}
	msg := FailureSummary(r.failure(context.Canceled))
	if !strings.Contains(msg, "端口预检") || !strings.Contains(msg, "已完成回滚") || strings.Contains(msg, "sss") {
		t.Fatal("incorrect diagnostics")
	}
}
