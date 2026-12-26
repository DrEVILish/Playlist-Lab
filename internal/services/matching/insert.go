// insert.go holds InsertMatchedTrackIntoPlaylist and RememberMatches -
// shared by every caller that resolves a missing track to
// a real Plex track (the manual retry batch, deemix/Lidarr reconciliation,
// and manual rematch/replace-similar), so "add it to the playlist, moving
// it back to roughly where it was" behaves identically everywhere.
package matching

import (
	"database/sql"
	"log/slog"
	"strings"
	"sync"

	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/services/plex"
)

// PlaylistTarget is the subset of a user's server config
// InsertMatchedTrackIntoPlaylist needs to build Plex playlist/track URIs.
type PlaylistTarget struct {
	ServerClientID string
	LibraryID      string
}

var playlistInsertLocks sync.Map // playlistID (int64) -> *sync.Mutex

func lockPlaylistInsert(playlistID int64) func() {
	mu, _ := playlistInsertLocks.LoadOrStore(playlistID, &sync.Mutex{})
	m := mu.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}

// InsertMatchedTrackIntoPlaylist adds a resolved Plex track to the playlist
// a missing_tracks row belongs to (creating the Plex playlist first if it
// only exists as a pending-placeholder row),
// then clears the missing_tracks row. Returns false (not an error) on any
// failure (log-and-continue): the
// missing_tracks row is left alone so Retry/Rematch can still be used.
func InsertMatchedTrackIntoPlaylist(sqlDB *sql.DB, client *plex.Client, target PlaylistTarget, track db.MissingTrack, plexRatingKey string) bool {
	defer lockPlaylistInsert(track.PlaylistID)()

	playlist, err := db.GetPlaylistByID(sqlDB, track.PlaylistID)
	if err != nil || playlist == nil || playlist.UserID != track.UserID {
		slog.Warn("[Matching] Playlist not found for missing track", "playlistId", track.PlaylistID)
		return false
	}
	if playlist.ServerClientID.Valid && playlist.ServerClientID.String != target.ServerClientID {
		slog.Warn("[Matching] Missing track belongs to a playlist on a different Plex server", "playlistId", track.PlaylistID)
		return false
	}

	trackURI := "server://" + target.ServerClientID + "/com.plexapp.plugins.library/library/metadata/" + plexRatingKey
	libraryURI := "server://" + target.ServerClientID + "/com.plexapp.plugins.library/library/sections/" + target.LibraryID

	plexPlaylistID := playlist.PlexPlaylistID
	if strings.HasPrefix(plexPlaylistID, "pending-") {
		newPlaylist, err := client.CreatePlaylist(playlist.Name, libraryURI, []string{trackURI})
		if err != nil {
			slog.Error("[Matching] Failed to create Plex playlist for missing track", "error", err, "trackId", track.ID)
			return false
		}
		if err := db.UpdatePlaylistPlexID(sqlDB, playlist.ID, newPlaylist.RatingKey); err != nil {
			slog.Error("[Matching] Failed to persist new Plex playlist id", "error", err, "trackId", track.ID)
			return false
		}
	} else {
		if err := client.AddToPlaylist(plexPlaylistID, []string{trackURI}); err != nil {
			if !strings.Contains(err.Error(), "not found") && !strings.Contains(err.Error(), "404") {
				slog.Error("[Matching] Failed to add matched track to playlist", "error", err, "trackId", track.ID, "playlistId", playlist.ID)
				return false
			}
			slog.Warn("[Matching] Plex playlist not found, creating new one", "playlistId", playlist.ID, "plexPlaylistId", plexPlaylistID)
			newPlaylist, err := client.CreatePlaylist(playlist.Name, libraryURI, []string{trackURI})
			if err != nil {
				slog.Error("[Matching] Failed to recreate Plex playlist for missing track", "error", err, "trackId", track.ID)
				return false
			}
			if err := db.UpdatePlaylistPlexID(sqlDB, playlist.ID, newPlaylist.RatingKey); err != nil {
				slog.Error("[Matching] Failed to persist recreated Plex playlist id", "error", err, "trackId", track.ID)
				return false
			}
		}
	}

	if err := db.RemoveMissingTrack(sqlDB, track.ID); err != nil {
		slog.Error("[Matching] Failed to clear resolved missing track", "error", err, "trackId", track.ID)
		return false
	}
	return true
}

// RememberMatches records the certain matches from a matching run (same title
// and artist, no version penalty) as manual matches, so a repeated
// retry/import of the same source track reuses the resolved Plex track instead
// of re-running the fuzzy search. Guesses are searched again every time, so a
// better copy added later still wins. Batched into one RecordManualMatches call
// (one transaction) rather than one RecordManualMatch call per track - a
// large playlist otherwise meant one BEGIN/COMMIT round trip per track.
func RememberMatches(sqlDB *sql.DB, userID int64, matches []MatchedTrack) {
	var inputs []db.ManualMatchInput
	for _, m := range matches {
		if m.Matched && m.PlexRatingKey != "" && m.Score >= 100 &&
			normalizeForComparison(m.Title) == normalizeForComparison(m.PlexTitle) &&
			normalizeForComparison(m.Artist) == normalizeForComparison(m.PlexArtist) {
			inputs = append(inputs, db.ManualMatchInput{Title: m.Title, Artist: m.Artist, Album: m.Album, PlexRatingKey: m.PlexRatingKey})
		}
	}
	if err := db.RecordManualMatches(sqlDB, userID, inputs); err != nil {
		slog.Warn("[Matching] Failed to remember matches", "error", err, "count", len(inputs))
	}
}
