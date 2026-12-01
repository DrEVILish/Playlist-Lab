package jobs

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/drevilish/playlist-lab/internal/db"
)

func TestRunCacheCleanupPrunesStaleHistory(t *testing.T) {
	sqlDB, err := db.Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { sqlDB.Close() })

	u, err := db.CreateUser(sqlDB, "plex-jobs", "alice", "tok", "")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	oldSec := time.Now().AddDate(0, 0, -120).Unix()
	recentSec := time.Now().AddDate(0, 0, -5).Unix()
	sched, err := db.CreateSchedule(sqlDB, u.ID, 0, 0, "mix_generation", "daily", "2026-01-01", `{}`)
	if err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	if _, err := sqlDB.Exec(
		`INSERT INTO schedule_executions (schedule_id, user_id, status, started_at) VALUES (?, ?, 'success', ?), (?, ?, 'success', ?)`,
		sched.ID, u.ID, oldSec, sched.ID, u.ID, recentSec,
	); err != nil {
		t.Fatalf("seed schedule_executions: %v", err)
	}

	oldMs := time.Now().AddDate(0, 0, -30).UnixMilli()
	recentMs := time.Now().UnixMilli()
	if _, err := sqlDB.Exec(
		`INSERT INTO deemix_downloads (user_id, uuid, title, created_at) VALUES (?, 'old-dl', 'Old', ?), (?, 'new-dl', 'New', ?)`,
		u.ID, oldMs, u.ID, recentMs,
	); err != nil {
		t.Fatalf("seed deemix_downloads: %v", err)
	}

	if err := RunCacheCleanup(sqlDB); err != nil {
		t.Fatalf("RunCacheCleanup: %v", err)
	}

	var execCount, dlCount int
	if err := sqlDB.QueryRow("SELECT COUNT(*) FROM schedule_executions").Scan(&execCount); err != nil {
		t.Fatalf("count executions: %v", err)
	}
	if execCount != 1 {
		t.Fatalf("remaining schedule_executions = %d, want 1", execCount)
	}
	if err := sqlDB.QueryRow("SELECT COUNT(*) FROM deemix_downloads").Scan(&dlCount); err != nil {
		t.Fatalf("count deemix_downloads: %v", err)
	}
	if dlCount != 1 {
		t.Fatalf("remaining deemix_downloads = %d, want 1", dlCount)
	}
}
