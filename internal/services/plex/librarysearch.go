// librarysearch.go generalizes discovery.go's GetTracksWithAdvancedFilters
// (music-only) to movie/show libraries too, for Collections' "smart"
// rule-based builder. GetTracksWithAdvancedFilters
// itself is untouched - this is a deliberately smaller, curated-field
// sibling, not a replacement: no general boolean-expression DSL, just a
// flat list of fields AND-combined together, matching what's realistically
// buildable as a plain HTML form.
package plex

import (
	"net/url"
	"strconv"
	"strings"
)

// LibraryFilterOptions is the movie/show/music-generalized sibling of
// AdvancedFilterOptions (discovery.go). Genres/Moods/Styles/Actors are each
// OR'd together internally (any matching value), never across fields.
type LibraryFilterOptions struct {
	Genres         []string
	YearFrom       int
	YearTo         int      // YearFrom==YearTo expresses a single year; a decade is YearFrom=1990,YearTo=1999
	ContentRatings []string // movie only
	Studios        []string // movie studio, or show network (Plex has no separate network field)
	Actors         []string
	Directors      []string
	Writers        []string
	Unwatched      bool
	Moods          []string // music only
	Styles         []string // music only
	Limit          int      // 0 = no cap
}

// SearchLibraryItems is GetTracksWithAdvancedFilters generalized across
// item types. itemType: 1=movie, 2=show, 10=track - music collections
// operate at track level in v1, matching this app's existing track-centric
// model rather than album/artist level.
func (c *Client) SearchLibraryItems(libraryID string, itemType int, opts LibraryFilterOptions) ([]Track, error) {
	var filters []string
	yearField := "year"
	if itemType == 10 {
		yearField = "parentYear"
	}

	if opts.YearFrom > 0 {
		filters = append(filters, yearField+">="+strconv.Itoa(opts.YearFrom))
	}
	if opts.YearTo > 0 {
		filters = append(filters, yearField+"<="+strconv.Itoa(opts.YearTo))
	}
	if opts.Unwatched {
		// viewCount=0 is the same never-played filter already proven out by
		// GetStalePlayedTracks' neverPath (discovery.go).
		filters = append(filters, "viewCount=0")
	}
	if len(opts.ContentRatings) > 0 {
		filters = appendOrFilter(filters, []string{"contentRating"}, opts.ContentRatings)
	}
	if itemType == 10 {
		if len(opts.Genres) > 0 {
			filters = appendOrFilter(filters, []string{"artist.genre", "album.genre"}, opts.Genres)
		}
		if len(opts.Moods) > 0 {
			filters = appendOrFilter(filters, []string{"track.mood", "album.mood"}, opts.Moods)
		}
		if len(opts.Styles) > 0 {
			filters = appendOrFilter(filters, []string{"artist.style", "album.style"}, opts.Styles)
		}
	}

	path := "/library/sections/" + url.PathEscape(libraryID) + "/all?type=" + strconv.Itoa(itemType)
	if len(filters) > 0 {
		path += "&" + strings.Join(filters, "&")
	}

	var items []Track
	pageOpts := opts
	if itemType == 10 {
		// Plex matched these on the artist or album; the track itself is
		// usually untagged.
		pageOpts.Genres, pageOpts.Moods, pageOpts.Styles = nil, nil, nil
	}
	if err := c.forEachTrackPage(path, func(page []Track) (bool, error) {
		for _, it := range filterLibraryPage(page, pageOpts) {
			items = append(items, it)
			if opts.Limit > 0 && len(items) >= opts.Limit {
				return false, nil
			}
		}
		return true, nil
	}); err != nil {
		return nil, err
	}
	return items, nil
}

func filterLibraryPage(items []Track, opts LibraryFilterOptions) []Track {
	items = filterByTags(items, opts.Genres, nil, func(t Track) []Tag { return t.Genre })
	items = filterByTags(items, opts.Moods, nil, func(t Track) []Tag { return t.Mood })
	items = filterByTags(items, opts.Styles, nil, func(t Track) []Tag { return t.Style })
	items = filterByTags(items, opts.Actors, nil, func(t Track) []Tag { return t.Role })
	items = filterByTags(items, opts.Directors, nil, func(t Track) []Tag { return t.Director })
	items = filterByTags(items, opts.Writers, nil, func(t Track) []Tag { return t.Writer })

	if len(opts.Studios) > 0 {
		studios := lowerAll(opts.Studios)
		items = filterSlice(items, func(t Track) bool {
			studio := t.Studio
			if studio == "" {
				studio = t.ParentStudio
			}
			return containsAnySubstring(studios, strings.ToLower(studio))
		})
	}
	return items
}

// GetLibraryItemsWithGuids fetches an entire library section's items with
// their external agent GUIDs included (includeGuids=1 - Plex omits the Guid
// array by default, confirmed live). Used by Collections' external-list
// builder to build a guid -> ratingKey lookup for
// matching a TMDb/IMDb/TVDb list/chart's entries against what's actually in
// the library. Pages through the whole section (X-Plex-Container-Start/
// -Size) rather than one fixed-size request - a library past the old
// single-request cap silently had everything beyond it invisible to
// matching, misreporting genuinely-owned items as missing.
func (c *Client) GetLibraryItemsWithGuids(libraryID string, itemType int) ([]Track, error) {
	return c.getTrackPages("/library/sections/" + url.PathEscape(libraryID) + "/all?type=" + strconv.Itoa(itemType) + "&includeGuids=1")
}

// hubTypeForItemType maps itemType to the Hub.Type name Plex's /hubs/search
// groups results under.
var hubTypeForItemType = map[int]string{1: "movie", 2: "show", 10: "track"}

// SearchLibraryItemsByQuery does a free-text title search scoped to one
// library section, for the Collections manual-item picker. Uses /hubs/search (confirmed against a live server to support
// sectionId scoping) rather than a title= library filter, since that filter
// needs a type-specific field prefix - track.title= works for tracks
// (search.go's searchByTitleOnly), but a bare title= silently matches
// everything rather than filtering, and the correct prefix for movie/show
// sections is unverified.
func (c *Client) SearchLibraryItemsByQuery(libraryID string, itemType int, query string, limit int) ([]Track, error) {
	if limit <= 0 {
		limit = 25
	}
	mc, err := c.get("/hubs/search?query=" + url.QueryEscape(query) + "&sectionId=" + url.QueryEscape(libraryID) + "&limit=" + strconv.Itoa(limit))
	if err != nil {
		return nil, err
	}
	wantType := hubTypeForItemType[itemType]
	for i := range mc.MediaContainer.Hub {
		h := &mc.MediaContainer.Hub[i]
		if h.Type == wantType {
			return DecodeTracks(h.Metadata)
		}
	}
	return nil, nil
}
