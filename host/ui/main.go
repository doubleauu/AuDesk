//go:build windows

package main

import (
	"embed"
	"flag"
	"log"

	"audesk/host/ipc"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/options/windows"
)

//go:embed all:frontend/dist
var assets embed.FS

func main() {
	pipeName := flag.String("pipe", ipc.DefaultPipeName, "AuDesk host service Named Pipe")
	startHidden := flag.Bool("minimized", false, "start hidden in system tray")
	flag.Parse()

	app := NewApp(*pipeName)

	err := wails.Run(&options.App{
		Title:             "AuDesk Host 控制中心",
		Width:             1020,
		Height:            680,
		MinWidth:          860,
		MinHeight:         580,
		StartHidden:       *startHidden,
		BackgroundColour:  &options.RGBA{R: 15, G: 23, B: 42, A: 255},
		AssetServer:       &assetserver.Options{Assets: assets},
		OnStartup:         app.startup,
		OnBeforeClose:     app.beforeClose,
		OnShutdown:        app.shutdown,
		Bind:              []any{app},
		Windows: &windows.Options{
			WebviewIsTransparent: false,
			WindowIsTranslucent:  false,
			Theme:                windows.Dark,
		},
	})
	if err != nil {
		log.Fatal(err)
	}
}
