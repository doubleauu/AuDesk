package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"audesk/protocol"
	"audesk/server/api"
	"audesk/server/relay"
	"audesk/server/store"
	"audesk/server/stun"
)

var buildRev string // Set via -ldflags when the build context omits VCS metadata.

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

func main() {
	httpAddr := flag.String("http", envOr("AUDESK_HTTP_ADDR", ":8080"), "HTTP control-plane listen address (put behind HTTPS proxy)")
	stunPort := flag.Int("stun-port", envIntOr("AUDESK_STUN_PORT", protocol.DefaultSTUNPort), "UDP STUN listen port")
	relayPort := flag.Int("relay-port", envIntOr("AUDESK_RELAY_PORT", protocol.DefaultRelayPort), "UDP relay listen port")
	publicSTUNPort := flag.Int("public-stun-port", envIntOr("AUDESK_PUBLIC_STUN_PORT", 0), "external advertised STUN port (defaults to stun-port)")
	publicRelayPort := flag.Int("public-relay-port", envIntOr("AUDESK_PUBLIC_RELAY_PORT", 0), "external advertised relay port (defaults to relay-port)")
	dataDir := flag.String("data", envOr("AUDESK_DATA_DIR", "/data"), "persistent state directory")
	publicURL := flag.String("public-url", envOr("AUDESK_PUBLIC_URL", ""), "external HTTPS base URL for pair URIs")
	relayIPv4 := flag.String("relay-ipv4", envOr("AUDESK_RELAY_IPV4", ""), "optional public IPv4 advertised for UDP relay")
	relayIPv6 := flag.String("relay-ipv6", envOr("AUDESK_RELAY_IPV6", ""), "optional public IPv6 advertised for UDP relay")
	trustedProxies := flag.String("trusted-proxies", envOr("AUDESK_TRUSTED_PROXIES", "127.0.0.1/32,::1/128"), "comma-separated trusted reverse-proxy CIDRs for X-Real-IP")
	healthCheck := flag.Bool("healthcheck", false, "probe local HTTP /healthz and exit 0 if healthy")
	flag.Parse()

	if *healthCheck {
		target := *httpAddr
		if strings.HasPrefix(target, ":") {
			target = "127.0.0.1" + target
		}
		client := &http.Client{Timeout: 2 * time.Second}
		resp, err := client.Get("http://" + target + "/healthz")
		if err != nil || resp.StatusCode != http.StatusOK {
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

	st, err := store.Open(*dataDir, os.Getenv("AUDESK_ENROLL_TOKEN"))
	if err != nil {
		log.Fatalf("open state store: %v", err)
	}
	defer st.Close()
	if st.GeneratedEnrollToken() {
		log.Printf("Generated initial enroll token in %s (kept out of logs for safety)", st.EnrollTokenFilePath())
	}

	stunSrv, err := stun.Start(*stunPort)
	if err != nil {
		log.Fatalf("start STUN server: %v", err)
	}
	defer stunSrv.Close()
	log.Printf("STUN server listening on UDP :%d (ipv6=%v)", stunSrv.Addr4().Port, stunSrv.Addr6() != nil)

	relaySrv, err := relay.Start(*relayPort, relay.DefaultMaxSessions)
	if err != nil {
		log.Fatalf("start UDP relay server: %v", err)
	}
	defer relaySrv.Close()
	log.Printf("UDP relay server listening on UDP :%d (ipv6=%v)", relaySrv.Addr4().Port, relaySrv.Addr6() != nil)

	if cleanV6 != "" && relaySrv.Addr6() == nil {
		log.Printf("Warning: AUDESK_RELAY_IPV6 configured, but udp6 listener is unavailable; suppressing IPv6 relay advertisement")
		cleanV6 = ""
	}

	advSTUN := stunSrv.Addr4().Port
	if *publicSTUNPort > 0 {
		advSTUN = *publicSTUNPort
	}
	advRelay := relaySrv.Addr4().Port
	if *publicRelayPort > 0 {
		advRelay = *publicRelayPort
	}

	buildInfo, _ := debug.ReadBuildInfo()
	revision := resolveRevision(buildRev, buildInfo)
	handler := api.NewServer(api.Config{
		PublicURL:         *publicURL,
		Revision:          revision,
		STUNPort:          advSTUN,
		RelayPort:         advRelay,
		RelayIPv4:         cleanV4,
		RelayIPv6:         cleanV6,
		TrustedProxyCIDRs: parseCIDRs(*trustedProxies),
	}, st, relaySrv)
	defer handler.Close()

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
		log.Printf("AuDesk server v%s revision=%s HTTP API listening on %s (adv stun=%d relay=%d)", protocol.Version, revision, *httpAddr, advSTUN, advRelay)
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
