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
	ServerURL         string `json:"server_url"`
	HostID            string `json:"host_id"`
	HostName          string `json:"host_name"`
	HostToken         string `json:"-"` // Persisted exclusively in credentials.json (#35)
	ApolloCertSHA256  string `json:"apollo_cert_sha256"`
	STUNPort          int    `json:"stun_port"`
	RelayPort         int    `json:"relay_port"`
	RelayIPv4         string `json:"relay_ipv4,omitempty"`
	RelayIPv6         string `json:"relay_ipv6,omitempty"`
	WlanAlias         string `json:"wlan_alias,omitempty"`
	EnableSmallCursor bool   `json:"enable_small_cursor"`
	EnableAutoLock    bool   `json:"enable_auto_lock"`
	AutoLockDelaySec  int    `json:"auto_lock_delay_sec"`
}

type hostCredentials struct {
	HostID    string `json:"host_id"`
	HostToken string `json:"host_token"`
}

// PublicConfig is the secret-free view exposed over IPC and readable from settings.json.
type PublicConfig struct {
	Enrolled          bool   `json:"enrolled"`
	ServerURL         string `json:"server_url"`
	HostID            string `json:"host_id"`
	HostName          string `json:"host_name"`
	ApolloCertSHA256  string `json:"apollo_cert_sha256"`
	STUNPort          int    `json:"stun_port"`
	RelayPort         int    `json:"relay_port"`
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
		HostName:          name,
		STUNPort:          protocol.DefaultSTUNPort,
		RelayPort:         protocol.DefaultRelayPort,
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
		ServerURL:         c.ServerURL,
		HostID:            c.HostID,
		HostName:          c.HostName,
		ApolloCertSHA256:  c.ApolloCertSHA256,
		STUNPort:          c.STUNPort,
		RelayPort:         c.RelayPort,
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

// LoadConfig loads both settings.json and credentials.json (for the privileged host service).
func LoadConfig(path string) (HostConfig, error) {
	cfg := DefaultHostConfig()
	raw, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return cfg, err
		}
	} else {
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
		if creds.HostID != "" && creds.HostID == cfg.HostID {
			cfg.HostToken = creds.HostToken
		}
	} else if !errors.Is(cerr, os.ErrNotExist) {
		return DefaultHostConfig(), cerr
	}
	return cfg, nil
}

func SaveConfig(path string, cfg HostConfig) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	// Persist secret credentials separately BEFORE updating public settings.
	if cfg.HostToken != "" && cfg.HostID != "" {
		credsPath := CredentialsPathFor(path)
		if err := os.MkdirAll(filepath.Dir(credsPath), 0700); err != nil {
			return err
		}
		credsRaw, err := json.MarshalIndent(hostCredentials{
			HostID:    cfg.HostID,
			HostToken: cfg.HostToken,
		}, "", "  ")
		if err != nil {
			return err
		}
		if err := atomicWriteFile(credsPath, credsRaw, 0600); err != nil {
			return err
		}
	}
	encoded, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(path, encoded, 0644)
}

func normalizeDefaults(cfg *HostConfig) {
	if cfg.STUNPort == 0 {
		cfg.STUNPort = protocol.DefaultSTUNPort
	}
	if cfg.RelayPort == 0 {
		cfg.RelayPort = protocol.DefaultRelayPort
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
