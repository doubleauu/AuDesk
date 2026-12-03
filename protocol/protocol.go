package protocol

import (
	"encoding/hex"
	"errors"
	"net/url"
	"regexp"
	"strings"
)

const (
	Version           = "0.1.0"
	DefaultSTUNPort   = 3478
	DefaultRelayPort  = 3479
	DefaultProbePort  = 49017
	MaxHostNameLen    = 64
	MaxDeviceNameLen  = 64
	MaxBodyBytes      = 64 * 1024
	DefaultLanTTLSecs = 75
)

var (
	reBase64URL = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	reHexLower  = regexp.MustCompile(`^[0-9a-f]+$`)
)

type HealthResponse struct {
	Status    string `json:"status"`
	Version   string `json:"version"`
	Revision  string `json:"revision"`
	STUNPort  int    `json:"stun_port"`
	RelayPort int    `json:"relay_port"`
}

type EnrollHostRequest struct {
	Name             string `json:"name"`
	ApolloCertSHA256 string `json:"apollo_cert_sha256"`
}

type RotateHostRequest struct {
	Name             string `json:"name,omitempty"`
	ApolloCertSHA256 string `json:"apollo_cert_sha256,omitempty"`
}

type EnrollHostResponse struct {
	HostID    string `json:"host_id"`
	HostToken string `json:"host_token"`
	STUNPort  int    `json:"stun_port"`
	RelayPort int    `json:"relay_port"`
	RelayIPv4 string `json:"relay_ipv4,omitempty"`
	RelayIPv6 string `json:"relay_ipv6,omitempty"`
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
	HostID           string `json:"host_id"`
	HostName         string `json:"host_name"`
	ApolloCertSHA256 string `json:"apollo_cert_sha256"`
	ClientCertSHA256 string `json:"client_cert_sha256"`
	STUNPort         int    `json:"stun_port"`
	RelayPort        int    `json:"relay_port"`
	RelayIPv4        string `json:"relay_ipv4,omitempty"`
	RelayIPv6        string `json:"relay_ipv6,omitempty"`
}

type ClientSummary struct {
	ClientCertSHA256 string `json:"client_cert_sha256"`
	DeviceName       string `json:"device_name"`
	PairedAt         int64  `json:"paired_at"`
	LastSeenAt       int64  `json:"last_seen_at,omitempty"`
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
	Available bool   `json:"available"`
	IPv4      string `json:"ipv4,omitempty"`
	Prefix    int    `json:"prefix,omitempty"`
	UDPPort   int    `json:"udp_port,omitempty"`
	ProbeKey  string `json:"probe_key,omitempty"`
	IPv6      string `json:"ipv6,omitempty"`
	ExpiresIn int    `json:"expires_in,omitempty"`
	STUNPort  int    `json:"stun_port"`
	RelayPort int    `json:"relay_port"`
	RelayIPv4 string `json:"relay_ipv4,omitempty"`
	RelayIPv6 string `json:"relay_ipv6,omitempty"`
}

type ICEDescription struct {
	Username    string   `json:"username"`
	Password    string   `json:"password"`
	Candidates  []string `json:"candidates"`
	Fingerprint string   `json:"fingerprint"`
}

type RelayOffer struct {
	Fingerprint string `json:"fingerprint"`
	Family      string `json:"family,omitempty"` // "ipv6", "ipv4", or "any"
}

type RelayAnswer struct {
	Fingerprint string `json:"fingerprint"`
}

type RelayTicket struct {
	SessionID       string `json:"session_id"`
	Token           string `json:"token"`
	Port            int    `json:"port"`
	IPv4            string `json:"ipv4,omitempty"`
	IPv6            string `json:"ipv6,omitempty"`
	PeerFingerprint string `json:"peer_fingerprint,omitempty"`
}

const (
	SessionModeICE   = "ice"
	SessionModeRelay = "relay"
)

type CreateSessionRequest struct {
	Mode       string          `json:"mode"`
	ICEOffer   *ICEDescription `json:"ice_offer,omitempty"`
	RelayOffer *RelayOffer     `json:"relay_offer,omitempty"`
}

type CreateSessionResponse struct {
	ID    string       `json:"id"`
	Mode  string       `json:"mode"`
	Relay *RelayTicket `json:"relay,omitempty"`
}

type PendingSession struct {
	ID               string          `json:"id"`
	Mode             string          `json:"mode"`
	ClientCertSHA256 string          `json:"client_cert_sha256"`
	ICEOffer         *ICEDescription `json:"ice_offer,omitempty"`
	Relay            *RelayTicket    `json:"relay,omitempty"`
}

type PendingSessionResponse struct {
	Pending           *PendingSession `json:"pending"`
	RevokedClients    []string        `json:"revoked_clients,omitempty"`
	CancelledSessions []string        `json:"cancelled_sessions,omitempty"`
	RevokedSeq        uint64          `json:"revoked_seq,omitempty"` // Acknowledges both event types.
}

type SessionRejectRequest struct {
	Reason string `json:"reason"` // "busy", "cancelled"
}

type SessionAnswerRequest struct {
	ICEAnswer   *ICEDescription `json:"ice_answer,omitempty"`
	RelayAnswer *RelayAnswer    `json:"relay_answer,omitempty"`
}

type SessionStatusResponse struct {
	Status      string          `json:"status"` // "pending", "answered", "busy", "cancelled", "expired"
	Mode        string          `json:"mode,omitempty"`
	ICEAnswer   *ICEDescription `json:"ice_answer,omitempty"`
	RelayAnswer *RelayAnswer    `json:"relay_answer,omitempty"`
}

type PairURI struct {
	ServerURL        string
	HostID           string
	HostName         string
	ApolloCertSHA256 string
	PairCode         string
}

func FormatPairURI(p PairURI) (string, error) {
	if _, err := ValidateHTTPSURL(p.ServerURL); err != nil {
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
	q.Set("server", strings.TrimRight(p.ServerURL, "/"))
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
