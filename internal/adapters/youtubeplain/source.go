// Package youtubeplain is the "youtube" source adapter (it also reads
// music.youtube.com links). FetchTracks parses the public playlist page's
// embedded ytInitialData JSON blob - plain HTTP + regex + encoding/json, no
// browser needed. ListPlaylists/SearchPlaylists call YouTube's internal
// (undocumented) API directly.
package youtubeplain

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/drevilish/playlist-lab/internal/adapters"
	"github.com/drevilish/playlist-lab/internal/adapters/shared"
	"github.com/drevilish/playlist-lab/internal/logging"
)

const serviceName = "youtube"

type Source struct {
	httpClient *http.Client
}

func NewSource() *Source {
	return &Source{httpClient: &http.Client{Timeout: 15 * time.Second}}
}

func (s *Source) Meta() adapters.ServiceMeta {
	return adapters.ServiceMeta{ID: serviceName, Name: "YouTube"}
}

var playlistIDPattern = regexp.MustCompile(`[?&]list=([a-zA-Z0-9_-]+)`)

// FetchTracks parses the public playlist page's embedded ytInitialData JSON
// - no auth, no browser, matching scrapeYouTubePlaylist()'s approach
// exactly.
func (s *Source) FetchTracks(ctx context.Context, playlistURLOrID string, userID int64) (adapters.PlaylistInfo, []adapters.TrackInfo, error) {
	if err := ctx.Err(); err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}
	m := playlistIDPattern.FindStringSubmatch(playlistURLOrID)
	if m == nil {
		return adapters.PlaylistInfo{}, nil, fmt.Errorf("invalid YouTube playlist URL. Please provide a URL containing ?list=...")
	}
	playlistID := m[1]

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://www.youtube.com/playlist?list="+playlistID, nil)
	if err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	// Without a consent cookie, YouTube 302s this request to a
	// consent.youtube.com interstitial for any request originating from an
	// EU/UK-geolocated IP (confirmed live). CONSENT/SOCS are the
	// standard values a browser gets after clicking through that page once.
	req.Header.Set("Cookie", "CONSENT=YES+cb; SOCS=CAI")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return adapters.PlaylistInfo{}, nil, fmt.Errorf("failed to fetch YouTube playlist: status %d", resp.StatusCode)
	}

	const maxYouTubePageBytes = 10 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxYouTubePageBytes))
	if err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}

	data, err := extractYtInitialData(body)
	if err != nil {
		logging.Check(err)
		return adapters.PlaylistInfo{}, nil, fmt.Errorf("could not parse YouTube playlist page")
	}

	itemSection := shared.DigArray(data, "contents", "twoColumnBrowseResultsRenderer", "tabs", 0,
		"tabRenderer", "content", "sectionListRenderer", "contents", 0, "itemSectionRenderer", "contents")

	// Classic pages wrap the actual video items one level deeper inside a
	// playlistVideoListRenderer; live verification found current YouTube
	// serving playlist pages where itemSection's entries (lockupViewModel
	// items, see extractVideoTrack) sit directly at this level with no such
	// wrapper - try the classic wrapper first, fall back to the flat shape.
	contents := shared.DigArray(itemSection, 0, "playlistVideoListRenderer", "contents")
	if len(contents) == 0 {
		contents = itemSection
	}

	// microformatDataRenderer.title is a bare string; playlistHeaderRenderer's
	// is the usual {simpleText}/{runs} shape - current YouTube pages were
	// found live to use neither of those header renderers (a
	// "pageHeaderRenderer" instead, not handled here), so the microformat fallback carries the actual name in
	// practice.
	name, _ := shared.DigString(data, "microformat", "microformatDataRenderer", "title")
	if name == "" {
		header, _ := shared.DigMap(data, "header", "playlistHeaderRenderer")
		name, _ = shared.DigString(header, "title", "simpleText")
		if name == "" {
			name, _ = shared.DigStringFrom(shared.DigArray(header, "title", "runs"), 0, "text")
		}
	}
	if name == "" {
		name = "YouTube Playlist"
	}

	var tracks []adapters.TrackInfo
	extractPage := func(items []any) (nextToken string) {
		for _, item := range items {
			if track, ok := extractVideoTrack(item); ok {
				tracks = append(tracks, track)
				continue
			}
			if tok := extractContinuationToken(item); tok != "" {
				nextToken = tok
			}
		}
		return nextToken
	}

	continuation := extractPage(contents)
	if continuation != "" {
		apiKey := extractInnertubeAPIKey(body)
		if apiKey == "" {
			return adapters.PlaylistInfo{}, nil, fmt.Errorf("could not read the whole YouTube playlist: page key not found")
		}
		const maxContinuationPages = 200 // safety ceiling (~20,000 tracks); cycle-guarded below
		seenTokens := map[string]bool{}
		for page := 0; page < maxContinuationPages && continuation != "" && !seenTokens[continuation]; page++ {
			seenTokens[continuation] = true
			nextItems, err := s.fetchContinuation(ctx, apiKey, continuation)
			if err != nil {
				// Never return just the first pages: a refresh would delete
				// everything after them.
				return adapters.PlaylistInfo{}, nil, fmt.Errorf("could not read the whole YouTube playlist, please try again: %w", err)
			}
			if len(nextItems) == 0 {
				break
			}
			continuation = extractPage(nextItems)
		}
	}
	if len(contents) > 0 && len(tracks) == 0 {
		return adapters.PlaylistInfo{}, nil, fmt.Errorf("could not extract any tracks from YouTube playlist")
	}

	playlist := adapters.PlaylistInfo{ID: "youtube-" + playlistID, Name: name, TrackCount: len(tracks)}
	return playlist, tracks, nil
}

var innertubeAPIKeyRe = regexp.MustCompile(`"INNERTUBE_API_KEY"\s*:\s*"([^"]+)"`)

func extractInnertubeAPIKey(body []byte) string {
	m := innertubeAPIKeyRe.FindSubmatch(body)
	if len(m) < 2 {
		return ""
	}
	return string(m[1])
}

func extractContinuationToken(item any) string {
	if tok, ok := shared.DigString(item, "continuationItemRenderer", "continuationEndpoint", "continuationCommand", "token"); ok {
		return tok
	}
	// The newer shape, served alongside lockupViewModel items.
	tok, _ := shared.DigString(item, "continuationItemViewModel", "continuationCommand", "innertubeCommand", "continuationCommand", "token")
	return tok
}

func (s *Source) fetchContinuation(ctx context.Context, apiKey, token string) ([]any, error) {
	payload, err := json.Marshal(map[string]any{
		"context": map[string]any{
			"client": map[string]any{
				"clientName":    "WEB",
				"clientVersion": "2.20250101.00.00",
			},
		},
		"continuation": token,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://www.youtube.com/youtubei/v1/browse?key="+url.QueryEscape(apiKey), bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("youtube continuation HTTP %d", resp.StatusCode)
	}
	var data map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 10<<20)).Decode(&data); err != nil {
		return nil, err
	}
	actions := shared.DigArray(data, "onResponseReceivedActions")
	for _, act := range actions {
		if items := shared.DigArray(act, "appendContinuationItemsAction", "continuationItems"); len(items) > 0 {
			return items, nil
		}
	}
	return nil, nil
}

// extractVideoTrack reads a single playlist-page item. YouTube has migrated
// at least some playlists from the classic playlistVideoRenderer to a newer
// "lockupViewModel" item shape (a real playlist returned zero tracks without
// it), so both shapes are handled.
func extractVideoTrack(item any) (adapters.TrackInfo, bool) {
	if video, ok := shared.DigMap(item, "playlistVideoRenderer"); ok {
		title, _ := shared.DigStringFrom(shared.DigArray(video, "title", "runs"), 0, "text")
		if title == "" {
			title, _ = shared.DigString(video, "title", "simpleText")
		}
		artist, _ := shared.DigStringFrom(shared.DigArray(video, "shortBylineText", "runs"), 0, "text")
		title, artist = splitVideoTitle(title, artist)
		return adapters.TrackInfo{Title: orUnknown(title), Artist: orUnknown(artist)}, true
	}

	if lvm, ok := shared.DigMap(item, "lockupViewModel"); ok {
		title, _ := shared.DigString(lvm, "metadata", "lockupMetadataViewModel", "title", "content")
		artist, _ := shared.DigStringFrom(
			shared.DigArray(lvm, "metadata", "lockupMetadataViewModel", "metadata", "contentMetadataViewModel", "metadataRows", 0, "metadataParts"),
			0, "text", "content")
		if title == "" {
			return adapters.TrackInfo{}, false
		}
		title, artist = splitVideoTitle(title, artist)
		return adapters.TrackInfo{Title: orUnknown(title), Artist: orUnknown(artist)}, true
	}

	return adapters.TrackInfo{}, false
}

var (
	// "Artist - Title", with a spaced hyphen, en dash or em dash.
	videoTitleSeparator = regexp.MustCompile(`\s+[-–—]\s+`)
	// Upload noise that is never part of the song title: "(Official Music
	// Video)", "[HD Remaster]", "(Lyrics)", a trailing "HD".
	videoTitleNoise = regexp.MustCompile(`(?i)\s*[(\[][^)\]]*\b(official|video|audio|lyrics?|visuali[sz]er|hd|hq|4k|remaster(ed)?)\b[^)\]]*[)\]]|\s+(hd|hq)$`)
	channelSuffix   = regexp.MustCompile(`(?i)\s*(vevo|official)$`)
)

// splitVideoTitle turns a music video's title and uploading channel into a
// track title and artist. Plain YouTube playlists carry no track metadata,
// so the channel was being used as the artist ("OceanColourSceneVEVO",
// a fan's upload account) and the title kept the "Artist - " prefix, so no
// Plex track could ever match. Auto-generated "Artist - Topic" channels
// already have the bare song title.
func splitVideoTitle(title, channel string) (string, string) {
	if name, ok := strings.CutSuffix(channel, " - Topic"); ok {
		return title, name
	}
	cleaned := strings.TrimSpace(videoTitleNoise.ReplaceAllString(title, ""))
	parts := videoTitleSeparator.Split(cleaned, 2)
	if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
		// "Title - Artist" from the artist's own channel.
		if looseEqual(parts[1], channel) && !looseEqual(parts[0], channel) {
			return parts[0], parts[1]
		}
		return parts[1], parts[0]
	}
	return title, strings.TrimSpace(channelSuffix.ReplaceAllString(channel, ""))
}

func looseEqual(a, b string) bool {
	norm := func(s string) string {
		s = channelSuffix.ReplaceAllString(s, "")
		var out strings.Builder
		for _, r := range strings.ToLower(s) {
			if unicode.IsLetter(r) || unicode.IsNumber(r) {
				out.WriteRune(r)
			}
		}
		return out.String()
	}
	na := norm(a)
	return na != "" && na == norm(b)
}

func orUnknown(s string) string {
	if s == "" {
		return "Unknown"
	}
	return s
}

// extractYtInitialData pulls the `var ytInitialData = {...};` JSON blob
// YouTube embeds directly in the playlist page's HTML.
var ytInitialDataPattern = regexp.MustCompile(`(?s)var ytInitialData\s*=\s*(\{.+?\});\s*</script>`)

func extractYtInitialData(html []byte) (map[string]any, error) {
	m := ytInitialDataPattern.FindSubmatch(html)
	if m == nil {
		return nil, fmt.Errorf("ytInitialData not found")
	}
	var data map[string]any
	if err := json.Unmarshal(m[1], &data); err != nil {
		return nil, err
	}
	return data, nil
}
