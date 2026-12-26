package matching

import (
	"database/sql"
	"log/slog"
	"time"

	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/logging"
	"github.com/drevilish/playlist-lab/internal/services/notifications"
	"github.com/drevilish/playlist-lab/internal/services/plex"
)

// ReconcileTarget is what's needed to resolve a download back to the
// missing_tracks row it was fetched for, and the Plex library to look in.
type ReconcileTarget struct {
	MissingTrackID int64
	ServerURL      string
	PlexToken      string
	LibraryID      string
	ServerClientID string
}

// ReconcileOptions configures polling Plex until a newly downloaded/grabbed
// missing track appears and can be inserted back into its playlist.
type ReconcileOptions struct {
	ReconcileTarget
	UserID         int64
	NotificationID string

	LogPrefix       string
	MaxAttempts     int           // 0 means 10
	PollInterval    time.Duration // 0 means 30s
	WaitingDetail   func(attempt, max int) string
	AlreadyDetail   string
	MatchedDetail   string
	ExhaustedDetail string
	ExhaustedStatus notifications.Status
	WaitingProgress *int
	// File, when set, is the downloaded file. If it is in Plex but its tags
	// don't pass the match gate, it is still the track that was asked for:
	// it is inserted and remembered so later refreshes don't miss it again.
	File *DownloadedFile
}

// DownloadedFile is a finished download: its path relative to the download
// folder (matched as a suffix of the Plex file path) and its tagged title.
type DownloadedFile struct {
	RelPath string
	Title   string
}

// ReconcileMissingTrack polls Plex up to opts.MaxAttempts times for
// opts.MissingTrackID, inserting it into its playlist as soon as it matches.
func ReconcileMissingTrack(sqlDB *sql.DB, notif *notifications.Store, opts ReconcileOptions) {
	// shortcut: fixed attempts, since neither download/import timing nor Plex's scan interval is known here.
	if opts.MaxAttempts == 0 {
		opts.MaxAttempts = 10
	}
	if opts.PollInterval == 0 {
		opts.PollInterval = 30 * time.Second
	}
	for attempt := 1; attempt <= opts.MaxAttempts; attempt++ {
		// Create a fresh Plex client per attempt so plex.Client's 5-minute
		// artist/search cache from attempt 1 doesn't hide newly scanned tracks.
		client := plex.NewClient(opts.ServerURL, opts.PlexToken, "", "Playlist Lab")
		tracks, err := db.GetUserMissingTracks(sqlDB, opts.UserID)
		if err != nil {
			logging.Check(err)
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

		settingsJSON := logging.Value(db.GetMatchingSettingsJSON(sqlDB, opts.UserID))
		settings := SettingsFromJSON(settingsJSON)
		matched, err := MatchPlaylist(
			[]Track{{Title: track.Title, Artist: track.Artist, Album: track.Album.String}},
			client, opts.LibraryID, settings, nil, nil, nil,
		)
		if err != nil {
			slog.Warn(opts.LogPrefix+" Reconciliation attempt failed, retrying", "error", err, "missingTrackId", opts.MissingTrackID, "attempt", attempt)
			continue
		}
		ratingKey := ""
		if len(matched) > 0 && matched[0].Matched {
			ratingKey = matched[0].PlexRatingKey
		} else if opts.File != nil {
			if found, ferr := client.FindTrackByFile(opts.LibraryID, opts.File.Title, opts.File.RelPath); ferr != nil {
				slog.Warn(opts.LogPrefix+" Lookup by downloaded file failed", "error", ferr, "missingTrackId", opts.MissingTrackID)
			} else if found != nil {
				ratingKey = found.RatingKey
				slog.Info(opts.LogPrefix+" Matched download by file path", "missingTrackId", opts.MissingTrackID, "ratingKey", ratingKey, "file", opts.File.RelPath)
				if err := db.RecordManualMatches(sqlDB, opts.UserID, []db.ManualMatchInput{{Title: track.Title, Artist: track.Artist, Album: track.Album.String, PlexRatingKey: ratingKey}}); err != nil {
					slog.Warn(opts.LogPrefix+" Failed to remember file-path match", "error", err, "missingTrackId", opts.MissingTrackID)
				}
			}
		}
		if ratingKey != "" {
			target := PlaylistTarget{ServerClientID: opts.ServerClientID, LibraryID: opts.LibraryID}
			if InsertMatchedTrackIntoPlaylist(sqlDB, client, target, *track, ratingKey) {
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
