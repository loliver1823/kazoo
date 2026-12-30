package backend

import (
	"encoding/json"
	"os"
	"testing"
)

// AUD-013: the legacy "filenameFormat" setting must migrate to the template
// that names files exactly as before. The cases are shared with the
// frontend (src/lib/__tests__/settings-filename-migration.test.ts) so the
// queue/organizer and the Settings screen provably agree.
type legacyFilenameCase struct {
	Name             string                 `json:"name"`
	Input            map[string]interface{} `json:"input"`
	FilenamePreset   string                 `json:"filenamePreset"`
	FilenameTemplate string                 `json:"filenameTemplate"`
}

func loadLegacyFilenameCases(t *testing.T) []legacyFilenameCase {
	t.Helper()
	raw, err := os.ReadFile("testdata/legacy_filename_migrations.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []legacyFilenameCase
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) < 6 {
		t.Fatalf("only %d cases loaded", len(cases))
	}
	return cases
}

func TestLegacyFilenameFormatMigration(t *testing.T) {
	for _, tc := range loadLegacyFilenameCases(t) {
		t.Run(tc.Name, func(t *testing.T) {
			out := SanitizeSettingsMap(tc.Input)
			if out["filenameTemplate"] != tc.FilenameTemplate {
				t.Fatalf("filenameTemplate = %v, want %q", out["filenameTemplate"], tc.FilenameTemplate)
			}
			// The queue only reads templates; when the backend does set a
			// preset it must be the same one the UI shows.
			if p, ok := out["filenamePreset"]; ok && p != tc.FilenamePreset {
				t.Fatalf("filenamePreset = %v, want %q", p, tc.FilenamePreset)
			}
			// Idempotent: sanitizing what was sanitized changes nothing.
			again := SanitizeSettingsMap(out)
			if again["filenameTemplate"] != out["filenameTemplate"] || again["filenamePreset"] != out["filenamePreset"] {
				t.Fatalf("second pass changed naming: %v/%v -> %v/%v",
					out["filenamePreset"], out["filenameTemplate"], again["filenamePreset"], again["filenameTemplate"])
			}
		})
	}
}

func TestLegacyTitleArtistNamesFilesTitleFirst(t *testing.T) {
	// The original bug: "title-artist" migrated to "{artist} - {title}",
	// renaming every file and breaking existing-file detection.
	out := SanitizeSettingsMap(map[string]interface{}{"filenameFormat": "title-artist"})
	tpl, _ := out["filenameTemplate"].(string)
	got := BuildExpectedFilename("Hide Out", "Chunk! No, Captain Chunk!", "", "", "", tpl, "", "", false, 0, 1, 1, true, "")
	if want := "Hide Out - Chunk! No, Captain Chunk!.flac"; got != want {
		t.Fatalf("filename = %q, want %q", got, want)
	}
}

func TestLegacyTrackNumberMigrationMatchesTheLegacyName(t *testing.T) {
	// Before templates, trackNumber prefixed "NN. " to the legacy format.
	// The migrated template must produce the identical name.
	for format := range legacyFilenamePresets {
		legacy := BuildExpectedFilename("Hide Out", "Chunk!", "", "", "", format, "", "", true, 7, 1, 1, false, "")
		out := SanitizeSettingsMap(map[string]interface{}{"filenameFormat": format, "trackNumber": true})
		tpl, _ := out["filenameTemplate"].(string)
		migrated := BuildExpectedFilename("Hide Out", "Chunk!", "", "", "", tpl, "", "", true, 7, 1, 1, false, "")
		if migrated != legacy {
			t.Errorf("%s: migrated %q, legacy %q", format, migrated, legacy)
		}
		plainLegacy := BuildExpectedFilename("Hide Out", "Chunk!", "", "", "", format, "", "", false, 7, 1, 1, false, "")
		plainOut := SanitizeSettingsMap(map[string]interface{}{"filenameFormat": format})
		plainTpl, _ := plainOut["filenameTemplate"].(string)
		if format == "artist-title" {
			// "{artist} - {title}" is also the old Kazoo default, which the
			// disc-prefix migration deliberately upgrades.
			continue
		}
		if got := BuildExpectedFilename("Hide Out", "Chunk!", "", "", "", plainTpl, "", "", false, 7, 1, 1, false, ""); got != plainLegacy {
			t.Errorf("%s (no track number): migrated %q, legacy %q", format, got, plainLegacy)
		}
	}
}
