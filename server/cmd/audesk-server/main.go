package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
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

func main() {
	httpAddr := flag.String("http", envOr("AUDESK_HTTP_ADDR", ":8080"), "HTTP control-plane listen address (put behind HTTPS proxy)")
	stunPort := flag.Int("stun-port", envIntOr("AUDESK_STUN_PORT", protocol.DefaultSTUNPort), "UDP STUN listen port")
	relayPort := flag.Int("relay-port", envIntOr("AUDESK_RELAY_PORT", protocol.DefaultRelayPort), "UDP relay listen port")
	dataDir := flag.String("data", envOr("AUDESK_DATA_DIR", "/data"), "persistent state directory")
	publicURL := flag.String("public-url", envOr("AUDESK_PUBLIC_URL", ""), "external HTTPS base URL for pair URIs")
	relayIPv4 := flag.String("relay-ipv4", envOr("AUDESK_RELAY_IPV4", ""), "public IPv4 advertised for UDP relay")
	relayIPv6 := flag.String("relay-ipv6", envOr("AUDESK_RELAY_IPV6", ""), "public IPv6 advertised for UDP relay")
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

	st, err := store.Open(*dataDir, os.Getenv("AUDESK_ENROLL_TOKEN"))
	if err != nil {
		log.Fatalf("open state store: %v", err)
	}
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

	handler := api.NewServer(api.Config{
		PublicURL: *publicURL,
		STUNPort:  stunSrv.Addr4().Port,
		RelayPort: relaySrv.Addr4().Port,
		RelayIPv4: *relayIPv4,
		RelayIPv6: *relayIPv6,
	}, st, relaySrv)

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
		log.Printf("AuDesk server v%s HTTP API listening on %s", protocol.Version, *httpAddr)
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
