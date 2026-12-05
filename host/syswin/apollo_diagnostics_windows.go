//go:build windows

package syswin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"audesk/host/core"

	"golang.org/x/sys/windows"
)

var displayClass = windows.GUID{Data1: 0x4d36e968, Data2: 0xe325, Data3: 0x11ce, Data4: [8]byte{0xbf, 0xc1, 0x08, 0x00, 0x2b, 0xe1, 0x03, 0x18}}

type virtualAdapter struct {
	id      string
	started bool
}

func isSudoVDAID(ids []string) bool {
	for _, id := range ids {
		switch strings.ToLower(id) {
		case `root\sudomaker\sudovda`, `sudomaker\sudovda`:
			return true
		}
	}
	return false
}

func sudoVDAAdapters() ([]virtualAdapter, error) {
	devices, err := windows.SetupDiGetClassDevsEx(&displayClass, "", 0, windows.DIGCF_PRESENT, 0, "")
	if err != nil {
		return nil, err
	}
	defer devices.Close()
	var adapters []virtualAdapter
	for index := 0; ; index++ {
		device, err := devices.EnumDeviceInfo(index)
		if errors.Is(err, windows.ERROR_NO_MORE_ITEMS) {
			return adapters, nil
		}
		if err != nil {
			return nil, err
		}
		property, err := devices.DeviceRegistryProperty(device, windows.SPDRP_HARDWAREID)
		if errors.Is(err, windows.ERROR_INVALID_DATA) || errors.Is(err, windows.ERROR_NOT_FOUND) {
			continue
		}
		if err != nil {
			return nil, err
		}
		ids, _ := property.([]string)
		if !isSudoVDAID(ids) {
			continue
		}
		id, err := devices.DeviceInstanceID(device)
		if err != nil {
			return nil, err
		}
		var flags, problem uint32
		err = windows.CM_Get_DevNode_Status(&flags, &problem, device.DevInst, 0)
		adapters = append(adapters, virtualAdapter{id: id, started: err == nil && problem == 0 && flags&windows.DN_STARTED != 0})
	}
}

func SudoVDADeviceState() string {
	adapters, err := sudoVDAAdapters()
	if err != nil {
		return "unknown"
	}
	if len(adapters) == 0 {
		return "missing"
	}
	for _, adapter := range adapters {
		if !adapter.started {
			return "not_ready"
		}
	}
	return "ready"
}

// RestartSudoVDA restarts only present devices with the SudoVDA hardware ID.
func RestartSudoVDA(ctx context.Context) error {
	adapters, err := sudoVDAAdapters()
	if err != nil {
		return errors.New("could not enumerate Windows display devices")
	}
	if len(adapters) == 0 {
		return errors.New("SudoMaker virtual display adapter not found")
	}
	root, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	for _, adapter := range adapters {
		cmd := exec.CommandContext(ctx, filepath.Join(root, "pnputil.exe"), "/restart-device", adapter.id)
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		if err := cmd.Run(); err != nil {
			return errors.New("Windows could not restart the SudoMaker display adapter")
		}
	}
	ready, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		if SudoVDADeviceState() == "ready" {
			return nil
		}
		select {
		case <-ready.Done():
			return errors.New("Windows did not confirm that the SudoMaker display adapter restarted")
		case <-ticker.C:
		}
	}
}

func apolloConfigValue(dir, key string) string {
	values := apolloConfigValues(dir, key)
	if len(values) != 0 {
		return values[len(values)-1]
	}
	return ""
}

func apolloConfigValues(dir, key string) []string {
	raw, err := os.ReadFile(filepath.Join(dir, "config", "sunshine.conf"))
	if err != nil {
		return nil
	}
	var values []string
	for _, line := range strings.Split(strings.TrimPrefix(string(raw), "\ufeff"), "\n") {
		name, rest, ok := strings.Cut(line, "=")
		if ok && strings.TrimSpace(name) == key {
			rest, _, _ = strings.Cut(rest, "#")
			values = append(values, strings.Trim(strings.TrimSpace(rest), "\"'"))
		}
	}
	return values
}

func apolloDataPath(dir, key, fallback string) string {
	path := apolloConfigValue(dir, key)
	if path == "" {
		path = fallback
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, "config", path)
	}
	return filepath.Clean(path)
}

const apolloLogTailBytes = 512 << 10

var apolloLogLine = regexp.MustCompile(`^\[(\d{4}-\d\d-\d\d \d\d:\d\d:\d\d)(?:\.\d+)?\]: (Info|Warning|Error|Fatal): (.*)$`)
var apolloDisplayName = regexp.MustCompile(`^Virtual Display created at (\\\\\.\\DISPLAY[0-9]+)$`)
var apolloVersionLine = regexp.MustCompile(`^(?:Apollo|Sunshine) version: (v?[0-9]+\.[0-9]+\.[0-9]+)\b`)

// ReadApolloLog keeps a small tail and emits only recognized diagnostic events.
// Apollo can log HTTP headers, credentials and client details, so unknown lines
// and variable fields other than the validated Windows display name are omitted.
func ReadApolloLog(dir string) ([]core.LogEntry, error) {
	path := apolloDataPath(dir, "log_path", "sunshine.log")
	if strings.HasPrefix(path, `\\`) {
		return nil, errors.New("Apollo log is not on a local filesystem")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	stat, err := file.Stat()
	if err != nil || !stat.Mode().IsRegular() {
		return nil, errors.New("Apollo log is not a regular file")
	}
	offset := max(0, stat.Size()-apolloLogTailBytes)
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(file, apolloLogTailBytes))
	if err != nil {
		return nil, err
	}
	if offset > 0 {
		_, raw, _ = bytes.Cut(raw, []byte{'\n'})
	}
	return parseApolloLogs(string(raw)), nil
}

func parseApolloLogs(raw string) []core.LogEntry {
	entries := make([]core.LogEntry, 0, 32)
	for _, line := range strings.Split(raw, "\n") {
		match := apolloLogLine.FindStringSubmatch(strings.TrimSuffix(line, "\r"))
		if match == nil {
			continue
		}
		message := apolloDiagnosticMessage(match[3])
		if message == "" {
			continue
		}
		level := strings.ToUpper(match[2])
		if level == "WARNING" {
			level = "WARN"
		}
		if level == "FATAL" {
			level = "ERROR"
		}
		entries = append(entries, core.LogEntry{Timestamp: match[1], Level: level, Component: "apollo-native", Message: message})
	}
	return entries[max(0, len(entries)-150):]
}

func apolloDiagnosticMessage(line string) string {
	if match := apolloDisplayName.FindStringSubmatch(line); match != nil {
		return "Virtual Display created at " + match[1]
	}
	if match := apolloVersionLine.FindStringSubmatch(line); match != nil {
		return "Apollo version " + match[1]
	}
	switch {
	case line == "CLIENT CONNECTED", line == "CLIENT DISCONNECTED",
		line == "Virtual Display removed successfully":
		return line
	case strings.HasPrefix(line, "Virtual Display creation failed"):
		return "Apollo could not create or enumerate the virtual display"
	case strings.HasPrefix(line, "Virtual Display remove failed"):
		return "Apollo could not remove the virtual display"
	case strings.HasPrefix(line, "Session resuming"):
		return "Apollo session resuming"
	case strings.HasPrefix(line, "Session pausing"):
		return "Apollo session pausing"
	case strings.HasPrefix(line, "No compatible capture formats"):
		return "No compatible capture formats for the encoder"
	case strings.HasPrefix(line, "Display device session failed"):
		return "Display device session failed to initialize"
	case strings.HasPrefix(line, "Couldn't bind Control server"):
		return "Apollo could not bind its control stream"
	case strings.HasPrefix(line, "Configuration UI available"):
		return "Apollo management UI is available"
	case strings.HasPrefix(line, "Initializing Encoder"), strings.HasPrefix(line, "Trying encoder"):
		return "Apollo initializing the encoder"
	case strings.HasPrefix(line, "Found H.264 encoder"):
		return "Apollo found an H.264 encoder"
	case strings.HasPrefix(line, "Found HEVC encoder"):
		return "Apollo found an HEVC encoder"
	case strings.HasPrefix(line, "Found AV1 encoder"):
		return "Apollo found an AV1 encoder"
	default:
		return ""
	}
}

func latestVirtualDisplay(entries []core.LogEntry, started time.Time) (state, name string) {
	if started.IsZero() {
		return "unknown", ""
	}
	for i := len(entries) - 1; i >= 0; i-- {
		observed, err := time.ParseInLocation("2006-01-02 15:04:05", entries[i].Timestamp, time.Local)
		if err != nil || observed.Before(started.Truncate(time.Second)) {
			break
		}
		message := entries[i].Message
		if match := apolloDisplayName.FindStringSubmatch(message); match != nil {
			return "created", match[1]
		}
		switch message {
		case "Virtual Display removed successfully":
			return "removed", ""
		case "Apollo could not create or enumerate the virtual display", "Apollo could not remove the virtual display":
			return "failed", ""
		}
	}
	return "unknown", ""
}

type apolloStateFile struct {
	Root *struct {
		NamedDevices []struct {
			UUID string `json:"uuid"`
			Cert string `json:"cert"`
			Name string `json:"name"`
		} `json:"named_devices"`
		LegacyDevices []struct {
			Certs []string `json:"certs"`
		} `json:"devices"`
	} `json:"root"`
}

type ApolloPairing struct {
	Fingerprint string
	UUID        string
	Name        string
}

// ReadApolloPairings reads only the pairing identities. The state file can
// also contain Apollo credentials, which must never reach IPC or logs.
func ReadApolloPairings(dir string) ([]ApolloPairing, error) {
	path := apolloDataPath(dir, "file_state", "sunshine_state.json")
	if strings.HasPrefix(path, `\\`) {
		return nil, errors.New("Apollo pairing state is not on a local filesystem")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	stat, err := file.Stat()
	if err != nil || !stat.Mode().IsRegular() || stat.Size() > 4<<20 {
		return nil, errors.New("Apollo pairing state is unavailable")
	}
	var state apolloStateFile
	if err := json.NewDecoder(io.LimitReader(file, 4<<20)).Decode(&state); err != nil {
		return nil, errors.New("could not read Apollo pairing state")
	}
	if state.Root == nil {
		return nil, errors.New("Apollo pairing state is missing its device data")
	}
	var result []ApolloPairing
	for _, device := range state.Root.NamedDevices {
		if _, err := windows.GUIDFromString("{" + device.UUID + "}"); err != nil {
			return nil, errors.New("Apollo pairing state contains an invalid device ID")
		}
		fingerprint, err := apolloPairingFingerprint(device.Cert)
		if err != nil {
			return nil, err
		}
		result = append(result, ApolloPairing{Fingerprint: fingerprint, UUID: device.UUID, Name: strings.TrimSpace(device.Name)})
	}
	for _, device := range state.Root.LegacyDevices {
		for _, cert := range device.Certs {
			fingerprint, err := apolloPairingFingerprint(cert)
			if err != nil {
				return nil, err
			}
			result = append(result, ApolloPairing{Fingerprint: fingerprint})
		}
	}
	return result, nil
}

func apolloPairingFingerprint(cert string) (string, error) {
	block, _ := pem.Decode([]byte(cert))
	if block == nil || block.Type != "CERTIFICATE" {
		return "", errors.New("Apollo pairing state contains an invalid certificate")
	}
	if _, err := x509.ParseCertificate(block.Bytes); err != nil {
		return "", errors.New("Apollo pairing state contains an invalid certificate")
	}
	sum := sha256.Sum256(block.Bytes)
	return hex.EncodeToString(sum[:]), nil
}

func apolloPairingIndex(dir string) (map[string][]string, error) {
	pairings, err := ReadApolloPairings(dir)
	if err != nil {
		return nil, err
	}
	index := make(map[string][]string)
	for _, pairing := range pairings {
		if pairing.UUID == "" {
			return nil, errors.New("Apollo pairing state does not identify all paired devices")
		}
		index[pairing.Fingerprint] = append(index[pairing.Fingerprint], pairing.UUID)
	}
	return index, nil
}

func apolloConfiguredPort(dir string) int {
	var port int
	for _, value := range apolloConfigValues(dir, "port") {
		if candidate, err := strconv.Atoi(value); err == nil && candidate >= 6 && candidate <= 65514 {
			port = candidate
		}
	}
	return port
}

func apolloConfigEnabled(dir, key string) bool {
	switch strings.ToLower(apolloConfigValue(dir, key)) {
	case "enabled", "on", "true", "yes", "1":
		return true
	default:
		return false
	}
}
