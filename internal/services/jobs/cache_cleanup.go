package jobs

import (
	"database/sql"
	"log/slog"

	"github.com/drevilish/playlist-lab/internal/db"
)

const (
	cacheMaxAgeDays              = 7
	scheduleExecutionsMaxAgeDays = 90
	deemixDownloadsMaxAgeDays    = 7
	musicBrainzCacheMaxAgeDays   = 90
)

// RunCacheCleanup ports cache-cleanup-job.ts: removes stale
// cached_playlists rows, old schedule execution history, stale
// deemix_downloads rows, and old musicbrainz_cache rows. SQLite's WAL mode
// doesn't need frequent vacuuming, so (matching the Node job) no VACUUM runs.
func RunCacheCleanup(sqlDB *sql.DB) error {
	slog.Info("starting cache cleanup job")
	deleted, err := db.DeleteOldCache(sqlDB, cacheMaxAgeDays)
	if err != nil {
		return err
	}
	execDeleted, err := db.DeleteOldScheduleExecutions(sqlDB, scheduleExecutionsMaxAgeDays)
	if err != nil {
		slog.Warn("failed to prune old schedule executions", "error", err)
	}
	dlDeleted, err := db.DeleteOldDeemixDownloads(sqlDB, deemixDownloadsMaxAgeDays)
	if err != nil {
		slog.Warn("failed to prune old deemix downloads", "error", err)
	}
	mbDeleted, err := db.DeleteOldMusicBrainzCache(sqlDB, musicBrainzCacheMaxAgeDays)
	if err != nil {
		slog.Warn("failed to prune old MusicBrainz cache", "error", err)
	}
	slog.Info("cache cleanup job completed",
		"deletedCache", deleted,
		"deletedScheduleExecutions", execDeleted,
		"deletedDeemixDownloads", dlDeleted,
		"deletedMusicBrainzCache", mbDeleted,
	)
	return nil
}
