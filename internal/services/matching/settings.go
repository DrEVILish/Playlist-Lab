// Package matching is the track-matching/scoring engine: deciding whether
// a Plex search result is the same song as a
// source track, and how confident that decision is. This file only covers
// the fields the scoring engine itself reads (minMatchScore,
// stripParentheses/Brackets, useFirstArtistOnly, ignoreFeaturedArtists +
// its patterns, preferNonCompilation, variousArtistsNames); other stored
// matching-settings fields are left out until something reads them.
package matching

import (
	"encoding/json"

	"github.com/drevilish/playlist-lab/internal/logging"
)

// Settings is the scoring engine's view of a user's matching settings.
// JSON tags match the field names stored in
// user_settings.matching_settings, so SettingsFromJSON can unmarshal that
// column directly without a translation layer.
type Settings struct {
	MinMatchScore          float64  `json:"minMatchScore"`
	StripParentheses       bool     `json:"stripParentheses"`
	StripBrackets          bool     `json:"stripBrackets"`
	UseFirstArtistOnly     bool     `json:"useFirstArtistOnly"`
	IgnoreFeaturedArtists  bool     `json:"ignoreFeaturedArtists"`
	FeaturedArtistPatterns []string `json:"featuredArtistPatterns"`
	PreferNonCompilation   bool     `json:"preferNonCompilation"`
	VariousArtistsNames    []string `json:"variousArtistsNames"`
	StrictSearch           bool     `json:"-"`
}

// SettingsFromJSON parses a user_settings.matching_settings JSON blob (as
// returned by db.GetMatchingSettingsJSON), falling back to DefaultSettings
// when raw is empty or fails to parse.
func SettingsFromJSON(raw string) Settings {
	settings := DefaultSettings()
	if raw == "" {
		return settings
	}
	if err := json.Unmarshal([]byte(raw), &settings); err != nil {
		logging.Check(err)
		return DefaultSettings()
	}
	return settings
}

// DefaultSettings returns the default matching settings for the fields
// this package uses. MinMatchScore is a fraction (0.8) here, same as the
// stored setting - matchPlaylist's caller scales it to a 0-100 percentage
// before scoring.
func DefaultSettings() Settings {
	return Settings{
		MinMatchScore:          0.8,
		StripParentheses:       true,
		StripBrackets:          true,
		UseFirstArtistOnly:     false,
		IgnoreFeaturedArtists:  true,
		FeaturedArtistPatterns: []string{"feat.", "ft.", "featuring"},
		PreferNonCompilation:   true,
		VariousArtistsNames:    []string{"Various Artists", "Various", "VA"},
	}
}
