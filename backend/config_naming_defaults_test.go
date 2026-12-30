package backend

import "testing"

func TestNamingDefaultsFillAPartialConfig(t *testing.T) {
	// A config.json holding only a few keys (it happened: a test once
	// rewrote the real one with four) must still name downloads by the
	// library layout, not loose "{title}" files at the download root.
	s := SanitizeSettingsMap(map[string]interface{}{
		"downloadPath": `D:\Music\Library`,
		"downloader":   "auto",
	})
	want := map[string]string{
		"folderTemplate":        "{album_artist}/[{year}] {album}",
		"filenameTemplate":      "{disc}-{track}. {title}",
		"albumFilenameTemplate": "{disc}-{track}. {title}",
	}
	for k, v := range want {
		if s[k] != v {
			t.Errorf("%s = %v, want %q", k, s[k], v)
		}
	}
}

func TestNamingDefaultsKeepADeliberateEmptyFolder(t *testing.T) {
	// "" is the "no subfolder" choice, not a missing value.
	s := SanitizeSettingsMap(map[string]interface{}{"folderTemplate": ""})
	if s["folderTemplate"] != "" {
		t.Fatalf("folderTemplate = %v, want the empty choice kept", s["folderTemplate"])
	}
}

func TestNamingDefaultsKeepChosenTemplates(t *testing.T) {
	s := SanitizeSettingsMap(map[string]interface{}{
		"folderTemplate":   "{artist}/{album}",
		"filenameTemplate": "{isrc} - {title}",
	})
	if s["folderTemplate"] != "{artist}/{album}" || s["filenameTemplate"] != "{isrc} - {title}" {
		t.Fatalf("chosen templates rewritten: folder=%v filename=%v", s["folderTemplate"], s["filenameTemplate"])
	}
}

func TestNamingDefaultsStillMigrateTheInterimFilename(t *testing.T) {
	// The last settings saved before the artist was dropped from the default
	// carry "{disc}-{track}. {artist} - {title}"; loading them must land on
	// the current default.
	s := SanitizeSettingsMap(map[string]interface{}{"filenameTemplate": interimFilenameTemplate})
	if s["filenameTemplate"] != DefaultFilenameTemplate {
		t.Fatalf("filenameTemplate = %v, want %q", s["filenameTemplate"], DefaultFilenameTemplate)
	}
}
