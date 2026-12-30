package backend

import "strings"

// ArtistFieldSeparator joins several artist names into one serialized
// artist field (artist / album_artist / composer text).
//
// Only ";" ever splits such a field back apart — see SplitArtistField. Real
// names contain commas ("Chunk! No, Captain Chunk!", "Tyler, The Creator"),
// ampersands ("Simon & Garfunkel") and slashes ("AC/DC"), so text that is
// going to be split again must never be joined with any of those.
const ArtistFieldSeparator = "; "

// SplitArtistField splits a serialized artist field into names on ";" only
// (the same rule the library scanner applies to tags), trimming each name
// and dropping empties. Commas, ampersands, slashes and "feat." are part of
// a name here, never a separator.
func SplitArtistField(field string) []string {
	return splitArtists(field)
}

// JoinArtistField serializes artist names into one field that
// SplitArtistField recovers exactly.
func JoinArtistField(names []string) string {
	kept := make([]string, 0, len(names))
	for _, n := range names {
		if n = strings.TrimSpace(n); n != "" {
			kept = append(kept, n)
		}
	}
	return strings.Join(kept, ArtistFieldSeparator)
}

func normalizeArtistSeparator(separator string) string {
	separator = strings.TrimSpace(separator)
	if separator == "," || separator == ";" {
		return separator
	}
	return ""
}

func splitArtistSegment(segment string, separator string) []string {
	segment = strings.TrimSpace(segment)
	if segment == "" {
		return nil
	}

	if strings.Contains(segment, "|||SEP|||") {
		return strings.Split(segment, "|||SEP|||")
	}

	parts := []string{segment}

	if separator = normalizeArtistSeparator(separator); separator != "" {
		var separated []string
		for _, part := range parts {
			for _, item := range strings.Split(part, separator) {
				separated = append(separated, item)
			}
		}
		parts = separated
	} else if strings.Contains(segment, ";") {
		var separated []string
		for _, part := range parts {
			for _, item := range strings.Split(part, ";") {
				separated = append(separated, item)
			}
		}
		parts = separated
	}

	return parts
}

// SplitArtistCredits splits an artist-type field (artist, album artist,
// composer) into the values written as separate tags. It ignores the
// configured metadata separator on purpose: with "comma" chosen, splitting
// on it would write "Chunk! No" and "Captain Chunk!" as two artists. Only
// ";" separates artists.
func SplitArtistCredits(artistStr string) []string {
	rawParts := splitArtistSegment(artistStr, ";")
	if len(rawParts) == 0 {
		return nil
	}

	seen := make(map[string]struct{}, len(rawParts))
	result := make([]string, 0, len(rawParts))
	for _, part := range rawParts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if _, exists := seen[part]; exists {
			continue
		}
		seen[part] = struct{}{}
		result = append(result, part)
	}

	return result
}

func SplitMetadataValues(value, separator string) []string {
	rawParts := splitArtistSegment(value, separator)
	if len(rawParts) == 0 {
		return nil
	}

	seen := make(map[string]struct{}, len(rawParts))
	result := make([]string, 0, len(rawParts))
	for _, part := range rawParts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if _, exists := seen[part]; exists {
			continue
		}
		seen[part] = struct{}{}
		result = append(result, part)
	}

	return result
}
