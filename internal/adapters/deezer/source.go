package deezer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/drevilish/playlist-lab/internal/adapters"
)

// Source reads Deezer playlists: a plain, unauthenticated public API call -
// no browser scraping needed, unlike the Apple/Tidal source adapters.
type Source struct {
	httpClient *http.Client
	retryDelay time.Duration
}

func NewSource() *Source {
	return &Source{
		httpClient: &http.Client{Timeout: 25 * time.Second},
		retryDelay: 250 * time.Millisecond,
	}
}

func (s *Source) Meta() adapters.ServiceMeta {
	return adapters.ServiceMeta{ID: "deezer", Name: "Deezer"}
}

var deezerPlaylistIDPattern = regexp.MustCompile(`playlist/(\d+)`)

func extractPlaylistID(urlOrID string) string {
	if m := deezerPlaylistIDPattern.FindStringSubmatch(urlOrID); m != nil {
		return m[1]
	}
	return urlOrID
}

type deezerTrackItem struct {
	Title  string `json:"title"`
	Artist struct {
		Name string `json:"name"`
	} `json:"artist"`
	Album struct {
		Title string `json:"title"`
	} `json:"album"`
}

var errDeezerForbidden = errors.New("this Deezer playlist is unavailable (it may have been deleted, made private, or is region-restricted)")

type deezerAPIError struct {
	Message string
}

func (e deezerAPIError) Error() string { return e.Message }

func (s *Source) sleepBackoff(ctx context.Context, attempt int) error {
	base := s.retryDelay
	if base <= 0 {
		base = 250 * time.Millisecond
	}
	delay := base * time.Duration(1+attempt*2) // 1x, 3x
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (s *Source) getJSONWithRetry(ctx context.Context, endpoint string, out any) error {
	client := s.httpClient
	if client == nil {
		client = &http.Client{Timeout: 25 * time.Second}
	}
	const maxAttempts = 3
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() == nil && attempt+1 < maxAttempts {
				if serr := s.sleepBackoff(ctx, attempt); serr != nil {
					return serr
				}
				continue
			}
			return err
		}

		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()

		// A 403 from Deezer's public API means the playlist itself is
		// unreachable (deleted, made private, or region-restricted) - not transient.
		if resp.StatusCode == http.StatusForbidden {
			return errDeezerForbidden
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			if attempt+1 < maxAttempts {
				if serr := s.sleepBackoff(ctx, attempt); serr != nil {
					return serr
				}
				continue
			}
			return fmt.Errorf("Deezer API returned status %d", resp.StatusCode)
		}
		if resp.StatusCode >= 400 {
			return fmt.Errorf("Deezer API returned status %d", resp.StatusCode)
		}
		if readErr != nil {
			if attempt+1 < maxAttempts {
				if serr := s.sleepBackoff(ctx, attempt); serr != nil {
					return serr
				}
				continue
			}
			return readErr
		}

		var apiErr struct {
			Error *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(raw, &apiErr) == nil && apiErr.Error != nil {
			if apiErr.Error.Code == 4 && attempt+1 < maxAttempts {
				if serr := s.sleepBackoff(ctx, attempt); serr != nil {
					return serr
				}
				continue
			}
			return deezerAPIError{Message: orDefault(apiErr.Error.Message, "Deezer API error")}
		}

		return json.Unmarshal(raw, out)
	}
	return fmt.Errorf("Deezer API request failed after retries")
}

func toTrackInfos(items []deezerTrackItem) []adapters.TrackInfo {
	out := make([]adapters.TrackInfo, len(items))
	for i, t := range items {
		artist := t.Artist.Name
		if artist == "" {
			artist = "Unknown"
		}
		out[i] = adapters.TrackInfo{Title: t.Title, Artist: artist, Album: t.Album.Title}
	}
	return out
}

func (s *Source) FetchTracks(ctx context.Context, playlistURLOrID string, userID int64) (adapters.PlaylistInfo, []adapters.TrackInfo, error) {
	if err := ctx.Err(); err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}
	playlistID := extractPlaylistID(playlistURLOrID)

	var data struct {
		Title       string `json:"title"`
		Description string `json:"description"`
		NbTracks    int    `json:"nb_tracks"`
		PictureXL   string `json:"picture_xl"`
		PictureBig  string `json:"picture_big"`
		PictureMed  string `json:"picture_medium"`
		Picture     string `json:"picture"`
		Tracks      struct {
			Data []deezerTrackItem `json:"data"`
			Next string            `json:"next"`
		} `json:"tracks"`
	}
	if err := s.getJSONWithRetry(ctx, "https://api.deezer.com/playlist/"+url.PathEscape(playlistID), &data); err != nil {
		if errors.Is(err, errDeezerForbidden) {
			return adapters.PlaylistInfo{}, nil, err
		}
		var apiErr deezerAPIError
		if errors.As(err, &apiErr) {
			return adapters.PlaylistInfo{}, nil, apiErr
		}
		return adapters.PlaylistInfo{}, nil, fmt.Errorf("failed to scrape Deezer playlist: %w", err)
	}

	tracks := toTrackInfos(data.Tracks.Data)
	nextURL := data.Tracks.Next
	// Deezer's /playlist/{id} caps embedded tracks.data at 400 and omits
	// tracks.next; fall back to /playlist/{id}/tracks?index=... when nb_tracks
	// indicates more tracks remain.
	if nextURL == "" && data.NbTracks > len(tracks) && len(tracks) > 0 {
		nextURL = fmt.Sprintf("https://api.deezer.com/playlist/%s/tracks?index=%d&limit=100", url.PathEscape(playlistID), len(tracks))
	}
	const maxExtraPages = 200 // safety ceiling; cycle-guarded via seenURLs
	seenURLs := map[string]bool{}
	for page := 0; page < maxExtraPages && strings.HasPrefix(nextURL, "https://api.deezer.com/") && !seenURLs[nextURL]; page++ {
		seenURLs[nextURL] = true
		if err := ctx.Err(); err != nil {
			return adapters.PlaylistInfo{}, nil, err
		}
		var pageData struct {
			Data []deezerTrackItem `json:"data"`
			Next string            `json:"next"`
		}
		if err := s.getJSONWithRetry(ctx, nextURL, &pageData); err != nil {
			return adapters.PlaylistInfo{}, nil, fmt.Errorf("failed to fetch Deezer playlist page %d: %w", page+2, err)
		}
		if len(pageData.Data) == 0 {
			break
		}
		tracks = append(tracks, toTrackInfos(pageData.Data)...)
		nextURL = pageData.Next
		if nextURL == "" && data.NbTracks > len(tracks) {
			nextURL = fmt.Sprintf("https://api.deezer.com/playlist/%s/tracks?index=%d&limit=100", url.PathEscape(playlistID), len(tracks))
		}
	}

	cover := firstNonEmpty(data.PictureXL, data.PictureBig, data.PictureMed, data.Picture)
	name := data.Title
	if name == "" {
		name = "Deezer Playlist"
	}
	playlist := adapters.PlaylistInfo{
		ID: "deezer-" + playlistID, Name: name, TrackCount: len(tracks), CoverURL: cover,
	}
	return playlist, tracks, nil
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
