package qobuz

import (
	"context"
	"encoding/json"
	"regexp"
	"time"

	"github.com/drevilish/playlist-lab/internal/adapters"
	"github.com/drevilish/playlist-lab/internal/services/browser"
)

// Source reads Qobuz playlists with a headless browser: Qobuz's
// public playlist pages have no unauthenticated read API either, so this
// follows the same browser-scrape pattern as apple/tidal/amazon.
type Source struct{}

func NewSource() *Source { return &Source{} }

func (s *Source) Meta() adapters.ServiceMeta {
	return adapters.ServiceMeta{ID: "qobuz", Name: "Qobuz"}
}

var qobuzPlaylistIDPattern = regexp.MustCompile(`playlist/([0-9]+)`)

type qobuzScrapedPlaylist struct {
	Name   string `json:"name"`
	Tracks []struct {
		Title  string `json:"title"`
		Artist string `json:"artist"`
	} `json:"tracks"`
}

// qobuzScrapeJS runs in the playlist page to pull its track list.
const qobuzScrapeJS = `(() => {
  const tracks = [];
  let playlistName = (document.querySelector('h1, .playlist-title, [class*="PlaylistTitle"]') || {}).textContent;
  playlistName = (playlistName || '').trim() || 'Qobuz Playlist';

  document.querySelectorAll('.track-row, [class*="TrackRow"], tr[class*="track"], .track__item').forEach(row => {
    const titleEl = row.querySelector('.track-title, [class*="TrackTitle"], .track__name, td:nth-child(2)');
    const artistEl = row.querySelector('.track-artist, [class*="ArtistName"], .track__artist, td:nth-child(3)');

    if (titleEl) {
      const title = titleEl.textContent.trim();
      const artist = (artistEl && artistEl.textContent.trim()) || 'Unknown';
      if (title && !tracks.some(t => t.title === title && t.artist === artist)) {
        tracks.push({ title, artist });
      }
    }
  });

  return JSON.stringify({ name: playlistName, tracks });
})()`

func (s *Source) FetchTracks(ctx context.Context, playlistURLOrID string, userID int64) (adapters.PlaylistInfo, []adapters.TrackInfo, error) {
	var raw string
	err := browser.Scrape(ctx, "Qobuz Browser", browser.DefaultTimeout, playlistURLOrID, []string{"qobuz.com", "qobuz-cdn.com"},
		func(ctx context.Context, p *browser.Page) error {
			if err := p.WaitSelector(ctx, `.track-row, [class*="TrackRow"], tr[class*="track"], .track__item`, 20*time.Second); err != nil {
				return err
			}
			return p.Eval(ctx, qobuzScrapeJS, &raw)
		},
	)
	if err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}

	var parsed qobuzScrapedPlaylist
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}
	if err := browser.AssertTracksScraped(len(parsed.Tracks), "[Qobuz Browser]"); err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}

	tracks := make([]adapters.TrackInfo, 0, len(parsed.Tracks))
	for _, t := range parsed.Tracks {
		tracks = append(tracks, adapters.TrackInfo{Title: t.Title, Artist: t.Artist})
	}

	playlistID := "unknown"
	if m := qobuzPlaylistIDPattern.FindStringSubmatch(playlistURLOrID); m != nil {
		playlistID = m[1]
	}

	return adapters.PlaylistInfo{
		ID:         "qobuz-" + playlistID,
		Name:       parsed.Name,
		TrackCount: len(tracks),
	}, tracks, nil
}
