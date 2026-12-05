//go:build windows

package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"audesk/host/ipc"
	"audesk/host/syswin"
	"audesk/protocol"
	"golang.org/x/sys/windows"
)

// The Windows release script sets this to the same version as the installer.
var hostUpdateVersion = protocol.Version

func (a *App) CheckForUpdate() (HostUpdateInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 18*time.Second)
	defer cancel()
	update, err := findHostUpdate(ctx, updateHTTP, hostUpdateVersion)
	a.mu.Lock()
	a.update = update
	a.mu.Unlock()
	return update.info, err
}

func (a *App) InstallUpdate(version string) (string, error) {
	a.mu.RLock()
	update := a.update
	a.mu.RUnlock()
	if !update.info.Available || update.info.LatestVersion != version {
		return "", errors.New("请先检查更新并选择可用的新版本")
	}
	if !strings.EqualFold(a.pipeName, ipc.DefaultPipeName) {
		return "", errors.New("在线安装需要使用正式宿主服务")
	}
	if !a.updateBusy.CompareAndSwap(false, true) {
		return "", errors.New("更新正在下载或安装")
	}
	if err := a.checkUpdateIdle(); err != nil {
		a.updateBusy.Store(false)
		return "", err
	}
	dir, err := os.MkdirTemp("", "audesk-update-")
	if err != nil {
		a.updateBusy.Store(false)
		return "", errors.New("无法创建临时更新目录")
	}
	path := filepath.Join(dir, updateInstaller)
	cleanup := func() {
		_ = os.Remove(path)
		_ = os.Remove(dir)
		a.updateBusy.Store(false)
	}
	started := false
	defer func() {
		if !started {
			cleanup()
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	source, err := downloadHostUpdate(ctx, updateHTTP, update, path)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(path+":Zone.Identifier", []byte("[ZoneTransfer]\r\nZoneId=3\r\n"), 0600); err != nil {
		return "", errors.New("无法标记安装包的互联网来源")
	}
	if err := a.checkUpdateIdle(); err != nil {
		return "", err
	}
	verified, err := lockVerifiedInstaller(path, update.digest)
	if err != nil {
		return "", err
	}
	process, err := launchUpdateInstaller(path)
	_ = verified.Close()
	if err != nil {
		return "", err
	}
	started = true
	go func() {
		_, _ = windows.WaitForSingleObject(process, windows.INFINITE)
		_ = windows.CloseHandle(process)
		cleanup()
	}()
	return source, nil
}

func (a *App) checkUpdateIdle() error {
	statusCtx, cancelStatus := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelStatus()
	status, err := a.ipcClient.GetStatus(statusCtx)
	if err != nil || status.Agent.SandboxMode {
		return errors.New("无法通过正式宿主服务确认 Apollo 空闲")
	}
	if status.Apollo.StreamState != syswin.StreamIdle || status.Apollo.StreamActive || len(status.Apollo.ActiveUDPPorts) != 0 {
		return errors.New("Apollo 正在串流或状态未确认，请在空闲后安装更新")
	}
	return nil
}

func lockVerifiedInstaller(path string, expected [sha256.Size]byte) (*os.File, error) {
	filename, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, errors.New("安装包路径无效")
	}
	// Keep other processes from modifying or replacing the verified file before launch.
	handle, err := windows.CreateFile(filename, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, errors.New("无法锁定待安装文件")
	}
	file := os.NewFile(uintptr(handle), path)
	hash := sha256.New()
	size, err := io.Copy(hash, io.LimitReader(file, updateFileLimit+1))
	if err != nil || size == 0 || size > updateFileLimit || [sha256.Size]byte(hash.Sum(nil)) != expected {
		_ = file.Close()
		return nil, errors.New("启动前安装包 SHA-256 校验失败")
	}
	return file, nil
}

var shellExecuteUpdate = windows.NewLazySystemDLL("shell32.dll").NewProc("ShellExecuteExW")

type updateShellExecuteInfo struct {
	size, mask                        uint32
	window                            windows.Handle
	verb, file, parameters, directory *uint16
	show                              int32
	instance                          windows.Handle
	idList                            uintptr
	class                             *uint16
	classKey                          windows.Handle
	hotkey                            uint32
	icon, process                     windows.Handle
}

func launchUpdateInstaller(path string) (windows.Handle, error) {
	filename, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, errors.New("安装包路径无效")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	comErr := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED|windows.COINIT_DISABLE_OLE1DDE)
	switch comErr {
	case nil, syscall.Errno(1): // S_OK or S_FALSE both require CoUninitialize.
		defer windows.CoUninitialize()
	case syscall.Errno(windows.RPC_E_CHANGED_MODE):
		// The thread already has a COM apartment.
	default:
		return 0, errors.New("无法初始化 Windows 安装向导")
	}
	info := updateShellExecuteInfo{
		mask: 0x40 | 0x100, // SEE_MASK_NOCLOSEPROCESS | SEE_MASK_NOASYNC
		verb: windows.StringToUTF16Ptr("runas"),
		file: filename,
		show: windows.SW_SHOWNORMAL,
	}
	info.size = uint32(unsafe.Sizeof(info))
	ok, _, callErr := shellExecuteUpdate.Call(uintptr(unsafe.Pointer(&info)))
	if ok == 0 {
		if errors.Is(callErr, windows.ERROR_CANCELLED) {
			return 0, errors.New("已取消 Windows 安装授权")
		}
		return 0, errors.New("无法启动 Windows 安装向导")
	}
	if info.process == 0 {
		return 0, errors.New("无法确认 Windows 安装向导已启动")
	}
	return info.process, nil
}
