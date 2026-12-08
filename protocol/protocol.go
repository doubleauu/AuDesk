package protocol

import (
	"encoding/hex"
	"errors"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

const (
	Version           = "0.2.9"
	DefaultProbePort  = 49017
	MaxHostNameLen    = 64
	MaxDeviceNameLen  = 64
	MaxBodyBytes      = 64 * 1024
	DefaultLanTTLSecs = 75
)

var (
	reBase64URL = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	reHexLower  = regexp.MustCompile(`^[0-9a-f]+$`)
	reDNSLabel  = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
	reDigits    = regexp.MustCompile(`^[0-9]+$`)
)

type HealthResponse struct {
	WGPort      int    `json:"wg_port"`
	WGInterface string `json:"wg_interface"`
	Status      string `json:"status"`
	Version     string `json:"version"`
	Revision    string `json:"revision"`
}

type EnrollHostRequest struct {
	WGPublicKey      string `json:"wg_public_key,omitempty"`
	ApolloHTTPPort   int    `json:"apollo_http_port,omitempty"`
	Name             string `json:"name"`
	ApolloCertSHA256 string `json:"apollo_cert_sha256"`
}

type RotateHostRequest struct {
	WGPublicKey      string `json:"wg_public_key,omitempty"`
	ApolloHTTPPort   int    `json:"apollo_http_port,omitempty"`
	Name             string `json:"name,omitempty"`
	ApolloCertSHA256 string `json:"apollo_cert_sha256,omitempty"`
}

type EnrollHostResponse struct {
	WGServerPublicKey string `json:"wg_server_public_key"`
	WGEndpointIPv4    string `json:"wg_endpoint_ipv4"`
	WGEndpointIPv6    string `json:"wg_endpoint_ipv6"`
	WGAssignedIP      string `json:"wg_assigned_ip"`
	WGServerIP        string `json:"wg_server_ip"`
	WGSubnetCIDR      string `json:"wg_subnet_cidr"`
	WGMTU             int    `json:"wg_mtu"`
	RelayPortOffset   int    `json:"relay_port_offset"`
	ApolloHTTPPort    int    `json:"apollo_http_port"`
	HostID            string `json:"host_id"`
	HostToken         string `json:"host_token"`
	RelayIPv4         string `json:"relay_ipv4,omitempty"`
	RelayIPv6         string `json:"relay_ipv6,omitempty"`
}

type CreatePairCodeRequest struct {
	TTLSeconds int `json:"ttl_seconds,omitempty"`
}

type CreatePairCodeResponse struct {
	PairCode  string `json:"pair_code"`
	ExpiresAt int64  `json:"expires_at"`
	PairURI   string `json:"pair_uri,omitempty"`
}

type ClaimPairRequest struct {
	PairCode      string `json:"pair_code"`
	DeviceName    string `json:"device_name"`
	ClientCertPEM string `json:"client_cert_pem"`
}

type ClaimPairResponse struct {
	RelayPortOffset  int    `json:"relay_port_offset"`
	ApolloHTTPPort   int    `json:"apollo_http_port"`
	HostID           string `json:"host_id"`
	HostName         string `json:"host_name"`
	ApolloCertSHA256 string `json:"apollo_cert_sha256"`
	ClientCertSHA256 string `json:"client_cert_sha256"`
	RelayIPv4        string `json:"relay_ipv4,omitempty"`
	RelayIPv6        string `json:"relay_ipv6,omitempty"`
}

type ClientSummary struct {
	ClientCertSHA256 string              `json:"client_cert_sha256"`
	DeviceName       string              `json:"device_name"`
	PairedAt         int64               `json:"paired_at"`
	LastSeenAt       int64               `json:"last_seen_at,omitempty"`
	ApolloPairing    string              `json:"apollo_pairing,omitempty"`
	Stream           *ClientStreamReport `json:"stream,omitempty"`
}

// ClientStreamReport carries a current client-side sample without network addresses.
type ClientStreamReport struct {
	Route          string `json:"route"`
	FrameLossBP    *int   `json:"frame_loss_bp,omitempty"`
	ControlRTTMS   *int   `json:"control_rtt_ms,omitempty"`
	ObservedAt     int64  `json:"observed_at,omitempty"`
	CursorStreamID string `json:"cursor_stream_id,omitempty"`
}

type ListClientsResponse struct {
	HostID  string          `json:"host_id"`
	Clients []ClientSummary `json:"clients"`
}

type LanRoutePublish struct {
	IPv4     string `json:"ipv4"`
	Prefix   int    `json:"prefix"`
	UDPPort  int    `json:"udp_port"`
	ProbeKey string `json:"probe_key"`
	IPv6     string `json:"ipv6,omitempty"`
}

type LanRouteResponse struct {
	P2PSTUN         []string `json:"p2p_stun,omitempty"`
	HostName        string   `json:"host_name"`
	RelayPortOffset int      `json:"relay_port_offset"`
	ApolloHTTPPort  int      `json:"apollo_http_port"`
	Available       bool     `json:"available"`
	IPv4            string   `json:"ipv4,omitempty"`
	Prefix          int      `json:"prefix,omitempty"`
	UDPPort         int      `json:"udp_port,omitempty"`
	ProbeKey        string   `json:"probe_key,omitempty"`
	IPv6            string   `json:"ipv6,omitempty"`
	ExpiresIn       int      `json:"expires_in,omitempty"`
	RelayIPv4       string   `json:"relay_ipv4,omitempty"`
	RelayIPv6       string   `json:"relay_ipv6,omitempty"`
}

type PairURI struct {
	ServerURL        string
	HostID           string
	HostName         string
	ApolloCertSHA256 string
	PairCode         string
}

func FormatPairURI(p PairURI) (string, error) {
	serverURL, err := ValidateHTTPSURL(p.ServerURL)
	if err != nil {
		return "", err
	}
	if !IsHexID(p.HostID, 16) {
		return "", errors.New("invalid host_id")
	}
	cert, err := NormalizeFingerprint(p.ApolloCertSHA256)
	if err != nil {
		return "", err
	}
	if !IsBase64URL(p.PairCode, 32, 64) {
		return "", errors.New("invalid pair_code")
	}
	q := url.Values{}
	q.Set("v", "2")
	q.Set("server", serverURL)
	q.Set("host", p.HostID)
	if strings.TrimSpace(p.HostName) != "" {
		q.Set("name", strings.TrimSpace(p.HostName))
	}
	q.Set("cert", cert)
	q.Set("code", p.PairCode)
	return "audesk://pair?" + q.Encode(), nil
}

func ParsePairURI(raw string) (PairURI, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "audesk" || u.Host != "pair" {
		return PairURI{}, errors.New("invalid audesk pair URI")
	}
	q := u.Query()
	if q.Get("v") != "2" {
		return PairURI{}, errors.New("unsupported pair URI version")
	}
	serverURL, err := ValidateHTTPSURL(q.Get("server"))
	if err != nil {
		return PairURI{}, err
	}
	hostID := q.Get("host")
	if !IsHexID(hostID, 16) {
		return PairURI{}, errors.New("invalid host_id in pair URI")
	}
	cert, err := NormalizeFingerprint(q.Get("cert"))
	if err != nil {
		return PairURI{}, err
	}
	code := q.Get("code")
	if !IsBase64URL(code, 32, 64) {
		return PairURI{}, errors.New("invalid pair_code in pair URI")
	}
	name := strings.TrimSpace(q.Get("name"))
	if len(name) > MaxHostNameLen {
		name = name[:MaxHostNameLen]
	}
	return PairURI{
		ServerURL:        serverURL,
		HostID:           hostID,
		HostName:         name,
		ApolloCertSHA256: cert,
		PairCode:         code,
	}, nil
}

func ValidateHTTPSURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if strings.ContainsAny(trimmed, "?#") {
		return "", errors.New("server URL must not contain query or fragment delimiters")
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("server URL must be a clean https:// origin")
	}
	if (u.Path != "" && u.Path != "/") || (u.RawPath != "" && u.RawPath != "/") {
		return "", errors.New("server URL must be a root https:// origin without a path prefix")
	}
	host := u.Hostname()
	addr, ipErr := netip.ParseAddr(host)
	switch {
	case strings.HasPrefix(u.Host, "["):
		if ipErr != nil || !addr.Is6() || addr.Is4In6() || addr.Zone() != "" {
			return "", errors.New("server URL must contain a valid bracketed IPv6 address")
		}
	case ipErr == nil:
		if !addr.Is4() || addr.String() != host {
			return "", errors.New("server URL must contain a canonical IPv4 or bracketed IPv6 address")
		}
	default:
		labels := strings.Split(host, ".")
		if len(host) > 253 || reDigits.MatchString(labels[len(labels)-1]) {
			return "", errors.New("server URL must contain a valid DNS name or IP address")
		}
		for _, label := range labels {
			if !reDNSLabel.MatchString(label) {
				return "", errors.New("server URL must contain a valid DNS name or IP address")
			}
		}
	}
	if rawPort := u.Port(); rawPort != "" || strings.HasSuffix(u.Host, ":") {
		if port, err := strconv.ParseUint(rawPort, 10, 16); err != nil || port == 0 {
			return "", errors.New("server URL port must be between 1 and 65535")
		}
	}
	return strings.TrimRight(trimmed, "/"), nil
}

func NormalizeFingerprint(raw string) (string, error) {
	clean := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(raw), ":", ""))
	if len(clean) != 64 {
		return "", errors.New("SHA-256 fingerprint must be 64 hex characters")
	}
	if _, err := hex.DecodeString(clean); err != nil {
		return "", errors.New("SHA-256 fingerprint contains non-hex characters")
	}
	return clean, nil
}

func IsHexID(s string, exactLen int) bool {
	return len(s) == exactLen && reHexLower.MatchString(s)
}

func IsBase64URL(s string, minLen, maxLen int) bool {
	return len(s) >= minLen && len(s) <= maxLen && reBase64URL.MatchString(s)
}

func SanitizeLabel(s string, maxLen int) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > maxLen {
		return "", errors.New("label must be non-empty and within length limit")
	}
	for _, r := range s {
		if r < 32 || r == 127 {
			return "", errors.New("label contains control characters")
		}
	}
	return s, nil
}

type HostStatusResponse struct {
	WGLatestHandshake int64              `json:"wg_latest_handshake"`
	WGConnected       bool               `json:"wg_connected"`
	WGEndpointIPv4    string             `json:"wg_endpoint_ipv4,omitempty"`
	WGEndpointIPv6    string             `json:"wg_endpoint_ipv6,omitempty"`
	RelayIPv4         string             `json:"relay_ipv4,omitempty"`
	RelayIPv6         string             `json:"relay_ipv6,omitempty"`
	RelayPortOffset   int                `json:"relay_port_offset,omitempty"`
	WGMTU             int                `json:"wg_mtu,omitempty"`
	RelayCursor       *RelayCursorDemand `json:"relay_cursor,omitempty"`
}
