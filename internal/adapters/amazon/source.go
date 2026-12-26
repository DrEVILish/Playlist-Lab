package amazon

import (
	"context"
	"regexp"

	"github.com/drevilish/playlist-lab/internal/adapters"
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

var amazonPlaylistIDPattern = regexp.MustCompile(`(?i)playlists/([A-Z0-9]+)`)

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
	return adapters.ScrapePlaylist(
		ctx,
		"Amazon Music Browser",
		playlistURLOrID,
		[]string{"amazon.com", "amazon.co.uk", "amazon.de", "amazon.fr", "amazon.ca", "amazon.com.au", "media-amazon.com", "ssl-images-amazon.com"},
		`[data-testid="tracklist-row"], .trackListRow, tr[class*="track"], music-image-row`,
		amazonScrapeJS,
		"amazon-",
		amazonPlaylistIDPattern,
	)
}
