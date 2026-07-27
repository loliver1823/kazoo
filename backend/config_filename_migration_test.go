package backend

import "testing"

func TestFilenameDiscPrefixDefaultUpgradesTheOldDefault(t *testing.T) {
	s := map[string]interface{}{
		"filenameTemplate":      legacyFilenameTemplate,
		"albumFilenameTemplate": legacyAlbumFilenameTemplate,
	}
	applyFilenameDiscPrefixDefault(s)
	if s["filenameTemplate"] != discPrefixFilenameTemplate {
		t.Fatalf("filenameTemplate = %v, want the disc-prefixed default", s["filenameTemplate"])
	}
	if s["albumFilenameTemplate"] != discPrefixAlbumTemplate {
		t.Fatalf("albumFilenameTemplate = %v", s["albumFilenameTemplate"])
	}
	if s["filenamePreset"] != "disc-track-title" {
		t.Fatalf("preset = %v, want it to match the template", s["filenamePreset"])
	}
}

func TestFilenameDiscPrefixDefaultDropsTheArtistFromTheInterimDefault(t *testing.T) {
	// The prefix shipped for an hour with the artist still in it. Files sit
	// under "<Album Artist>/[Year] Album" already, so nobody should be left
	// carrying the artist twice.
	s := map[string]interface{}{"filenameTemplate": interimFilenameTemplate}
	applyFilenameDiscPrefixDefault(s)
	if s["filenameTemplate"] != discPrefixFilenameTemplate {
		t.Fatalf("filenameTemplate = %v, want the artist dropped", s["filenameTemplate"])
	}
}

func TestFilenameDiscPrefixDefaultLeavesChosenTemplatesAlone(t *testing.T) {
	// Someone who set their own naming keeps it. Rewriting a deliberate
	// choice because the default moved would rename their whole library out
	// from under them the next time anything organizes.
	s := map[string]interface{}{"filenameTemplate": "{isrc} - {title}"}
	applyFilenameDiscPrefixDefault(s)
	if s["filenameTemplate"] != "{isrc} - {title}" {
		t.Fatalf("filenameTemplate = %v, want it untouched", s["filenameTemplate"])
	}
}

func TestFilenameDiscPrefixDefaultRespectsADeliberateRevert(t *testing.T) {
	// Once the UI has saved the flag, going back to the old naming on purpose
	// must survive the next load instead of being migrated again.
	s := map[string]interface{}{
		"filenameTemplate":           legacyFilenameTemplate,
		"filenameDiscPrefixMigrated": true,
	}
	applyFilenameDiscPrefixDefault(s)
	if s["filenameTemplate"] != legacyFilenameTemplate {
		t.Fatalf("filenameTemplate = %v, want the revert respected", s["filenameTemplate"])
	}
}

func TestSanitizeSettingsMapAppliesTheFilenameDefault(t *testing.T) {
	// The queue and the organizer both come through here; if the migration
	// were only in the settings screen they would keep the old naming until
	// someone opened it.
	out := SanitizeSettingsMap(map[string]interface{}{"filenameTemplate": legacyFilenameTemplate})
	if out["filenameTemplate"] != discPrefixFilenameTemplate {
		t.Fatalf("filenameTemplate = %v, want the disc-prefixed default", out["filenameTemplate"])
	}
}
