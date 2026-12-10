package matching

import (
	"regexp"
	"strings"

	"github.com/drevilish/playlist-lab/internal/services/plex"
)

var (
	letterOrDigitOnlyPattern     = regexp.MustCompile(`[^\p{L}\p{N}]`)
	curlyApostrophePattern       = regexp.MustCompile(`[\x{2018}\x{2019}\x{201A}\x{201B}` + "`" + `\x{00B4}'` + "`" + `\x{FFFD}]`)
	nonWordDashPattern           = regexp.MustCompile(`[^\p{L}\p{N}_\s\-]`)
	nonWordDashApostrophePattern = regexp.MustCompile(`[^\p{L}\p{N}_\s\-']`)
)

// normalizeSearch/normalizeSearchKeepApostrophe are the two
// query-normalization helpers used to build the literal-substring queries
// Plex's own search filters expect (as opposed to the fuzzy comparison
// normalizeForComparison does for scoring). The apostrophe-preserving
// variant exists because Plex's title/artist filters are a literal
// substring match: stripping the apostrophe changes the literal query, so a
// library that kept "Wan'na" as tagged needs a search that also keeps it.
func normalizeSearch(s string) string { return normalizeSearchWith(s, "", nonWordDashPattern) }

func normalizeSearchKeepApostrophe(s string) string {
	return normalizeSearchWith(s, "'", nonWordDashApostrophePattern)
}

func normalizeSearchWith(s, apostrophe string, strip *regexp.Regexp) string {
	s = stripCombiningMarks(nfkd(s))
	s = nfc(s)
	s = curlyApostrophePattern.ReplaceAllString(s, apostrophe)
	s = strings.ReplaceAll(s, "/", " ")
	s = strings.ReplaceAll(s, ".", "")
	s = strip.ReplaceAllString(s, " ")
	return strings.TrimSpace(whitespacePattern.ReplaceAllString(s, " "))
}

// FindPlexCandidates runs the same multi-tier Plex search findBestMatch
// uses and returns the raw, unscored, unfiltered results - exported so a
// manual-rematch search endpoint (later phase) can retrieve candidates for
// a track the same way, rather than maintaining a second implementation.
func FindPlexCandidates(track Track, client *plex.Client, libraryID string, settings Settings) ([]plex.Track, error) {
	// Counts letters/digits in any script - restricted to [a-zA-Z0-9], this
	// guard would see a fully Japanese/Cyrillic/Korean title as having no
	// characters at all and never search Plex for it even once.
	titleWithoutPunctuation := letterOrDigitOnlyPattern.ReplaceAllString(track.Title, "")
	if len([]rune(titleWithoutPunctuation)) == 0 {
		return nil, nil
	}

	cleanedArtist := cleanArtistName(track.Artist, settings)
	coreTitle := getCoreTitle(track.Title, settings)
	// A title made only of parentheticals ("(Coffee's For Closers) (Album
	// Version)") cleans down to nothing; an empty filter makes Plex return
	// 400, which strict search treats as fatal.
	if letterOrDigitOnlyPattern.ReplaceAllString(coreTitle, "") == "" {
		coreTitle = track.Title
	}

	searchTitle := normalizeSearch(coreTitle)
	searchArtist := normalizeSearch(cleanedArtist)
	searchTitleWithApostrophe := normalizeSearchKeepApostrophe(coreTitle)
	searchArtistWithApostrophe := normalizeSearchKeepApostrophe(cleanedArtist)
	originalTitle := normalizeSearch(track.Title)
	searchArtistNoHyphen := strings.TrimSpace(whitespacePattern.ReplaceAllString(strings.ReplaceAll(searchArtist, "-", " "), " "))

	var allResults []plex.Track
	seen := map[string]bool{}

	searchTrack := client.SearchTrack
	if settings.StrictSearch {
		searchTrack = client.SearchTrackComplete
	}
	runTier := func(search func() ([]plex.Track, error)) error {
		results, err := search()
		if err != nil {
			if _, ok := err.(*plex.AuthError); ok || settings.StrictSearch {
				return err
			}
			return nil
		}
		for _, r := range results {
			if !seen[r.RatingKey] {
				seen[r.RatingKey] = true
				allResults = append(allResults, r)
			}
		}
		return nil
	}

	stillSearching := func() bool { return !HasGateWorthyCandidate(track, allResults, settings) }

	if strings.Contains(searchTitleWithApostrophe, "'") || strings.Contains(searchArtistWithApostrophe, "'") {
		if err := runTier(func() ([]plex.Track, error) {
			return searchTrack("", libraryID, searchArtistWithApostrophe, searchTitleWithApostrophe)
		}); err != nil {
			return nil, err
		}
	}

	if stillSearching() {
		if err := runTier(func() ([]plex.Track, error) {
			return searchTrack("", libraryID, searchArtist, searchTitle)
		}); err != nil {
			return nil, err
		}
	}

	if stillSearching() && originalTitle != searchTitle {
		if err := runTier(func() ([]plex.Track, error) {
			return searchTrack("", libraryID, searchArtist, originalTitle)
		}); err != nil {
			return nil, err
		}
	}

	if stillSearching() && searchArtistNoHyphen != searchArtist {
		if err := runTier(func() ([]plex.Track, error) {
			return searchTrack("", libraryID, searchArtistNoHyphen, searchTitle)
		}); err != nil {
			return nil, err
		}
	}

	// Spotify/Apple credit every artist in one string ("Mike Posner,
	// Gigamesh"). Plex has no artist by that combined name, so the
	// artist-first tiers above find nothing even when the track is in the
	// library under its lead artist. The gate still checks the full credit.
	if artists := splitArtists(cleanedArtist); stillSearching() && len(artists) > 1 {
		firstArtist := normalizeSearch(artists[0])
		if firstArtist != "" && firstArtist != searchArtist {
			if err := runTier(func() ([]plex.Track, error) {
				return searchTrack("", libraryID, firstArtist, searchTitle)
			}); err != nil {
				return nil, err
			}
		}
	}

	titleWithoutParens := normalizeSearch(strings.TrimSpace(whitespacePattern.ReplaceAllString(parenthesesPattern.ReplaceAllString(coreTitle, ""), " ")))
	if stillSearching() && titleWithoutParens != "" && titleWithoutParens != searchTitle {
		if err := runTier(func() ([]plex.Track, error) {
			return searchTrack("", libraryID, searchArtist, titleWithoutParens)
		}); err != nil {
			return nil, err
		}
	}

	if stillSearching() {
		hubQuery := cleanedArtist + " " + cleanTrackTitle(track.Title, settings)
		if err := runTier(func() ([]plex.Track, error) {
			return searchTrack(hubQuery, libraryID, "", "")
		}); err != nil {
			return nil, err
		}
	}

	return allResults, nil
}
