//go:build windows

package main

import (
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	trayClassName  = "AuDeskHostTrayWndClass"
	wmNull         = 0x0000
	wmDestroy      = 0x0002
	wmClose        = 0x0010
	wmCommand      = 0x0111
	wmApp          = 0x8000
	wmTrayEvent    = wmApp + 1
	wmLButtonDbl   = 0x0203
	wmRButtonUp    = 0x0205
	nimAdd         = 0x00000000
	nimModify      = 0x00000001
	nimDelete      = 0x00000002
	nifMessage     = 0x00000001
	nifIcon        = 0x00000002
	nifTip         = 0x00000004
	mfString       = 0x00000000
	mfSeparator    = 0x00000800
	tpmRightBtn    = 0x0002
	tpmBottomAlign = 0x0020

	cmdShowWindow = 1001
	cmdRecover    = 1002
	cmdQuit       = 1003 // Also used by the installer to request graceful shutdown.
)

var (
	user32                  = windows.NewLazySystemDLL("user32.dll")
	shell32                 = windows.NewLazySystemDLL("shell32.dll")
	kernel32                = windows.NewLazySystemDLL("kernel32.dll")
	procRegisterClassExW    = user32.NewProc("RegisterClassExW")
	procRegisterWindowMsgW  = user32.NewProc("RegisterWindowMessageW")
	procCreateWindowExW     = user32.NewProc("CreateWindowExW")
	procDestroyWindow       = user32.NewProc("DestroyWindow")
	procDefWindowProcW      = user32.NewProc("DefWindowProcW")
	procGetMessageW         = user32.NewProc("GetMessageW")
	procTranslateMessage    = user32.NewProc("TranslateMessage")
	procDispatchMessageW    = user32.NewProc("DispatchMessageW")
	procPostMessageW        = user32.NewProc("PostMessageW")
	procPostQuitMessage     = user32.NewProc("PostQuitMessage")
	procCreatePopupMenu     = user32.NewProc("CreatePopupMenu")
	procAppendMenuW         = user32.NewProc("AppendMenuW")
	procTrackPopupMenu      = user32.NewProc("TrackPopupMenu")
	procDestroyMenu         = user32.NewProc("DestroyMenu")
	procGetCursorPos        = user32.NewProc("GetCursorPos")
	procSetForegroundWindow = user32.NewProc("SetForegroundWindow")
	procShellNotifyIconW    = shell32.NewProc("Shell_NotifyIconW")
	procGetModuleHandleW    = kernel32.NewProc("GetModuleHandleW")
)

type wndClassExW struct {
	Size       uint32
	Style      uint32
	WndProc    uintptr
	ClsExtra   int32
	WndExtra   int32
	Instance   uintptr
	Icon       uintptr
	Cursor     uintptr
	Background uintptr
	MenuName   *uint16
	ClassName  *uint16
	IconSm     uintptr
}

type point struct {
	X, Y int32
}

type msg struct {
	Hwnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      point
	Private uint32
}

type notifyIconDataW struct {
	CbSize           uint32
	Hwnd             uintptr
	UID              uint32
	UFlags           uint32
	UCallbackMessage uint32
	HIcon            uintptr
	SzTip            [128]uint16
	DwState          uint32
	DwStateMask      uint32
	SzInfo           [256]uint16
	UVersion         uint32
	SzInfoTitle      [64]uint16
	DwInfoFlags      uint32
	GuidItem         windows.GUID
	HBalloonIcon     uintptr
}

type trayIcon struct {
	mu      sync.Mutex
	hwnd    uintptr
	stopped bool
	done    chan struct{}

	// The notification icon and its callbacks belong to the tray window thread.
	nid               notifyIconDataW
	added             bool
	taskbarCreatedMsg uint32
	onShow            func()
	onRec             func()
	onQuit            func()
	onAvailability    func(bool)
}

func startTray(onShow, onRecover, onQuit func(), onAvailability func(bool)) *trayIcon {
	t := &trayIcon{
		onShow:         onShow,
		onRec:          onRecover,
		onQuit:         onQuit,
		onAvailability: onAvailability,
		done:           make(chan struct{}),
	}
	go t.runLoop()
	return t
}

func (t *trayIcon) Stop() {
	t.mu.Lock()
	t.stopped = true
	if t.hwnd != 0 {
		procPostMessageW.Call(t.hwnd, wmClose, 0, 0)
	}
	t.mu.Unlock()
	<-t.done
}

func (t *trayIcon) addIcon() {
	if t.nid.HIcon != 0 {
		added, _, _ := procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&t.nid)))
		if added == 0 {
			added, _, _ = procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&t.nid)))
		}
		t.added = added != 0
	}
	t.onAvailability(t.added)
}

func (t *trayIcon) removeIcon() {
	if t.added {
		procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&t.nid)))
		t.added = false
	}
}

func (t *trayIcon) runLoop() {
	defer close(t.done)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	hInst, _, _ := procGetModuleHandleW.Call(0)
	className := windows.StringToUTF16Ptr(trayClassName)
	wc := wndClassExW{
		Size:      uint32(unsafe.Sizeof(wndClassExW{})),
		WndProc:   syscall.NewCallback(t.windowProc),
		Instance:  hInst,
		ClassName: className,
	}
	registered, _, _ := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
	if registered == 0 {
		t.onAvailability(false)
		return
	}

	// Listen for Windows Explorer restart so tray icon is re-created automatically (#41).
	tbMsgName, _ := syscall.UTF16PtrFromString("TaskbarCreated")
	tbMsg, _, _ := procRegisterWindowMsgW.Call(uintptr(unsafe.Pointer(tbMsgName)))
	t.taskbarCreatedMsg = uint32(tbMsg)

	hwnd, _, _ := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(className)),
		0, 0, 0, 0, 0, 0, 0, hInst, 0,
	)
	if hwnd == 0 {
		t.onAvailability(false)
		return
	}
	defer func() {
		t.mu.Lock()
		t.hwnd = 0
		t.mu.Unlock()
		procDestroyWindow.Call(hwnd)
	}()

	icon, owned := loadTrayIcon(hInst)
	if owned {
		defer procDestroyIcon.Call(icon)
	}
	t.nid = notifyIconDataW{
		CbSize:           uint32(unsafe.Sizeof(notifyIconDataW{})),
		Hwnd:             hwnd,
		UID:              1,
		UFlags:           nifMessage | nifIcon | nifTip,
		UCallbackMessage: wmTrayEvent,
		HIcon:            icon,
	}
	tip, _ := syscall.UTF16FromString("AuDesk Host 控制中心")
	copy(t.nid.SzTip[:], tip)

	t.mu.Lock()
	t.hwnd = hwnd
	alreadyStopped := t.stopped
	t.mu.Unlock()

	if alreadyStopped {
		return
	}

	t.addIcon()
	defer t.removeIcon()

	var m msg
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
}

func (t *trayIcon) windowProc(hwnd uintptr, message uint32, wParam, lParam uintptr) uintptr {
	if t.nid.Hwnd != 0 && t.taskbarCreatedMsg != 0 && message == t.taskbarCreatedMsg {
		t.addIcon()
		return 0
	}

	switch message {
	case wmTrayEvent:
		switch uint32(lParam) {
		case wmLButtonDbl:
			go t.onShow()
		case wmRButtonUp:
			showTrayMenu(hwnd)
		}
		return 0
	case wmCommand:
		switch uint32(wParam & 0xffff) {
		case cmdShowWindow:
			go t.onShow()
		case cmdRecover:
			go t.onRec()
		case cmdQuit:
			go t.onQuit()
		}
		return 0
	case wmDestroy:
		t.removeIcon()
		_, _, _ = procPostQuitMessage.Call(0)
		return 0
	}
	ret, _, _ := procDefWindowProcW.Call(hwnd, uintptr(message), wParam, lParam)
	return ret
}

func showTrayMenu(hwnd uintptr) {
	menu, _, _ := procCreatePopupMenu.Call()
	if menu == 0 {
		return
	}
	defer procDestroyMenu.Call(menu)

	appendMenuItem(menu, cmdShowWindow, "打开 AuDesk 控制面板")
	appendMenuItem(menu, cmdRecover, "切回内置物理屏幕")
	_, _, _ = procAppendMenuW.Call(menu, mfSeparator, 0, 0)
	appendMenuItem(menu, cmdQuit, "退出界面（后台服务继续运行）")

	var pt point
	_, _, _ = procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	_, _, _ = procSetForegroundWindow.Call(hwnd)
	_, _, _ = procTrackPopupMenu.Call(menu, tpmRightBtn|tpmBottomAlign, uintptr(pt.X), uintptr(pt.Y), 0, hwnd, 0)
	procPostMessageW.Call(hwnd, wmNull, 0, 0)
}

func appendMenuItem(menu uintptr, id uint32, text string) {
	ptr, _ := syscall.UTF16PtrFromString(text)
	_, _, _ = procAppendMenuW.Call(menu, mfString, uintptr(id), uintptr(unsafe.Pointer(ptr)))
}
