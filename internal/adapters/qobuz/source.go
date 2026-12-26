package qobuz

import (
	"context"
	"regexp"

	"github.com/drevilish/playlist-lab/internal/adapters"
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
	return adapters.ScrapePlaylist(
		ctx,
		"Qobuz Browser",
		playlistURLOrID,
		[]string{"qobuz.com", "qobuz-cdn.com"},
		`.track-row, [class*="TrackRow"], tr[class*="track"], .track__item`,
		qobuzScrapeJS,
		"qobuz-",
		qobuzPlaylistIDPattern,
	)
}
