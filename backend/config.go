package backend

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const legacyTidalAPICacheFile = "tidal-api-urls.json"

func normalizeCustomTidalAPIValue(value interface{}) string {
	customAPI, _ := value.(string)
	customAPI = strings.TrimRight(strings.TrimSpace(customAPI), "/")
	if strings.HasPrefix(customAPI, "https://") {
		return customAPI
	}
	return ""
}

func sanitizeDownloaderValue(value interface{}) string {
	downloader, _ := value.(string)
	switch strings.TrimSpace(strings.ToLower(downloader)) {
	case "tidal":
		return "tidal"
	case "qobuz":
		return "qobuz"
	case "amazon":
		return "amazon"
	default:
		return "auto"
	}
}

func sanitizeAutoOrderValue(value interface{}) string {
	autoOrder, _ := value.(string)
	allowed := map[string]struct{}{
		"tidal":  {},
		"qobuz":  {},
		"amazon": {},
	}
	fallback := "tidal-qobuz-amazon"

	seen := make(map[string]struct{})
	parts := make([]string, 0, 3)
	for _, rawPart := range strings.Split(strings.TrimSpace(strings.ToLower(autoOrder)), "-") {
		part := strings.TrimSpace(rawPart)
		if part == "" {
			continue
		}
		if _, ok := allowed[part]; !ok {
			continue
		}
		if _, ok := seen[part]; ok {
			continue
		}
		seen[part] = struct{}{}
		parts = append(parts, part)
	}

	if len(parts) < 2 {
		return fallback
	}

	return strings.Join(parts, "-")
}

func SanitizeSettingsMap(settings map[string]interface{}) map[string]interface{} {
	if settings == nil {
		return nil
	}

	sanitized := make(map[string]interface{}, len(settings))
	for key, value := range settings {
		sanitized[key] = value
	}

	customAPI := normalizeCustomTidalAPIValue(sanitized["customTidalApi"])
	sanitized["customTidalApi"] = customAPI
	sanitized["downloader"] = sanitizeDownloaderValue(sanitized["downloader"])
	sanitized["autoOrder"] = sanitizeAutoOrderValue(sanitized["autoOrder"])
	applyLegacyFilenameFormat(sanitized)
	applyNamingDefaults(sanitized)
	applyFilenameDiscPrefixDefault(sanitized)

	return sanitized
}

// The library layout: <Album Artist>/[Year] Album/<disc>-<track>. Title,
// where {disc} renders only for multi-disc releases (so single-disc albums
// read "01. Title"). Mirrored by DEFAULT_SETTINGS in
// frontend/src/lib/settings.ts — keep the two in step.
const (
	DefaultFolderTemplate        = "{album_artist}/[{year}] {album}"
	DefaultFilenameTemplate      = discPrefixFilenameTemplate
	DefaultAlbumFilenameTemplate = discPrefixAlbumTemplate
)

// applyNamingDefaults fills naming templates that were never set.
//
// The download queue and the library organizer read config.json directly,
// not the frontend's normalized copy. Without this, a config that lacks
// these keys — a partial file, or one written before they existed — makes
// the queue file downloads loose at the download root as "{title}" while
// Settings shows the default template. Only an absent key is filled: an
// empty string is a deliberate "no subfolder" and is left alone.
func applyNamingDefaults(settings map[string]interface{}) {
	defaults := map[string]string{
		"folderTemplate":        DefaultFolderTemplate,
		"filenameTemplate":      DefaultFilenameTemplate,
		"albumFilenameTemplate": DefaultAlbumFilenameTemplate,
	}
	for key, def := range defaults {
		if _, ok := settings[key].(string); !ok {
			settings[key] = def
		}
	}
}

// legacyFilenamePresets maps the pre-template "filenameFormat" setting to
// the preset (and template) that names files identically. The old
// trackNumber flag prefixed "NN. ", which a template only does through
// {track}, so it selects the numbered variant.
var legacyFilenamePresets = map[string]struct {
	plain, numbered       string
	plainTpl, numberedTpl string
}{
	"title-artist": {"title-artist", "track-title-artist", "{title} - {artist}", "{track}. {title} - {artist}"},
	"artist-title": {"artist-title", "track-artist-title", "{artist} - {title}", "{track}. {artist} - {title}"},
	"title":        {"title", "track-title", "{title}", "{track}. {title}"},
}

// applyLegacyFilenameFormat migrates a config that still has only the old
// "filenameFormat" key. It mirrors normalizeSettingsPayload in
// frontend/src/lib/settings.ts (shared cases in
// testdata/legacy_filename_migrations.json): the queue and organizer read
// config.json directly, so without this they would name files by the
// default template while Settings showed the user's legacy choice. A
// stored filenamePreset means the migration already happened; an unknown
// value is not guessed at and the default template applies.
func applyLegacyFilenameFormat(settings map[string]interface{}) {
	if _, migrated := settings["filenamePreset"]; migrated {
		return
	}
	format, _ := settings["filenameFormat"].(string)
	legacy, ok := legacyFilenamePresets[format]
	if !ok {
		return
	}
	if numbered, _ := settings["trackNumber"].(bool); numbered {
		settings["filenamePreset"] = legacy.numbered
		settings["filenameTemplate"] = legacy.numberedTpl
		return
	}
	settings["filenamePreset"] = legacy.plain
	settings["filenameTemplate"] = legacy.plainTpl
}

// Filename templates before and after the disc/track prefix became default.
// The artist is deliberately not in the new one: files already live under
// "<Album Artist>/[Year] Album", so repeating it in every file name is noise.
const (
	legacyFilenameTemplate      = "{artist} - {title}"
	legacyAlbumFilenameTemplate = "{track}. {title}"
	// Briefly the default between the prefix landing and the artist being
	// dropped from it. Migrated too, so nobody is left carrying it.
	interimFilenameTemplate    = "{disc}-{track}. {artist} - {title}"
	discPrefixFilenameTemplate = "{disc}-{track}. {title}"
	discPrefixAlbumTemplate    = "{disc}-{track}. {title}"
)

// applyFilenameDiscPrefixDefault moves anyone still on the old default
// filename onto the disc/track-prefixed one.
//
// This has to happen here rather than only in the settings UI: the download
// queue and the library organizer read the stored settings directly, so a
// migration that runs when Settings is opened would leave them naming files
// the old way until someone happened to visit that screen — and the two
// would disagree in the meantime. A template that was chosen deliberately is
// left alone, and the flag the UI writes on save stops a deliberate return
// to the old naming being undone on the next load.
func applyFilenameDiscPrefixDefault(settings map[string]interface{}) {
	if migrated, ok := settings["filenameDiscPrefixMigrated"].(bool); ok && migrated {
		return
	}
	if v, ok := settings["filenameTemplate"].(string); ok &&
		(v == legacyFilenameTemplate || v == interimFilenameTemplate) {
		settings["filenameTemplate"] = discPrefixFilenameTemplate
		settings["filenamePreset"] = "disc-track-title"
	}
	if v, ok := settings["albumFilenameTemplate"].(string); ok && v == legacyAlbumFilenameTemplate {
		settings["albumFilenameTemplate"] = discPrefixAlbumTemplate
	}
}

func CleanupLegacyTidalPublicAPIState() error {
	appDir, err := EnsureAppDir()
	if err != nil {
		return err
	}

	cachePath := filepath.Join(appDir, legacyTidalAPICacheFile)
	if err := os.Remove(cachePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	return nil
}

func SanitizePersistedConfigSettings() error {
	configPath, err := GetConfigPath()
	if err != nil {
		return err
	}

	if _, err := os.Stat(configPath); os.IsNotExist(err) {
		return nil
	}

	data, err := os.ReadFile(configPath)
	if err != nil {
		return err
	}

	var settings map[string]interface{}
	if err := json.Unmarshal(data, &settings); err != nil {
		return err
	}

	sanitized := SanitizeSettingsMap(settings)
	payload, err := json.MarshalIndent(sanitized, "", "  ")
	if err != nil {
		return err
	}

	return WriteFileAtomic(configPath, payload, 0o644)
}

// SaveConfigSettings sanitizes settings and persists them as config.json.
//
// The write is atomic (WriteFileAtomic): a failure — full disk, no
// permission, a value JSON cannot encode — returns an error and leaves the
// previous config.json intact, so the UI can say the save failed instead
// of showing success over a truncated or stale file.
func SaveConfigSettings(settings map[string]interface{}) error {
	if settings == nil {
		// Writing "null" would silently wipe every setting on next load.
		return errors.New("no settings to save")
	}
	configPath, err := GetConfigPath()
	if err != nil {
		return err
	}
	payload, err := json.MarshalIndent(SanitizeSettingsMap(settings), "", "  ")
	if err != nil {
		return fmt.Errorf("encode settings: %w", err)
	}
	if err := WriteFileAtomic(configPath, payload, 0o644); err != nil {
		return fmt.Errorf("save settings: %w", err)
	}
	return nil
}

func GetDefaultMusicPath() string {
	// Environment override for the default music directory.
	if p := strings.TrimSpace(os.Getenv("KAZOO_DEFAULT_MUSIC_DIR")); p != "" {
		return p
	}

	homeDir, err := os.UserHomeDir()
	if err != nil {

		return "C:\\Users\\Public\\Music"
	}

	return filepath.Join(homeDir, "Music")
}

func GetConfigPath() (string, error) {
	dir, err := EnsureAppDir()
	if err != nil {
		return "", err
	}

	return filepath.Join(dir, "config.json"), nil
}

func LoadConfigSettings() (map[string]interface{}, error) {
	configPath, err := GetConfigPath()
	if err != nil {
		return nil, err
	}

	if _, err := os.Stat(configPath); os.IsNotExist(err) {
		return nil, nil
	}

	data, err := os.ReadFile(configPath)
	if err != nil {
		return nil, err
	}
	// Tolerate a UTF-8 BOM (external editors add one; it must never cause a
	// silent fallback that overwrites the config with stale cached settings).
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})

	var settings map[string]interface{}
	if err := json.Unmarshal(data, &settings); err != nil {
		return nil, err
	}

	return SanitizeSettingsMap(settings), nil
}

func GetRedownloadWithSuffixSetting() bool {
	settings, err := LoadConfigSettings()
	if err != nil || settings == nil {
		return false
	}

	enabled, ok := settings["redownloadWithSuffix"].(bool)
	if !ok {
		return false
	}
	return enabled
}

func normalizeExistingFileCheckMode(value string) string {
	switch strings.TrimSpace(strings.ToLower(value)) {
	case "isrc", "upc":
		return "isrc"
	default:
		return "filename"
	}
}

// GetLastfmApiKeySetting returns the user's Last.fm API key (used as a bio
// fallback when Spotify has none for an artist).
func GetLastfmApiKeySetting() string {
	settings, err := LoadConfigSettings()
	if err != nil || settings == nil {
		return ""
	}
	key, _ := settings["lastfmApiKey"].(string)
	return strings.TrimSpace(key)
}

func GetExistingFileCheckModeSetting() string {
	settings, err := LoadConfigSettings()
	if err != nil || settings == nil {
		return "filename"
	}

	rawMode, _ := settings["existingFileCheckMode"].(string)
	return normalizeExistingFileCheckMode(rawMode)
}

func GetLinkResolverSetting() string {
	settings, err := LoadConfigSettings()
	if err != nil || settings == nil {
		return linkResolverProviderDeezerSongLink
	}

	resolver, _ := settings["linkResolver"].(string)
	switch strings.TrimSpace(strings.ToLower(resolver)) {
	case "songlink", linkResolverProviderDeezerSongLink:
		return linkResolverProviderDeezerSongLink
	case "songstats":
		return linkResolverProviderSongstats
	case "":
		return linkResolverProviderDeezerSongLink
	default:
		return linkResolverProviderDeezerSongLink
	}
}

func GetLinkResolverAllowFallback() bool {
	settings, err := LoadConfigSettings()
	if err != nil || settings == nil {
		return true
	}

	allowFallback, ok := settings["allowResolverFallback"].(bool)
	if !ok {
		return true
	}

	return allowFallback
}
