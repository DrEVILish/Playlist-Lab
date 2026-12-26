package db

import (
	"database/sql"
	"testing"
)

// TestOpenIdempotent checks that running the migration/init path twice
// against the same database file is safe - no error, no duplicate-column
// failures.
func TestOpenIdempotent(t *testing.T) {
	dbPath := t.TempDir() + "/test.db"

	sqlDB1, err := Open(dbPath)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	if _, err := CreateUser(sqlDB1, "plex1", "user1", "tok1", ""); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	sqlDB1.Close()

	// Re-open the same file - schema.sql's CREATE TABLE IF NOT EXISTS and
	// runMigrations' hasColumn checks must both tolerate an already-migrated DB.
	sqlDB2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("second Open (should be idempotent): %v", err)
	}
	defer sqlDB2.Close()

	count, err := GetUserCount(sqlDB2)
	if err != nil {
		t.Fatalf("GetUserCount: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected data to survive re-open, got %d users", count)
	}

	// Also directly call runMigrations twice in a row on the live handle.
	if err := runMigrations(sqlDB2); err != nil {
		t.Fatalf("runMigrations first extra call: %v", err)
	}
	if err := runMigrations(sqlDB2); err != nil {
		t.Fatalf("runMigrations second extra call: %v", err)
	}
}

func TestHasColumn(t *testing.T) {
	sqlDB := newTestDB(t)

	has, err := hasColumn(sqlDB, "users", "plex_user_id")
	if err != nil {
		t.Fatalf("hasColumn: %v", err)
	}
	if !has {
		t.Fatal("expected users.plex_user_id to exist")
	}

	has, err = hasColumn(sqlDB, "users", "no_such_column")
	if err != nil {
		t.Fatalf("hasColumn: %v", err)
	}
	if has {
		t.Fatal("expected users.no_such_column to not exist")
	}
}

func TestOpenReadsSchedulesCreatedBeforeTimestampMigration(t *testing.T) {
	path := t.TempDir() + "/legacy.db"
	oldDB, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	user, err := CreateUser(oldDB, "test-plex-user", "Test", "test-token", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := oldDB.Exec("ALTER TABLE schedules DROP COLUMN created_at"); err != nil {
		t.Fatal(err)
	}
	if _, err := oldDB.Exec("INSERT INTO schedules (user_id,schedule_type,frequency,start_date) VALUES (?,'mix_generation','daily','2026-01-01')", user.ID); err != nil {
		t.Fatal(err)
	}
	if err := oldDB.Close(); err != nil {
		t.Fatal(err)
	}
	migratedDB, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer migratedDB.Close()
	if rows, err := GetDueSchedules(migratedDB); err != nil || len(rows) != 1 {
		t.Fatalf("due schedules = %v, %v", rows, err)
	}
	if rows, err := GetAllSchedules(migratedDB); err != nil || len(rows) != 1 {
		t.Fatalf("admin schedules = %v, %v", rows, err)
	}
}

// Indexes on migration-added columns must be created after runMigrations,
// or schema.sql fails on a database whose tables predate those columns.
func TestOpenIndexesColumnsAddedByMigrations(t *testing.T) {
	path := t.TempDir() + "/legacy.db"
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`
		CREATE TABLE collections (id INTEGER PRIMARY KEY, user_id INTEGER NOT NULL, server_id INTEGER NOT NULL);
		CREATE TABLE schedules (id INTEGER PRIMARY KEY, user_id INTEGER NOT NULL, playlist_id INTEGER,
			schedule_type TEXT NOT NULL, frequency TEXT NOT NULL, start_date TEXT NOT NULL, last_run INTEGER);
	`); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	sqlDB, err := Open(path)
	if err != nil {
		t.Fatalf("Open legacy database: %v", err)
	}
	defer sqlDB.Close()
	for _, name := range []string{"idx_collections_dynamic_set_id", "idx_schedules_collection_id"} {
		var n int
		if err := sqlDB.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?", name).Scan(&n); err != nil || n != 1 {
			t.Fatalf("index %s: count=%d err=%v", name, n, err)
		}
	}
}

func TestOpenDeduplicatesLegacySchedulesAndMigratesUserAccess(t *testing.T) {
	path := t.TempDir() + "/legacy_sched.db"
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`
		CREATE TABLE users (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			plex_user_id TEXT UNIQUE NOT NULL,
			plex_username TEXT NOT NULL,
			plex_token TEXT NOT NULL,
			plex_thumb TEXT,
			created_at INTEGER NOT NULL,
			last_login INTEGER NOT NULL,
			is_enabled INTEGER DEFAULT 1
		);
		INSERT INTO users (plex_user_id, plex_username, plex_token, created_at, last_login, is_enabled)
		VALUES ('u1', 'disabled-legacy', 'tok', 1, 1, 0), ('u2', 'enabled-legacy', 'tok', 1, 1, 1);
		CREATE TABLE playlists (
			id INTEGER PRIMARY KEY AUTOINCREMENT, user_id INTEGER NOT NULL, plex_playlist_id TEXT NOT NULL,
			name TEXT NOT NULL, source TEXT NOT NULL, source_url TEXT, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL
		);
		INSERT INTO playlists (user_id, plex_playlist_id, name, source, created_at, updated_at) VALUES (2, 'px1', 'List', 'spotify', 1, 1);
		CREATE TABLE schedules (
			id INTEGER PRIMARY KEY AUTOINCREMENT, user_id INTEGER NOT NULL, playlist_id INTEGER,
			schedule_type TEXT NOT NULL, frequency TEXT NOT NULL, start_date TEXT NOT NULL, last_run INTEGER
		);
		INSERT INTO schedules (user_id, playlist_id, schedule_type, frequency, start_date)
		VALUES (2, 1, 'playlist_refresh', 'daily', '2026-01-01'), (2, 1, 'playlist_refresh', 'weekly', '2026-01-02');
	`); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	sqlDB, err := Open(path)
	if err != nil {
		t.Fatalf("Open legacy db: %v", err)
	}
	defer sqlDB.Close()

	disabled, err := GetUserByPlexID(sqlDB, "u1")
	if err != nil || disabled.IsEnabled || !disabled.AccessManaged {
		t.Fatalf("legacy disabled user = %+v, %v, want IsEnabled=false AccessManaged=true", disabled, err)
	}
	var count int
	if err := sqlDB.QueryRow("SELECT COUNT(*) FROM schedules WHERE playlist_id = 1").Scan(&count); err != nil || count != 1 {
		t.Fatalf("deduplicated schedule count = %d (err=%v), want 1", count, err)
	}
}
