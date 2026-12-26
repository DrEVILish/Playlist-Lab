package amazon

import (
	"context"
	"encoding/json"
	"regexp"
	"time"

	"github.com/drevilish/playlist-lab/internal/adapters"
	"github.com/drevilish/playlist-lab/internal/services/browser"
)

// Source reads a public Amazon Music playlist page. Amazon Music has no
// public read API, so reading a public playlist page requires a real
// rendered DOM, following the same browser-scrape pattern
// as apple.Source/tidal.Source.
type Source struct{}

func NewSource() *Source { return &Source{} }

func (s *Source) Meta() adapters.ServiceMeta {
	return adapters.ServiceMeta{ID: "amazon", Name: "Amazon Music"}
}

var amazonPlaylistIDPattern = regexp.MustCompile(`playlists/([A-Z0-9]+)`)

type amazonScrapedPlaylist struct {
	Name   string `json:"name"`
	Tracks []struct {
		Title  string `json:"title"`
		Artist string `json:"artist"`
	} `json:"tracks"`
}

// amazonScrapeJS runs in the rendered page and returns the playlist name
// and tracks.
const amazonScrapeJS = `(() => {
  const tracks = [];
  let playlistName = (document.querySelector('h1, [data-testid="playlistHeaderTitle"], .playlistHeaderTitle') || {}).textContent;
  playlistName = (playlistName || '').trim() || 'Amazon Music Playlist';

  document.querySelectorAll('[data-testid="tracklist-row"], .trackListRow, tr[class*="track"], music-image-row').forEach(row => {
    const titleEl = row.querySelector('[data-testid="track-title"], .trackTitle, td:nth-child(2), .col1 a, .col1');
    const artistEl = row.querySelector('[data-testid="track-artist"], .trackArtist, td:nth-child(3), .col2 a, .col2');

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
	err := browser.Scrape(ctx, "Amazon Music Browser", browser.DefaultTimeout, playlistURLOrID, []string{"amazon.com", "amazon.co.uk", "amazon.de", "amazon.fr", "amazon.ca", "amazon.com.au", "media-amazon.com", "ssl-images-amazon.com"},
		func(ctx context.Context, p *browser.Page) error {
			if err := p.WaitSelector(ctx, `[data-testid="tracklist-row"], .trackListRow, tr[class*="track"], music-image-row`, 20*time.Second); err != nil {
				return err
			}
			return p.Eval(ctx, amazonScrapeJS, &raw)
		},
	)
	if err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}

	var parsed amazonScrapedPlaylist
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}
	if err := browser.AssertTracksScraped(len(parsed.Tracks), "[Amazon Music Browser]"); err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}

	tracks := make([]adapters.TrackInfo, 0, len(parsed.Tracks))
	for _, t := range parsed.Tracks {
		tracks = append(tracks, adapters.TrackInfo{Title: t.Title, Artist: t.Artist})
	}

	playlistID := "unknown"
	if m := amazonPlaylistIDPattern.FindStringSubmatch(playlistURLOrID); m != nil {
		playlistID = m[1]
	}

	return adapters.PlaylistInfo{
		ID:         "amazon-" + playlistID,
		Name:       parsed.Name,
		TrackCount: len(tracks),
	}, tracks, nil
}
