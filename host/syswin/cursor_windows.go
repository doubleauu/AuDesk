//go:build windows

package syswin

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	spiSetCursors  = 0x0057
	imageCursor    = 2
	lrLoadFromFile = 0x0010
)

var (
	modUser32                     = windows.NewLazySystemDLL("user32.dll")
	procSetThreadDpiAwarenessCtx  = modUser32.NewProc("SetThreadDpiAwarenessContext")
	procLoadImageW                = modUser32.NewProc("LoadImageW")
	procSetSystemCursor           = modUser32.NewProc("SetSystemCursor")
	procSystemParametersInfoW     = modUser32.NewProc("SystemParametersInfoW")
	procLockWorkStation           = modUser32.NewProc("LockWorkStation")
	modKernel32                   = windows.NewLazySystemDLL("kernel32.dll")
	procExpandEnvironmentStringsW = modKernel32.NewProc("ExpandEnvironmentStringsW")
)

type cursorRole struct {
	regName string
	id      uint32
}

var standardCursorRoles = []cursorRole{
	{"Arrow", 32512},
	{"IBeam", 32513},
	{"Wait", 32514},
	{"Crosshair", 32515},
	{"UpArrow", 32516},
	{"SizeNWSE", 32642},
	{"SizeNESW", 32643},
	{"SizeWE", 32644},
	{"SizeNS", 32645},
	{"SizeAll", 32646},
	{"No", 32648},
	{"Hand", 32649},
	{"AppStarting", 32650},
	{"Help", 32651},
}

// All size checks and writes must use the same per-monitor DPI context.
func cursorDPI() func() {
	runtime.LockOSThread()
	prevDPI, _, _ := procSetThreadDpiAwarenessCtx.Call(^uintptr(3)) // DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 (-4)
	return func() {
		if prevDPI != 0 {
			_, _, _ = procSetThreadDpiAwarenessCtx.Call(prevDPI)
		}
		runtime.UnlockOSThread()
	}
}

// Only roles successfully loaded from this user's scheme are eligible for repair.
func applyCursorRoles(roles cursorRoles) (cursorRoles, error) {
	defer cursorDPI()()

	key, err := registry.OpenKey(registry.CURRENT_USER, `Control Panel\Cursors`, registry.QUERY_VALUE)
	if err != nil {
		return 0, fmt.Errorf("open cursor registry key: %w", err)
	}
	defer key.Close()

	var applied cursorRoles
	var failures []error
	for i, role := range standardCursorRoles {
		if roles&(1<<i) == 0 {
			continue
		}
		rawPath, _, err := key.GetStringValue(role.regName)
		if err != nil || rawPath == "" {
			continue
		}
		expanded := expandEnvWindows(rawPath)
		if expanded == "" {
			continue
		}
		if _, err := os.Stat(expanded); err != nil {
			continue
		}
		pathUTF16, err := syscall.UTF16PtrFromString(expanded)
		if err != nil {
			continue
		}
		handle, _, err := procLoadImageW.Call(0, uintptr(unsafe.Pointer(pathUTF16)), imageCursor, 16, 16, lrLoadFromFile)
		if handle == 0 {
			failures = append(failures, fmt.Errorf("LoadImageW failed for %s: %w", role.regName, err))
			continue
		}
		ok, _, err := procSetSystemCursor.Call(handle, uintptr(role.id))
		if ok == 0 {
			failures = append(failures, fmt.Errorf("SetSystemCursor failed for %s: %w", role.regName, err))
			continue
		}
		applied |= 1 << i
	}
	if applied == 0 && len(failures) == 0 {
		return 0, errors.New("no cursor files were found to apply")
	}
	return applied, errors.Join(failures...)
}

func restoreCursorScheme() error {
	ok, _, err := procSystemParametersInfoW.Call(spiSetCursors, 0, 0, 0)
	if ok == 0 {
		return fmt.Errorf("SystemParametersInfoW(SPI_SETCURSORS): %w", err)
	}
	return nil
}

func expandEnvWindows(input string) string {
	src, err := syscall.UTF16PtrFromString(input)
	if err != nil {
		return input
	}
	buf := make([]uint16, 512)
	n, _, _ := procExpandEnvironmentStringsW.Call(
		uintptr(unsafe.Pointer(src)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
	)
	if n == 0 || int(n) > len(buf) {
		return input
	}
	return syscall.UTF16ToString(buf[:n])
}
