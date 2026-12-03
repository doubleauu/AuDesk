package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"audesk/protocol"
)

const (
	DefaultDataDir        = `C:\ProgramData\AuDeskHost`
	DefaultAutoLockDelay  = 3
	DefaultConfigFileName = "settings.json"
	DefaultCredsSubdir    = "secrets"
	DefaultCredsFileName  = "credentials.json"
)

// HostConfig holds the full runtime configuration inside the privileged host service.
// Non-secret settings are persisted in settings.json; the host_token is isolated
// in credentials.json (SYSTEM + Administrators only, never readable by UI/Hook).
type HostConfig struct {
	ApolloHTTPPort    int    `json:"apollo_http_port"`
	WGPublicKey       string `json:"wg_public_key,omitempty"`
	WGServerPublicKey string `json:"wg_server_public_key,omitempty"`
	WGEndpointIPv4    string `json:"wg_endpoint_ipv4,omitempty"`
	WGEndpointIPv6    string `json:"wg_endpoint_ipv6,omitempty"`
	WGEndpointFamily  string `json:"wg_endpoint_family"`
	WGAssignedIP      string `json:"wg_assigned_ip,omitempty"`
	WGServerIP        string `json:"wg_server_ip,omitempty"`
	WGMTU             int    `json:"wg_mtu"`
	RelayPortOffset   int    `json:"relay_port_offset"`

	ServerURL         string `json:"server_url"`
	HostID            string `json:"host_id"`
	HostName          string `json:"host_name"`
	WGPrivateKey      string `json:"-"`
	HostToken         string `json:"-"` // Persisted exclusively in credentials.json (#35)
	ApolloCertSHA256  string `json:"apollo_cert_sha256"`
	RelayIPv4         string `json:"relay_ipv4,omitempty"`
	RelayIPv6         string `json:"relay_ipv6,omitempty"`
	WlanAlias         string `json:"wlan_alias,omitempty"`
	EnableSmallCursor bool   `json:"enable_small_cursor"`
	EnableAutoLock    bool   `json:"enable_auto_lock"`
	AutoLockDelaySec  int    `json:"auto_lock_delay_sec"`
}

type hostCredentials struct {
	WGPrivateKey string `json:"wg_private_key,omitempty"`
	HostID       string `json:"host_id"`
	HostToken    string `json:"host_token"`
}

// PublicConfig is the secret-free view exposed over IPC and readable from settings.json.
type PublicConfig struct {
	ApolloHTTPPort    int    `json:"apollo_http_port"`
	WGPublicKey       string `json:"wg_public_key,omitempty"`
	WGServerPublicKey string `json:"wg_server_public_key,omitempty"`
	WGEndpointIPv4    string `json:"wg_endpoint_ipv4,omitempty"`
	WGEndpointIPv6    string `json:"wg_endpoint_ipv6,omitempty"`
	WGEndpointFamily  string `json:"wg_endpoint_family"`
	WGAssignedIP      string `json:"wg_assigned_ip,omitempty"`
	WGServerIP        string `json:"wg_server_ip,omitempty"`
	WGMTU             int    `json:"wg_mtu"`
	RelayPortOffset   int    `json:"relay_port_offset"`

	Enrolled          bool   `json:"enrolled"`
	ServerURL         string `json:"server_url"`
	HostID            string `json:"host_id"`
	HostName          string `json:"host_name"`
	ApolloCertSHA256  string `json:"apollo_cert_sha256"`
	RelayIPv4         string `json:"relay_ipv4,omitempty"`
	RelayIPv6         string `json:"relay_ipv6,omitempty"`
	WlanAlias         string `json:"wlan_alias,omitempty"`
	EnableSmallCursor bool   `json:"enable_small_cursor"`
	EnableAutoLock    bool   `json:"enable_auto_lock"`
	AutoLockDelaySec  int    `json:"auto_lock_delay_sec"`
}

func DefaultConfigPath() string {
	if env := strings.TrimSpace(os.Getenv("AUDESK_HOST_CONFIG")); env != "" {
		return env
	}
	return filepath.Join(DefaultDataDir, DefaultConfigFileName)
}

func CredentialsPathFor(settingsPath string) string {
	return filepath.Join(filepath.Dir(settingsPath), DefaultCredsSubdir, DefaultCredsFileName)
}

func DefaultHostConfig() HostConfig {
	name, _ := os.Hostname()
	if strings.TrimSpace(name) == "" {
		name = "Windows-PC"
	}
	return HostConfig{
		HostName: name, ApolloHTTPPort: protocol.DefaultApolloHTTPPort, WGMTU: protocol.DefaultWGMTU, WGEndpointFamily: "auto",
		EnableSmallCursor: true,
		EnableAutoLock:    true,
		AutoLockDelaySec:  DefaultAutoLockDelay,
	}
}

func (c HostConfig) IsEnrolled() bool {
	return c.ServerURL != "" && protocol.IsHexID(c.HostID, 16) && c.HostToken != ""
}

func (c HostConfig) Public() PublicConfig {
	return PublicConfig{
		Enrolled:          c.IsEnrolled(),
		ApolloHTTPPort:    c.ApolloHTTPPort,
		WGPublicKey:       c.WGPublicKey,
		WGServerPublicKey: c.WGServerPublicKey,
		WGEndpointIPv4:    c.WGEndpointIPv4,
		WGEndpointIPv6:    c.WGEndpointIPv6,
		WGEndpointFamily:  c.WGEndpointFamily,
		WGAssignedIP:      c.WGAssignedIP,
		WGServerIP:        c.WGServerIP,
		WGMTU:             c.WGMTU,
		RelayPortOffset:   c.RelayPortOffset,

		ServerURL:         c.ServerURL,
		HostID:            c.HostID,
		HostName:          c.HostName,
		ApolloCertSHA256:  c.ApolloCertSHA256,
		RelayIPv4:         c.RelayIPv4,
		RelayIPv6:         c.RelayIPv6,
		WlanAlias:         c.WlanAlias,
		EnableSmallCursor: c.EnableSmallCursor,
		EnableAutoLock:    c.EnableAutoLock,
		AutoLockDelaySec:  c.AutoLockDelaySec,
	}
}

// LoadPublicSettings reads only non-secret settings.json (safe for UI/Hook in degraded mode).
func LoadPublicSettings(path string) (PublicConfig, error) {
	cfg := DefaultHostConfig()
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg.Public(), nil
		}
		return cfg.Public(), err
	}
	raw = bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf})
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return DefaultHostConfig().Public(), err
	}
	normalizeDefaults(&cfg)
	pub := cfg.Public()
	pub.Enrolled = cfg.ServerURL != "" && protocol.IsHexID(cfg.HostID, 16)
	return pub, nil
}

type legacyHostConfig struct {
	ServerURL         string `json:"server_url"`
	HostID            string `json:"host_id"`
	HostName          string `json:"host_name"`
	HostToken         string `json:"host_token"`
	ApolloCertSHA256  string `json:"apollo_cert_sha256"`
	RelayIPv4         string `json:"relay_ipv4,omitempty"`
	RelayIPv6         string `json:"relay_ipv6,omitempty"`
	WlanAlias         string `json:"wlan_alias,omitempty"`
	EnableSmallCursor bool   `json:"enable_small_cursor"`
	EnableAutoLock    bool   `json:"enable_auto_lock"`
	AutoLockDelaySec  int    `json:"auto_lock_delay_sec"`
}

// LoadConfig loads both settings.json and secrets/credentials.json (for the privileged host service).
// On upgrade from legacy single-file config.json, it transparently migrates host_token into
// secrets/credentials.json + settings.json and scrubs/removes the legacy plaintext token (#35).
func LoadConfig(path string) (HostConfig, error) {
	cfg := DefaultHostConfig()
	settingsExists := false
	raw, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return cfg, err
		}
	} else {
		settingsExists = true
		raw = bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf})
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return DefaultHostConfig(), err
		}
	}
	normalizeDefaults(&cfg)

	credsPath := CredentialsPathFor(path)
	if craw, cerr := os.ReadFile(credsPath); cerr == nil {
		craw = bytes.TrimPrefix(craw, []byte{0xef, 0xbb, 0xbf})
		var creds hostCredentials
		if err := json.Unmarshal(craw, &creds); err != nil {
			return DefaultHostConfig(), err
		}
		if creds.HostID == cfg.HostID {
			cfg.HostToken = creds.HostToken
			cfg.WGPrivateKey = creds.WGPrivateKey
		}
	} else if !errors.Is(cerr, os.ErrNotExist) {
		return DefaultHostConfig(), cerr
	}

	// Transparent one-time upgrade migration from legacy config.json -> settings.json + secrets/credentials.json (#35).
	if !cfg.IsEnrolled() && !settingsExists {
		legacyPath := filepath.Join(filepath.Dir(path), "config.json")
		if legacyPath != path {
			if lraw, lerr := os.ReadFile(legacyPath); lerr == nil {
				lraw = bytes.TrimPrefix(lraw, []byte{0xef, 0xbb, 0xbf})
				var legacy legacyHostConfig
				if json.Unmarshal(lraw, &legacy) == nil && legacy.HostToken != "" && protocol.IsHexID(legacy.HostID, 16) && legacy.ServerURL != "" {
					migrated := DefaultHostConfig()
					migrated.ServerURL = legacy.ServerURL
					migrated.HostID = legacy.HostID
					migrated.HostName = legacy.HostName
					migrated.HostToken = legacy.HostToken
					migrated.ApolloCertSHA256 = legacy.ApolloCertSHA256
					migrated.RelayIPv4 = legacy.RelayIPv4
					migrated.RelayIPv6 = legacy.RelayIPv6
					migrated.WlanAlias = legacy.WlanAlias
					migrated.EnableSmallCursor = legacy.EnableSmallCursor
					migrated.EnableAutoLock = legacy.EnableAutoLock
					migrated.AutoLockDelaySec = legacy.AutoLockDelaySec
					normalizeDefaults(&migrated)
					if saveErr := SaveConfig(path, migrated); saveErr == nil {
						// Scrub & remove legacy config.json so plaintext host_token does not linger on disk.
						_ = os.Remove(legacyPath)
						return migrated, nil
					}
					return migrated, nil
				}
			}
		}
	}
	return cfg, nil
}

func SaveConfig(path string, cfg HostConfig) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	credsPath := CredentialsPathFor(path)
	var prevCreds []byte
	var hadPrevCreds bool
	wroteCreds := false

	// Persist secret credentials separately BEFORE updating public settings,
	// with automatic rollback of credentials.json if settings.json write fails (#18, #35).
	if (cfg.HostToken != "" && cfg.HostID != "") || cfg.WGPrivateKey != "" {
		if old, err := os.ReadFile(credsPath); err == nil {
			prevCreds = old
			hadPrevCreds = true
		}
		if err := os.MkdirAll(filepath.Dir(credsPath), 0700); err != nil {
			return err
		}
		credsRaw, err := json.MarshalIndent(hostCredentials{
			HostID:       cfg.HostID,
			HostToken:    cfg.HostToken,
			WGPrivateKey: cfg.WGPrivateKey,
		}, "", "  ")
		if err != nil {
			return err
		}
		if err := atomicWriteFile(credsPath, credsRaw, 0600); err != nil {
			return err
		}
		wroteCreds = true
	}
	encoded, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		if wroteCreds {
			rollbackCreds(credsPath, hadPrevCreds, prevCreds)
		}
		return err
	}
	if err := atomicWriteFile(path, encoded, 0644); err != nil {
		if wroteCreds {
			rollbackCreds(credsPath, hadPrevCreds, prevCreds)
		}
		return err
	}
	return nil
}

func rollbackCreds(credsPath string, hadPrev bool, prev []byte) {
	if hadPrev {
		_ = atomicWriteFile(credsPath, prev, 0600)
	} else {
		_ = os.Remove(credsPath)
	}
}

func normalizeDefaults(cfg *HostConfig) {
	if cfg.ApolloHTTPPort == 0 {
		cfg.ApolloHTTPPort = protocol.DefaultApolloHTTPPort
	}
	if cfg.WGMTU == 0 {
		cfg.WGMTU = protocol.DefaultWGMTU
	}
	if cfg.WGEndpointFamily != "ipv4" && cfg.WGEndpointFamily != "ipv6" {
		cfg.WGEndpointFamily = "auto"
	}

	if cfg.AutoLockDelaySec < 0 || cfg.AutoLockDelaySec > 300 {
		cfg.AutoLockDelaySec = DefaultAutoLockDelay
	}
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".cfg-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	_ = tmp.Chmod(perm)
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
