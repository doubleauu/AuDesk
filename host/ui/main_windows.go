//go:build !bindings

package main

import (
	"context"
	"flag"
	"log"

	"audesk/host/ipc"

	"github.com/wailsapp/wails/v2"
)

func main() {
	pipeName := flag.String("pipe", ipc.DefaultPipeName, "AuDesk host service Named Pipe")
	startHidden := flag.Bool("minimized", false, "start hidden in system tray")
	flag.Parse()

	if err := runUI(*pipeName, *startHidden); err != nil {
		log.Fatal(err)
	}
}

func runUI(pipeName string, startHidden bool) error {
	app := NewApp(pipeName)
	instance, err := claimUIInstance(app.pipeName, startHidden)
	if err != nil || instance == nil {
		return err
	}
	defer instance.close()
	defer app.shutdown()

	opts := uiOptions(app, startHidden)
	opts.OnStartup = func(ctx context.Context) { app.startup(ctx, instance) }
	return wails.Run(opts)
}
