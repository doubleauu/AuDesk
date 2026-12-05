//go:build windows

package wg

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const (
	serviceName    = "WireGuardTunnel$" + TunnelName
	secretDirSDDL  = "O:SYD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"
	secretFileSDDL = "O:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)"
)

type WindowsManager struct {
	mu          sync.Mutex
	path        string
	installDir  string
	firewallKey string
}

func NewWindowsManager(secretsDir string) (*WindowsManager, error) {
	path, err := filepath.Abs(filepath.Join(secretsDir, TunnelName+".conf"))
	if err != nil {
		return nil, err
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return &WindowsManager{path: path, installDir: filepath.Dir(exe)}, nil
}

// ProtectSecrets applies an exact inheritable DACL and repairs any legacy file ACL.
func ProtectSecrets(dir string) error {
	if err := checkSecretPath(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if err := setSecretACL(dir, secretDirSDDL); err != nil {
		return err
	}
	for _, file := range []string{"credentials.json", TunnelName + ".conf", "apollo-session.dpapi"} {
		if err := setSecretACL(filepath.Join(dir, file), secretFileSDDL); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func checkSecretPath(path string) error {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	for current := absolute; ; current = filepath.Dir(current) {
		name, err := windows.UTF16PtrFromString(current)
		if err != nil {
			return err
		}
		attributes, err := windows.GetFileAttributes(name)
		if err == nil && attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return errors.New("unexpected reparse point in AuDesk secrets path")
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if filepath.Dir(current) == current {
			return nil
		}
	}
}

func setSecretACL(path, sddl string) error {
	if err := checkSecretPath(path); err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		owner, nil, dacl, nil)
}

func (m *WindowsManager) binaries() (wireguard, wg string, err error) {
	for _, dir := range []string{filepath.Join(m.installDir, "wireguard"), `C:\Program Files\WireGuard`} {
		wireguard = filepath.Join(dir, "wireguard.exe")
		wg = filepath.Join(dir, "wg.exe")
		a, errA := os.Stat(wireguard)
		b, errB := os.Stat(wg)
		if errA == nil && errB == nil && a.Mode().IsRegular() && b.Mode().IsRegular() {
			return wireguard, wg, nil
		}
	}
	return "", "", errors.New("WireGuard binaries not found")
}

func runWindows(exe string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	return cmd.Output()
}

func statusService() (svc.State, error) {
	manager, err := mgr.Connect()
	if err != nil {
		return 0, err
	}
	defer manager.Disconnect()
	service, err := manager.OpenService(serviceName)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer service.Close()
	status, err := service.Query()
	return status.State, err
}

func waitForTunnelRemoval() error {
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		state, err := statusService()
		if err == nil && state == 0 {
			return nil
		}
		if err != nil && !errors.Is(err, windows.ERROR_SERVICE_MARKED_FOR_DELETE) {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.New("AuDesk WireGuard service removal timed out")
}

func waitForTunnelReady() error {
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		state, err := statusService()
		if err != nil {
			return err
		}
		if state == svc.Running {
			if _, err := net.InterfaceByName(TunnelName); err == nil {
				return nil
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	return errors.New("AuDesk WireGuard adapter readiness timed out")
}

func uninstallTunnel(wireguard string) error {
	if _, err := runWindows(wireguard, "/uninstalltunnelservice", TunnelName); err != nil {
		return fmt.Errorf("remove AuDesk WireGuard service: %w", err)
	}
	return waitForTunnelRemoval()
}

func (m *WindowsManager) EnsureTunnel(cfg TunnelConfig) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, err := RenderConfig(cfg)
	if err != nil {
		return err
	}
	wireguard, _, err := m.binaries()
	if err != nil {
		return err
	}
	if err := checkSecretPath(m.path); err != nil {
		return err
	}
	previous, err := os.ReadFile(m.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	state, err := statusService()
	if errors.Is(err, windows.ERROR_SERVICE_MARKED_FOR_DELETE) {
		state, err = 0, waitForTunnelRemoval()
	}
	if err != nil {
		return err
	}
	if bytes.Equal(previous, data) && (state == svc.Running || state == svc.StartPending) {
		return waitForTunnelReady()
	}
	if err := ProtectSecrets(filepath.Dir(m.path)); err != nil {
		return err
	}
	if state != 0 {
		if err := uninstallTunnel(wireguard); err != nil {
			return err
		}
	}
	restore := func() error {
		m.firewallKey = ""
		if previous == nil {
			err := os.Remove(m.path)
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if err := writeTunnel(m.path, previous); err != nil {
			return err
		}
		if state == svc.Running || state == svc.StartPending {
			if _, err := runWindows(wireguard, "/installtunnelservice", m.path); err != nil {
				return err
			}
			return waitForTunnelReady()
		}
		return nil
	}
	if err := writeTunnel(m.path, data); err != nil {
		return errors.Join(err, restore())
	}
	_, err = runWindows(wireguard, "/installtunnelservice", m.path)
	if err == nil {
		err = waitForTunnelReady()
	}
	if err != nil {
		m.firewallKey = ""
		// Installation or adapter startup may fail after creating the service.
		if now, queryErr := statusService(); queryErr == nil && now != 0 {
			if removeErr := uninstallTunnel(wireguard); removeErr != nil {
				return errors.Join(fmt.Errorf("install AuDesk WireGuard service: %w", err), removeErr)
			}
		}
		return errors.Join(fmt.Errorf("install AuDesk WireGuard service: %w", err), restore())
	}
	// Firewall rules bind the adapter alias. Apply them again after recreating it.
	m.firewallKey = ""
	return nil
}

func (m *WindowsManager) RemoveTunnel() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.firewallKey = ""
	state, err := statusService()
	if errors.Is(err, windows.ERROR_SERVICE_MARKED_FOR_DELETE) {
		state, err = 0, waitForTunnelRemoval()
	}
	if err != nil {
		return err
	}
	if state != 0 {
		wireguard, _, err := m.binaries()
		if err != nil {
			return err
		}
		if err := uninstallTunnel(wireguard); err != nil {
			return err
		}
	}
	err = os.Remove(m.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (m *WindowsManager) Status() TunnelStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	state, err := statusService()
	if err != nil {
		return TunnelStatus{Error: "WireGuard service status unavailable"}
	}
	if state != svc.Running {
		return TunnelStatus{}
	}
	_, wg, err := m.binaries()
	if err != nil {
		return TunnelStatus{Running: true, Error: err.Error()}
	}
	out, err := runWindows(wg, "show", TunnelName, "dump")
	if err != nil {
		return TunnelStatus{Running: true, Error: "WireGuard peer status unavailable"}
	}
	return parseDump(string(out), time.Now())
}

func parseDump(output string, now time.Time) TunnelStatus {
	result := TunnelStatus{Running: true}
	_, peer, ok := strings.Cut(strings.TrimSpace(output), "\n")
	if !ok {
		return result
	}
	fields := strings.Split(strings.TrimSpace(peer), "\t")
	if len(fields) != 8 {
		return TunnelStatus{Running: true, Error: "unexpected WireGuard peer status"}
	}
	last, err1 := strconv.ParseInt(fields[4], 10, 64)
	rx, err2 := strconv.ParseUint(fields[5], 10, 64)
	tx, err3 := strconv.ParseUint(fields[6], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return TunnelStatus{Running: true, Error: "invalid WireGuard peer counters"}
	}
	result.LastHandshake, result.RxBytes, result.TxBytes = last, rx, tx
	result.Connected = last > 0 && now.Sub(time.Unix(last, 0)) < 3*time.Minute
	if fields[2] != "(none)" {
		result.Endpoint = fields[2]
	}
	return result
}

//go:embed Firewall-AuDesk.ps1
var firewallHelper string

const firewallAllowNames = `@('AuDesk-WG-Relay-TCP','AuDesk-WG-Relay-UDP','AuDesk-WG-Ping')`
const firewallBlockName = "AuDesk-WG-Block-WebUI"
const firewallRuleNames = `(` + firewallAllowNames + ` + '` + firewallBlockName + `')`
const firewallRemoveAllows = "Set-AuDeskFirewallRules -Remove " + firewallAllowNames
const firewallRemove = "Set-AuDeskFirewallRules -Remove " + firewallRuleNames

func firewallCommand(script string) error {
	ps := filepath.Join(os.Getenv("SystemRoot"), "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	if !filepath.IsAbs(ps) {
		return errors.New("Windows PowerShell path unavailable")
	}
	_, err := runWindows(ps, "-NoProfile", "-NonInteractive", "-Command", "$ErrorActionPreference='Stop'\n"+firewallHelper+"\n"+script)
	if err != nil {
		return fmt.Errorf("configure AuDesk WireGuard firewall: %w", err)
	}
	return nil
}

func (m *WindowsManager) EnsureFirewall(ip string, httpPort int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	script, err := firewallRules(ip, httpPort)
	if err != nil {
		m.firewallKey = ""
		return err
	}
	key := fmt.Sprintf("%s:%d", ip, httpPort)
	if key == m.firewallKey {
		return nil
	}
	if err := firewallCommand(script); err != nil {
		m.firewallKey = ""
		return errors.Join(err, firewallCommand(firewallRemoveAllows))
	}
	m.firewallKey = key
	return nil
}

func firewallRules(ip string, httpPort int) (string, error) {
	tcp, udp, err := firewallPorts(ip, httpPort)
	if err != nil {
		return "", err
	}
	web := []int{httpPort + 1}
	if web[0] != 47990 {
		web = append(web, 47990)
	}
	csv := func(ports []int) string {
		out := make([]string, 0, len(ports))
		for _, p := range ports {
			out = append(out, strconv.Itoa(p))
		}
		return strings.Join(out, ",")
	}
	spec := func(name, action, protocol, filter string) string {
		scope := ""
		if action == "Allow" {
			scope = "; RemoteAddress = '" + ip + "'"
		}
		return "@{ Name = '" + name + "'; DisplayName = '" + name + "'; Action = '" + action +
			"'; InterfaceAlias = '" + TunnelName + "'; Protocol = '" + protocol + "'; " + filter + scope + " }"
	}
	return strings.Join([]string{"Set-AuDeskFirewallRules -Remove " + firewallRuleNames + " -WithdrawOnFailure " + firewallAllowNames + " -Add @(",
		spec(firewallBlockName, "Block", "TCP", "LocalPort = "+csv(web)),
		spec("AuDesk-WG-Relay-TCP", "Allow", "TCP", "LocalPort = "+csv(tcp)),
		spec("AuDesk-WG-Relay-UDP", "Allow", "UDP", "LocalPort = "+csv(udp)),
		spec("AuDesk-WG-Ping", "Allow", "ICMPv4", "IcmpType = 8"),
		")",
	}, "\n"), nil
}

func (m *WindowsManager) RemoveFirewall() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.firewallKey = ""
	return firewallCommand(firewallRemove)
}
