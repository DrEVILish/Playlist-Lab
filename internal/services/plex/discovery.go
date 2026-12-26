// This file holds the discovery/mix-seeding queries: recently-played and
// stale-played track lookups, artist
// search/details/albums/popular-tracks, sonic and metadata-based similarity,
// related hubs, recently-added albums, and the advanced multi-field track
// filter. internal/services/mixes is the consumer - these
// are all read-only GET queries against a user's own Plex server.
package plex

import (
	"log/slog"
	"math/rand"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/drevilish/playlist-lab/internal/logging"
)

// GetRecentTracks returns tracks played within the last `days` days, most
// recently played first. Plex's own sort only orders server-side; the
// day-cutoff filter happens client-side.
func (c *Client) GetRecentTracks(libraryID string, days, limit int) ([]Track, error) {
	if days <= 0 {
		days = 7
	}
	if limit <= 0 {
		limit = 200
	}
	path := "/library/sections/" + url.PathEscape(libraryID) + "/all?type=10&sort=lastViewedAt:desc&lastViewedAt>>=0"
	mc, err := c.getWithHeaders(path, map[string]string{"X-Plex-Container-Size": strconv.Itoa(limit)})
	if err != nil {
		return nil, err
	}
	tracks, err := DecodeTracks(mc.MediaContainer.Metadata)
	if err != nil {
		return nil, err
	}
	cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour).UnixMilli()
	out := make([]Track, 0, len(tracks))
	for _, t := range tracks {
		if t.LastViewedAt*1000 >= cutoff {
			out = append(out, t)
		}
	}
	return out, nil
}

func pickBestArtist(artists []Track, name string) *Track {
	if len(artists) == 0 {
		return nil
	}
	for i := range artists {
		if strings.EqualFold(artists[i].Title, name) {
			return &artists[i]
		}
	}
	wantLoose := normalizeLoose(name)
	if wantLoose != "" {
		for i := range artists {
			if normalizeLoose(artists[i].Title) == wantLoose {
				return &artists[i]
			}
		}
	}
	return &artists[0]
}

// SearchArtist finds a single artist by title match, returning nil
// (not an error) if the library has none by that name.
func (c *Client) SearchArtist(libraryID, name string) (*Track, error) {
	base := "/library/sections/" + url.PathEscape(libraryID) + "/all?type=8&artist.title"
	// Try exact match first (Plex's == operator); fall back to substring
	// match and pick the closest title so short names like "Sia" or "Rush"
	// don't lose to "Asia" or "Big Time Rush".
	mc, err := c.getWithHeaders(base+"=="+url.QueryEscape(name), map[string]string{"X-Plex-Container-Size": "5"})
	if err != nil {
		return nil, err
	}
	artists, err := DecodeTracks(mc.MediaContainer.Metadata)
	if err != nil {
		return nil, err
	}
	if len(artists) > 0 {
		return pickBestArtist(artists, name), nil
	}
	mc, err = c.getWithHeaders(base+"="+url.QueryEscape(name), map[string]string{"X-Plex-Container-Size": "20"})
	if err != nil {
		return nil, err
	}
	artists, err = DecodeTracks(mc.MediaContainer.Metadata)
	if err != nil || len(artists) == 0 {
		return nil, err
	}
	return pickBestArtist(artists, name), nil
}

// GetArtistPopularTracks prefers Plex's external-popularity hubs (Last.fm-
// backed "Popular"/"Top Tracks"), falling back to the artist's own catalog
// sorted by local play count when no such hub exists.
func (c *Client) GetArtistPopularTracks(libraryID, artistKey string, limit int) ([]Track, error) {
	if limit <= 0 {
		limit = 10
	}
	path := "/hubs/sections/" + url.PathEscape(libraryID) + "?metadataItemId=" + url.QueryEscape(artistKey) + "&count=" + strconv.Itoa(limit)
	if mc, err := c.get(path); err == nil {
		for _, h := range mc.MediaContainer.Hub {
			title := strings.ToLower(h.Title)
			if title == "popular" || title == "top tracks" {
				tracks, err := DecodeTracks(h.Metadata)
				if err != nil {
					return nil, err
				}
				if len(tracks) > 0 {
					if len(tracks) > limit {
						tracks = tracks[:limit]
					}
					return tracks, nil
				}
			}
		}
	}

	mc, err := c.getWithHeaders(
		"/library/metadata/"+url.PathEscape(artistKey)+"/allLeaves?sort=viewCount:desc",
		map[string]string{"X-Plex-Container-Size": strconv.Itoa(limit)},
	)
	if err != nil {
		return nil, err
	}
	tracks, err := DecodeTracks(mc.MediaContainer.Metadata)
	if err != nil {
		return nil, err
	}
	if len(tracks) > limit {
		tracks = tracks[:limit]
	}
	return tracks, nil
}

// GetArtistDetails fetches an artist's full metadata (including its
// external-popularity ratingCount), returning nil, nil if it no longer
// exists.
func (c *Client) GetArtistDetails(artistKey string) (*Track, error) {
	mc, err := c.get("/library/metadata/" + url.PathEscape(artistKey))
	if err != nil {
		return nil, err
	}
	if len(mc.MediaContainer.Metadata) == 0 {
		return nil, nil
	}
	tracks, err := DecodeTracks(mc.MediaContainer.Metadata[:1])
	if err != nil || len(tracks) == 0 {
		return nil, err
	}
	return &tracks[0], nil
}

// GetArtistAlbums returns every album belonging to an artist.
func (c *Client) GetArtistAlbums(artistKey string) ([]Track, error) {
	mc, err := c.get("/library/metadata/" + url.PathEscape(artistKey) + "/children")
	if err != nil {
		return nil, err
	}
	return DecodeTracks(mc.MediaContainer.Metadata)
}

// GetAlbumTracks returns every track on an album.
func (c *Client) GetAlbumTracks(albumRatingKey string) ([]Track, error) {
	mc, err := c.get("/library/metadata/" + url.PathEscape(albumRatingKey) + "/children")
	if err != nil {
		return nil, err
	}
	return DecodeTracks(mc.MediaContainer.Metadata)
}

// GetSimilarTracks tries Plex's sonic-analysis "nearest" endpoint first,
// falling back to metadata-based "similar" if sonic analysis isn't
// available for this track. Both tiers failing yields an
// empty slice, not an error - similarity is a nice-to-have for mix seeding,
// never worth aborting a whole mix generation over.
func (c *Client) GetSimilarTracks(trackKey string, limit int) ([]Track, error) {
	if limit <= 0 {
		limit = 10
	}
	path := "/library/metadata/" + url.PathEscape(trackKey) + "/nearest"
	if mc, err := c.getWithHeaders(path, map[string]string{"X-Plex-Container-Size": strconv.Itoa(limit)}); err == nil {
		return DecodeTracks(mc.MediaContainer.Metadata)
	}
	mc, err := c.get("/library/metadata/" + url.PathEscape(trackKey) + "/similar?count=" + strconv.Itoa(limit))
	if err != nil {
		return nil, nil
	}
	return DecodeTracks(mc.MediaContainer.Metadata)
}

// GetRelatedHubs returns an artist's or track's "Related" content hubs
// (e.g. "Fans Also Like", "Similar Artists"). A failure here is swallowed
// (returns an empty slice), except for an already-known
// unreachable server, which propagates so callers can distinguish "no
// related content" from "server down".
func (c *Client) GetRelatedHubs(ratingKey string) ([]Hub, error) {
	mc, err := c.get("/library/metadata/" + url.PathEscape(ratingKey) + "/related")
	if err != nil {
		if _, ok := err.(*UnreachableError); ok {
			return nil, err
		}
		return []Hub{}, nil
	}
	return mc.MediaContainer.Hub, nil
}

// GetStalePlayedTracks returns tracks not played in daysAgo days (oldest
// play first), optionally interleaved with never-played tracks so they
// aren't crowded out by a stale-play pool that's already bigger than limit
// on its own. Time Capsule wants includeNeverPlayed=true while Daily Mix
// rediscoveries want it false.
func (c *Client) GetStalePlayedTracks(libraryID string, daysAgo, limit int, includeNeverPlayed bool) ([]Track, error) {
	if limit <= 0 {
		limit = 50
	}
	path := "/library/sections/" + url.PathEscape(libraryID) + "/all?type=10&sort=lastViewedAt:asc&lastViewedAt>>=0"
	mc, err := c.getWithHeaders(path, map[string]string{"X-Plex-Container-Size": strconv.Itoa(limit * 2)})
	if err != nil {
		return nil, err
	}
	tracks, err := DecodeTracks(mc.MediaContainer.Metadata)
	if err != nil {
		return nil, err
	}

	cutoff := time.Now().Add(-time.Duration(daysAgo) * 24 * time.Hour).UnixMilli()
	staleTracks := make([]Track, 0, len(tracks))
	for _, t := range tracks {
		if t.LastViewedAt*1000 < cutoff {
			staleTracks = append(staleTracks, t)
		}
	}

	if !includeNeverPlayed {
		if len(staleTracks) > limit {
			staleTracks = staleTracks[:limit]
		}
		return staleTracks, nil
	}

	neverPath := "/library/sections/" + url.PathEscape(libraryID) + "/all?type=10&viewCount=0"
	neverMC, err := c.getWithHeaders(neverPath, map[string]string{"X-Plex-Container-Size": strconv.Itoa(limit * 2)})
	if err != nil {
		return nil, err
	}
	neverPlayed, err := DecodeTracks(neverMC.MediaContainer.Metadata)
	if err != nil {
		return nil, err
	}

	merged := make([]Track, 0, limit)
	seenKeys := map[string]bool{}
	poolLength := len(staleTracks)
	if len(neverPlayed) > poolLength {
		poolLength = len(neverPlayed)
	}
	for i := 0; i < poolLength && len(merged) < limit; i++ {
		for _, pool := range [][]Track{staleTracks, neverPlayed} {
			if i >= len(pool) || len(merged) >= limit {
				continue
			}
			t := pool[i]
			if !seenKeys[t.RatingKey] {
				merged = append(merged, t)
				seenKeys[t.RatingKey] = true
			}
		}
	}
	return merged, nil
}

// GetRecentlyAddedAlbums returns the most recently added albums in a
// library.
func (c *Client) GetRecentlyAddedAlbums(libraryID string, limit int) ([]Track, error) {
	if limit <= 0 {
		limit = 10
	}
	path := "/library/sections/" + url.PathEscape(libraryID) + "/recentlyAdded?type=9"
	mc, err := c.getWithHeaders(path, map[string]string{"X-Plex-Container-Size": strconv.Itoa(limit)})
	if err != nil {
		return nil, err
	}
	return DecodeTracks(mc.MediaContainer.Metadata)
}

// AdvancedFilterOptions are the filters for GetTracksWithAdvancedFilters.
// Fields left at their zero value are simply omitted from the
// query/client-side filtering.
type AdvancedFilterOptions struct {
	PlayedInLastDays    int
	NotPlayedInLastDays int
	AddedInLastDays     int

	ReleasedAfterYear  int
	ReleasedBeforeYear int

	MinRating int
	MaxRating int

	MinPlayCount *int // pointer: 0 is a meaningful value here, unlike the others
	MaxPlayCount *int

	MinDuration int // seconds
	MaxDuration int // seconds

	MinTrackNumber int
	MaxTrackNumber int
	DiscNumber     int

	MinBitrate    int
	AudioCodec    []string
	MinSampleRate int
	LosslessOnly  bool

	Genres         []string
	RequiredGenres []string // every genre must match artist.genre or album.genre (AND across genres)
	ExcludeGenres  []string
	Moods          []string
	ExcludeMoods   []string
	Styles         []string
	ExcludeStyles  []string
	Collections   []string
	Labels        []string
	ArtistNames   []string
	AlbumTitles   []string

	// "" (unset), "random", "playCount", "lastPlayed", "dateAdded",
	// "releaseDate", "rating", "duration", "title".
	SortBy        string
	SortDirection string // "asc" or "desc", default "desc"

	Limit int
}

var advancedFilterSortFields = map[string]string{
	"playCount":   "viewCount",
	"lastPlayed":  "lastViewedAt",
	"dateAdded":   "addedAt",
	"releaseDate": "parentYear",
	"rating":      "userRating",
	"duration":    "duration",
	"title":       "titleSort",
}

// GetTracksWithAdvancedFilters supports Plex's full filter-field surface
// plus complex boolean logic (push/or/pop for "any of several codecs") via
// raw query-string filters, then applies client-side filtering for the
// fields not queried server-side (excluded tags, styles, labels).
func (c *Client) GetTracksWithAdvancedFilters(libraryID string, opts AdvancedFilterOptions) ([]Track, error) {
	now := time.Now().Unix()
	var filters []string

	if opts.PlayedInLastDays > 0 {
		filters = append(filters, "lastViewedAt>="+strconv.FormatInt(now-int64(opts.PlayedInLastDays)*86400, 10))
	}
	if opts.NotPlayedInLastDays > 0 {
		filters = append(filters, "lastViewedAt<="+strconv.FormatInt(now-int64(opts.NotPlayedInLastDays)*86400, 10))
	}
	if opts.AddedInLastDays > 0 {
		filters = append(filters, "addedAt>="+strconv.FormatInt(now-int64(opts.AddedInLastDays)*86400, 10))
	}
	if opts.ReleasedAfterYear > 0 {
		// Single >=, not doubled >>= - confirmed live (librarysearch.go's
		// SearchLibraryItems had the identical bug) that the doubled form
		// silently returns zero/wrong results unless carefully escaped,
		// while single >=/<= works correctly raw, matching every other
		// filter in this function.
		filters = append(filters, "parentYear>="+strconv.Itoa(opts.ReleasedAfterYear))
	}
	if opts.ReleasedBeforeYear > 0 {
		filters = append(filters, "parentYear<="+strconv.Itoa(opts.ReleasedBeforeYear))
	}
	if opts.MinRating > 0 {
		filters = append(filters, "userRating>="+strconv.Itoa(opts.MinRating))
	}
	if opts.MaxRating > 0 {
		filters = append(filters, "userRating<="+strconv.Itoa(opts.MaxRating))
	}
	if opts.MinPlayCount != nil {
		filters = append(filters, "viewCount>="+strconv.Itoa(*opts.MinPlayCount))
	}
	if opts.MaxPlayCount != nil {
		filters = append(filters, "viewCount<="+strconv.Itoa(*opts.MaxPlayCount))
	}
	if opts.MinDuration > 0 {
		filters = append(filters, "duration>="+strconv.Itoa(opts.MinDuration*1000))
	}
	if opts.MaxDuration > 0 {
		filters = append(filters, "duration<="+strconv.Itoa(opts.MaxDuration*1000))
	}
	if opts.MinTrackNumber > 0 {
		filters = append(filters, "index>="+strconv.Itoa(opts.MinTrackNumber))
	}
	if opts.MaxTrackNumber > 0 {
		filters = append(filters, "index<="+strconv.Itoa(opts.MaxTrackNumber))
	}
	if opts.DiscNumber > 0 {
		filters = append(filters, "parentIndex="+strconv.Itoa(opts.DiscNumber))
	}
	if opts.MinBitrate > 0 {
		filters = append(filters, "bitrate>="+strconv.Itoa(opts.MinBitrate))
	}
	switch {
	case opts.LosslessOnly:
		filters = appendOrFilter(filters, []string{"audioCodec"}, []string{"flac", "alac", "ape", "wav", "aiff", "pcm", "dsd", "wv"})
	case len(opts.AudioCodec) > 0:
		filters = appendOrFilter(filters, []string{"audioCodec"}, opts.AudioCodec)
	}
	if opts.MinSampleRate > 0 {
		filters = append(filters, "sampleRate>="+strconv.Itoa(opts.MinSampleRate))
	}
	// Positive and negative tag filters are Plex's alone: genres/styles sit
	// on the artist or album, so checking the track's own tags fails on Plex.
	if len(opts.Genres) > 0 {
		filters = appendOrFilter(filters, []string{"artist.genre", "album.genre"}, opts.Genres)
	}
	for _, genre := range opts.RequiredGenres {
		filters = appendOrFilter(filters, []string{"artist.genre", "album.genre"}, []string{genre})
	}
	if len(opts.ExcludeGenres) > 0 {
		filters = appendExcludeFilter(filters, []string{"artist.genre", "album.genre"}, opts.ExcludeGenres)
	}
	if len(opts.Moods) > 0 {
		filters = appendOrFilter(filters, []string{"track.mood", "album.mood"}, opts.Moods)
	}
	if len(opts.ExcludeMoods) > 0 {
		filters = appendExcludeFilter(filters, []string{"track.mood", "album.mood"}, opts.ExcludeMoods)
	}
	if len(opts.Styles) > 0 {
		filters = appendOrFilter(filters, []string{"artist.style", "album.style"}, opts.Styles)
	}
	if len(opts.ExcludeStyles) > 0 {
		filters = appendExcludeFilter(filters, []string{"artist.style", "album.style"}, opts.ExcludeStyles)
	}
	if len(opts.Collections) > 0 {
		filters = appendOrFilter(filters, []string{"album.collection"}, opts.Collections)
	}
	if len(opts.ArtistNames) > 0 {
		filters = appendOrFilter(filters, []string{"artist.title"}, opts.ArtistNames)
	}
	if len(opts.AlbumTitles) > 0 {
		filters = appendOrFilter(filters, []string{"album.title"}, opts.AlbumTitles)
	}

	path := "/library/sections/" + url.PathEscape(libraryID) + "/all?type=10"
	if len(filters) > 0 {
		path += "&" + strings.Join(filters, "&")
	}
	if opts.SortBy == "random" {
		path += "&sort=random"
	} else if opts.SortBy != "" {
		sortField := opts.SortBy
		if mapped, ok := advancedFilterSortFields[opts.SortBy]; ok {
			sortField = mapped
		}
		direction := "desc"
		if opts.SortDirection == "asc" {
			direction = "asc"
		}
		path += "&sort=" + url.QueryEscape(sortField) + ":" + direction
	}
	limit := opts.Limit // 0 = unbounded (stream all matching pages)

	var tracks []Track
	if hasClientAdvancedFilters(opts) || limit <= 0 {
		seen := make(map[string]bool)
		if err := c.forEachTrackPage(path, func(page []Track) (bool, error) {
			filtered := page
			if hasClientAdvancedFilters(opts) {
				filtered = filterAdvancedTracks(page, opts)
			}
			for _, t := range filtered {
				if seen[t.RatingKey] {
					continue
				}
				seen[t.RatingKey] = true
				tracks = append(tracks, t)
				if limit > 0 && len(tracks) >= limit {
					return false, nil
				}
			}
			return true, nil
		}); err != nil {
			return nil, err
		}
	} else {
		mc, err := c.getWithHeaders(path, map[string]string{"X-Plex-Container-Size": strconv.Itoa(limit)})
		if err != nil {
			return nil, err
		}
		tracks, err = DecodeTracks(mc.MediaContainer.Metadata)
		if err != nil {
			return nil, err
		}
	}

	if opts.SortBy == "random" {
		rand.Shuffle(len(tracks), func(i, j int) { tracks[i], tracks[j] = tracks[j], tracks[i] })
	}

	return tracks, nil
}

// appendOrFilter emits a Plex push=1 ... or=1 ... pop=1 disjunction across
// every (field, value) pair (or a bare field=value when there is only one).
func appendOrFilter(filters, fields, values []string) []string {
	var clauses []string
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		esc := url.QueryEscape(v)
		for _, f := range fields {
			clauses = append(clauses, f+"="+esc)
		}
	}
	if len(clauses) == 0 {
		return filters
	}
	if len(clauses) == 1 {
		return append(filters, clauses[0])
	}
	filters = append(filters, "push=1", clauses[0])
	for _, c := range clauses[1:] {
		filters = append(filters, "or=1", c)
	}
	return append(filters, "pop=1")
}

func appendExcludeFilter(filters, fields, values []string) []string {
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		esc := url.QueryEscape(v)
		for _, f := range fields {
			filters = append(filters, f+"!="+esc)
		}
	}
	return filters
}

func hasClientAdvancedFilters(opts AdvancedFilterOptions) bool {
	return len(opts.Labels) > 0
}

func filterAdvancedTracks(tracks []Track, opts AdvancedFilterOptions) []Track {
	if len(opts.Labels) > 0 {
		labels := lowerAll(opts.Labels)
		tracks = filterSlice(tracks, func(t Track) bool {
			return containsAnySubstring(labels, strings.ToLower(t.ParentStudio))
		})
	}
	return tracks
}

func lowerAll(s []string) []string {
	out := make([]string, len(s))
	for i, v := range s {
		out[i] = strings.ToLower(v)
	}
	return out
}

// containsAnySubstring reports whether needle is a substring of haystack
// for any needle in needles - used for label/artist/album filters.
func containsAnySubstring(needles []string, haystack string) bool {
	for _, n := range needles {
		if strings.Contains(haystack, n) {
			return true
		}
	}
	return false
}

func filterSlice(tracks []Track, keep func(Track) bool) []Track {
	out := tracks[:0]
	for _, t := range tracks {
		if keep(t) {
			out = append(out, t)
		}
	}
	return out
}

// filterByTags applies include/exclude genre-style tag filtering:
// keep a track if it has any of the included tags (skipped when includes is
// empty), then drop it if it has any of the excluded tags.
func filterByTags(tracks []Track, includes, excludes []string, tagsOf func(Track) []Tag) []Track {
	if len(includes) > 0 {
		want := lowerAll(includes)
		tracks = filterSlice(tracks, func(t Track) bool {
			for _, tag := range tagsOf(t) {
				for _, w := range want {
					if strings.ToLower(tag.Tag) == w {
						return true
					}
				}
			}
			return false
		})
	}
	if len(excludes) > 0 {
		unwant := lowerAll(excludes)
		tracks = filterSlice(tracks, func(t Track) bool {
			for _, tag := range tagsOf(t) {
				for _, u := range unwant {
					if strings.ToLower(tag.Tag) == u {
						return false
					}
				}
			}
			return true
		})
	}
	return tracks
}

// SonicRange is an inclusive [Min, Max] band for one of the sonic-analysis
// dimensions (tempo/energy/danceability) in GetSonicallySimilarTracks.
type SonicRange struct {
	Min, Max float64
}

// SonicSimilarOptions are the options for GetSonicallySimilarTracks.
type SonicSimilarOptions struct {
	// MaxDistance is accepted but unused (Plex's /nearest endpoint doesn't
	// take a distance param) - kept as a documented no-op rather than
	// silently dropped.
	MaxDistance float64
	Limit       int

	TempoRange        *SonicRange
	EnergyRange       *SonicRange
	DanceabilityRange *SonicRange
}

// GetSonicallySimilarTracks finds tracks near a seed track using Plex's
// sonic (audio-fingerprint) analysis, optionally narrowed to tempo/energy/
// danceability bands. Falls back to GetSimilarTracks (metadata-based) if
// the seed track has no sonic analysis available yet.
func (c *Client) GetSonicallySimilarTracks(seedTrackKey, _libraryID string, opts SonicSimilarOptions) ([]Track, error) {
	seedTrack, err := c.GetTrackDetails(seedTrackKey)
	if err != nil {
		return nil, err
	}
	if seedTrack == nil {
		return nil, &notFoundError{"Seed track not found"}
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}

	mc, err := c.getWithHeaders(
		"/library/metadata/"+url.PathEscape(seedTrackKey)+"/nearest?limit="+strconv.Itoa(limit),
		map[string]string{"X-Plex-Container-Size": strconv.Itoa(limit)},
	)
	if err != nil {
		logging.Check(err)
		return c.GetSimilarTracks(seedTrackKey, limit)
	}
	tracks, err := DecodeTracks(mc.MediaContainer.Metadata)
	if err != nil {
		return nil, err
	}

	if opts.TempoRange == nil && opts.EnergyRange == nil && opts.DanceabilityRange == nil {
		return tracks, nil
	}
	return filterSlice(tracks, func(t Track) bool {
		a := t.MusicAnalysis
		if a == nil {
			return true // include if no analysis data
		}
		if r := opts.TempoRange; r != nil && (a.Tempo < r.Min || a.Tempo > r.Max) {
			return false
		}
		if r := opts.EnergyRange; r != nil && (a.Energy < r.Min || a.Energy > r.Max) {
			return false
		}
		if r := opts.DanceabilityRange; r != nil && (a.Danceability < r.Min || a.Danceability > r.Max) {
			return false
		}
		return true
	}), nil
}

type notFoundError struct{ Message string }

func (e *notFoundError) Error() string { return e.Message }

// GetLibraryFacet fetches the distinct values of a Plex library facet.
func (c *Client) GetLibraryFacet(libraryID, kind string) ([]string, error) {
	mc, err := c.get("/library/sections/" + url.PathEscape(libraryID) + "/" + url.PathEscape(kind))
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(mc.MediaContainer.Directory))
	for _, d := range mc.MediaContainer.Directory {
		out = append(out, d.Title)
	}
	sort.Strings(out)
	return out, nil
}

// GetPopularArtistKeys pages through all artists in a music library in bulk
// (~1-5 requests) and returns the set of artist ratingKeys with Last.fm
// popularity data (RatingCount > 0).
func (c *Client) GetPopularArtistKeys(libraryID string) (map[string]bool, error) {
	const pageSize = 2000
	popular := make(map[string]bool)
	basePath := "/library/sections/" + url.PathEscape(libraryID) + "/all?type=8"
	for start := 0; ; start += pageSize {
		mc, err := c.getWithHeaders(basePath, map[string]string{
			"X-Plex-Container-Start": strconv.Itoa(start),
			"X-Plex-Container-Size":  strconv.Itoa(pageSize),
		})
		if err != nil {
			return nil, err
		}
		artists, err := DecodeTracks(mc.MediaContainer.Metadata)
		if err != nil {
			return nil, err
		}
		for _, a := range artists {
			if a.RatingKey != "" && a.RatingCount > 0 {
				popular[a.RatingKey] = true
			}
		}
		if len(artists) < pageSize || (mc.MediaContainer.TotalSize > 0 && start+len(artists) >= mc.MediaContainer.TotalSize) {
			break
		}
	}
	return popular, nil
}

var (
	scanDebounceMu sync.Mutex
	pendingScans   = map[[2]string]bool{}
)

// ScheduleLibraryScan coalesces repeated Plex library scan triggers for the
// same (serverURL, libraryID) across Deemix and Lidarr into a single debounced
// scan, retrying once after 5s on transient failure. If wg is non-nil, it is
// incremented until the scheduled scan finishes.
func ScheduleLibraryScan(serverURL, plexToken, libraryID string, delay time.Duration, wg *sync.WaitGroup) {
	if serverURL == "" || plexToken == "" || libraryID == "" {
		return
	}
	if delay <= 0 {
		delay = 3 * time.Second
	}
	key := [2]string{serverURL, libraryID}
	scanDebounceMu.Lock()
	if pendingScans[key] {
		scanDebounceMu.Unlock()
		return
	}
	pendingScans[key] = true
	scanDebounceMu.Unlock()

	if wg != nil {
		wg.Add(1)
	}
	time.AfterFunc(delay, func() {
		if wg != nil {
			defer wg.Done()
		}
		scanDebounceMu.Lock()
		delete(pendingScans, key)
		scanDebounceMu.Unlock()
		client := NewClient(serverURL, plexToken, "", "Playlist Lab")
		if err := client.ScanLibrary(libraryID, ""); err != nil {
			slog.Warn("[Plex] Could not trigger library scan, retrying once", "libraryId", libraryID, "error", err)
			time.Sleep(5 * time.Second)
			if err2 := client.ScanLibrary(libraryID, ""); err2 != nil {
				slog.Warn("[Plex] Library scan retry failed", "libraryId", libraryID, "error", err2)
			}
		}
	})
}
