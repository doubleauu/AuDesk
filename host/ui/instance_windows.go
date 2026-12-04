package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	procFindWindowW              = user32.NewProc("FindWindowW")
	procGetWindowThreadProcessID = user32.NewProc("GetWindowThreadProcessId")
	procAllowSetForegroundWindow = user32.NewProc("AllowSetForegroundWindow")
)

type uiInstance struct {
	mutex, activate windows.Handle
}

func instanceWindowClass(pipeName string) string {
	return fmt.Sprintf("AuDeskHostUI-%x", sha256.Sum256([]byte(strings.ToUpper(pipeName))))
}

// claimUIInstance returns nil to a repeat launch after handling its activation request.
func claimUIInstance(pipeName string, minimized bool) (*uiInstance, error) {
	class := instanceWindowClass(pipeName)
	// Open the auto-reset event before taking the lock so a launch during Wails
	// startup can queue activation even before the primary has a window.
	activate, err := windows.CreateEvent(nil, 0, 0, windows.StringToUTF16Ptr(`Local\`+class+"-activate"))
	if err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return nil, fmt.Errorf("open activation event: %w", err)
	}
	mutex, err := windows.CreateMutex(nil, false, windows.StringToUTF16Ptr(`Local\`+class+"-instance"))
	if err == nil {
		return &uiInstance{mutex: mutex, activate: activate}, nil
	}
	defer windows.CloseHandle(activate)
	if !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return nil, fmt.Errorf("open instance mutex: %w", err)
	}
	_ = windows.CloseHandle(mutex)
	if minimized {
		return nil, nil
	}

	// A launch from Explorer can transfer its foreground permission to the primary.
	hwnd, _, _ := procFindWindowW.Call(uintptr(unsafe.Pointer(windows.StringToUTF16Ptr(class))), 0)
	if hwnd != 0 {
		var pid uint32
		procGetWindowThreadProcessID.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
		if pid != 0 {
			procAllowSetForegroundWindow.Call(uintptr(pid))
		}
	}
	return nil, windows.SetEvent(activate)
}

func (i *uiInstance) watch(onShow func()) (stop func(), err error) {
	stopEvent, err := windows.CreateEvent(nil, 0, 0, nil)
	if err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			event, err := windows.WaitForMultipleObjects([]windows.Handle{stopEvent, i.activate}, false, windows.INFINITE)
			if err != nil {
				log.Printf("Wait for UI activation: %v", err)
				return
			}
			if event != windows.WAIT_OBJECT_0+1 {
				return
			}
			onShow()
		}
	}()
	return func() {
		_ = windows.SetEvent(stopEvent)
		<-done
		_ = windows.CloseHandle(stopEvent)
	}, nil
}

func (i *uiInstance) close() {
	_ = windows.CloseHandle(i.activate)
	_ = windows.CloseHandle(i.mutex)
}
