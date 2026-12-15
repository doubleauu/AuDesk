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
	Installed           bool           `json:"installed"`
	InstallDir          string         `json:"install_dir"`
	ServiceState        string         `json:"service_state"` // "running", "stopped", "starting", "stopping", "missing", "unknown"
	StreamState         StreamActivity `json:"stream_state"`  // "idle", "active", "unknown"
	StreamActive        bool           `json:"stream_active"`
	ActiveUDPPorts      []uint16       `json:"active_udp_ports,omitempty"`
	CertSHA256          string         `json:"cert_sha256,omitempty"`
	WebUIURL            string         `json:"web_ui_url"`
	HTTPPort            int            `json:"http_port"`
	Elevated            bool           `json:"elevated"`
	SessionSource       string         `json:"session_source"`
	WebSignedIn         bool           `json:"web_signed_in"`
	WebCredentialsSaved bool           `json:"web_credentials_saved"`
	DriverPnP           string         `json:"driver_pnp"`
	DriverApollo        string         `json:"driver_apollo"`
	VirtualDisplay      string         `json:"virtual_display"`
	DisplayName         string         `json:"display_name,omitempty"`
	Headless            bool           `json:"headless"`
	LogReadable         bool           `json:"log_readable"`
}

func ApolloInstallDir() string {
	if env := strings.TrimSpace(os.Getenv("APOLLO_INSTALL_DIR")); env != "" {
		return env
	}
	return DefaultApolloDir
}

func ApolloHTTPPort(installDir string) int {
	if port := apolloConfiguredPort(installDir); port != 0 {
		return port
	}
	return protocol.DefaultApolloHTTPPort
}

func ApolloWebUIURL(httpPort int) string {
	return fmt.Sprintf("https://localhost:%d", httpPort+1)
}

func IsElevated() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}

func DetectApolloStatus(allowLoopbackFallback bool) ApolloStatus {
	return ReadApolloStatus(context.Background(), nil, allowLoopbackFallback)
}

func ReadApolloStatus(ctx context.Context, web *ApolloWebSession, allowLoopbackFallback bool) ApolloStatus {
	dir := ApolloInstallDir()
	_, exeErr := os.Stat(filepath.Join(dir, "sunshine.exe"))
	httpPort := ApolloHTTPPort(dir)
	if web != nil {
		web.ReconnectAfterRestart(ctx)
	}
	state, ports, source := probeApolloSessions(ctx, web, httpPort)
	certFP, _ := readApolloCertFingerprint(dir, allowLoopbackFallback, os.ReadFile, func() (string, error) {
		return cachedLoopbackApolloCert(uint16(httpPort - 5))
	})

	status := ApolloStatus{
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
		SessionSource:  source,
		DriverPnP:      SudoVDADeviceState(),
		DriverApollo:   "unknown",
		VirtualDisplay: "unknown",
		Headless:       apolloConfigEnabled(dir, "headless_mode"),
	}
	if web != nil && web.SignedIn() {
		var err error
		status.DriverApollo, err = web.DriverState(ctx)
		status.WebSignedIn = web.SignedIn() && (source == "apollo" || err == nil)
	}
	if web != nil {
		status.WebCredentialsSaved = web.HasSavedCredentials()
	}
	if logs, err := ReadApolloLog(dir); err == nil {
		status.LogReadable = true
		status.VirtualDisplay, status.DisplayName = latestVirtualDisplay(logs, apolloEngineStarted())
	}
	return status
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
	ports, foreign, err := apolloMediaPorts(httpPort)
	if err != nil || foreign {
		return StreamUnknown, ports, err
	}
	if len(ports) != 0 {
		return StreamActive, ports, nil
	}
	return StreamIdle, ports, nil
}

func apolloMediaOwners(httpPort int) (map[uint16]uint32, bool, error) {
	first, last := uint16(httpPort+9), uint16(httpPort+11)
	found := make(map[uint16]uint32)
	ambiguous := false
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
			return nil, false, fmt.Errorf("GetExtendedUdpTable size query failed (%d)", r1)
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
			return nil, false, fmt.Errorf("GetExtendedUdpTable read failed (%d)", res)
		}
		count := int(binary.LittleEndian.Uint32(buf[:4]))
		if 4+count*spec.rowSize > len(buf) {
			return nil, false, errors.New("GetExtendedUdpTable returned truncated table")
		}
		for i := 0; i < count; i++ {
			off := 4 + i*spec.rowSize + spec.portOffset
			port := binary.BigEndian.Uint16(buf[off : off+2])
			if port >= first && port <= last {
				owner := binary.LittleEndian.Uint32(buf[off+4 : off+8])
				if previous, ok := found[port]; ok && previous != owner {
					ambiguous = true
				}
				found[port] = owner
			}
		}
	}
	return found, ambiguous, nil
}

func apolloMediaPorts(httpPort int) ([]uint16, bool, error) {
	first, last := uint16(httpPort+9), uint16(httpPort+11)
	found, ambiguous, err := apolloMediaOwners(httpPort)
	if err != nil {
		return nil, false, err
	}
	if len(found) == 0 {
		return nil, false, nil
	}
	service, err := queryServiceProcess(ApolloServiceName)
	if err != nil {
		return nil, true, err
	}
	engine, err := apolloServiceEnginePID(service.ProcessId)
	if err != nil {
		return nil, true, err
	}
	var out []uint16
	for p := first; p <= last; p++ {
		if owner, exists := found[p]; exists && owner == engine {
			out = append(out, p)
		} else if exists {
			ambiguous = true
		}
	}
	return out, ambiguous, nil
}

func ActiveStreamUDPPorts() ([]uint16, error) {
	_, ports, err := ProbeStreamActivity()
	return ports, err
}

func probeApolloSessions(ctx context.Context, web *ApolloWebSession, port int) (StreamActivity, []uint16, string) {
	service := QueryServiceState(ApolloServiceName)
	var connected *int
	if service == "running" && web != nil && web.SignedIn() {
		if count, err := web.ConnectedClients(ctx); err == nil {
			connected = &count
		}
	}
	// Read the media sockets after checking the API, near the action.
	ports, foreign, err := apolloMediaPorts(port)
	if QueryServiceState(ApolloServiceName) != service {
		return StreamUnknown, ports, "unknown"
	}
	state, source := reconcileApolloSessions(service, connected, len(ports) != 0, foreign || err != nil)
	return state, ports, source
}

func reconcileApolloSessions(service string, connected *int, media, uncertainMedia bool) (StreamActivity, string) {
	if connected != nil && *connected > 0 {
		return StreamActive, "apollo"
	}
	if media {
		return StreamActive, "windows_udp"
	}
	if uncertainMedia {
		return StreamUnknown, "unknown"
	}
	if service == "stopped" || service == "missing" {
		return StreamIdle, "service_stopped"
	}
	if connected != nil && service == "running" {
		return StreamIdle, "apollo"
	}
	return StreamUnknown, "unknown"
}

func ApolloActionState(ctx context.Context, web *ApolloWebSession) StreamActivity {
	state, _, _ := probeApolloSessions(ctx, web, ApolloHTTPPort(ApolloInstallDir()))
	return state
}

func CheckApolloAction(ctx context.Context, web *ApolloWebSession, force bool) error {
	switch ApolloActionState(ctx, web) {
	case StreamIdle:
		return nil
	case StreamActive:
		if force {
			return nil
		}
		return ErrStreamActive
	default:
		return ErrStreamStateUnknown
	}
}

func apolloEngineStarted() time.Time {
	service, err := queryServiceProcess(ApolloServiceName)
	if err != nil {
		return time.Time{}
	}
	pid, err := apolloServiceEnginePID(service.ProcessId)
	if err != nil {
		return time.Time{}
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return time.Time{}
	}
	defer windows.CloseHandle(handle)
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(handle, &created, &exited, &kernel, &user); err != nil {
		return time.Time{}
	}
	return time.Unix(0, created.Nanoseconds())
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
	owner, err := apolloServiceEnginePID(status.ProcessId)
	if err != nil {
		return 0, err
	}
	table, err := readTCPListenerTable(windows.AF_INET)
	if err != nil {
		return 0, err
	}
	if err := verifyApolloLoopbackListener(table, owner, port); !errors.Is(err, errApolloListenerMissing) {
		return owner, err
	}
	table, err = readTCPListenerTable(windows.AF_INET6)
	if err != nil {
		return 0, err
	}
	return owner, verifyApolloLoopback6Listener(table, owner, port)
}

func readTCPListenerTable(family uintptr) ([]byte, error) {
	const tcpTableOwnerPIDListener = 3
	size := uint32(0)
	var table []byte
	for range 4 {
		result, _, _ := procGetExtendedTCPTable.Call(
			uintptr(unsafe.Pointer(unsafe.SliceData(table))), uintptr(unsafe.Pointer(&size)),
			0, family, tcpTableOwnerPIDListener, 0,
		)
		switch result {
		case 0:
			if uint64(size) > uint64(len(table)) {
				return nil, errors.New("GetExtendedTcpTable returned invalid size")
			}
			return table[:size], nil
		case uintptr(windows.ERROR_INSUFFICIENT_BUFFER):
			table = make([]byte, size)
		default:
			return nil, fmt.Errorf("GetExtendedTcpTable: %w", syscall.Errno(result))
		}
	}
	return nil, errors.New("TCP listener table changed during lookup")
}

var errApolloListenerMissing = errors.New("Apollo loopback listener was not found")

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
		return errApolloListenerMissing
	}
	return nil
}

func verifyApolloLoopback6Listener(table []byte, enginePID uint32, port uint16) error {
	const rowSize = 56 // MIB_TCP6ROW_OWNER_PID
	if len(table) < 4 || uint64(binary.LittleEndian.Uint32(table[:4])) > uint64((len(table)-4)/rowSize) {
		return errors.New("GetExtendedTcpTable returned a truncated IPv6 table")
	}
	found := false
	for i := range int(binary.LittleEndian.Uint32(table[:4])) {
		row := table[4+i*rowSize:][:rowSize]
		address := [16]byte(row[:16])
		mappedLoopback := [16]byte{10: 255, 11: 255, 12: 127, 15: 1}
		if binary.BigEndian.Uint16(row[20:22]) != port || (address != [16]byte{} && address != mappedLoopback) {
			continue
		}
		if enginePID == 0 || binary.LittleEndian.Uint32(row[52:56]) != enginePID {
			return errors.New("Apollo loopback listener is not owned by ApolloService")
		}
		found = true
	}
	if !found {
		return errApolloListenerMissing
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

// RestartApolloService requires a known state, even for an explicit force request.
func RestartApolloService(ctx context.Context, web *ApolloWebSession, force bool) error {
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

	if err := CheckApolloAction(ctx, web, force); err != nil {
		return err
	}
	var st windows.SERVICE_STATUS
	if err := windows.ControlService(svc, windows.SERVICE_CONTROL_STOP, &st); err != nil && !errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
		return fmt.Errorf("stop ApolloService: %w", err)
	}
	if err := waitApolloService(ctx, "stopped"); err != nil {
		return err
	}

	if err := windows.StartService(svc, 0, nil); err != nil {
		return fmt.Errorf("start %s: %w", ApolloServiceName, err)
	}
	return waitApolloService(ctx, "running")
}

func waitApolloService(ctx context.Context, want string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()
	for {
		if QueryServiceState(ApolloServiceName) == want {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("ApolloService did not reach %s: %w", want, ctx.Err())
		case <-ticker.C:
		}
	}
}
