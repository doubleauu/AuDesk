//go:build windows

package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"audesk/host/core"
	"audesk/host/ipc"
	"audesk/host/syswin"
	"audesk/host/wg"
	"audesk/protocol"

	"golang.org/x/sys/windows/svc"
)

const ServiceName = "AuDeskHostService"

type hostService struct {
	opts        core.AgentOptions
	pipeName    string
	operatorSID string
}

func (m *hostService) Execute(_ []string, r <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	const accepted = svc.AcceptStop | svc.AcceptShutdown | svc.AcceptSessionChange
	changes <- svc.Status{State: svc.StartPending}

	dir := filepath.Dir(core.CredentialsPathFor(m.opts.ConfigPath))
	if err := wg.ProtectSecrets(dir); err != nil {
		return false, 1
	}
	manager, err := wg.NewWindowsManager(dir)
	if err != nil {
		return false, 1
	}
	opts := m.opts
	opts.TunnelManager = manager
	// Always create a single shared CursorHub so both P2P and pure-relay cursor sync
	// reuse the same on-demand sampler (zero 30Hz polling while subscriber count is 0).
	cursorHub := core.NewCursorHub()
	opts.CursorSource = cursorHub
	opts.ProbeLocalStreamActive = func() bool {
		state, ports, err := syswin.ProbeStreamActivity()
		return err == nil && state == syswin.StreamActive && len(ports) > 0
	}
	agent, err := core.NewAgent(opts)
	if err != nil {
		return false, 1
	}

	ipcSrv, err := ipc.StartServerWithOperator(m.pipeName, m.operatorSID, filepath.Join(dir, syswin.ApolloSessionFile), agent)
	if err != nil {
		agent.LogBuffer().Error("ipc", "Failed to start Named Pipe IPC: %v", err)
		return false, 2
	}
	defer ipcSrv.Close()
	agent.SetRelaySessionVerifier(syswin.NewApolloRelaySessionVerifier(ipcSrv.ApolloSession()))
	agent.Start()
	defer agent.Stop()
	agent.LogBuffer().Info("service", "AuDeskHostService started (pipe=%s)", m.pipeName)
	cursorSessions := make(chan struct{}, 1)
	{
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			ipc.RunCursorServer(ctx, cursorHub, cursorSessions)
		}()
		defer func() {
			cancel()
			<-done
		}()
	}

	changes <- svc.Status{State: svc.Running, Accepts: accepted}
	for c := range r {
		switch c.Cmd {
		case svc.Interrogate:
			changes <- c.CurrentStatus
		case svc.SessionChange:
			select {
			case cursorSessions <- struct{}{}:
			default:
			}
		case svc.Stop, svc.Shutdown:
			changes <- svc.Status{State: svc.StopPending}
			return false, 0
		}
	}
	return false, 0
}

func main() {
	configPath := flag.String("config", core.DefaultConfigPath(), "path to AuDesk host settings.json")
	logPath := flag.String("log", filepath.Join(core.DefaultDataDir, "host-service.log"), "path to sanitized service log")
	pipeName := flag.String("pipe", ipc.DefaultPipeName, "Windows Named Pipe path for GUI/hook IPC")
	operatorSID := flag.String("operator-sid", "", "optional single Windows user SID authorized for IPC alongside SYSTEM and Administrators")
	lanPort := flag.Int("lan-port", protocol.DefaultProbePort, "UDP port for authenticated LAN probes")
	console := flag.Bool("console", false, "run interactively in console (sandbox / dev mode)")
	p2p := flag.Bool("p2p", strings.TrimSpace(os.Getenv("AUDESK_P2P")) != "0", "enable AuDesk P2P sessions")
	flag.Parse()

	opts := core.AgentOptions{
		ConfigPath:   *configPath,
		LogPath:      *logPath,
		LANProbePort: *lanPort,
		SandboxMode:  *console,
		EnableP2P:    *p2p,
	}

	inService, err := svc.IsWindowsService()
	if err == nil && inService && !*console {
		if err := svc.Run(ServiceName, &hostService{opts: opts, pipeName: *pipeName, operatorSID: *operatorSID}); err != nil {
			log.Fatalf("Windows service failed: %v", err)
		}
		return
	}

	opts.SandboxMode = true
	specified := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { specified[f.Name] = true })
	if !specified["pipe"] {
		*pipeName = ipc.SandboxPipeName
	}
	if !specified["lan-port"] {
		opts.LANProbePort = 49117
	}
	if opts.LANProbePort == protocol.DefaultProbePort {
		log.Fatal("console mode requires a sandbox LAN port")
	}
	if !specified["config"] || !specified["log"] {
		base, err := os.UserConfigDir()
		if err != nil {
			log.Fatalf("locate sandbox data directory: %v", err)
		}
		sandbox := filepath.Join(base, "AuDeskHostSandbox")
		if !specified["config"] {
			opts.ConfigPath = filepath.Join(sandbox, core.DefaultConfigFileName)
		}
		if !specified["log"] {
			opts.LogPath = filepath.Join(sandbox, "host-service.log")
		}
	}
	for _, path := range []string{opts.ConfigPath, opts.LogPath} {
		abs, err := filepath.Abs(path)
		if err != nil || strings.EqualFold(abs, core.DefaultDataDir) ||
			strings.HasPrefix(strings.ToLower(abs), strings.ToLower(core.DefaultDataDir)+string(os.PathSeparator)) {
			log.Fatal("console mode requires sandbox paths outside the service data directory")
		}
	}
	agent, err := core.NewAgent(opts)
	if err != nil {
		log.Fatalf("init agent: %v", err)
	}
	agent.Start()
	defer agent.Stop()

	ipcSrv, err := ipc.StartServerWithOperator(*pipeName, *operatorSID, "", agent)
	if err != nil {
		log.Fatalf("start IPC server: %v", err)
	}
	defer ipcSrv.Close()
	log.Printf("AuDesk host daemon running in console mode (config=%s, pipe=%s)", *configPath, *pipeName)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh
	log.Print("Shutting down AuDesk host daemon...")
}
