//go:build windows

package main

import (
	"embed"

	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/options/windows"
)

//go:embed all:frontend/dist
var assets embed.FS

func uiOptions(app *App, startHidden bool) *options.App {
	return &options.App{
		Title:            "AuDesk Host 控制中心",
		Width:            1020,
		Height:           680,
		MinWidth:         360,
		MinHeight:        360,
		StartHidden:      startHidden,
		BackgroundColour: &options.RGBA{R: 228, G: 232, B: 238, A: 255},
		AssetServer:      &assetserver.Options{Assets: assets},
		OnBeforeClose:    app.beforeClose,
		Bind:             []any{app},
		Windows: &windows.Options{
			WebviewIsTransparent: false,
			WindowIsTranslucent:  false,
			Theme:                windows.SystemDefault,
			WindowClassName:      instanceWindowClass(app.pipeName),
		},
	}
}
