package main

import (
	_ "embed"
	"encoding/binary"
	"errors"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	smCXSmallIcon  = 49
	smCYSmallIcon  = 50
	imageIcon      = 1
	lrShared       = 0x8000
	idiInformation = 32516
	wailsIconGroup = 3
	wmSetIcon      = 0x0080
	iconBig        = 1
)

//go:embed build/windows/icon.ico
var appIconICO []byte

var (
	procGetSystemMetrics         = user32.NewProc("GetSystemMetrics")
	procLookupIconID             = user32.NewProc("LookupIconIdFromDirectoryEx")
	procCreateIconFromResourceEx = user32.NewProc("CreateIconFromResourceEx")
	procDestroyIcon              = user32.NewProc("DestroyIcon")
	procLoadImageW               = user32.NewProc("LoadImageW")
	procLoadIconW                = user32.NewProc("LoadIconW")
)

// iconDirectory converts ICO file offsets into the resource IDs expected by Win32.
func iconDirectory(ico []byte) ([]byte, [][]byte, error) {
	const headerSize, fileEntrySize, resourceEntrySize = 6, 16, 14
	if len(ico) < headerSize || binary.LittleEndian.Uint32(ico) != 0x00010000 {
		return nil, nil, errors.New("invalid ICO header")
	}
	count := int(binary.LittleEndian.Uint16(ico[4:]))
	dataStart := headerSize + count*fileEntrySize
	if count == 0 || dataStart > len(ico) {
		return nil, nil, errors.New("invalid ICO directory")
	}
	group := make([]byte, headerSize+count*resourceEntrySize)
	copy(group, ico[:headerSize])
	images := make([][]byte, count)
	for i := range images {
		src := ico[headerSize+i*fileEntrySize:]
		dst := group[headerSize+i*resourceEntrySize:]
		size := uint64(binary.LittleEndian.Uint32(src[8:]))
		offset := uint64(binary.LittleEndian.Uint32(src[12:]))
		if size == 0 || offset < uint64(dataStart) || offset+size > uint64(len(ico)) {
			return nil, nil, errors.New("invalid ICO image bounds")
		}
		copy(dst[:12], src[:12])
		binary.LittleEndian.PutUint16(dst[12:], uint16(i+1))
		images[i] = ico[offset : offset+size]
	}
	return group, images, nil
}

func createEmbeddedIcon(width, height uintptr) (uintptr, error) {
	group, images, err := iconDirectory(appIconICO)
	if err != nil {
		return 0, err
	}
	id, _, _ := procLookupIconID.Call(uintptr(unsafe.Pointer(&group[0])), 1, width, height, 0)
	if id == 0 || id > uintptr(len(images)) {
		return 0, errors.New("Win32 found no matching ICO image")
	}
	// CreateIconFromResourceEx expects a DWORD-aligned resource.
	data := append([]byte(nil), images[id-1]...)
	icon, _, err := procCreateIconFromResourceEx.Call(
		uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)), 1, 0x00030000, width, height, 0,
	)
	if icon == 0 {
		return 0, err
	}
	return icon, nil
}

func loadTrayIcon(module uintptr) (icon uintptr, owned bool) {
	width, _, _ := procGetSystemMetrics.Call(smCXSmallIcon)
	height, _, _ := procGetSystemMetrics.Call(smCYSmallIcon)
	if icon, err := createEmbeddedIcon(width, height); err == nil {
		return icon, true
	}
	if icon, _, _ := procLoadImageW.Call(module, wailsIconGroup, imageIcon, width, height, 0); icon != 0 {
		return icon, true
	}
	// The system information symbol is visible and owned by Windows.
	icon, _, _ = procLoadImageW.Call(0, idiInformation, imageIcon, width, height, lrShared)
	return icon, false
}

func setMainWindowIcon(class string) {
	hwnd, _, _ := procFindWindowW.Call(uintptr(unsafe.Pointer(windows.StringToUTF16Ptr(class))), 0)
	module, _, _ := procGetModuleHandleW.Call(0)
	// Wails sets ICON_SMALL from group 3. Also set ICON_BIG for the taskbar and Alt+Tab.
	icon, _, _ := procLoadIconW.Call(module, wailsIconGroup)
	if hwnd != 0 && icon != 0 {
		procPostMessageW.Call(hwnd, wmSetIcon, iconBig, icon)
	}
}
