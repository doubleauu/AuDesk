//go:build windows

package main

import (
	"flag"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"audesk/host/core"
	"audesk/host/ipc"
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
	const accepted = svc.AcceptStop | svc.AcceptShutdown
	changes <- svc.Status{State: svc.StartPending}

	agent, err := core.NewAgent(m.opts)
	if err != nil {
		return false, 1
	}
	agent.Start()
	defer agent.Stop()

	ipcSrv, err := ipc.StartServerWithOperator(m.pipeName, m.operatorSID, agent)
	if err != nil {
		agent.LogBuffer().Error("ipc", "Failed to start Named Pipe IPC: %v", err)
		return false, 2
	}
	defer ipcSrv.Close()
	agent.LogBuffer().Info("service", "AuDeskHostService started (pipe=%s)", m.pipeName)

	changes <- svc.Status{State: svc.Running, Accepts: accepted}
	for c := range r {
		switch c.Cmd {
		case svc.Interrogate:
			changes <- c.CurrentStatus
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
	flag.Parse()

	opts := core.AgentOptions{
		ConfigPath:   *configPath,
		LogPath:      *logPath,
		LANProbePort: *lanPort,
		SandboxMode:  *console,
	}

	inService, err := svc.IsWindowsService()
	if err == nil && inService && !*console {
		if err := svc.Run(ServiceName, &hostService{opts: opts, pipeName: *pipeName, operatorSID: *operatorSID}); err != nil {
			log.Fatalf("Windows service failed: %v", err)
		}
		return
	}

	agent, err := core.NewAgent(opts)
	if err != nil {
		log.Fatalf("init agent: %v", err)
	}
	agent.Start()
	defer agent.Stop()

	ipcSrv, err := ipc.StartServerWithOperator(*pipeName, *operatorSID, agent)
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
