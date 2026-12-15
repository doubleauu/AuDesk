//go:build windows

package main

import (
	"context"
	"encoding/base64"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"audesk/host/core"
	"audesk/host/ipc"
	"audesk/host/lan"
	"audesk/host/syswin"
	"audesk/protocol"

	qrcode "github.com/skip2/go-qrcode"
	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

type DashboardState struct {
	ServiceConnected bool                   `json:"service_connected"`
	ServiceError     string                 `json:"service_error,omitempty"`
	Status           ipc.StatusPayload      `json:"status"`
	LockInfo         syswin.SessionLockInfo `json:"lock_info"`
}

type PairQRResult struct {
	PairCode  string `json:"pair_code"`
	PairURI   string `json:"pair_uri"`
	ExpiresAt int64  `json:"expires_at"`
	QRDataURL string `json:"qr_data_url"`
}

type App struct {
	pipeName   string
	ipcClient  *ipc.Client
	trayActive atomic.Bool
	allowClose atomic.Bool
	updateBusy atomic.Bool

	cursorMu       sync.Mutex
	mu             sync.RWMutex
	ctx            context.Context
	tray           *trayIcon
	stopActivation func()
	stopCursor     func()
	closed         bool
	update         hostUpdate
}

func NewApp(pipeName string) *App {
	if pipeName == "" {
		pipeName = ipc.DefaultPipeName
	}
	return &App{
		pipeName:  pipeName,
		ipcClient: ipc.NewClient(pipeName),
	}
}

func (a *App) startup(ctx context.Context, instance *uiInstance) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return
	}
	a.ctx = ctx
	setMainWindowIcon(instanceWindowClass(a.pipeName))
	stop, err := instance.watch(a.ShowWindow)
	if err != nil {
		log.Printf("Start UI activation listener: %v", err)
	}
	a.stopActivation = stop
	if strings.EqualFold(a.pipeName, ipc.DefaultPipeName) {
		cursorCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			ipc.RunCursorSampler(cursorCtx)
		}()
		a.stopCursor = func() {
			cancel()
			<-done
		}
	}
	a.tray = startTray(
		a.ShowWindow,
		func() { _ = a.RecoverDisplay() },
		a.QuitApp,
		func(available bool) {
			a.trayActive.Store(available)
			if !available {
				// Keep the UI reachable if Explorer cannot register the tray icon (#41).
				go a.ShowWindow()
			}
		},
	)
}

func (a *App) beforeClose(ctx context.Context) bool {
	if a.allowClose.Load() || !a.trayActive.Load() {
		return false
	}
	// Hide to system tray instead of closing; remote control service continues unaffected.
	wailsruntime.WindowHide(ctx)
	return true
}

func (a *App) shutdown() {
	a.mu.Lock()
	a.closed = true
	a.ctx = nil
	stopActivation, stopCursor, tray := a.stopActivation, a.stopCursor, a.tray
	a.mu.Unlock()
	if stopCursor != nil {
		stopCursor()
	}
	if stopActivation != nil {
		stopActivation()
	}
	if tray != nil {
		tray.Stop()
	}
}

func (a *App) runtimeContext() context.Context {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.ctx
}

func (a *App) ShowWindow() {
	if ctx := a.runtimeContext(); ctx != nil {
		// Wails restores an iconic window, shows a hidden one and sets foreground
		// and keyboard focus together on the Windows UI thread.
		wailsruntime.WindowShow(ctx)
	}
}

func (a *App) QuitApp() {
	a.allowClose.Store(true)
	if ctx := a.runtimeContext(); ctx != nil {
		wailsruntime.Quit(ctx)
	}
}

func (a *App) GetDashboard() DashboardState {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	lockInfo, _ := syswin.QueryCurrentSessionLock()
	st, err := a.ipcClient.GetStatus(ctx)
	if err == nil {
		return DashboardState{
			ServiceConnected: true,
			Status:           st,
			LockInfo:         lockInfo,
		}
	}

	// Graceful degraded read-only view (reads ONLY non-secret settings.json, #35).
	pubCfg, _ := core.LoadPublicSettings(core.DefaultConfigPath())
	cands, _ := lan.ListCandidates()
	ifNames := make([]string, 0, len(cands))
	seen := make(map[string]bool)
	for _, c := range cands {
		if !seen[c.Name] {
			seen[c.Name] = true
			ifNames = append(ifNames, c.Name)
		}
	}
	return DashboardState{
		ServiceConnected: false,
		ServiceError:     err.Error(),
		LockInfo:         lockInfo,
		Status: ipc.StatusPayload{
			Agent: core.AgentStatus{
				Config: pubCfg,
			},
			Apollo:        syswin.DetectApolloStatus(false),
			LANInterfaces: ifNames,
			PipeName:      a.pipeName,
		},
	}
}

func (a *App) GetLogs() ([]core.LogEntry, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return a.ipcClient.GetLogs(ctx)
}

func (a *App) EnrollHost(serverURL, enrollToken, hostName, apolloCertSHA256 string, apolloHTTPPort int) (core.PublicConfig, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	return a.ipcClient.Enroll(ctx, ipc.EnrollPayload{
		ServerURL:        strings.TrimSpace(serverURL),
		EnrollToken:      strings.TrimSpace(enrollToken),
		ApolloHTTPPort:   apolloHTTPPort,
		HostName:         strings.TrimSpace(hostName),
		ApolloCertSHA256: strings.TrimSpace(apolloCertSHA256),
	})
}

func (a *App) SaveSettings(wlanAlias string, enableSmallCursor, enableAutoLock bool, autoLockDelaySec int) (core.PublicConfig, error) {
	// Serialize the setting transition with the operator's manual override.
	a.cursorMu.Lock()
	defer a.cursorMu.Unlock()
	var previous core.PublicConfig
	local := strings.EqualFold(a.pipeName, ipc.DefaultPipeName)
	if local {
		var err error
		previous, err = core.LoadPublicSettings(core.DefaultConfigPath())
		if err != nil {
			return core.PublicConfig{}, err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cfg, err := a.ipcClient.UpdateSettings(ctx, ipc.SettingsPayload{
		WlanAlias:         strings.TrimSpace(wlanAlias),
		EnableSmallCursor: enableSmallCursor,
		EnableAutoLock:    enableAutoLock,
		AutoLockDelaySec:  autoLockDelaySec,
	})
	if err != nil || !local || previous.EnableSmallCursor == cfg.EnableSmallCursor {
		return cfg, err
	}
	if !cfg.EnableSmallCursor {
		return cfg, syswin.StopCursorGuard()
	}
	exe, err := os.Executable()
	if err != nil {
		return cfg, err
	}
	return cfg, syswin.StartCursorGuard(filepath.Join(filepath.Dir(exe), "audesk-hook.exe"), a.ipcClient.CursorStreamPorts)
}

func (a *App) GeneratePairQR(ttlSeconds int) (PairQRResult, error) {
	if ttlSeconds <= 0 {
		ttlSeconds = 300
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := a.ipcClient.CreatePairCode(ctx, ttlSeconds)
	if err != nil {
		return PairQRResult{}, err
	}
	qrTarget := resp.PairURI
	if qrTarget == "" {
		qrTarget = resp.PairCode
	}
	pngBytes, err := qrcode.Encode(qrTarget, qrcode.Medium, 256)
	if err != nil {
		return PairQRResult{}, err
	}
	return PairQRResult{
		PairCode:  resp.PairCode,
		PairURI:   resp.PairURI,
		ExpiresAt: resp.ExpiresAt,
		QRDataURL: "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes),
	}, nil
}

func (a *App) ListClients() ([]protocol.ClientSummary, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	return a.ipcClient.ListClients(ctx)
}

func (a *App) ListDevices() (ipc.DeviceList, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return a.ipcClient.ListDevices(ctx)
}

func (a *App) ReconnectWireGuard(family string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	return a.ipcClient.ReconnectWireGuard(ctx, family)
}

func (a *App) UnenrollHost(forceLocal bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	return a.ipcClient.Unenroll(ctx, forceLocal)
}

func (a *App) RevokeClient(certSHA256 string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return a.ipcClient.RevokeClient(ctx, certSHA256)
}

func (a *App) LoginApollo(username, password string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	return a.ipcClient.LoginApollo(ctx, username, password)
}

func (a *App) LogoutApollo() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return a.ipcClient.LogoutApollo(ctx)
}

func (a *App) CancelApolloRestart() error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return a.ipcClient.CancelApolloRestart(ctx)
}

func (a *App) ProbeServer() (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	return a.ipcClient.ProbeServer(ctx)
}

func (a *App) RestartApollo(force, waitIdle bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return a.ipcClient.RestartApollo(ctx, force, waitIdle)
}

func (a *App) ResetVirtualDisplay(force bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return a.ipcClient.ResetVDD(ctx, force)
}

func (a *App) RecoverDisplay() error {
	if !strings.EqualFold(a.pipeName, ipc.DefaultPipeName) {
		return errors.New("local display recovery requires the production AuDesk service")
	}
	displayCtx, cancelDisplay := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancelDisplay()
	if err := syswin.SwitchToInternalDisplay(displayCtx); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_ = a.ipcClient.ReportHookEvent(ctx, "display_recover", "switched to internal display")
	return nil
}

func (a *App) ApplySmallCursorNow() error {
	a.cursorMu.Lock()
	defer a.cursorMu.Unlock()
	if err := syswin.ApplySmallCursor(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_ = a.ipcClient.ReportHookEvent(ctx, "cursor_small", "manual test applied")
	return nil
}

func (a *App) RestoreCursorNow() error {
	a.cursorMu.Lock()
	defer a.cursorMu.Unlock()
	if err := syswin.RestoreCursor(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_ = a.ipcClient.ReportHookEvent(ctx, "cursor_restore", "manual restore applied")
	return nil
}

func (a *App) OpenApolloWebUI() error {
	ctx := a.runtimeContext()
	if ctx == nil {
		return errors.New("UI runtime not initialized")
	}
	wailsruntime.BrowserOpenURL(ctx, syswin.ApolloWebUIURL(syswin.ApolloHTTPPort(syswin.ApolloInstallDir())))
	return nil
}
