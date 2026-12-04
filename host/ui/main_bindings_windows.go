//go:build bindings

package main

import (
	"log"

	"github.com/wailsapp/wails/v2"
)

// Wails runs a separate executable to generate bindings, even when the UI is open.
func main() {
	if err := wails.Run(uiOptions(NewApp(""), false)); err != nil {
		log.Fatal(err)
	}
}
