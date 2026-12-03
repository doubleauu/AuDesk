//go:build windows

package syswin

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/pem"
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
	"unsafe"

	"audesk/protocol"

	"golang.org/x/sys/windows"
)

const (
	ApolloServiceName = "ApolloService"
	DefaultApolloDir  = `C:\Program Files\Apollo`
)

type StreamActivity string

const (
	StreamIdle    StreamActivity = "idle"
	StreamActive  StreamActivity = "active"
	StreamUnknown StreamActivity = "unknown"
)

var (
	ErrStreamActive       = errors.New("an Apollo streaming session is currently active")
	ErrStreamStateUnknown = errors.New("cannot determine Apollo stream activity safely")

	modIphlpapi             = windows.NewLazySystemDLL("iphlpapi.dll")
	procGetExtendedUdpTable = modIphlpapi.NewProc("GetExtendedUdpTable")
	procGetExtendedTCPTable = modIphlpapi.NewProc("GetExtendedTcpTable")
)

type ApolloStatus struct {
	Installed      bool           `json:"installed"`
	InstallDir     string         `json:"install_dir"`
	ServiceState   string         `json:"service_state"` // "running", "stopped", "starting", "stopping", "missing", "unknown"
	StreamState    StreamActivity `json:"stream_state"`  // "idle", "active", "unknown"
	StreamActive   bool           `json:"stream_active"`
	ActiveUDPPorts []uint16       `json:"active_udp_ports,omitempty"`
	CertSHA256     string         `json:"cert_sha256,omitempty"`
	WebUIURL       string         `json:"web_ui_url"`
	HTTPPort       int            `json:"http_port"`
	Elevated       bool           `json:"elevated"`
}

func ApolloInstallDir() string {
	if env := strings.TrimSpace(os.Getenv("APOLLO_INSTALL_DIR")); env != "" {
		return env
	}
	return DefaultApolloDir
}

func ApolloHTTPPort(installDir string) int {
	raw, _ := os.ReadFile(filepath.Join(installDir, "config", "sunshine.conf"))
	port := protocol.DefaultApolloHTTPPort
	for _, line := range strings.Split(string(raw), "\n") {
		key, value, found := strings.Cut(line, "=")
		if !found || strings.TrimSpace(key) != "port" {
			continue
		}
		value, _, _ = strings.Cut(value, "#")
		if n, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && n >= 6 && n <= 65535-21 {
			port = n
		}
	}
	return port
}

func ApolloWebUIURL(httpPort int) string {
	return fmt.Sprintf("https://localhost:%d", httpPort+1)
}

func IsElevated() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}

func DetectApolloStatus(allowLoopbackFallback bool) ApolloStatus {
	dir := ApolloInstallDir()
	_, exeErr := os.Stat(filepath.Join(dir, "sunshine.exe"))
	httpPort := ApolloHTTPPort(dir)
	state, ports, _ := probeStreamActivity(httpPort)
	certFP, _ := readApolloCertFingerprint(dir, allowLoopbackFallback, os.ReadFile, func() (string, error) {
		return cachedLoopbackApolloCert(uint16(httpPort - 5))
	})

	return ApolloStatus{
		Installed:      exeErr == nil,
		InstallDir:     dir,
		ServiceState:   QueryServiceState(ApolloServiceName),
		StreamState:    state,
		StreamActive:   state == StreamActive,
		ActiveUDPPorts: ports,
		CertSHA256:     certFP,
		WebUIURL:       ApolloWebUIURL(httpPort),
		HTTPPort:       httpPort,
		Elevated:       IsElevated(),
	}
}

func QueryServiceState(serviceName string) string {
	status, err := queryServiceProcess(serviceName)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return "missing"
	}
	if err != nil {
		return "unknown"
	}
	switch status.CurrentState {
	case windows.SERVICE_RUNNING:
		return "running"
	case windows.SERVICE_STOPPED:
		return "stopped"
	case windows.SERVICE_START_PENDING:
		return "starting"
	case windows.SERVICE_STOP_PENDING:
		return "stopping"
	case windows.SERVICE_PAUSED:
		return "paused"
	default:
		return "unknown"
	}
}

func queryServiceProcess(serviceName string) (windows.SERVICE_STATUS_PROCESS, error) {
	var status windows.SERVICE_STATUS_PROCESS
	scm, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return status, err
	}
	defer windows.CloseServiceHandle(scm)

	namePtr, err := windows.UTF16PtrFromString(serviceName)
	if err != nil {
		return status, err
	}
	svc, err := windows.OpenService(scm, namePtr, windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return status, err
	}
	defer windows.CloseServiceHandle(svc)

	var needed uint32
	err = windows.QueryServiceStatusEx(
		svc,
		windows.SC_STATUS_PROCESS_INFO,
		(*byte)(unsafe.Pointer(&status)),
		uint32(unsafe.Sizeof(status)),
		&needed,
	)
	return status, err
}

// ProbeStreamActivity returns a tri-state result (StreamActive / StreamIdle / StreamUnknown)
// by inspecting both IPv4 and IPv6 Windows UDP tables for Apollo media ports.
func ProbeStreamActivity() (StreamActivity, []uint16, error) {
	return probeStreamActivity(ApolloHTTPPort(ApolloInstallDir()))
}

func probeStreamActivity(httpPort int) (StreamActivity, []uint16, error) {
	first, last := uint16(httpPort+9), uint16(httpPort+11)
	found := make(map[uint16]bool)
	type familySpec struct {
		family     uint32
		rowSize    int
		portOffset int
	}
	specs := []familySpec{
		{family: windows.AF_INET, rowSize: 12, portOffset: 4},
		{family: windows.AF_INET6, rowSize: 28, portOffset: 20},
	}
	for _, spec := range specs {
		var size uint32
		r1, _, _ := procGetExtendedUdpTable.Call(0, uintptr(unsafe.Pointer(&size)), 0, uintptr(spec.family), 1, 0)
		if r1 == 0 && size == 0 {
			continue
		}
		if r1 != uintptr(windows.ERROR_INSUFFICIENT_BUFFER) {
			return StreamUnknown, nil, fmt.Errorf("GetExtendedUdpTable size query failed (%d)", r1)
		}
		var buf []byte
		var res uintptr
		for range 3 {
			buf = make([]byte, size)
			res, _, _ = procGetExtendedUdpTable.Call(
				uintptr(unsafe.Pointer(&buf[0])),
				uintptr(unsafe.Pointer(&size)),
				0,
				uintptr(spec.family),
				1, // UDP_TABLE_OWNER_PID
				0,
			)
			if res != uintptr(windows.ERROR_INSUFFICIENT_BUFFER) {
				break
			}
		}
		if res != 0 || len(buf) < 4 {
			return StreamUnknown, nil, fmt.Errorf("GetExtendedUdpTable read failed (%d)", res)
		}
		count := int(binary.LittleEndian.Uint32(buf[:4]))
		if 4+count*spec.rowSize > len(buf) {
			return StreamUnknown, nil, errors.New("GetExtendedUdpTable returned truncated table")
		}
		for i := 0; i < count; i++ {
			off := 4 + i*spec.rowSize + spec.portOffset
			port := binary.BigEndian.Uint16(buf[off : off+2])
			if port >= first && port <= last {
				found[port] = true
			}
		}
	}
	var out []uint16
	for p := first; p <= last; p++ {
		if found[p] {
			out = append(out, p)
		}
	}
	if len(out) > 0 {
		return StreamActive, out, nil
	}
	return StreamIdle, nil, nil
}

func ActiveStreamUDPPorts() ([]uint16, error) {
	_, ports, err := ProbeStreamActivity()
	return ports, err
}

func ReadApolloCertFingerprint(installDir string, allowLoopbackFallback bool) (string, error) {
	if installDir == "" {
		installDir = ApolloInstallDir()
	}
	return readApolloCertFingerprint(installDir, allowLoopbackFallback, os.ReadFile, func() (string, error) {
		return verifiedLoopbackApolloCert(uint16(ApolloHTTPPort(installDir) - 5))
	})
}

func readApolloCertFingerprint(installDir string, allowLoopbackFallback bool,
	readFile func(string) ([]byte, error), probe func() (string, error)) (string, error) {
	candidates := []string{
		filepath.Join(installDir, "config", "credentials", "cacert.pem"),
		filepath.Join(installDir, "config", "sunshine_cert.pem"),
	}
	if rawConf, err := readFile(filepath.Join(installDir, "config", "sunshine.conf")); err == nil {
		for _, line := range strings.Split(string(rawConf), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "#") || !strings.Contains(line, "=") {
				continue
			}
			parts := strings.SplitN(line, "=", 2)
			if strings.TrimSpace(parts[0]) == "cert" {
				p := strings.Trim(strings.TrimSpace(parts[1]), `"'`)
				if p != "" {
					if !filepath.IsAbs(p) {
						p = filepath.Join(installDir, "config", p)
					}
					candidates = append([]string{p}, candidates...)
				}
				break
			}
		}
	}

	sawPermissionErr := false
	for _, path := range candidates {
		raw, err := readFile(path)
		if err != nil {
			if errors.Is(err, os.ErrPermission) {
				sawPermissionErr = true
			}
			continue
		}
		block, _ := pem.Decode(raw)
		if block == nil || block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			continue
		}
		sum := sha256.Sum256(cert.Raw)
		return hex.EncodeToString(sum[:]), nil
	}
	if allowLoopbackFallback && sawPermissionErr {
		return probe()
	}
	return "", errors.New("Apollo public certificate not found")
}

var loopbackCertCache struct {
	sync.Mutex
	port        uint16
	expires     time.Time
	fingerprint string
	err         error
}

func cachedLoopbackApolloCert(port uint16) (string, error) {
	loopbackCertCache.Lock()
	defer loopbackCertCache.Unlock()
	if loopbackCertCache.port == port && time.Now().Before(loopbackCertCache.expires) {
		return loopbackCertCache.fingerprint, loopbackCertCache.err
	}
	pending := errors.New("Apollo loopback certificate probe pending")
	loopbackCertCache.port, loopbackCertCache.expires = port, time.Now().Add(3*time.Second)
	loopbackCertCache.fingerprint, loopbackCertCache.err = "", pending
	go func() {
		fingerprint, err := verifiedLoopbackApolloCert(port)
		loopbackCertCache.Lock()
		defer loopbackCertCache.Unlock()
		if loopbackCertCache.port == port {
			loopbackCertCache.fingerprint, loopbackCertCache.err = fingerprint, err
			loopbackCertCache.expires = time.Now().Add(10 * time.Second)
		}
	}()
	return "", pending
}

func verifiedLoopbackApolloCert(port uint16) (string, error) {
	owner, err := apolloLoopbackListenerPID(port)
	if err != nil {
		return "", err
	}
	fingerprint, err := probeLoopbackApolloCert(net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))))
	if err != nil {
		return "", err
	}
	if current, err := apolloLoopbackListenerPID(port); err != nil || current != owner {
		return "", errors.New("Apollo loopback listener changed during certificate probe")
	}
	return fingerprint, nil
}

func apolloLoopbackListenerPID(port uint16) (uint32, error) {
	status, err := queryServiceProcess(ApolloServiceName)
	if err != nil {
		return 0, fmt.Errorf("query Apollo service process: %w", err)
	}
	if status.CurrentState != windows.SERVICE_RUNNING || status.ProcessId == 0 {
		return 0, errors.New("ApolloService has no running process")
	}
	const tcpTableOwnerPIDListener = 3
	size := uint32(0)
	var table []byte
	for range 4 {
		result, _, _ := procGetExtendedTCPTable.Call(
			uintptr(unsafe.Pointer(unsafe.SliceData(table))), uintptr(unsafe.Pointer(&size)),
			0, windows.AF_INET, tcpTableOwnerPIDListener, 0,
		)
		switch result {
		case 0:
			if uint64(size) > uint64(len(table)) {
				return 0, errors.New("GetExtendedTcpTable returned invalid size")
			}
			return status.ProcessId, verifyApolloLoopbackListener(table[:size], status.ProcessId, port)
		case uintptr(windows.ERROR_INSUFFICIENT_BUFFER):
			table = make([]byte, size)
		default:
			return 0, fmt.Errorf("GetExtendedTcpTable: %w", syscall.Errno(result))
		}
	}
	return 0, errors.New("TCP listener table changed during lookup")
}

func verifyApolloLoopbackListener(table []byte, servicePID uint32, port uint16) error {
	const rowSize = 24 // MIB_TCPROW_OWNER_PID
	if len(table) < 4 || uint64(binary.LittleEndian.Uint32(table[:4])) > uint64((len(table)-4)/rowSize) {
		return errors.New("GetExtendedTcpTable returned a truncated table")
	}
	found := false
	for i := range int(binary.LittleEndian.Uint32(table[:4])) {
		row := table[4+i*rowSize:][:rowSize]
		address := [4]byte(row[4:8])
		if binary.BigEndian.Uint16(row[8:10]) != port ||
			(address != [4]byte{127, 0, 0, 1} && address != [4]byte{}) {
			continue
		}
		if servicePID == 0 || binary.LittleEndian.Uint32(row[20:24]) != servicePID {
			return errors.New("Apollo loopback listener is not owned by ApolloService")
		}
		found = true
	}
	if !found {
		return errors.New("Apollo loopback listener was not found")
	}
	return nil
}

func probeLoopbackApolloCert(addr string) (string, error) {
	dialer := &net.Dialer{Timeout: 1500 * time.Millisecond}
	conn, err := tls.DialWithDialer(dialer, "tcp", addr, &tls.Config{
		InsecureSkipVerify: true, // Reading Apollo's self-signed public leaf cert over local loopback
		ServerName:         "localhost",
	})
	if err != nil {
		return "", err
	}
	defer conn.Close()
	certs := conn.ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return "", errors.New("no peer certificate presented by loopback Apollo")
	}
	sum := sha256.Sum256(certs[0].Raw)
	return hex.EncodeToString(sum[:]), nil
}

// RestartApolloService safely restarts ApolloService; refuses on BOTH StreamActive and StreamUnknown unless force=true (#19).
func RestartApolloService(ctx context.Context, force bool) error {
	if !force {
		state, _, _ := ProbeStreamActivity()
		if state == StreamActive {
			return ErrStreamActive
		}
		if state == StreamUnknown {
			return ErrStreamStateUnknown
		}
	}
	scm, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return fmt.Errorf("open SCM: %w", err)
	}
	defer windows.CloseServiceHandle(scm)

	namePtr, _ := windows.UTF16PtrFromString(ApolloServiceName)
	svc, err := windows.OpenService(scm, namePtr, windows.SERVICE_STOP|windows.SERVICE_START|windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return fmt.Errorf("open %s (requires administrator/service rights): %w", ApolloServiceName, err)
	}
	defer windows.CloseServiceHandle(svc)

	var st windows.SERVICE_STATUS
	_ = windows.ControlService(svc, windows.SERVICE_CONTROL_STOP, &st)

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if QueryServiceState(ApolloServiceName) == "stopped" {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}

	if err := windows.StartService(svc, 0, nil); err != nil {
		return fmt.Errorf("start %s: %w", ApolloServiceName, err)
	}
	deadline = time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if QueryServiceState(ApolloServiceName) == "running" {
			return nil
		}
		time.Sleep(300 * time.Millisecond)
	}
	return errors.New("ApolloService did not reach running state in time")
}

// WaitIdleAndRestartApollo counts ONLY confirmed StreamIdle samples before restarting (#19).
func WaitIdleAndRestartApollo(ctx context.Context) error {
	idleCount := 0
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		state, _, _ := ProbeStreamActivity()
		if state == StreamIdle {
			idleCount++
			if idleCount >= 3 {
				return RestartApolloService(ctx, false)
			}
		} else {
			idleCount = 0
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func SwitchToInternalDisplay() error {
	cmd := exec.Command("DisplaySwitch.exe", "/internal")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// ResetVirtualDisplay restarts strictly SudoMaker VDD devices via pnputil (#19).
func ResetVirtualDisplay(ctx context.Context, force bool) error {
	if !force {
		state, _, _ := ProbeStreamActivity()
		if state == StreamActive {
			return ErrStreamActive
		}
		if state == StreamUnknown {
			return ErrStreamStateUnknown
		}
	}
	listCmd := exec.CommandContext(ctx, "pnputil.exe", "/enum-devices", "/class", "Display")
	listCmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := listCmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("enumerate display devices: %w", err)
	}
	instances := findSudoMakerInstances(string(out))
	if len(instances) == 0 {
		return errors.New("SudoMaker virtual display adapter not found")
	}
	for _, id := range instances {
		restartCmd := exec.CommandContext(ctx, "pnputil.exe", "/restart-device", id)
		restartCmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		if rOut, err := restartCmd.CombinedOutput(); err != nil {
			return fmt.Errorf("restart VDD %s: %v (%s)", id, err, strings.TrimSpace(string(rOut)))
		}
	}
	return nil
}

// findSudoMakerInstances matches strictly SudoMaker VDD identifiers (never broad generic "virtual display").
func findSudoMakerInstances(pnputilOutput string) []string {
	var ids []string
	var currentID string
	var isSudoMaker bool
	flush := func() {
		if currentID != "" && isSudoMaker {
			ids = append(ids, currentID)
		}
		currentID = ""
		isSudoMaker = false
	}
	for _, rawLine := range strings.Split(pnputilOutput, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			flush()
			continue
		}
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "instance id:") || strings.HasPrefix(line, "实例 ID:") {
			parts := strings.SplitN(line, ":", 2)
			if len(parts) == 2 {
				currentID = strings.TrimSpace(parts[1])
			}
		}
		if strings.Contains(lower, "sudomaker") || strings.Contains(lower, "suy_vdd") || strings.Contains(lower, "sudovda") {
			isSudoMaker = true
		}
	}
	flush()
	return ids
}
