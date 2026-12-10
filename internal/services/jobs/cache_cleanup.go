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

// RunCacheCleanup removes stale
// cached_playlists rows, old schedule execution history, stale
// deemix_downloads rows, and old musicbrainz_cache rows, then runs SQLite
// maintenance (db.Maintain: ANALYZE via PRAGMA optimize, WAL truncate, and a
// VACUUM only when the prunes left the file mostly free pages).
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
	vacuumed, err := db.Maintain(sqlDB)
	if err != nil {
		slog.Warn("SQLite maintenance failed", "error", err)
	}
	slog.Info("cache cleanup job completed",
		"vacuumed", vacuumed,
		"deletedCache", deleted,
		"deletedScheduleExecutions", execDeleted,
		"deletedDeemixDownloads", dlDeleted,
		"deletedMusicBrainzCache", mbDeleted,
	)
	return nil
}
