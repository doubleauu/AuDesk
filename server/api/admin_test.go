package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"audesk/protocol"
	"audesk/server/gost"
	"audesk/server/ops"
	"audesk/server/store"
	"audesk/server/wg"
)

func doAdminJSON(t *testing.T, client *http.Client, method, url string, csrf bool, body any, dst any) int {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req, err := http.NewRequest(method, url, &buf)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if csrf {
		req.Header.Set(adminCSRFHeader, "1")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if dst != nil {
		_ = json.NewDecoder(resp.Body).Decode(dst)
	}
	return resp.StatusCode
}

func TestAdminPanelEndToEnd(t *testing.T) {
	dir := t.TempDir()
	st, err := store.OpenWithSubnet(dir, "", netip.MustParsePrefix(store.DefaultWGSubnet), store.ReservedPorts{
		TCP: []int{80, 443, 8080},
		UDP: []int{443, 51820},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	adminAuth, err := store.OpenAdminAuth(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	initialRaw, err := os.ReadFile(adminAuth.InitialPasswordPath())
	if err != nil {
		t.Fatal(err)
	}
	initialPw := strings.TrimSpace(string(initialRaw))

	deployEnv := filepath.Join(dir, "deploy.env")
	opsUnit := filepath.Join(dir, "audesk-ops.path")
	if err := os.WriteFile(deployEnv, []byte("HTTPS_MODE=proxy\nPUBLIC_URL=https://remote.example.com\nHTTP_PORT=8080\nMIRROR=cnb\nIPV4=203.0.113.10\nIPV6=2001:db8::10\nWG_CIDR=10.78.0.1/16\nWG_PORT=51820\n"), 0640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(opsUnit, []byte("[Path]\n"), 0644); err != nil {
		t.Fatal(err)
	}

	fakeBin := []byte("v0.2.7-binary")
	fakeSum := sha256.Sum256(fakeBin)
	fakeHex := hex.EncodeToString(fakeSum[:])
	var relSrv *httptest.Server
	relSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gh-latest":
			_, _ = w.Write([]byte(`{"tag_name":"v0.2.8"}`))
		case "/gh/download/v0.2.8/SHA256SUMS.txt":
			_, _ = fmt.Fprintf(w, "%s  audesk-server-linux-amd64\n", fakeHex)
		case "/cnb/latest":
			http.Redirect(w, r, relSrv.URL+"/cnb/tag/v9.9.9", http.StatusFound)
		case "/cnb/download/v9.9.9/SHA256SUMS.txt":
			_, _ = fmt.Fprintf(w, "%s  audesk-server-linux-amd64\n", fakeHex)
		default:
			http.NotFound(w, r)
		}
	}))
	defer relSrv.Close()

	opsMgr := ops.NewManager(dir, deployEnv, opsUnit, ops.DeployConfig{})
	opsMgr.Release.CNBBaseURL = relSrv.URL + "/cnb"
	opsMgr.Release.GitHubBaseURL = relSrv.URL + "/gh"
	opsMgr.Release.GitHubAPIURL = relSrv.URL + "/gh-latest"

	wgMem := &wg.Memory{}
	gostPath := filepath.Join(dir, "gost.json")
	forwarder, err := gost.New(gost.Config{
		Path: gostPath, BindIPv4: "0.0.0.0", BindIPv6: "2001:db8::10",
		ReservedTCPPorts: []int{80, 443, 8080}, ReservedUDPPorts: []int{443, 51820},
	})
	if err != nil {
		t.Fatal(err)
	}

	history, err := OpenHistory(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer history.Close()
	srv := NewServer(Config{
		History:           history,
		PublicURL:         "https://remote.example.com",
		Revision:          "abc12345",
		WGInterface:       "wg-audesk",
		WGPort:            51820,
		WGServerPublicKey: wgKey("s"),
		WGSubnet:          netip.MustParsePrefix(store.DefaultWGSubnet),
		RelayIPv4:         "203.0.113.10",
		RelayIPv6:         "2001:db8::10",
		P2PSTUN:           []string{"stun:stun.cloudflare.com:3478", "stun:global.stun.twilio.com:3478"},
		AdminAuth:         adminAuth,
		Ops:               opsMgr,
	}, st, wgMem, forwarder)

	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Static UI checks (no auth needed for login page & assets; root redirects to /admin/).
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := noFollow.Get(ts.URL + "/")
	if err != nil || resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/admin/" {
		t.Fatalf("root redirect mismatch: err=%v status=%v loc=%v", err, resp.StatusCode, resp.Header.Get("Location"))
	}
	resp.Body.Close()

	resp, err = noFollow.Get(ts.URL + "/admin/")
	if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'self'") {
		t.Fatalf("admin index failed: err=%v status=%v", err, resp.StatusCode)
	}
	resp.Body.Close()

	for _, asset := range []string{"app.css", "app.js"} {
		r, err := noFollow.Get(ts.URL + "/admin/assets/" + asset)
		if err != nil || r.StatusCode != http.StatusOK {
			t.Fatalf("asset %s failed: err=%v status=%v", asset, err, r.StatusCode)
		}
		r.Body.Close()
	}

	// Enroll two hosts and pair one Android client.
	enrollTokBytes, _ := os.ReadFile(st.EnrollTokenFilePath())
	enrollTok := strings.TrimSpace(string(enrollTokBytes))
	var hostA, hostB protocol.EnrollHostResponse
	if code := doHostJSON(t, ts.URL, "POST", "/api/v2/hosts/enroll", enrollTok, protocol.EnrollHostRequest{
		Name: "PC-A", ApolloCertSHA256: strings.Repeat("aa", 32), WGPublicKey: wgKey("a"),
	}, &hostA); code != 200 {
		t.Fatalf("enroll A = %d", code)
	}
	if code := doHostJSON(t, ts.URL, "POST", "/api/v2/hosts/enroll", enrollTok, protocol.EnrollHostRequest{
		Name: "PC-B", ApolloCertSHA256: strings.Repeat("bb", 32), WGPublicKey: wgKey("b"),
	}, &hostB); code != 200 {
		t.Fatalf("enroll B = %d", code)
	}
	wgMem.SetPeerStats(map[string]wg.PeerStats{
		wgKey("a"): {PublicKey: wgKey("a"), LatestHandshake: time.Now(), RxBytes: 4096, TxBytes: 8192},
	})

	var pairCode protocol.CreatePairCodeResponse
	if code := doHostJSON(t, ts.URL, "POST", "/api/v2/hosts/"+hostB.HostID+"/pair-codes", hostB.HostToken, nil, &pairCode); code != 200 {
		t.Fatalf("create pair code = %d", code)
	}
	clientKey, clientPEM, clientFP := makeClientIdentity(t)
	if code, _, _ := doClientSignedJSON(t, ts.URL, "POST", "/api/v2/pair/claim", clientKey, "", protocol.ClaimPairRequest{
		PairCode: pairCode.PairCode, DeviceName: "Tablet-1", ClientCertPEM: clientPEM,
	}, nil); code != 200 {
		t.Fatalf("claim pair = %d", code)
	}
	rtt := 18
	if code, _, _ := doClientSignedJSON(t, ts.URL, "PUT", "/api/v2/hosts/"+hostB.HostID+"/clients/self/stream", clientKey, clientFP, protocol.ClientStreamReport{
		Route: "relay_ipv6", ControlRTTMS: &rtt,
	}, nil); code != 204 {
		t.Fatalf("report stream = %d", code)
	}

	// Admin cookie jar client.
	jar, _ := cookiejar.New(nil)
	adminClient := &http.Client{Jar: jar}

	// Unauthenticated overview rejected.
	if code := doAdminJSON(t, adminClient, "GET", ts.URL+"/admin/api/overview", false, nil, nil); code != 401 {
		t.Fatalf("unauthenticated overview = %d", code)
	}
	// Wrong password rejected.
	if code := doAdminJSON(t, adminClient, "POST", ts.URL+"/admin/api/login", true, map[string]string{"password": "wrong"}, nil); code != 401 {
		t.Fatalf("wrong login = %d", code)
	}
	if code := doAdminJSON(t, adminClient, "GET", ts.URL+"/admin/api/history", false, nil, nil); code != 401 {
		t.Fatal(code)
	}
	// Correct login succeeds.
	if code := doAdminJSON(t, adminClient, "POST", ts.URL+"/admin/api/login", true, map[string]string{"password": initialPw}, nil); code != 200 {
		t.Fatalf("valid login = %d", code)
	}
	// Missing CSRF header on mutation rejected.
	if code := doAdminJSON(t, adminClient, "POST", ts.URL+"/admin/api/sync", false, nil, nil); code != 403 {
		t.Fatalf("missing csrf = %d", code)
	}

	if code := doAdminJSON(t, adminClient, "HEAD", ts.URL+"/admin/api/maintenance", false, nil, nil); code != 200 {
		t.Fatal(code)
	}
	if _, b, err := history.maintenance(t.Context()); err != nil || len(b) != 0 {
		t.Fatal("HEAD must not create a snapshot")
	}
	if code := doAdminJSON(t, adminClient, "POST", ts.URL+"/admin/api/backups", false, nil, nil); code != 403 {
		t.Fatal(code)
	}
	if code := doAdminJSON(t, adminClient, "POST", ts.URL+"/admin/api/backups", true, nil, nil); code != 201 {
		t.Fatal(code)
	}
	if code := doAdminJSON(t, adminClient, "PUT", ts.URL+"/admin/api/runtime-config", true, map[string]int{"history_days": 366}, nil); code != 400 {
		t.Fatal(code)
	}
	if code := doAdminJSON(t, adminClient, "GET", ts.URL+"/admin/api/history?span=7d", false, nil, nil); code != 200 {
		t.Fatal(code)
	}
	if code := doAdminJSON(t, adminClient, "POST", ts.URL+"/admin/api/upgrade/start", true, map[string]string{"target_tag": "latest"}, nil); code != 409 {
		t.Fatal(code)
	}
	if code := doAdminJSON(t, adminClient, "POST", ts.URL+"/admin/api/deploy-config/apply", true, map[string]any{}, nil); code != 409 {
		t.Fatalf("active deploy %d", code)
	}
	if code := doAdminJSON(t, adminClient, "PATCH", ts.URL+"/admin/api/hosts/"+hostB.HostID, true, map[string]string{"name": "NewName"}, nil); code != 200 {
		t.Fatal(code)
	}
	for _, param := range []string{"span=invalid", "host=invalid"} {
		if code := doAdminJSON(t, adminClient, "GET", ts.URL+"/admin/api/history?"+param, false, nil, nil); code != 400 {
			t.Fatal(code)
		}
	}
	if code := doAdminJSON(t, adminClient, "GET", ts.URL+"/admin/api/history?host="+hostA.HostID, false, nil, nil); code != 200 {
		t.Fatal(code)
	}
	// Fetch overview and verify WG stats, active stream, firewall ports, and lowercase reserved_ports JSON keys.
	var overview adminOverviewResponse
	if code := doAdminJSON(t, adminClient, "GET", ts.URL+"/admin/api/overview", false, nil, &overview); code != 200 {
		t.Fatalf("overview = %d", code)
	}
	var rawOverview map[string]any
	if code := doAdminJSON(t, adminClient, "GET", ts.URL+"/admin/api/overview", false, nil, &rawOverview); code != 200 {
		t.Fatalf("raw overview = %d", code)
	}
	rpMap, ok := rawOverview["reserved_ports"].(map[string]any)
	if !ok || rpMap["tcp"] == nil || rpMap["udp"] == nil {
		t.Fatalf("reserved_ports must serialize lowercase tcp/udp keys: %#v", rawOverview["reserved_ports"])
	}
	if len(overview.Hosts) != 2 || !overview.Hosts[0].WGConnected || overview.Hosts[0].WGRxBytes != 4096 || overview.Hosts[1].ActiveStreams != 1 {
		t.Fatalf("unexpected overview hosts: %+v", overview.Hosts)
	}
	if !slices.Contains(overview.Firewall.AllUDP, 51820) || !slices.Contains(overview.Firewall.BlockedPorts, 47990) {
		t.Fatalf("unexpected firewall summary: %+v", overview.Firewall)
	}

	// Web API rejects mutating ApolloHTTPPort (read-only on VPS panel).
	if code := doAdminJSON(t, adminClient, "PATCH", ts.URL+"/admin/api/hosts/"+hostB.HostID, true, map[string]any{
		"apollo_http_port": 49000,
	}, nil); code != 400 {
		t.Fatalf("expected 400 rejecting apollo_http_port mutation, got %d", code)
	}

	if code := doAdminJSON(t, adminClient, "PATCH", ts.URL+"/admin/api/hosts/"+hostB.HostID, true, map[string]int{"port_slot": 2}, nil); code != 409 {
		t.Fatalf("active slot change = %d", code)
	}
	if code := doAdminJSON(t, adminClient, "POST", ts.URL+"/admin/api/hosts/swap-slots", true, map[string]string{"host_id_a": hostA.HostID, "host_id_b": hostB.HostID}, nil); code != 409 {
		t.Fatalf("active swap = %d", code)
	}
	// Replace the active pairing with an idle one.
	if code := doAdminJSON(t, adminClient, "DELETE", ts.URL+"/admin/api/hosts/"+hostB.HostID+"/clients/"+clientFP, true, nil, nil); code != 200 {
		t.Fatal(code)
	}
	if code := doHostJSON(t, ts.URL, "POST", "/api/v2/hosts/"+hostB.HostID+"/pair-codes", hostB.HostToken, nil, &pairCode); code != 200 {
		t.Fatalf("create pair code = %d", code)
	}
	clientKey, clientPEM, clientFP = makeClientIdentity(t)
	if code, _, _ := doClientSignedJSON(t, ts.URL, "POST", "/api/v2/pair/claim", clientKey, "", protocol.ClaimPairRequest{
		PairCode: pairCode.PairCode, DeviceName: "Tablet-1", ClientCertPEM: clientPEM,
	}, nil); code != 200 {
		t.Fatalf("claim pair = %d", code)
	}
	// Move Host B to Slot 2 and verify Android /lan sees offset 200 immediately!
	slot2 := 2
	if code := doAdminJSON(t, adminClient, "PATCH", ts.URL+"/admin/api/hosts/"+hostB.HostID, true, map[string]any{
		"name": "PC-B-Slot2", "port_slot": slot2,
	}, nil); code != 200 {
		t.Fatalf("update host B slot = %d", code)
	}
	var lanResp protocol.LanRouteResponse
	if code, _, _ := doClientSignedJSON(t, ts.URL, "GET", "/api/v2/hosts/"+hostB.HostID+"/lan", clientKey, clientFP, nil, &lanResp); code != 200 || lanResp.RelayPortOffset != 200 || lanResp.HostName != "PC-B-Slot2" {
		t.Fatalf("Android /lan did not reflect updated slot: code=%d resp=%+v", code, lanResp)
	}

	// Swap slots between Host A (0) and Host B (2) -> Host B becomes Slot 0!
	if code := doAdminJSON(t, adminClient, "POST", ts.URL+"/admin/api/hosts/swap-slots", true, map[string]string{
		"host_id_a": hostA.HostID, "host_id_b": hostB.HostID,
	}, nil); code != 200 {
		t.Fatalf("swap slots = %d", code)
	}
	if code, _, _ := doClientSignedJSON(t, ts.URL, "GET", "/api/v2/hosts/"+hostB.HostID+"/lan", clientKey, clientFP, nil, &lanResp); code != 200 || lanResp.RelayPortOffset != 0 {
		t.Fatalf("Android /lan did not reflect swapped slot 0: code=%d resp=%+v", code, lanResp)
	}

	// Runtime config: disable enrollment & disable P2P live without restart.
	if code := doAdminJSON(t, adminClient, "PUT", ts.URL+"/admin/api/runtime-config", true, map[string]any{
		"allow_enroll": false,
		"p2p_enabled":  false,
	}, nil); code != 200 {
		t.Fatalf("update runtime config = %d", code)
	}
	if code := doHostJSON(t, ts.URL, "POST", "/api/v2/hosts/enroll", enrollTok, protocol.EnrollHostRequest{
		Name: "PC-C", ApolloCertSHA256: strings.Repeat("cc", 32), WGPublicKey: wgKey("c"),
	}, nil); code != 403 {
		t.Fatalf("expected 403 when enrollment disabled, got %d", code)
	}
	if code := doHostJSON(t, ts.URL, "GET", "/api/v2/hosts/"+hostA.HostID+"/p2p/inbox", hostA.HostToken, nil, nil); code != 404 {
		t.Fatalf("expected 404 on p2p inbox when disabled, got %d", code)
	}

	// Rotate enroll token & re-enable enrollment.
	var rotResp struct {
		EnrollToken string `json:"enroll_token"`
	}
	if code := doAdminJSON(t, adminClient, "POST", ts.URL+"/admin/api/enroll-token/rotate", true, nil, &rotResp); code != 200 || rotResp.EnrollToken == enrollTok {
		t.Fatalf("rotate enroll token failed: code=%d", code)
	}
	if code := doAdminJSON(t, adminClient, "PUT", ts.URL+"/admin/api/runtime-config", true, map[string]any{
		"allow_enroll": true,
		"p2p_enabled":  true,
		"p2p_stun":     []string{"stun:a.example:3478", "stun:b.example:3478"},
	}, nil); code != 200 {
		t.Fatalf("re-enable runtime config = %d", code)
	}
	var inbox protocol.P2PInbox
	if code := doHostJSON(t, ts.URL, "GET", "/api/v2/hosts/"+hostA.HostID+"/p2p/inbox", hostA.HostToken, nil, &inbox); code != 200 || len(inbox.STUN) != 2 || inbox.STUN[0] != "stun:a.example:3478" {
		t.Fatalf("expected live P2P re-enabled with custom STUN, code=%d inbox=%+v", code, inbox)
	}

	// Revoke client & delete host A via admin API.
	if code := doAdminJSON(t, adminClient, "DELETE", ts.URL+"/admin/api/hosts/"+hostB.HostID+"/clients/"+clientFP, true, nil, nil); code != 200 {
		t.Fatalf("admin revoke client = %d", code)
	}
	if code := doAdminJSON(t, adminClient, "DELETE", ts.URL+"/admin/api/hosts/"+hostA.HostID, true, nil, nil); code != 200 {
		t.Fatalf("admin delete host = %d", code)
	}

	for _, days := range []int{0, 6, 7, 365} {
		var resp map[string]any
		code := doAdminJSON(t, adminClient, "PUT", ts.URL+"/admin/api/runtime-config", true, map[string]any{"history_days": days, "p2p_enabled": false}, &resp)
		if days < 7 && code != 400 || days >= 7 && (code != 200 || resp["history_days"] != float64(days)) {
			t.Fatalf("days=%d status=%d", days, code)
		}
	}
	var disabled adminOverviewResponse
	if code := doAdminJSON(t, adminClient, "GET", ts.URL+"/admin/api/overview", false, nil, &disabled); code != 200 || disabled.Server.P2PEnabled || len(disabled.Server.P2PSTUN) != 2 {
		t.Fatal("lost disabled STUN configuration")
	}
	restore := func(id int64) int {
		return doAdminJSON(t, adminClient, "POST", fmt.Sprintf("%s/admin/api/backups/%d/restore", ts.URL, id), true, nil, nil)
	}
	if restore(999) != 404 || restore(1) != 200 || st.RuntimeConfig().RetentionDays() != 30 {
		t.Fatal("restore failed")
	}
	_, copies, err := history.maintenance(t.Context())
	if err != nil || len(copies) != 2 || restore(copies[0].ID) != 200 || st.RuntimeConfig().RetentionDays() != 365 {
		t.Fatal("missing automatic safety copy")
	}
	for i := 0; i < 7; i++ {
		if _, err := history.save(t.Context(), time.Now().Unix(), st.RuntimeConfig(), false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := history.db.Exec(`UPDATE snapshots SET config='{"history_days":366}' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if restore(1) != 422 {
		t.Fatal("invalid snapshot accepted")
	}
	_, copies, err = history.maintenance(t.Context())
	if err != nil || len(copies) != 10 || copies[9].ID != 1 || copies[0].ID != 10 {
		t.Fatal("failed restore displaced an existing snapshot")
	}
	// Check update & enqueue upgrade via ops API.
	if code := doAdminJSON(t, adminClient, "POST", ts.URL+"/admin/api/upgrade/start", true, map[string]string{"mirror": "github", "target_tag": "latest"}, nil); code != 409 {
		t.Fatalf("stale release queued: %d", code)
	}
	var upd ops.UpdateInfo
	if code := doAdminJSON(t, adminClient, "GET", ts.URL+"/admin/api/upgrade/check?mirror=cnb", false, nil, &upd); code != 200 || !upd.Available || upd.Tag != "v9.9.9" {
		t.Fatalf("upgrade check failed: code=%d upd=%+v", code, upd)
	}
	var opsSt ops.OpsStatus
	if code := doAdminJSON(t, adminClient, "POST", ts.URL+"/admin/api/upgrade/start", true, map[string]string{
		"target_tag": "latest", "mirror": "cnb",
	}, &opsSt); code != 202 || opsSt.State != "pending" || opsSt.TargetTag != "v9.9.9" {
		t.Fatalf("start upgrade failed: code=%d st=%+v", code, opsSt)
	}

	a, _, err := history.maintenance(t.Context())
	if err != nil || len(a) == 0 {
		t.Fatal("missing operations")
	}
	found := false
	for _, entry := range a {
		if entry.Operation == "DELETE /admin/api/hosts/{hostId}/clients/{clientId}" {
			found = true
		}
		if strings.Contains(entry.Operation, clientFP) || strings.Contains(entry.Operation, hostB.HostID) {
			t.Fatal("unredacted identifier")
		}
	}
	if !found {
		t.Fatal("missing registered operation")
	}
	// Change password revokes another session and removes initial password file.
	jar2, _ := cookiejar.New(nil)
	otherClient := &http.Client{Jar: jar2}
	if code := doAdminJSON(t, otherClient, "POST", ts.URL+"/admin/api/login", true, map[string]string{"password": initialPw}, nil); code != 200 {
		t.Fatalf("second session login = %d", code)
	}
	if code := doAdminJSON(t, adminClient, "POST", ts.URL+"/admin/api/password", true, map[string]string{
		"current_password": initialPw, "new_password": "updated-admin-password",
	}, nil); code != 200 {
		t.Fatalf("change password = %d", code)
	}
	if adminAuth.HasInitialPasswordFile() {
		t.Fatal("initial password file should be deleted after password change")
	}
	if code := doAdminJSON(t, otherClient, "GET", ts.URL+"/admin/api/overview", false, nil, nil); code != 401 {
		t.Fatalf("expected other session revoked after password change, got %d", code)
	}

	// Simulate audesk-server restart (new AdminAuth + Server reading same dataDir): current session survives!
	restartedAuth, err := store.OpenAdminAuth(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	srv2 := NewServer(Config{
		PublicURL: "https://remote.example.com", Revision: "restarted",
		WGInterface: "wg-audesk", WGPort: 51820, WGServerPublicKey: wgKey("s"),
		WGSubnet: netip.MustParsePrefix(store.DefaultWGSubnet), RelayIPv4: "203.0.113.10",
		AdminAuth: restartedAuth, Ops: opsMgr,
	}, st, wgMem, forwarder)
	ts2 := httptest.NewServer(srv2)
	defer ts2.Close()
	// Copy session cookie from ts to ts2 (same Path=/admin).
	reqRestart, _ := http.NewRequest("GET", ts2.URL+"/admin/api/overview", nil)
	for _, c := range jar.Cookies(reqRestart.URL) {
		reqRestart.AddCookie(c)
	}
	// jar scopes cookies by host:port; read directly from ts URL and pass on ts2 request.
	reqOrig, _ := http.NewRequest("GET", ts.URL+"/admin/api/overview", nil)
	for _, c := range jar.Cookies(reqOrig.URL) {
		reqRestart.AddCookie(c)
	}
	resp2, err := http.DefaultClient.Do(reqRestart)
	if err != nil || resp2.StatusCode != 200 {
		t.Fatalf("expected persisted admin session valid after restart: err=%v status=%v", err, resp2.StatusCode)
	}
	resp2.Body.Close()
}
