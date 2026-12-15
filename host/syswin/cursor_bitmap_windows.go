//go:build windows

package syswin

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	procGetIconInfo        = modUser32.NewProc("GetIconInfo")
	modCursorGDI           = windows.NewLazySystemDLL("gdi32.dll")
	procCursorGetObject    = modCursorGDI.NewProc("GetObjectW")
	procCursorDeleteObject = modCursorGDI.NewProc("DeleteObject")
)

type cursorIconInfo struct {
	icon, hotX, hotY uint32
	mask, color      uintptr
}

type cursorBitmap struct {
	kind, width, height, stride int32
	planes, bitsPerPixel        uint16
	bits                        uintptr
}

// The shared system cursor belongs to USER32. GetIconInfo creates two
// caller-owned GDI bitmaps, even when we only need the dimensions of one.
func cursorSize(id uint32) (width, height int32, known bool) {
	h, _, _ := procLoadImageW.Call(0, uintptr(id), imageCursor, 0, 0, lrSharedCursor)
	if h == 0 {
		return
	}
	var icon cursorIconInfo
	if ok, _, _ := procGetIconInfo.Call(h, uintptr(unsafe.Pointer(&icon))); ok == 0 {
		return
	}
	if icon.mask != 0 {
		defer procCursorDeleteObject.Call(icon.mask)
	}
	bitmap := icon.color
	if bitmap != 0 {
		defer procCursorDeleteObject.Call(bitmap)
	} else {
		bitmap = icon.mask
	}
	var b cursorBitmap
	n, _, _ := procCursorGetObject.Call(bitmap, unsafe.Sizeof(b), uintptr(unsafe.Pointer(&b)))
	if n != unsafe.Sizeof(b) || b.width <= 0 || b.height <= 0 {
		return
	}
	if icon.color == 0 {
		// A monochrome cursor stores AND and XOR masks one above the other.
		b.height /= 2
	}
	return b.width, b.height, b.height > 0
}

type cursorRoles uint16

var allCursors = cursorRoles(1<<len(standardCursorRoles) - 1)
var watchedCursors = func() (roles cursorRoles) {
	for i, role := range standardCursorRoles {
		switch role.id {
		case 32512, 32514, 32650, 32651: // Arrow, Wait, AppStarting, Help
			roles |= 1 << i
		}
	}
	return
}()

type cursorScan struct {
	wrong, unknown cursorRoles
}

func scanCursors(roles cursorRoles) (scan cursorScan) {
	for i, role := range standardCursorRoles {
		bit := cursorRoles(1 << i)
		if roles&bit == 0 {
			continue
		}
		w, h, ok := cursorSize(role.id)
		if !ok {
			scan.unknown |= bit
		} else if w != 16 || h != 16 {
			scan.wrong |= bit
		}
	}
	return
}

func cursorTouchState() (suppressed, known bool) {
	info := cursorInfo{size: uint32(unsafe.Sizeof(cursorInfo{}))}
	ok, _, _ := procGetCursorInfo.Call(uintptr(unsafe.Pointer(&info)))
	return info.flags&cursorSuppressed != 0, ok != 0
}
