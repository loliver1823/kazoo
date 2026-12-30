package main

import (
	"context"
	"embed"
	"encoding/json"
	"log"
	"os"

	"kazoo/backend"
)

//go:embed all:frontend/dist
var assets embed.FS

//go:embed wails.json
var wailsJSON []byte

func main() {

	type wailsInfo struct {
		Info struct {
			ProductVersion string `json:"productVersion"`
		} `json:"info"`
	}
	var config wailsInfo
	if err := json.Unmarshal(wailsJSON, &config); err == nil && config.Info.ProductVersion != "" {
		backend.AppVersion = config.Info.ProductVersion
	}

	app := NewApp()

	// Headless mode: `kazoo serve [addr]` runs the full app behind an HTTP
	// bridge — the portability layer for browsers.
	if len(os.Args) > 1 && os.Args[1] == "serve" {
		addr := "127.0.0.1:8899"
		if len(os.Args) > 2 {
			addr = os.Args[2]
		}
		app.serveMode = true
		app.startup(context.Background())
		if err := app.StartServe(addr); err != nil {
			log.Fatal("Serve error:", err.Error())
		}
		return
	}

	// `kazoo home-code` prints a new code for the owner of the home library
	// running here, for when they have no connected device to get one from.
	if len(os.Args) > 1 && os.Args[1] == "home-code" {
		if err := printHomeCode(os.Args[2:]); err != nil {
			log.Fatal(err)
		}
		return
	}

	// Home server: `kazoo home` shares this library with the other Kazoos in
	// the house (home_server.go).
	if len(os.Args) > 1 && os.Args[1] == "home" {
		app.serveMode = true
		backend.ChecksNeedAPerson.Store(true)
		app.startup(context.Background())
		if err := app.runHome(os.Args[2:]); err != nil {
			log.Fatal("Home server error: ", err.Error())
		}
		return
	}

	runDesktop(app)
}
