package main

import (
	"os"
	"path/filepath"
	"testing"
)

// AUD-012: the bound SaveSettings must return failures (the UI turns them
// into an error and keeps its unsaved changes), and what it saved must be
// what the next launch loads.
func TestAppSaveSettingsRoundTripsAcrossRestart(t *testing.T) {
	home := hermeticHome(t, "")
	if err := NewApp().SaveSettings(map[string]interface{}{
		"filenameTemplate": "{title} - {artist}",
		"separator":        "semicolon",
	}); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	got, err := NewApp().LoadSettings() // a new App = a restart
	if err != nil {
		t.Fatalf("LoadSettings: %v", err)
	}
	if got["filenameTemplate"] != "{title} - {artist}" || got["separator"] != "semicolon" {
		t.Fatalf("after restart: %v", got)
	}
	if _, err := os.Stat(filepath.Join(home, ".spindle", "config.json")); err != nil {
		t.Fatalf("config.json not in the hermetic home: %v", err)
	}
}

func TestAppSaveSettingsReportsFailure(t *testing.T) {
	home := hermeticHome(t, "")
	// Make config.json impossible to replace: it is a directory.
	if err := os.MkdirAll(filepath.Join(home, ".spindle", "config.json", "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := NewApp().SaveSettings(map[string]interface{}{"separator": "semicolon"}); err == nil {
		t.Fatal("SaveSettings succeeded although config.json cannot be written")
	}
	if err := NewApp().SaveSettings(nil); err == nil {
		t.Fatal("SaveSettings(nil) succeeded; it must not write a null config")
	}
}

func TestAppLoadSettingsToleratesBOMLikeTheBackend(t *testing.T) {
	// The queue/organizer (backend.LoadConfigSettings) accept a BOM written
	// by an external editor. The UI load used not to, then fell back to its
	// stale local cache and saved it over the user's edited file.
	hermeticHome(t, "\xEF\xBB\xBF"+`{"filenameTemplate":"{title} - {artist}"}`)
	got, err := NewApp().LoadSettings()
	if err != nil {
		t.Fatalf("LoadSettings with BOM: %v", err)
	}
	if got["filenameTemplate"] != "{title} - {artist}" {
		t.Fatalf("filenameTemplate = %v", got["filenameTemplate"])
	}
}
