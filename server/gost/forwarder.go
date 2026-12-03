package gost

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"audesk/protocol"
)

type HostForwardSpec struct {
	HostID         string
	WGIP           string
	PortSlot       int
	ApolloHTTPPort int
}

type Forwarder interface {
	SyncHosts([]HostForwardSpec) error
	UpsertHost(HostForwardSpec) error
	RemoveHost(string) error
}

type Config struct {
	Path             string
	BindIPv4         string
	BindIPv6         string
	AdminURL         string
	Username         string
	Password         string
	Reload           func() error // Used when AdminURL is empty.
	ReservedUDPPorts []int
	ReservedTCPPorts []int
}

type Manager struct {
	mu     sync.Mutex
	cfg    Config
	client *http.Client
	hosts  map[string]HostForwardSpec
}

func New(cfg Config) (*Manager, error) {
	if cfg.Path == "" || (cfg.BindIPv4 == "" && cfg.BindIPv6 == "") {
		return nil, errors.New("GOST path and at least one bind address are required")
	}
	for i, raw := range []string{cfg.BindIPv4, cfg.BindIPv6} {
		if raw == "" {
			continue
		}
		ip, err := netip.ParseAddr(raw)
		if err != nil || ip.Is4() != (i == 0) || ip.Is4In6() || (i == 1 && ip.IsUnspecified()) {
			return nil, errors.New("invalid GOST family bind address (IPv6 requires a specific address)")
		}
	}
	if cfg.AdminURL != "" {
		u, err := url.Parse(cfg.AdminURL)
		if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
			return nil, errors.New("invalid GOST admin URL")
		}
		ip, err := netip.ParseAddr(u.Hostname())
		if err != nil || !ip.IsLoopback() {
			return nil, errors.New("GOST admin API requires a loopback address")
		}
	}
	return &Manager{
		cfg: cfg, hosts: make(map[string]HostForwardSpec),
		client: &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}, nil
}

type listener struct {
	Type     string         `json:"type"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

type node struct {
	Name string `json:"name"`
	Addr string `json:"addr"`
}

type forwarding struct {
	Nodes []node `json:"nodes"`
}

type service struct {
	Name      string     `json:"name"`
	Addr      string     `json:"addr"`
	Handler   listener   `json:"handler"`
	Listener  listener   `json:"listener"`
	Forwarder forwarding `json:"forwarder"`
}

func (m *Manager) services(hosts map[string]HostForwardSpec) ([]service, error) {
	out := make([]service, 0, len(hosts)*12)
	ports := make(map[int]bool)
	for _, h := range hosts {
		ip, err := netip.ParseAddr(h.WGIP)
		if !protocol.IsHexID(h.HostID, 16) || err != nil || !ip.Is4() || !ip.IsGlobalUnicast() {
			return nil, errors.New("invalid GOST host assignment")
		}
		local, err := protocol.ApolloPorts(h.ApolloHTTPPort)
		if err != nil {
			return nil, err
		}
		external, err := protocol.RelayPorts(h.ApolloHTTPPort, h.PortSlot)
		if err != nil {
			return nil, err
		}
		for i, port := range external {
			reserved := m.cfg.ReservedTCPPorts
			if port.Network == "udp" {
				reserved = m.cfg.ReservedUDPPorts
			}
			if ports[port.Port] || slices.Contains(reserved, port.Port) {
				return nil, errors.New("GOST listener port conflicts with a registered or reserved port")
			}
			ports[port.Port] = true
			handler := listener{Type: port.Network}
			l := listener{Type: port.Network}
			if port.Network == "udp" {
				l.Metadata = map[string]any{
					"keepalive": true, "ttl": "120s", "readbuffersize": float64(65535),
					"readqueuesize": float64(1024), "backlog": float64(128),
				}
				handler.Metadata = map[string]any{"readbuffersize": float64(65535)}
			}
			for family, bind := range []string{m.cfg.BindIPv4, m.cfg.BindIPv6} {
				if bind == "" {
					continue
				}
				out = append(out, service{
					Name:    fmt.Sprintf("audesk-%s-v%d-%s", h.HostID, 4+2*family, port.Name),
					Addr:    net.JoinHostPort(bind, strconv.Itoa(port.Port)),
					Handler: handler, Listener: l,
					Forwarder: forwarding{Nodes: []node{{Name: "apollo", Addr: net.JoinHostPort(h.WGIP, strconv.Itoa(local[i].Port))}}},
				})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (m *Manager) SyncHosts(hosts []HostForwardSpec) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := make(map[string]HostForwardSpec, len(hosts))
	for _, h := range hosts {
		next[h.HostID] = h
	}
	return m.apply(next)
}

func (m *Manager) UpsertHost(host HostForwardSpec) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := m.cloneHosts()
	next[host.HostID] = host
	return m.apply(next)
}

func (m *Manager) RemoveHost(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := m.cloneHosts()
	delete(next, id)
	return m.apply(next)
}

func (m *Manager) cloneHosts() map[string]HostForwardSpec {
	out := make(map[string]HostForwardSpec, len(m.hosts))
	for id, h := range m.hosts {
		out[id] = h
	}
	return out
}

func (m *Manager) apply(next map[string]HostForwardSpec) error {
	want, err := m.services(next)
	if err != nil {
		return err
	}
	previous, err := os.ReadFile(m.cfg.Path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	encoded, err := json.MarshalIndent(struct {
		Services []service `json:"services"`
	}{want}, "", "  ")
	if err != nil {
		return err
	}

	if m.cfg.AdminURL != "" {
		var response struct {
			Data struct {
				List []service `json:"list"`
			} `json:"data"`
		}
		if err := m.request("GET", "", nil, &response); err != nil {
			return err
		}
		live := make(map[string]service)
		for _, svc := range response.Data.List {
			if strings.HasPrefix(svc.Name, "audesk-") {
				live[svc.Name] = svc
			}
		}
		undo, err := m.updateLive(live, want)
		if err != nil {
			return errors.Join(err, undo())
		}
		if !bytes.Equal(previous, encoded) {
			if err := writeConfig(m.cfg.Path, encoded); err != nil {
				return errors.Join(err, undo(), m.restoreConfig(previous))
			}
		}
	} else if !bytes.Equal(previous, encoded) {
		if err := writeConfig(m.cfg.Path, encoded); err != nil {
			return errors.Join(err, m.restoreConfig(previous))
		}
		if m.cfg.Reload != nil {
			if err := m.cfg.Reload(); err != nil {
				return errors.Join(err, m.restoreConfig(previous), m.cfg.Reload())
			}
		}
	}
	m.hosts = next
	return nil
}

func (m *Manager) restoreConfig(previous []byte) error {
	if previous != nil {
		return writeConfig(m.cfg.Path, previous)
	}
	err := os.Remove(m.cfg.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (m *Manager) updateLive(live map[string]service, want []service) (func() error, error) {
	desired := make(map[string]service, len(want))
	for _, svc := range want {
		desired[svc.Name] = svc
	}
	touched := make(map[string]bool)
	undo := func() error {
		var errs []error
		// Clear attempted listeners first, including a PUT whose bind failed after closing its old socket.
		for name := range touched {
			errs = append(errs, m.request("DELETE", name, nil, nil))
		}
		for name := range touched {
			if old, exists := live[name]; exists {
				errs = append(errs, m.request("POST", "", &old, nil))
			}
		}
		return errors.Join(errs...)
	}
	for name, old := range live {
		next, keep := desired[name]
		if keep && old.Addr == next.Addr {
			continue
		}
		touched[name] = true
		if err := m.request("DELETE", name, nil, nil); err != nil {
			return undo, err
		}
	}
	for _, svc := range want {
		method, name := "POST", ""
		if old, exists := live[svc.Name]; exists && old.Addr == svc.Addr {
			if matchesService(old, svc) {
				continue
			}
			method, name = "PUT", svc.Name
		}
		touched[svc.Name] = true
		if err := m.request(method, name, &svc, nil); err != nil {
			return undo, err
		}
	}
	return undo, nil
}

func matchesService(live, want service) bool {
	return live.Name == want.Name && live.Addr == want.Addr &&
		live.Handler.Type == want.Handler.Type && live.Listener.Type == want.Listener.Type &&
		len(live.Forwarder.Nodes) > 0 && live.Forwarder.Nodes[0].Addr == want.Forwarder.Nodes[0].Addr &&
		matchesMetadata(live.Handler.Metadata, want.Handler.Metadata) &&
		matchesMetadata(live.Listener.Metadata, want.Listener.Metadata)
}

func matchesMetadata(live, want map[string]any) bool {
	for key, expected := range want {
		found := false
		for actualKey, actual := range live {
			if strings.EqualFold(actualKey, key) && reflect.DeepEqual(actual, expected) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func (m *Manager) request(method, name string, svc *service, target any) error {
	endpoint := strings.TrimRight(m.cfg.AdminURL, "/") + "/config/services"
	if name != "" {
		endpoint += "/" + url.PathEscape(name)
	}
	var body io.Reader
	if svc != nil {
		encoded, err := json.Marshal(svc)
		if err != nil {
			return err
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequest(method, endpoint, body)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if m.cfg.Username != "" {
		req.SetBasicAuth(m.cfg.Username, m.cfg.Password)
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return fmt.Errorf("GOST admin %s: %w", method, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	var envelope struct {
		Code int `json:"code"`
	}
	_ = json.Unmarshal(data, &envelope)
	// GOST uses 400/code 40004 for a missing service in current 3.x.
	if method == "DELETE" && (resp.StatusCode == http.StatusNotFound || envelope.Code == 40004) {
		return nil
	}
	if resp.StatusCode/100 != 2 || envelope.Code != 0 {
		return fmt.Errorf("GOST admin %s returned HTTP %d (code %d)", method, resp.StatusCode, envelope.Code)
	}
	if target != nil {
		return json.Unmarshal(data, target)
	}
	return nil
}
