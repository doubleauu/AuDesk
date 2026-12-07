//go:build windows

package syswin

import (
	"runtime"
	"strings"
	"unsafe"

	"audesk/protocol"
	"golang.org/x/sys/windows"
)

const (
	cursorShowing    = 1
	cursorSuppressed = 2
	desktopRead      = 0x0001          // DESKTOP_READOBJECTS
	userObjectName   = 2               // UOI_NAME
	lrSharedCursor   = 0x8000 | 0x0040 // LR_SHARED | LR_DEFAULTSIZE
)

var (
	procGetCursorInfo           = modUser32.NewProc("GetCursorInfo")
	procOpenInputDesktop        = modUser32.NewProc("OpenInputDesktop")
	procCloseDesktop            = modUser32.NewProc("CloseDesktop")
	procGetThreadDesktop        = modUser32.NewProc("GetThreadDesktop")
	procGetProcessWindowStation = modUser32.NewProc("GetProcessWindowStation")
	procGetUserObjectName       = modUser32.NewProc("GetUserObjectInformationW")
)

type cursorInfo struct {
	size, flags uint32
	handle      uintptr
	x, y        int32
}

// CursorProbe is owned by one tray sampling loop.
type CursorProbe struct {
	standard map[uintptr]uint16
}

func (p *CursorProbe) Sample() protocol.CursorState {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if !canReadInputDesktop() {
		p.standard = nil
		return protocol.UnknownCursor()
	}
	if p.standard == nil {
		p.standard = make(map[uintptr]uint16, len(standardCursorRoles))
		for _, role := range standardCursorRoles {
			handle, _, _ := procLoadImageW.Call(0, uintptr(role.id), imageCursor, 0, 0, lrSharedCursor)
			if handle != 0 {
				if _, duplicate := p.standard[handle]; duplicate {
					p.standard[handle] = 0 // Aliased handles have no unambiguous shape.
				} else {
					p.standard[handle] = uint16(role.id)
				}
			}
		}
	}
	info := cursorInfo{size: uint32(unsafe.Sizeof(cursorInfo{}))}
	ok, _, _ := procGetCursorInfo.Call(uintptr(unsafe.Pointer(&info)))
	if ok == 0 {
		return protocol.UnknownCursor()
	}
	return classifyCursor(info.flags, p.standard[info.handle])
}

func classifyCursor(flags uint32, shape uint16) protocol.CursorState {
	state := protocol.CursorState{Visible: flags == cursorShowing, ShapeID: shape}
	if flags&cursorSuppressed != 0 || flags&^uint32(cursorShowing) != 0 || shape == 0 || !state.Valid() {
		return protocol.UnknownCursor()
	}
	return state
}

func canReadInputDesktop() bool {
	var session uint32
	if windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session) != nil ||
		session == 0 || session != windows.WTSGetActiveConsoleSessionId() {
		return false
	}
	station, _, _ := procGetProcessWindowStation.Call()
	if !strings.EqualFold(cursorDesktopObjectName(station), "WinSta0") {
		return false
	}
	threadDesktop, _, _ := procGetThreadDesktop.Call(uintptr(windows.GetCurrentThreadId()))
	if !strings.EqualFold(cursorDesktopObjectName(threadDesktop), "Default") {
		return false
	}
	input, _, _ := procOpenInputDesktop.Call(0, 0, desktopRead)
	if input == 0 {
		return false
	}
	defer procCloseDesktop.Call(input)
	return strings.EqualFold(cursorDesktopObjectName(input), "Default")
}

func cursorDesktopObjectName(handle uintptr) string {
	if handle == 0 {
		return ""
	}
	var name [64]uint16
	var needed uint32
	ok, _, _ := procGetUserObjectName.Call(handle, userObjectName,
		uintptr(unsafe.Pointer(&name[0])), unsafe.Sizeof(name), uintptr(unsafe.Pointer(&needed)))
	if ok == 0 {
		return ""
	}
	return windows.UTF16ToString(name[:])
}
