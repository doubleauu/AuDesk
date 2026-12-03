package gost

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"audesk/protocol"
)

func TestIncrementalListenersPreserveOtherHost(t *testing.T) {
	var mu sync.Mutex
	live := make(map[string]service)
	changes := make(map[string]int)
	fail := ""
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		user, pass, ok := r.BasicAuth()
		if !ok || user != "local" || pass != "test-password" {
			w.WriteHeader(401)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/config/services/")
		switch r.Method {
		case "GET":
			list := make([]service, 0, len(live))
			for _, svc := range live {
				// GOST/Viper lowercases metadata and enriches existing service records.
				if svc.Listener.Type == "udp" {
					meta := make(map[string]any)
					for key, value := range svc.Listener.Metadata {
						meta[strings.ToLower(key)] = value
					}
					meta["gost_default"] = true
					svc.Listener.Metadata = meta
					svc.Forwarder.Nodes = append([]node(nil), svc.Forwarder.Nodes...)
					svc.Forwarder.Nodes[0].Name = "gost-generated-name"
				}
				list = append(list, svc)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"list": list}})
		case "DELETE":
			if _, exists := live[name]; !exists {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"code":40004}`))
				return
			}
			changes[name]++
			delete(live, name)
		case "POST", "PUT":
			var svc service
			if err := json.NewDecoder(r.Body).Decode(&svc); err != nil {
				w.WriteHeader(400)
				return
			}
			if r.Method == "POST" && live[svc.Name].Name != "" {
				w.WriteHeader(400)
				return
			}
			if svc.Name == fail {
				w.WriteHeader(500)
				return
			}
			changes[svc.Name]++
			live[svc.Name] = svc
		default:
			w.WriteHeader(405)
		}
	}))
	defer api.Close()

	path := filepath.Join(t.TempDir(), "gost.json")
	manager, err := New(Config{Path: path, BindIPv4: "127.0.0.1", BindIPv6: "::1", AdminURL: api.URL,
		Username: "local", Password: "test-password"})
	if err != nil {
		t.Fatal(err)
	}
	one := HostForwardSpec{"aaaaaaaaaaaaaaaa", "10.78.0.2", 0, protocol.DefaultApolloHTTPPort}
	two := HostForwardSpec{"bbbbbbbbbbbbbbbb", "10.78.0.3", 1, protocol.DefaultApolloHTTPPort}
	if err := manager.SyncHosts([]HostForwardSpec{one}); err != nil {
		t.Fatal(err)
	}
	initial, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	fail = "audesk-" + two.HostID + "-v6-video"
	mu.Unlock()
	if err := manager.UpsertHost(two); err == nil {
		t.Fatal("injected GOST error was ignored")
	}
	restored, err := os.ReadFile(path)
	if err != nil || string(restored) != string(initial) {
		t.Fatal("failed change replaced durable config")
	}
	mu.Lock()
	countAfterRollback := len(live)
	fail = ""
	mu.Unlock()
	if countAfterRollback != 12 {
		t.Fatalf("partial listeners survive: got %d", countAfterRollback)
	}
	if err := manager.UpsertHost(two); err != nil {
		t.Fatal(err)
	}
	updated, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var config struct{ Services []service }
	if err := json.Unmarshal(updated, &config); err != nil {
		t.Fatal(err)
	}
	if len(config.Services) != 24 {
		t.Fatalf("want 24 listeners, got %d", len(config.Services))
	}
	for _, svc := range config.Services {
		target := svc.Forwarder.Nodes[0].Addr
		if strings.HasSuffix(target, ":47990") || strings.HasSuffix(svc.Addr, ":47990") {
			t.Fatal("management exposed")
		}
		if strings.HasSuffix(svc.Name, "v6-audio") && strings.Contains(svc.Name, two.HostID) {
			if svc.Addr != "[::1]:48100" || target != "10.78.0.3:48000" ||
				svc.Listener.Metadata["keepalive"] != true || svc.Listener.Metadata["ttl"] != "120s" ||
				svc.Listener.Metadata["readbuffersize"] != float64(65535) ||
				svc.Listener.Metadata["readqueuesize"] != float64(1024) || svc.Listener.Metadata["backlog"] != float64(128) {
				t.Fatalf("bad audio forwarding: %+v", svc)
			}
		}
	}
	if err := manager.UpsertHost(HostForwardSpec{"cccccccccccccccc", "10.78.0.4", 2, 47990}); err == nil {
		t.Fatal("accepted management port")
	}
	if err := manager.RemoveHost(two.HostID); err != nil {
		t.Fatal(err)
	}
	if err := manager.SyncHosts([]HostForwardSpec{one}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(live) != 12 {
		t.Fatalf("expected only first host, got %d", len(live))
	}
	for name := range live {
		if !strings.Contains(name, one.HostID) || changes[name] != 1 {
			t.Fatalf("first host listener mutated: %s (%d operations)", name, changes[name])
		}
	}
}
