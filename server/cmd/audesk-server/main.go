package main

import (
	"context"
	"flag"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"audesk/protocol"
	"audesk/server/api"
	"audesk/server/deploy"
	"audesk/server/gost"
	"audesk/server/ops"
	"audesk/server/store"
	"audesk/server/version"
	"audesk/server/wg"
)

var buildRev string // Set via -ldflags when the build context omits VCS metadata.

const defaultP2PSTUN = "stun:stun.cloudflare.com:3478,stun:global.stun.twilio.com:3478"

func p2pSTUNFromEnv() ([]string, error) {
	if strings.TrimSpace(os.Getenv("AUDESK_P2P")) == "0" {
		return nil, nil
	}
	return protocol.ParseP2PSTUN(envOr("AUDESK_P2P_STUN", defaultP2PSTUN))
}

func resolveRevision(linked string, info *debug.BuildInfo) string {
	if linked != "" {
		return linked
	}
	if info != nil {
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" && setting.Value != "" {
				return setting.Value
			}
		}
	}
	return "dev"
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envIntOr(key string, fallback int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 65535 {
			return n
		}
	}
	return fallback
}

func parseCIDRs(raw string) []netip.Prefix {
	var out []netip.Prefix
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if p, err := netip.ParsePrefix(part); err == nil {
			out = append(out, p)
		} else if a, err := netip.ParseAddr(part); err == nil {
			out = append(out, netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()))
		} else {
			log.Printf("Ignoring invalid AUDESK_TRUSTED_PROXIES entry: %q", part)
		}
	}
	return out
}

func reservePublicHTTPSPort(ports *store.ReservedPorts, publicURL string, http3 bool) {
	// The caller validates the origin before reserving any ports.
	u, err := url.Parse(publicURL)
	if err != nil {
		return
	}
	if port, err := strconv.Atoi(u.Port()); err == nil && port != 443 {
		ports.TCP = append(ports.TCP, port)
		if http3 {
			ports.UDP = append(ports.UDP, port)
		}
	}
}

func main() {
	httpAddr := flag.String("http", envOr("AUDESK_HTTP_ADDR", "127.0.0.1:8080"), "HTTP control-plane listen address (put behind HTTPS proxy)")
	wgPort := flag.Int("wg-port", envIntOr("AUDESK_WG_PORT", protocol.DefaultWGPort), "public WireGuard UDP port")
	wgIface := flag.String("wg-interface", envOr("AUDESK_WG_INTERFACE", "wg-audesk"), "dedicated WireGuard interface")
	wgSubnet := flag.String("wg-subnet", envOr("AUDESK_WG_SUBNET", store.DefaultWGSubnet), "WireGuard IPv4 network")
	adminDefault, adminSet := os.LookupEnv("AUDESK_GOST_API")
	if !adminSet && strings.TrimSpace(os.Getenv("AUDESK_GOST_RELOAD")) == "" {
		adminDefault = "http://127.0.0.1:18080"
	}
	adminURL := flag.String("gost-api", strings.TrimSpace(adminDefault), "local GOST Admin API (empty with --gost-reload)")
	reloadCmd := flag.String("gost-reload", os.Getenv("AUDESK_GOST_RELOAD"), "optional trusted shell command for a GOST reload")
	bind4 := flag.String("gost-bind-ipv4", envOr("AUDESK_GOST_BIND_IPV4", "0.0.0.0"), "local GOST IPv4 bind address")
	bind6 := flag.String("gost-bind-ipv6", os.Getenv("AUDESK_GOST_BIND_IPV6"), "local GOST IPv6 bind address (defaults to advertised IPv6)")

	dataDir := flag.String("data", envOr("AUDESK_DATA_DIR", "/var/lib/audesk"), "persistent state directory")
	publicURL := flag.String("public-url", envOr("AUDESK_PUBLIC_URL", ""), "external HTTPS base URL for pair URIs")
	relayIPv4 := flag.String("relay-ipv4", envOr("AUDESK_RELAY_IPV4", ""), "public IPv4 advertised for forwarding and WireGuard")
	relayIPv6 := flag.String("relay-ipv6", envOr("AUDESK_RELAY_IPV6", ""), "public IPv6 advertised for forwarding and WireGuard")
	trustedProxies := flag.String("trusted-proxies", envOr("AUDESK_TRUSTED_PROXIES", "127.0.0.1/32,::1/128"), "comma-separated trusted reverse-proxy CIDRs for X-Real-IP")
	deployEnvPath := flag.String("deploy-env", envOr("AUDESK_DEPLOY_ENV", ops.DefaultDeployEnvPath), "path to VPS deploy.env for Web admin config/upgrade")
	healthCheck := flag.Bool("healthcheck", false, "probe local HTTP /healthz and exit 0 if healthy")
	printDeployScript := flag.Bool("print-deploy-script", false, "print the embedded deploy-vps.sh and exit")
	runOps := flag.Bool("run-ops", false, "execute a pending VPS ops task from -data/ops and exit")
	resetAdminPassword := flag.Bool("reset-admin-password", false, "reset Web admin password into -data/admin-password.txt and exit")
	flag.Parse()

	if *printDeployScript {
		_, _ = os.Stdout.Write(deploy.Script)
		os.Exit(0)
	}
	if *runOps {
		if err := ops.RunPending(context.Background(), ops.RunnerConfig{
			DataDir:       *dataDir,
			DeployEnvPath: *deployEnvPath,
		}); err != nil {
			log.Fatalf("Ops failed: %s", ops.FailureSummary(err))
		}
		os.Exit(0)
	}
	if *resetAdminPassword {
		auth, err := store.OpenAdminAuth(*dataDir, "")
		if err != nil {
			log.Fatalf("open admin auth: %v", err)
		}
		if _, err := auth.ResetPassword(os.Getenv("AUDESK_ADMIN_PASSWORD")); err != nil {
			log.Fatalf("reset admin password: %v", err)
		}
		log.Printf("Reset Web admin password file at %s (restart audesk-server.service to take effect)", auth.InitialPasswordPath())
		os.Exit(0)
	}

	p2pSTUN, err := p2pSTUNFromEnv()
	if err != nil {
		log.Fatal(err)
	}

	if *healthCheck {
		target := *httpAddr
		if strings.HasPrefix(target, ":") {
			target = "127.0.0.1" + target
		}
		client := &http.Client{Timeout: 2 * time.Second}
		resp, err := client.Get("http://" + target + "/healthz")
		if err != nil {
			os.Exit(1)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			os.Exit(1)
		}
		os.Exit(0)
	}

	if *publicURL != "" {
		clean, err := protocol.ValidateHTTPSURL(*publicURL)
		if err != nil {
			log.Fatalf("invalid AUDESK_PUBLIC_URL: %v", err)
		}
		*publicURL = clean
	}
	cleanV4 := ""
	if v := strings.TrimSpace(*relayIPv4); v != "" {
		addr, err := netip.ParseAddr(v)
		if err != nil || !addr.Is4() {
			log.Fatalf("invalid AUDESK_RELAY_IPV4 %q: must be an IPv4 address", v)
		}
		cleanV4 = addr.String()
	}
	cleanV6 := ""
	if v := strings.TrimSpace(*relayIPv6); v != "" {
		addr, err := netip.ParseAddr(v)
		if err != nil || !addr.Is6() || addr.Is4In6() {
			log.Fatalf("invalid AUDESK_RELAY_IPV6 %q: must be an IPv6 address", v)
		}
		cleanV6 = addr.String()
	}

	if cleanV4 == "" && cleanV6 == "" {
		log.Fatal("configure at least one public relay address")
	}
	if *wgPort < 1 || *wgPort > 65535 {
		log.Fatal("invalid WireGuard port")
	}
	subnet, err := netip.ParsePrefix(*wgSubnet)
	if err != nil {
		log.Fatal("invalid WireGuard subnet")
	}
	reserved := store.ReservedPorts{TCP: []int{80, 443}, UDP: []int{443, *wgPort}}
	reservePublicHTTPSPort(&reserved, *publicURL, os.Getenv("AUDESK_PUBLIC_HTTP3") == "true")
	if _, rawPort, err := net.SplitHostPort(*httpAddr); err == nil {
		port, err := strconv.Atoi(rawPort)
		if err != nil {
			port, err = net.LookupPort("tcp", rawPort)
		}
		if err == nil {
			reserved.TCP = append(reserved.TCP, port)
		}
	}
	if *adminURL != "" {
		u, err := url.Parse(*adminURL)
		if err != nil {
			log.Fatal("invalid GOST admin URL")
		}
		if port, err := strconv.Atoi(u.Port()); err == nil {
			reserved.TCP = append(reserved.TCP, port)
		}
	}
	st, err := store.OpenWithSubnet(*dataDir, os.Getenv("AUDESK_ENROLL_TOKEN"), subnet, reserved)
	if err != nil {
		log.Fatalf("open state store: %v", err)
	}
	defer st.Close()
	if st.GeneratedEnrollToken() {
		log.Print("Generated initial enrollment token file")
	}
	adminAuth, err := store.OpenAdminAuth(*dataDir, os.Getenv("AUDESK_ADMIN_PASSWORD"))
	if err != nil {
		log.Fatalf("open admin auth: %v", err)
	}
	if adminAuth.GeneratedInitialPassword() {
		log.Printf("Generated initial Web admin password file at %s", adminAuth.InitialPasswordPath())
	}

	controller, err := wg.NewCLI(*wgIface)
	if err != nil {
		log.Fatal(err)
	}
	publicKey, err := controller.PublicKey()
	if err != nil {
		log.Fatalf("read WireGuard public key: %v", err)
	}
	if cleanV4 == "" {
		*bind4 = ""
	}
	if cleanV6 == "" {
		*bind6 = ""
	} else if *bind6 == "" {
		*bind6 = cleanV6
	}
	var reload func() error
	if *adminURL == "" {
		if *reloadCmd == "" {
			log.Fatal("configure GOST Admin API or a reload command")
		}
		reload = func() error {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			return exec.CommandContext(ctx, "/bin/sh", "-c", *reloadCmd).Run()
		}
	}
	forwarder, err := gost.New(gost.Config{
		Path: filepath.Join(*dataDir, "gost.json"), AdminURL: *adminURL, BindIPv4: *bind4, BindIPv6: *bind6,
		Username: os.Getenv("AUDESK_GOST_API_USER"), Password: os.Getenv("AUDESK_GOST_API_PASSWORD"),
		Reload: reload, ReservedUDPPorts: reserved.UDP, ReservedTCPPorts: reserved.TCP,
	})
	if err != nil {
		log.Fatal(err)
	}
	httpPort := 8080
	if _, rawPort, err := net.SplitHostPort(*httpAddr); err == nil {
		if p, err := strconv.Atoi(rawPort); err == nil && p >= 1 && p <= 65535 {
			httpPort = p
		}
	}
	fallbackDeploy := ops.DeployConfig{
		HTTPSMode: "proxy",
		PublicURL: *publicURL,
		HTTPPort:  httpPort,
		Mirror:    "auto",
		IPv4:      cleanV4,
		IPv6:      cleanV6,
		BindIPv6:  *bind6,
		WGCIDR:    subnet.Addr().Next().String() + "/" + strconv.Itoa(subnet.Bits()),
		WGPort:    *wgPort,
	}
	if fallbackDeploy.IPv4 == "" {
		fallbackDeploy.IPv4 = "none"
	}
	if fallbackDeploy.IPv6 == "" {
		fallbackDeploy.IPv6 = "none"
	}
	if os.Getenv("AUDESK_PUBLIC_HTTP3") == "true" {
		fallbackDeploy.HTTPSMode = "caddy"
	}
	opsMgr := ops.NewManager(*dataDir, *deployEnvPath, ops.DefaultOpsPathUnit, fallbackDeploy)
	defaultSTUN, _ := protocol.ParseP2PSTUN(defaultP2PSTUN)

	buildInfo, _ := debug.ReadBuildInfo()
	revision := resolveRevision(buildRev, buildInfo)
	history, historyErr := api.OpenHistory(*dataDir)
	if historyErr != nil {
		log.Printf("Admin history unavailable (%s), continuing without statistics", api.HistoryErrorKind(historyErr))
	} else {
		defer history.Close()
	}
	handler := api.NewServer(api.Config{
		History:   history,
		PublicURL: *publicURL, Revision: revision, WGInterface: *wgIface, WGPort: *wgPort,
		WGServerPublicKey: publicKey, WGSubnet: subnet, RelayIPv4: cleanV4, RelayIPv6: cleanV6,
		TrustedProxyCIDRs: parseCIDRs(*trustedProxies),
		P2PSTUN:           p2pSTUN,
		DefaultP2PSTUN:    defaultSTUN,
		AdminAuth:         adminAuth,
		Ops:               opsMgr,
	}, st, controller, forwarder)
	deadline := time.Now().Add(15 * time.Second)
	for delay := 200 * time.Millisecond; ; delay = min(2*time.Second, 2*delay) {
		if err := handler.SyncNetwork(); err != nil {
			if time.Until(deadline) <= delay {
				log.Fatalf("reconcile host network: %v", err)
			}
		} else {
			break
		}
		time.Sleep(delay)
	}

	reconcileCtx, stopReconcile := context.WithCancel(context.Background())
	defer stopReconcile()
	if history != nil {
		done := make(chan struct{})
		go func() { defer close(done); handler.RunHistory(reconcileCtx) }()
		defer func() { stopReconcile(); <-done }()
	}
	go handler.RunRelayCursorSweeper(reconcileCtx)
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-reconcileCtx.Done():
				return
			case <-ticker.C:
				if err := handler.SyncNetwork(); err != nil {
					log.Printf("reconcile host network: %v", err)
				}
			}
		}
	}()

	httpSrv := &http.Server{
		Addr:              *httpAddr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("AuDesk server v%s revision=%s HTTP API listening on %s (WireGuard UDP %d)", version.Current, revision, *httpAddr, *wgPort)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		log.Printf("Received signal %s, shutting down...", sig)
	case err := <-errCh:
		log.Fatalf("HTTP server error: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(ctx)
}
