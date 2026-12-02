package matching

import (
	"database/sql"
	"log/slog"
	"time"

	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/services/notifications"
	"github.com/drevilish/playlist-lab/internal/services/plex"
)

// ReconcileOptions configures polling Plex until a newly downloaded/grabbed
// missing track appears and can be inserted back into its playlist.
type ReconcileOptions struct {
	UserID         int64
	NotificationID string
	MissingTrackID int64
	ServerURL      string
	PlexToken      string
	LibraryID      string
	ServerClientID string

	LogPrefix       string
	MaxAttempts     int
	PollInterval    time.Duration
	WaitingDetail   func(attempt, max int) string
	AlreadyDetail   string
	MatchedDetail   string
	ExhaustedDetail string
	ExhaustedStatus notifications.Status
	WaitingProgress *int
}

// ReconcileMissingTrack polls Plex up to opts.MaxAttempts times for
// opts.MissingTrackID, inserting it into its playlist as soon as it matches.
func ReconcileMissingTrack(sqlDB *sql.DB, notif *notifications.Store, opts ReconcileOptions) {
	for attempt := 1; attempt <= opts.MaxAttempts; attempt++ {
		// Create a fresh Plex client per attempt so plex.Client's 5-minute
		// artist/search cache from attempt 1 doesn't hide newly scanned tracks.
		client := plex.NewClient(opts.ServerURL, opts.PlexToken, "", "Playlist Lab")
		tracks, err := db.GetUserMissingTracks(sqlDB, opts.UserID)
		if err != nil {
			time.Sleep(opts.PollInterval)
			continue
		}
		var track *db.MissingTrack
		for i := range tracks {
			if tracks[i].ID == opts.MissingTrackID {
				track = &tracks[i]
				break
			}
		}
		if track == nil {
			status, detail, progress := notifications.StatusSuccess, opts.AlreadyDetail, 100
			notif.Update(opts.UserID, opts.NotificationID, notifications.Patch{Status: &status, Progress: &progress, Detail: &detail})
			return
		}

		detail := opts.WaitingDetail(attempt, opts.MaxAttempts)
		notif.Update(opts.UserID, opts.NotificationID, notifications.Patch{Progress: opts.WaitingProgress, Detail: &detail})

		time.Sleep(opts.PollInterval)

		settingsJSON, _ := db.GetMatchingSettingsJSON(sqlDB, opts.UserID)
		settings := SettingsFromJSON(settingsJSON)
		matched, err := MatchPlaylist(
			[]Track{{Title: track.Title, Artist: track.Artist, Album: track.Album.String}},
			client, opts.LibraryID, settings, nil, nil, nil,
		)
		if err != nil {
			slog.Warn(opts.LogPrefix+" Reconciliation attempt failed, retrying", "error", err, "missingTrackId", opts.MissingTrackID, "attempt", attempt)
			continue
		}
		if len(matched) > 0 && matched[0].Matched && matched[0].PlexRatingKey != "" {
			target := PlaylistTarget{ServerClientID: opts.ServerClientID, LibraryID: opts.LibraryID}
			if InsertMatchedTrackIntoPlaylist(sqlDB, client, target, *track, matched[0].PlexRatingKey) {
				status, detail, progress := notifications.StatusSuccess, opts.MatchedDetail, 100
				notif.Update(opts.UserID, opts.NotificationID, notifications.Patch{Status: &status, Progress: &progress, Detail: &detail})
				return
			}
		}
	}

	status := opts.ExhaustedStatus
	if status == "" {
		status = notifications.StatusSuccess
	}
	detail, progress := opts.ExhaustedDetail, 100
	notif.Update(opts.UserID, opts.NotificationID, notifications.Patch{Status: &status, Progress: &progress, Detail: &detail})
}
