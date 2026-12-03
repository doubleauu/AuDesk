package api

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"audesk/server/gost"
	"audesk/server/store"
	"audesk/server/wg"
)

// The Android unit suite runs this separately in a child process on a loopback port.
func TestAndroidControlPlaneFixture(t *testing.T) {
	port := os.Getenv("AUDESK_ANDROID_TEST_PORT")
	if port == "" {
		t.Skip("Android integration fixture")
	}
	dir := os.Getenv("AUDESK_ANDROID_TEST_DIR")
	st, err := store.Open(dir, os.Getenv("AUDESK_ANDROID_TEST_TOKEN"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	fwd, err := gost.New(gost.Config{Path: filepath.Join(dir, "gost.json"), BindIPv4: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	handler := NewServer(Config{PublicURL: os.Getenv("AUDESK_ANDROID_TEST_ORIGIN"), RelayIPv4: "203.0.113.10",
		WGServerPublicKey: wgKey("s")}, st, &wg.Memory{}, fwd)
	if err := handler.SyncNetwork(); err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Addr: net.JoinHostPort("127.0.0.1", port), Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	t.Fatal(server.ListenAndServe())
}
