// Package youtubemusic implements adapters.SourceAdapter for public YouTube
// Music playlists using music.youtube.com's unauthenticated innertube browse
// endpoint (no cookie or browser required).
package youtubemusic

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/drevilish/playlist-lab/internal/adapters"
	"github.com/drevilish/playlist-lab/internal/adapters/shared"
)

const (
	serviceName = "youtube-music"
	ytmBase     = "https://music.youtube.com"
	ytmAPI      = ytmBase + "/youtubei/v1"
)

type Target struct {
	httpClient *http.Client
}

func NewTarget(_ *sql.DB, _ string) *Target {
	return &Target{httpClient: &http.Client{Timeout: 15 * time.Second}}
}

func (t *Target) Meta() adapters.ServiceMeta {
	return adapters.ServiceMeta{ID: serviceName, Name: "YouTube Music", Icon: "youtube-music", IsSourceOnly: true}
}

var ytmPlaylistIDPattern = regexp.MustCompile(`[?&]list=([a-zA-Z0-9_-]+)`)

// FetchTracks implements adapters.SourceAdapter via an unauthenticated
// innertube "browse" call for a public YouTube Music playlist.
func (t *Target) FetchTracks(ctx context.Context, playlistURLOrID string, userID int64) (adapters.PlaylistInfo, []adapters.TrackInfo, error) {
	m := ytmPlaylistIDPattern.FindStringSubmatch(playlistURLOrID)
	if m == nil {
		return adapters.PlaylistInfo{}, nil, fmt.Errorf("invalid YouTube Music playlist URL. Please provide a URL containing ?list=...")
	}
	playlistID := m[1]
	browseID := playlistID
	if !strings.HasPrefix(browseID, "VL") {
		browseID = "VL" + browseID
	}

	data, err := t.ytmBrowse(ctx, browseID)
	if err != nil {
		return adapters.PlaylistInfo{}, nil, fmt.Errorf("failed to fetch YouTube Music playlist: %w", err)
	}

	ytmTracks := extractPlaylistTracks(data)
	if len(ytmTracks) == 0 {
		return adapters.PlaylistInfo{}, nil, fmt.Errorf("no tracks found in this YouTube Music playlist - it may be private or empty")
	}

	tracks := make([]adapters.TrackInfo, len(ytmTracks))
	for i, tr := range ytmTracks {
		artist := tr.Artist
		if artist == "" {
			artist = "Unknown"
		}
		tracks[i] = adapters.TrackInfo{Title: tr.Title, Artist: artist}
	}

	name, _ := shared.DigString(data, "microformat", "microformatDataRenderer", "title")
	if name == "" {
		name = "YouTube Music Playlist"
	}
	cover, _ := shared.DigString(data, "microformat", "microformatDataRenderer", "thumbnail", "thumbnails", 0, "url")
	playlist := adapters.PlaylistInfo{ID: serviceName + "-" + playlistID, Name: name, TrackCount: len(tracks), CoverURL: cover}
	return playlist, tracks, nil
}

func (t *Target) ytmBrowse(ctx context.Context, browseID string) (map[string]any, error) {
	fullBody := map[string]any{
		"context": map[string]any{"client": map[string]string{
			"clientName": "WEB_REMIX", "clientVersion": "1.20240101.01.00",
		}},
		"browseId": browseID,
	}
	payload, err := json.Marshal(fullBody)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ytmAPI+"/browse?prettyPrint=false", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Origin", ytmBase)
	req.Header.Set("Origin", ytmBase)
	req.Header.Set("Referer", ytmBase+"/")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")

	resp, err := t.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("YouTube Music API error: status %d", resp.StatusCode)
	}
	var data map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, err
	}
	return data, nil
}

type ytmTrack struct {
	VideoID string
	Title   string
	Artist  string
}

// extractPlaylistTracks parses a "browse" response's first playlist shelf page.
// ponytail: single-page fetch, add continuation-token paging if a playlist
// over ~100 tracks needs to import completely.
func extractPlaylistTracks(data map[string]any) []ytmTrack {
	items := shared.DigArray(data,
		"contents", "twoColumnBrowseResultsRenderer", "secondaryContents",
		"sectionListRenderer", "contents", 0, "musicPlaylistShelfRenderer", "contents")
	var tracks []ytmTrack
	for _, item := range items {
		renderer, _ := shared.DigMap(item, "musicResponsiveListItemRenderer")
		if renderer == nil {
			continue
		}
		videoID, _ := shared.DigString(renderer, "playlistItemData", "videoId")
		if videoID == "" {
			videoID, _ = shared.DigString(renderer, "overlay", "musicItemThumbnailOverlayRenderer", "content",
				"musicPlayButtonRenderer", "playNavigationEndpoint", "watchEndpoint", "videoId")
		}
		if videoID == "" {
			continue
		}
		cols := shared.DigArray(renderer, "flexColumns")
		title, _ := shared.DigStringFrom(cols, 0, "musicResponsiveListItemFlexColumnRenderer", "text", "runs", 0, "text")
		artist, _ := shared.DigStringFrom(cols, 1, "musicResponsiveListItemFlexColumnRenderer", "text", "runs", 0, "text")
		tracks = append(tracks, ytmTrack{VideoID: videoID, Title: title, Artist: artist})
	}
	return tracks
}
