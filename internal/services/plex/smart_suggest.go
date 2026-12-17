package plex

import (
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

type suggestCacheEntry struct {
	values  []string
	expires time.Time
}

var (
	suggestCacheMu sync.RWMutex
	suggestCache   = map[string]suggestCacheEntry{}
)

const suggestCacheTTL = 5 * time.Minute

var commonAudioCodecs = []string{"flac", "alac", "mp3", "aac", "opus", "ogg", "wav", "aiff", "dsf", "wma"}

// SuggestSmartValues returns semi-fuzzy suggestions from the user's Plex
// library for any typeable smart-playlist rule field (artists, albums, tracks,
// genres, moods, countries, collections, audio codecs). Compensates for
// accents/diacritics, punctuation differences, and minor typos.
func (c *Client) SuggestSmartValues(libraryID, field, query string, limit int) ([]string, error) {
	if limit <= 0 || limit > 25 {
		limit = 12
	}
	var pool []string
	var err error
	switch field {
	case "artist.title":
		pool, err = c.cachedSectionTitles(libraryID, "8")
	case "album.title":
		pool, err = c.cachedSectionTitles(libraryID, "9")
	case "track.title":
		// Music libraries can have 50k+ tracks; query Plex with the prefix/word
		// and fuzzy-rank the returned candidates instead of caching all tracks.
		pool, err = c.searchTrackTitlesForSuggest(libraryID, query)
	case "artist.genre", "album.genre":
		pool, err = c.cachedFacetValues(libraryID, "genre")
	case "track.mood", "album.mood":
		pool, err = c.cachedFacetValues(libraryID, "mood")
	case "artist.country":
		pool, err = c.cachedFacetValues(libraryID, "country")
	case "album.collection":
		pool, err = c.cachedFacetValues(libraryID, "collection")
	case "track.audioCodec":
		pool = commonAudioCodecs
	default:
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return rankFuzzySuggestions(pool, query, limit), nil
}

func (c *Client) cachedFacetValues(libraryID, kind string) ([]string, error) {
	key := c.ServerURL + "|facet|" + libraryID + "|" + kind
	if vals, ok := getSuggestCache(key); ok {
		return vals, nil
	}
	vals, err := c.GetLibraryFacet(libraryID, kind)
	if err != nil {
		return nil, err
	}
	setSuggestCache(key, vals)
	return vals, nil
}

func (c *Client) cachedSectionTitles(libraryID, itemType string) ([]string, error) {
	key := c.ServerURL + "|titles|" + libraryID + "|" + itemType
	if vals, ok := getSuggestCache(key); ok {
		return vals, nil
	}
	path := "/library/sections/" + url.PathEscape(libraryID) + "/all?type=" + itemType
	mc, err := c.getWithHeaders(path, map[string]string{
		"X-Plex-Container-Start": "0",
		"X-Plex-Container-Size":  "5000",
	})
	if err != nil {
		return nil, err
	}
	tracks, err := DecodeTracks(mc.MediaContainer.Metadata)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(tracks))
	vals := make([]string, 0, len(tracks))
	for _, t := range tracks {
		title := strings.TrimSpace(t.Title)
		if title != "" && !seen[title] {
			seen[title] = true
			vals = append(vals, title)
		}
	}
	sort.Strings(vals)
	setSuggestCache(key, vals)
	return vals, nil
}

func (c *Client) searchTrackTitlesForSuggest(libraryID, query string) ([]string, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, nil
	}
	path := "/library/sections/" + url.PathEscape(libraryID) + "/all?type=10&track.title=" + url.QueryEscape(q)
	mc, err := c.getWithHeaders(path, map[string]string{
		"X-Plex-Container-Start": "0",
		"X-Plex-Container-Size":  "60",
	})
	if err != nil {
		return nil, err
	}
	tracks, err := DecodeTracks(mc.MediaContainer.Metadata)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(tracks))
	vals := make([]string, 0, len(tracks))
	for _, t := range tracks {
		title := strings.TrimSpace(t.Title)
		if title != "" && !seen[title] {
			seen[title] = true
			vals = append(vals, title)
		}
	}
	return vals, nil
}

func getSuggestCache(key string) ([]string, bool) {
	suggestCacheMu.RLock()
	entry, ok := suggestCache[key]
	suggestCacheMu.RUnlock()
	if ok && time.Now().Before(entry.expires) {
		return entry.values, true
	}
	return nil, false
}

func setSuggestCache(key string, vals []string) {
	suggestCacheMu.Lock()
	suggestCache[key] = suggestCacheEntry{values: vals, expires: time.Now().Add(suggestCacheTTL)}
	suggestCacheMu.Unlock()
}

// normalizeFuzzy folds case, strips Unicode combining diacritics (Björk -> bjork,
// Sigur Rós -> sigur ros), and keeps ASCII letters/digits/spaces so punctuation
// like AC/DC or P!nk matches cleanly.
func normalizeFuzzy(s string) (spaced, compact string) {
	decomposed := norm.NFD.String(strings.ToLower(s))
	var sbSpaced, sbCompact strings.Builder
	lastSpace := true
	for _, r := range decomposed {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			sbSpaced.WriteRune(r)
			sbCompact.WriteRune(r)
			lastSpace = false
		} else if !lastSpace {
			sbSpaced.WriteByte(' ')
			lastSpace = true
		}
	}
	return strings.TrimSpace(sbSpaced.String()), sbCompact.String()
}

func rankFuzzySuggestions(pool []string, query string, limit int) []string {
	if len(pool) == 0 {
		return nil
	}
	qSpaced, qCompact := normalizeFuzzy(query)
	if qCompact == "" {
		if len(pool) > limit {
			return pool[:limit]
		}
		return pool
	}

	type scored struct {
		val   string
		score int
	}
	var matches []scored
	for _, cand := range pool {
		s := fuzzyScore(cand, qSpaced, qCompact)
		if s > 0 {
			matches = append(matches, scored{val: cand, score: s})
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		if len(matches[i].val) != len(matches[j].val) {
			return len(matches[i].val) < len(matches[j].val)
		}
		return strings.ToLower(matches[i].val) < strings.ToLower(matches[j].val)
	})
	if len(matches) > limit {
		matches = matches[:limit]
	}
	out := make([]string, len(matches))
	for i, m := range matches {
		out[i] = m.val
	}
	return out
}

func fuzzyScore(candidate, qSpaced, qCompact string) int {
	cSpaced, cCompact := normalizeFuzzy(candidate)
	if cCompact == "" {
		return 0
	}
	if cCompact == qCompact || cSpaced == qSpaced {
		return 1000
	}
	if strings.HasPrefix(cSpaced, qSpaced) || strings.HasPrefix(cCompact, qCompact) {
		return 850
	}
	// Word-boundary prefix match (e.g. "floyd" -> "Pink Floyd")
	for _, w := range strings.Fields(cSpaced) {
		if strings.HasPrefix(w, qCompact) {
			return 750
		}
	}
	if strings.Contains(cSpaced, qSpaced) || strings.Contains(cCompact, qCompact) {
		return 650
	}
	// Ordered subsequence match (e.g. "rdhd" -> "Radiohead")
	if len(qCompact) >= 3 && isSubsequence(qCompact, cCompact) {
		return 500
	}
	// Typo tolerance via bounded Levenshtein distance on the whole string or
	// individual words (e.g. "radohead" -> "Radiohead", "bork" -> "Björk").
	maxDist := 1
	if len(qCompact) >= 5 {
		maxDist = 2
	}
	if len(qCompact) >= 9 {
		maxDist = 3
	}
	bestDist := maxDist + 1
	// Compare against full compact name and against prefix of same length
	if d := editDistance(qCompact, cCompact, maxDist); d < bestDist {
		bestDist = d
	}
	if len(cCompact) > len(qCompact) {
		if d := editDistance(qCompact, cCompact[:len(qCompact)], maxDist); d < bestDist {
			bestDist = d
		}
	}
	for _, w := range strings.Fields(cSpaced) {
		if d := editDistance(qCompact, w, maxDist); d < bestDist {
			bestDist = d
		}
	}
	if bestDist <= maxDist {
		return 400 - bestDist*60
	}
	return 0
}

func isSubsequence(needle, haystack string) bool {
	ni := 0
	for hi := 0; hi < len(haystack) && ni < len(needle); hi++ {
		if haystack[hi] == needle[ni] {
			ni++
		}
	}
	return ni == len(needle)
}

func editDistance(a, b string, limit int) int {
	ra, rb := []rune(a), []rune(b)
	la, lb := len(ra), len(rb)
	if la-lb > limit || lb-la > limit {
		return limit + 1
	}
	prev := make([]int, lb+1)
	curr := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		curr[0] = i
		rowMin := curr[0]
		for j := 1; j <= lb; j++ {
			cost := 0
			if ra[i-1] != rb[j-1] {
				cost = 1
			}
			v := min(prev[j]+1, curr[j-1]+1, prev[j-1]+cost)
			curr[j] = v
			if v < rowMin {
				rowMin = v
			}
		}
		if rowMin > limit {
			return limit + 1
		}
		prev, curr = curr, prev
	}
	return prev[lb]
}
