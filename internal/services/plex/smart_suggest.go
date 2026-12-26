package plex

import (
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

type suggestItem struct {
	raw          string
	punct        string
	spaced       string
	compact      string
	compactRunes []rune
	words        []string
	wordRunes    [][]rune
}

type suggestCacheEntry struct {
	items   []suggestItem
	expires time.Time
}

func prepareSuggestItems(vals []string) []suggestItem {
	items := make([]suggestItem, len(vals))
	for i, v := range vals {
		spaced, compact := normalizeFuzzy(v)
		words := strings.Fields(spaced)
		wRunes := make([][]rune, len(words))
		for j, w := range words {
			wRunes[j] = []rune(w)
		}
		items[i] = suggestItem{
			raw:          v,
			punct:        foldKeepingPunct(v),
			spaced:       spaced,
			compact:      compact,
			compactRunes: []rune(compact),
			words:        words,
			wordRunes:    wRunes,
		}
	}
	return items
}

type suggestFlight struct {
	done  chan struct{}
	items []suggestItem
	err   error
}

var (
	suggestCacheMu  sync.RWMutex
	suggestCache    = map[string]suggestCacheEntry{}
	suggestFlightMu sync.Mutex
	suggestInFlight = map[string]*suggestFlight{}
)

// loadSuggestCached serves key from cache or deduplicates concurrent cold-cache
// loads for the same key so rapid typing doesn't trigger parallel section scans.
func loadSuggestCached(key string, fetch func() ([]suggestItem, bool, error)) ([]suggestItem, error) {
	if items, ok := getSuggestCache(key); ok {
		return items, nil
	}
	suggestFlightMu.Lock()
	if f, ok := suggestInFlight[key]; ok {
		suggestFlightMu.Unlock()
		<-f.done
		return f.items, f.err
	}
	f := &suggestFlight{done: make(chan struct{})}
	suggestInFlight[key] = f
	suggestFlightMu.Unlock()

	defer func() {
		suggestFlightMu.Lock()
		delete(suggestInFlight, key)
		suggestFlightMu.Unlock()
		close(f.done)
	}()

	if items, ok := getSuggestCache(key); ok {
		f.items = items
		return items, nil
	}
	items, cacheable, err := fetch()
	if err == nil && cacheable && len(items) > 0 {
		setSuggestCache(key, items)
	}
	f.items, f.err = items, err
	return items, err
}

const suggestCacheTTL = 5 * time.Minute

var commonAudioCodecs = []string{"flac", "alac", "mp3", "aac", "opus", "ogg", "wav", "aiff", "dsf", "wma"}

// SuggestSmartValues returns semi-fuzzy suggestions from the user's Plex
// library for any typeable smart-playlist rule field (artists, albums, tracks,
// genres, moods, countries, collections, audio codecs). Compensates for
// accents/diacritics, punctuation differences, and minor typos.
func (c *Client) SuggestSmartValues(libraryID, field, query string, limit int) ([]string, error) {
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	var pool []suggestItem
	var err error
	switch field {
	case "artist.title":
		pool, err = c.cachedSectionTitles(libraryID, "8")
	case "album.title":
		pool, err = c.cachedSectionTitles(libraryID, "9")
	case "track.title":
		// Music libraries can have 50k+ tracks; query Plex with the prefix/word
		// and fuzzy-rank the returned candidates instead of caching all tracks.
		if q := strings.TrimSpace(query); q != "" {
			var raw []string
			raw, err = c.searchTitles(libraryID, "10", "track.title", q)
			pool = prepareSuggestItems(raw)
		}
	case "artist.genre", "album.genre":
		pool, err = c.cachedFacetValues(libraryID, "genre")
	case "track.mood", "album.mood":
		pool, err = c.cachedFacetValues(libraryID, "mood")
	case "artist.country":
		pool, err = c.cachedFacetValues(libraryID, "country")
	case "album.collection":
		pool, err = c.cachedFacetValues(libraryID, "collection")
	case "track.audioCodec":
		pool = prepareSuggestItems(commonAudioCodecs)
	default:
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	results := rankPreparedSuggestions(pool, query, limit)
	// Fallback: if the cached library list returned no matches for an artist or
	// album query (e.g. brand-new addition within cache TTL or huge library),
	// query Plex directly using the longest query word and re-rank.
	if len(results) == 0 && (field == "artist.title" || field == "album.title") {
		if extra, ferr := c.searchSectionTitlesFallback(libraryID, field, query); ferr == nil && len(extra) > 0 {
			results = rankFuzzySuggestions(extra, query, limit)
		}
	}
	return results, nil
}

func tokenScope(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:8])
}

func (c *Client) cachedFacetValues(libraryID, kind string) ([]suggestItem, error) {
	key := c.ServerURL + "|" + tokenScope(c.Token) + "|facet|" + libraryID + "|" + kind
	return loadSuggestCached(key, func() ([]suggestItem, bool, error) {
		vals, err := c.GetLibraryFacet(libraryID, kind)
		if err != nil {
			return nil, false, err
		}
		return prepareSuggestItems(vals), true, nil
	})
}

func (c *Client) cachedSectionTitles(libraryID, itemType string) ([]suggestItem, error) {
	key := c.ServerURL + "|" + tokenScope(c.Token) + "|titles|" + libraryID + "|" + itemType
	return loadSuggestCached(key, func() ([]suggestItem, bool, error) {
		const (
			pageSize = 2500
			maxItems = 100000
		)
		basePath := "/library/sections/" + url.PathEscape(libraryID) + "/all?type=" + itemType
		seen := make(map[string]bool)
		var vals []string
		totalSize := -1
		partial := false

		for start := 0; start < maxItems; {
			mc, err := c.getWithHeaders(basePath, map[string]string{
				"X-Plex-Container-Start": strconv.Itoa(start),
				"X-Plex-Container-Size":  strconv.Itoa(pageSize),
			})
			if err != nil {
				if start == 0 {
					return nil, false, err
				}
				partial = true
				break
			}
			if mc.MediaContainer.TotalSize > 0 {
				totalSize = mc.MediaContainer.TotalSize
			}
			tracks, err := DecodeTracks(mc.MediaContainer.Metadata)
			if err != nil {
				if start == 0 {
					return nil, false, err
				}
				partial = true
				break
			}
			if len(tracks) == 0 {
				if totalSize > 0 && start < totalSize {
					partial = true
				}
				break
			}
			for _, t := range tracks {
				title := strings.TrimSpace(t.Title)
				if title != "" && !seen[title] {
					seen[title] = true
					vals = append(vals, title)
				}
			}
			start += len(tracks)
			if totalSize > 0 && start >= totalSize {
				break
			}
			if totalSize <= 0 && len(tracks) < pageSize {
				break
			}
		}
		sort.Strings(vals)
		slog.Debug("smart suggest section cache loaded", "libraryId", libraryID, "itemType", itemType, "count", len(vals), "totalSize", totalSize)
		return prepareSuggestItems(vals), !partial, nil
	})
}

func (c *Client) searchSectionTitlesFallback(libraryID, field, query string) ([]string, error) {
	qSpaced, _ := normalizeFuzzy(query)
	words := strings.Fields(qSpaced)
	if len(words) == 0 {
		return nil, nil
	}
	// Pick the longest token (at least 2 chars) so Plex's substring filter has
	// the best chance of returning the target even with punctuation/accents.
	token := words[0]
	for _, w := range words[1:] {
		if len(w) > len(token) {
			token = w
		}
	}
	if len(token) < 2 {
		return nil, nil
	}
	itemType := "8"
	if field == "album.title" {
		itemType = "9"
	}
	return c.searchTitles(libraryID, itemType, field, token)
}

// searchTitles returns the distinct titles Plex finds for one field filter.
func (c *Client) searchTitles(libraryID, itemType, field, query string) ([]string, error) {
	path := "/library/sections/" + url.PathEscape(libraryID) + "/all?type=" + itemType + "&" + field + "=" + url.QueryEscape(query)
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

func getSuggestCache(key string) ([]suggestItem, bool) {
	suggestCacheMu.RLock()
	entry, ok := suggestCache[key]
	suggestCacheMu.RUnlock()
	if ok && time.Now().Before(entry.expires) {
		return entry.items, true
	}
	return nil, false
}

const maxSuggestCacheEntries = 20

func setSuggestCache(key string, items []suggestItem) {
	now := time.Now()
	suggestCacheMu.Lock()
	for k, e := range suggestCache {
		if now.After(e.expires) {
			delete(suggestCache, k)
		}
	}
	for len(suggestCache) >= maxSuggestCacheEntries {
		var oldestKey string
		var oldestExp time.Time
		for k, e := range suggestCache {
			if oldestKey == "" || e.expires.Before(oldestExp) {
				oldestKey = k
				oldestExp = e.expires
			}
		}
		delete(suggestCache, oldestKey)
	}
	suggestCache[key] = suggestCacheEntry{items: items, expires: now.Add(suggestCacheTTL)}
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

// foldKeepingPunct lowercases, strips Unicode combining diacritics, and
// normalizes typographic quotes/apostrophes/dashes (’ -> ', – -> -) while
// keeping punctuation intact so queries like "L'" or "AC/" prefer exact
// punctuation matches ("L'Orchestra Cinématique") over plain "LP" / "Lorde".
func foldKeepingPunct(s string) string {
	decomposed := norm.NFD.String(strings.ToLower(strings.TrimSpace(s)))
	var sb strings.Builder
	for _, r := range decomposed {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		switch r {
		case '’', '‘', '`', '´', 'ʼ':
			sb.WriteByte('\'')
		case '“', '”':
			sb.WriteByte('"')
		case '–', '—':
			sb.WriteByte('-')
		default:
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

func hasPunctuation(s string) bool {
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsSpace(r) {
			return true
		}
	}
	return false
}

func rankFuzzySuggestions(pool []string, query string, limit int) []string {
	return rankPreparedSuggestions(prepareSuggestItems(pool), query, limit)
}

func rankPreparedSuggestions(pool []suggestItem, query string, limit int) []string {
	if len(pool) == 0 {
		return nil
	}
	qPunct := foldKeepingPunct(query)
	qHasPunct := hasPunctuation(qPunct)
	qSpaced, qCompact := normalizeFuzzy(query)
	if qCompact == "" && !qHasPunct {
		n := len(pool)
		if n > limit {
			n = limit
		}
		out := make([]string, n)
		for i := 0; i < n; i++ {
			out[i] = pool[i].raw
		}
		return out
	}
	qCompactRunes := []rune(qCompact)
	qWords := strings.Fields(qSpaced)
	qWordRunes := make([][]rune, len(qWords))
	for i, w := range qWords {
		qWordRunes[i] = []rune(w)
	}

	type scored struct {
		val   string
		score int
	}
	var matches []scored
	for i := range pool {
		s := fuzzyScoreItem(&pool[i], qPunct, qHasPunct, qSpaced, qCompact, qCompactRunes, qWords, qWordRunes)
		if s > 0 {
			matches = append(matches, scored{val: pool[i].raw, score: s})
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

func fuzzyScoreItem(c *suggestItem, qPunct string, qHasPunct bool, qSpaced, qCompact string, qCompactRunes []rune, qWords []string, qWordRunes [][]rune) int {
	if c.compact == "" {
		return 0
	}
	if qHasPunct {
		if c.punct == qPunct {
			return 1050
		}
		if strings.HasPrefix(c.punct, qPunct) {
			return 950
		}
		if strings.Contains(c.punct, qPunct) {
			return 780
		}
	}
	if qCompact == "" {
		return 0
	}
	if c.compact == qCompact || c.spaced == qSpaced {
		return 1000
	}
	if strings.HasPrefix(c.spaced, qSpaced) || strings.HasPrefix(c.compact, qCompact) {
		return 850
	}
	// Word-boundary prefix match (e.g. "floyd" -> "Pink Floyd")
	for _, w := range c.words {
		if strings.HasPrefix(w, qCompact) {
			return 750
		}
	}
	if strings.Contains(c.spaced, qSpaced) || strings.Contains(c.compact, qCompact) {
		return 650
	}
	// Multi-word token matching (e.g. "orchestra cinema", "l cinema",
	// "orchesta cinematiq" -> "L'Orchestra Cinématique"): every query word must
	// match a candidate word by prefix/contains or small edit distance.
	if len(qWords) >= 2 {
		if score := multiWordScore(qWords, qWordRunes, c.words, c.wordRunes); score > 0 {
			return score
		}
	}
	// Ordered subsequence match (e.g. "rdhd" -> "Radiohead")
	if len(qCompactRunes) >= 3 && isSubsequenceRunes(qCompactRunes, c.compactRunes) {
		return 500
	}
	// Typo tolerance via bounded Levenshtein distance on the whole string or
	// individual words (e.g. "radohead" -> "Radiohead", "bork" -> "Björk").
	maxDist := 1
	if len(qCompactRunes) >= 5 {
		maxDist = 2
	}
	if len(qCompactRunes) >= 9 {
		maxDist = 3
	}
	bestDist := maxDist + 1
	// Compare against full compact name and against prefix of same rune length
	if d := editDistanceRunes(qCompactRunes, c.compactRunes, maxDist); d < bestDist {
		bestDist = d
	}
	if len(c.compactRunes) > len(qCompactRunes) {
		if d := editDistanceRunes(qCompactRunes, c.compactRunes[:len(qCompactRunes)], maxDist); d < bestDist {
			bestDist = d
		}
	}
	for _, wr := range c.wordRunes {
		if d := editDistanceRunes(qCompactRunes, wr, maxDist); d < bestDist {
			bestDist = d
		}
	}
	if bestDist <= maxDist {
		return 400 - bestDist*60
	}
	return 0
}

func multiWordScore(qWords []string, qWordRunes [][]rune, cWords []string, cWordRunes [][]rune) int {
	totalDist := 0
	for qi, qw := range qWords {
		qwr := qWordRunes[qi]
		best := -1
		wMax := 0
		if len(qwr) >= 4 {
			wMax = 1
		}
		if len(qwr) >= 7 {
			wMax = 2
		}
		for ci, cw := range cWords {
			if cw == qw || strings.HasPrefix(cw, qw) || (len(qwr) >= 3 && strings.Contains(cw, qw)) {
				best = 0
				break
			}
			if wMax > 0 {
				cwr := cWordRunes[ci]
				if d := editDistanceRunes(qwr, cwr, wMax); d <= wMax && (best == -1 || d < best) {
					best = d
				}
				if len(cwr) > len(qwr) {
					if d := editDistanceRunes(qwr, cwr[:len(qwr)], wMax); d <= wMax && (best == -1 || d < best) {
						best = d
					}
				}
			}
		}
		if best < 0 {
			return 0
		}
		totalDist += best
	}
	if totalDist == 0 {
		return 740
	}
	score := 580 - totalDist*40
	if score < 220 {
		score = 220
	}
	return score
}

func isSubsequenceRunes(needle, haystack []rune) bool {
	ni := 0
	for hi := 0; hi < len(haystack) && ni < len(needle); hi++ {
		if haystack[hi] == needle[ni] {
			ni++
		}
	}
	return ni == len(needle)
}

func editDistanceRunes(ra, rb []rune, limit int) int {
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
