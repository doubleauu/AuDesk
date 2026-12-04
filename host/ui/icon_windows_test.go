package main

import "testing"

func TestEmbeddedIconDirectory(t *testing.T) {
	group, images, err := iconDirectory(appIconICO)
	if err != nil {
		t.Fatal(err)
	}
	sizes := make(map[byte]bool)
	for i := range images {
		entry := group[6+i*14:]
		if entry[0] == entry[1] {
			sizes[entry[0]] = true
		}
	}
	for _, size := range []byte{16, 24, 32, 48, 0} {
		if !sizes[size] {
			t.Fatalf("missing icon size (0 represents 256): %d", size)
		}
	}
	if _, _, err := iconDirectory(appIconICO[:len(appIconICO)-1]); err == nil {
		t.Fatal("truncated ICO was accepted")
	}
}

func TestTrayIconHandle(t *testing.T) {
	for _, size := range []uintptr{16, 24, 32, 48, 256} {
		icon, err := createEmbeddedIcon(size, size)
		if err != nil || icon == 0 {
			t.Fatalf("create %dx%d icon: %v", size, size, err)
		}
		if destroyed, _, err := procDestroyIcon.Call(icon); destroyed == 0 {
			t.Fatalf("destroy %dx%d icon: %v", size, size, err)
		}
	}
	icon, owned := loadTrayIcon(0)
	if icon == 0 || !owned {
		t.Fatal("tray did not load an owned icon from embedded artwork")
	}
	if destroyed, _, err := procDestroyIcon.Call(icon); destroyed == 0 {
		t.Fatalf("destroy tray icon: %v", err)
	}
}
