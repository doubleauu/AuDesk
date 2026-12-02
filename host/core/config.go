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
	DefaultDataDir         = `C:\ProgramData\AuDeskHost`
	DefaultAutoLockDelay   = 3
	DefaultConfigFileName  = "config.json"
)

type HostConfig struct {
	ServerURL         string `json:"server_url"`
	HostID            string `json:"host_id"`
	HostName          string `json:"host_name"`
	HostToken         string `json:"host_token"`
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

// PublicConfig is the secret-free view exposed over IPC to the GUI.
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

func LoadConfig(path string) (HostConfig, error) {
	cfg := DefaultHostConfig()
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg, nil
		}
		return cfg, err
	}
	raw = bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf})
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return DefaultHostConfig(), err
	}
	if cfg.STUNPort == 0 {
		cfg.STUNPort = protocol.DefaultSTUNPort
	}
	if cfg.RelayPort == 0 {
		cfg.RelayPort = protocol.DefaultRelayPort
	}
	if cfg.AutoLockDelaySec < 0 || cfg.AutoLockDelaySec > 300 {
		cfg.AutoLockDelaySec = DefaultAutoLockDelay
	}
	return cfg, nil
}

func SaveConfig(path string, cfg HostConfig) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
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
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	_ = tmp.Chmod(0600)
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
