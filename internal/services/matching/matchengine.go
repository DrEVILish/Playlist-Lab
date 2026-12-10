package matching

import (
	"fmt"
	"log/slog"
	"sort"
	"sync"

	"github.com/drevilish/playlist-lab/internal/services/limiter"
	"github.com/drevilish/playlist-lab/internal/services/plex"
)

// PickEffectiveVariant scores result against every one of variants and
// keeps whichever one actually explains it: a gate-passing reading beats
// one that isn't, and among several passing (or several failing) readings
// the highest-scoring one wins. Shared by FindBestMatch and any future
// deemix-style acquisition path, so a Japanese loanword title/artist gets
// the same romanized-reading fallback everywhere.
func PickEffectiveVariant(variants []Track, result plex.Track, settings Settings) (Track, MatchGateResult) {
	effectiveTrack := variants[0]
	effectiveGate := EvaluateMatchGate(variants[0], result, settings)
	for _, variant := range variants[1:] {
		candidateGate := EvaluateMatchGate(variant, result, settings)
		better := (!effectiveGate.Passes && candidateGate.Passes) ||
			(effectiveGate.Passes == candidateGate.Passes &&
				ScorePlexCandidate(variant.Title, variant.Artist, result, settings).RankScore >
					ScorePlexCandidate(effectiveTrack.Title, effectiveTrack.Artist, result, settings).RankScore)
		if better {
			effectiveTrack = variant
			effectiveGate = candidateGate
		}
	}
	return effectiveTrack, effectiveGate
}

// Match is a resolved candidate: the Plex track findBestMatch picked, and
// how confident that pick is.
type Match struct {
	RatingKey   string
	Score       float64
	PlexTitle   string
	PlexArtist  string
	PlexAlbum   string
	PlexCodec   string
	PlexBitrate int
}

// FindBestMatch runs the tiered Plex search (across kana-romanized variants,
// and - once those fail - kuromoji-style kanji variants, see kana.go) and
// picks the highest-scoring gate-passing candidate.
func FindBestMatch(track Track, client *plex.Client, libraryID string, settings Settings) (*Match, error) {
	variants := buildKanaVariants(track)
	allResults, err := FindPlexCandidates(variants[0], client, libraryID, settings)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, r := range allResults {
		seen[r.RatingKey] = true
	}
	for _, variant := range variants[1:] {
		variantResults, err := FindPlexCandidates(variant, client, libraryID, settings)
		if err != nil {
			return nil, err
		}
		for _, r := range variantResults {
			if !seen[r.RatingKey] {
				seen[r.RatingKey] = true
				allResults = append(allResults, r)
			}
		}
	}

	alreadyPassing := false
	for _, r := range allResults {
		for _, v := range variants {
			if EvaluateMatchGate(v, r, settings).Passes {
				alreadyPassing = true
				break
			}
		}
		if alreadyPassing {
			break
		}
	}
	if !alreadyPassing {
		for _, variant := range buildKanjiVariants(track) {
			variantResults, err := FindPlexCandidates(variant, client, libraryID, settings)
			if err != nil {
				return nil, err
			}
			for _, r := range variantResults {
				if !seen[r.RatingKey] {
					seen[r.RatingKey] = true
					allResults = append(allResults, r)
				}
			}
			variants = append(variants, variant)
		}
	}

	if len(allResults) == 0 {
		return nil, nil
	}

	minScore := settings.MinMatchScore
	if minScore <= 1 {
		minScore *= 100
	}

	type passingCandidate struct {
		result         plex.Track
		scored         ScoredCandidate
		effectiveTrack Track
	}
	var passing []passingCandidate

	for _, result := range allResults {
		effectiveTrack, effectiveGate := PickEffectiveVariant(variants, result, settings)

		if !effectiveGate.Passes {
			continue
		}

		scored := ScorePlexCandidate(effectiveTrack.Title, effectiveTrack.Artist, result, settings)
		passing = append(passing, passingCandidate{result: result, scored: scored, effectiveTrack: effectiveTrack})
	}

	if len(passing) == 0 {
		return nil, nil
	}

	// Rank candidates before hitting MusicBrainz so we check the top candidate
	// first and stop as soon as we confirm a non-live studio winner.
	sort.SliceStable(passing, func(i, j int) bool {
		return IsPreferredCandidate(passing[i].result, passing[i].scored, passing[j].result, passing[j].scored)
	})

	var best *Match
	var bestResult plex.Track
	var bestScored ScoredCandidate
	for i := range passing {
		cand := &passing[i]
		checkedLive := false
		if cand.scored.Score >= minScore &&
			!HasAlternateVersionIndicator(cand.effectiveTrack.Title) &&
			!HasAlternateVersionIndicator(cand.result.Title) &&
			!hasAlternateAlbumIndicator(cand.result.ParentTitle) {
			if mbid := cand.result.MusicBrainzRecordingID(); mbid != "" {
				if isLiveByMBID(mbid) {
					cand.scored.Score = max(0, cand.scored.Score-35)
					cand.scored.RankScore -= 35
					checkedLive = true
				}
			}
		}
		if best == nil || IsPreferredCandidate(cand.result, cand.scored, bestResult, bestScored) {
			best = &Match{
				RatingKey: cand.result.RatingKey, Score: cand.scored.Score, PlexTitle: cand.scored.PlexTitle,
				PlexArtist: cand.scored.PlexArtist, PlexAlbum: cand.scored.PlexAlbum, PlexCodec: cand.scored.PlexCodec, PlexBitrate: cand.scored.PlexBitrate,
			}
			bestResult = cand.result
			bestScored = cand.scored
		}
		// Since passing is already sorted best-first, the first non-penalized
		// candidate cannot be beaten by any lower-ranked candidate.
		if !checkedLive {
			break
		}
	}

	return best, nil
}

// MatchPlaylist caps how many full matching runs are in flight at once
// app-wide (see the limiter package) - every caller (import, deemix,
// lidarr, missing-track retry, cross-import, ...) should go through this
// one function rather than each capping itself locally.
func MatchPlaylist(tracks []Track, client *plex.Client, libraryID string, settings Settings, progress func(processed, total int), isCancelled func() bool, remembered map[string]string) ([]MatchedTrack, error) {
	return limiter.Run(limiter.Matching, func() ([]MatchedTrack, error) {
		return matchPlaylistImpl(tracks, client, libraryID, settings, progress, isCancelled, remembered)
	})
}

func matchPlaylistImpl(tracks []Track, client *plex.Client, libraryID string, settings Settings, progress func(processed, total int), isCancelled func() bool, remembered map[string]string) ([]MatchedTrack, error) {
	// minMatchScore is stored as a fraction (<=1) or already a 0-100
	// percentage - scale the fraction form up once per run
	// rather than mutating the caller's shared settings.
	effectiveSettings := settings
	if effectiveSettings.MinMatchScore <= 1 {
		effectiveSettings.MinMatchScore *= 100
	}

	const batchSize = 5
	matched := make([]MatchedTrack, len(tracks))
	processed := 0

	for i := 0; i < len(tracks); i += batchSize {
		if isCancelled != nil && isCancelled() {
			return nil, fmt.Errorf("import cancelled by user")
		}
		end := min(i+batchSize, len(tracks))
		batchErrs := make([]error, end-i)
		var wg sync.WaitGroup
		for j := i; j < end; j++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				track := tracks[idx]
				result, err := matchOneTrack(track, client, libraryID, effectiveSettings, remembered)
				if err != nil {
					if _, ok := err.(*plex.AuthError); ok {
						batchErrs[idx-i] = err
						return
					}
					if effectiveSettings.StrictSearch {
						batchErrs[idx-i] = fmt.Errorf("Plex search failed for %q: %w", track.Title, err)
						return
					}
					matched[idx] = MatchedTrack{Title: track.Title, Artist: track.Artist, Album: track.Album}
					return
				}
				matched[idx] = result
			}(j)
		}
		wg.Wait()
		for _, err := range batchErrs {
			if err != nil {
				return nil, err
			}
		}
		processed = end
		if progress != nil {
			progress(processed, len(tracks))
		}
	}

	return matched, nil
}

func matchOneTrack(track Track, client *plex.Client, libraryID string, settings Settings, remembered map[string]string) (MatchedTrack, error) {
	if remembered != nil {
		ratingKey, ok := remembered[RememberedMatchKey(track.Title, track.Artist, track.Album)]
		if !ok && track.Album != "" {
			ratingKey, ok = remembered[RememberedMatchKey(track.Title, track.Artist, "")]
		}
		if ok {
			details, err := client.GetTrackDetails(ratingKey)
			if err != nil {
				if _, ok := err.(*plex.AuthError); ok || settings.StrictSearch {
					return MatchedTrack{}, err
				}
				// Any other error (rating key vanished from Plex, a
				// transient network blip, ...) falls through to a fresh
				// search below rather than failing the whole match - but
				// silently, with nothing logged, a real Plex outage would
				// look identical to "this remembered match just needed
				// re-searching" in the logs.
				slog.Warn("remembered-match lookup failed, falling back to fresh search", "ratingKey", ratingKey, "error", err)
			}
			if details != nil {
				return MatchedTrack{
					Title: track.Title, Artist: track.Artist, Album: track.Album, Matched: true,
					PlexRatingKey: ratingKey, PlexTitle: details.Title, PlexArtist: details.DisplayArtist(),
					PlexAlbum: details.ParentTitle, PlexCodec: details.Codec(), PlexBitrate: firstBitrate(*details), Score: 100,
				}, nil
			}
			// Remembered match no longer exists in Plex - fall through to a
			// normal search instead.
		}
	}

	match, err := FindBestMatch(track, client, libraryID, settings)
	if err != nil {
		return MatchedTrack{}, err
	}
	if match == nil || match.Score < settings.MinMatchScore {
		return MatchedTrack{Title: track.Title, Artist: track.Artist, Album: track.Album}, nil
	}
	return MatchedTrack{
		Title: track.Title, Artist: track.Artist, Album: track.Album, Matched: true,
		PlexRatingKey: match.RatingKey, PlexTitle: match.PlexTitle, PlexArtist: match.PlexArtist,
		PlexAlbum: match.PlexAlbum, PlexCodec: match.PlexCodec, PlexBitrate: match.PlexBitrate, Score: match.Score,
	}, nil
}
