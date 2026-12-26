package db

import (
	"database/sql"
	"fmt"
)

// columnSpec is one additive column that may be missing from a database file
// created before schema.sql included it. schema.sql's CREATE TABLE IF NOT
// EXISTS only helps a brand-new database; an existing production file needs
// these run explicitly.
type columnSpec struct {
	table  string
	column string
	ddl    string
}

var additiveColumns = []columnSpec{
	{"user_settings", "gemini_api_key", "ALTER TABLE user_settings ADD COLUMN gemini_api_key TEXT"},
	{"user_settings", "grok_api_key", "ALTER TABLE user_settings ADD COLUMN grok_api_key TEXT"},
	{"user_settings", "ai_provider", "ALTER TABLE user_settings ADD COLUMN ai_provider TEXT DEFAULT 'gemini'"},
	{"users", "spotify_access_token", "ALTER TABLE users ADD COLUMN spotify_access_token TEXT"},
	{"users", "spotify_refresh_token", "ALTER TABLE users ADD COLUMN spotify_refresh_token TEXT"},
	{"users", "spotify_token_expires_at", "ALTER TABLE users ADD COLUMN spotify_token_expires_at INTEGER"},
	{"users", "spotify_client_id", "ALTER TABLE users ADD COLUMN spotify_client_id TEXT"},
	{"users", "spotify_client_secret", "ALTER TABLE users ADD COLUMN spotify_client_secret TEXT"},
	{"cached_playlists", "cover_url", "ALTER TABLE cached_playlists ADD COLUMN cover_url TEXT"},
	{"users", "is_enabled", "ALTER TABLE users ADD COLUMN is_enabled INTEGER DEFAULT 1"},
	{"users", "access_managed", "ALTER TABLE users ADD COLUMN access_managed INTEGER NOT NULL DEFAULT 0"},
	{"oauth_connections", "expires_at", "ALTER TABLE oauth_connections ADD COLUMN expires_at INTEGER"},
	{"schedules", "created_at", "ALTER TABLE schedules ADD COLUMN created_at INTEGER"},
	{"schedules", "last_attempt", "ALTER TABLE schedules ADD COLUMN last_attempt INTEGER"},
	{"playlists", "server_client_id", "ALTER TABLE playlists ADD COLUMN server_client_id TEXT"},
	{"user_servers", "access_token", "ALTER TABLE user_servers ADD COLUMN access_token TEXT"},
	// Per-user UI preferences, following the same
	// scalar-column-vs-JSON-blob-column split already used above (ai_provider
	// is a plain scalar; mix_settings/matching_settings are JSON blobs) -
	// text_scale is a simple enum, editor_columns is structured.
	{"user_settings", "text_scale", "ALTER TABLE user_settings ADD COLUMN text_scale TEXT DEFAULT 'medium'"},
	{"user_settings", "editor_columns", "ALTER TABLE user_settings ADD COLUMN editor_columns TEXT"},
	// Lets Settings > Sessions list a user's active sessions
	// by an indexed column instead of scanning every row in the table and
	// JSON-decoding sess to find the ones that match.
	{"sessions", "user_id", "ALTER TABLE sessions ADD COLUMN user_id INTEGER"},
	// Collections page gate - Plex account ownership of the
	// server (not this app's own admin flag), set once at server-select time.
	{"user_servers", "is_owner", "ALTER TABLE user_servers ADD COLUMN is_owner INTEGER NOT NULL DEFAULT 0"},
	// Lets a schedule row target a collection refresh
	// alongside the existing playlist_id/mix_generation schedule types.
	{"schedules", "collection_id", "ALTER TABLE schedules ADD COLUMN collection_id INTEGER REFERENCES collections(id) ON DELETE CASCADE"},
	// Multi-server support - the one server music-only
	// features resolve to automatically (GetUserMusicServer) when a user
	// has linked more than one Plex server.
	{"user_servers", "is_default", "ALTER TABLE user_servers ADD COLUMN is_default INTEGER NOT NULL DEFAULT 0"},
	// Dynamic Collections (Kometa's "dynamic_collections" feature, see
	// internal/services/scheduler/dynamic_collections.go): a generated
	// collection's link back to the set that created it, plus a per-
	// collection Plex sort title override.
	{"collections", "sort_title", "ALTER TABLE collections ADD COLUMN sort_title TEXT"},
	{"collections", "dynamic_set_id", "ALTER TABLE collections ADD COLUMN dynamic_set_id INTEGER REFERENCES dynamic_collections(id) ON DELETE CASCADE"},
	{"collections", "dynamic_key", "ALTER TABLE collections ADD COLUMN dynamic_key TEXT"},
	// Settings > Appearance: an ftl-themes slug (see internal/db/ui_preferences.go's
	// GetTheme/SaveTheme), alongside the existing text_scale preference.
	{"user_settings", "theme", "ALTER TABLE user_settings ADD COLUMN theme TEXT"},
	// The theme's palette variant (data-variant) and, per theme slug, a
	// user-chosen tint colour (ftl-themes CONTRACT.md "Palette variants" /
	// "Theme tint") - see GetThemeVariant/GetThemeTints.
	{"user_settings", "theme_variant", "ALTER TABLE user_settings ADD COLUMN theme_variant TEXT"},
	{"user_settings", "theme_tints", "ALTER TABLE user_settings ADD COLUMN theme_tints TEXT"},
	{"manual_matches", "norm_key", "ALTER TABLE manual_matches ADD COLUMN norm_key TEXT NOT NULL DEFAULT ''"},
}

// runMigrations applies any additive columns missing from an existing
// database file. Idempotent: safe to run on every startup.
func runMigrations(sqlDB *sql.DB) error {
	for _, spec := range additiveColumns {
		has, err := hasColumn(sqlDB, spec.table, spec.column)
		if err != nil {
			return fmt.Errorf("checking %s.%s: %w", spec.table, spec.column, err)
		}
		if has {
			continue
		}
		if spec.table == "users" && spec.column == "access_managed" {
			if err := migrateManagedUserAccess(sqlDB, spec.ddl); err != nil {
				return fmt.Errorf("migrating user access: %w", err)
			}
			continue
		}
		if _, err := sqlDB.Exec(spec.ddl); err != nil {
			return fmt.Errorf("adding %s.%s: %w", spec.table, spec.column, err)
		}
	}
	// Backfill: every pre-existing user's one server row becomes their
	// default with zero manual steps. Matches nothing once every user has
	// exactly one is_default=1 row, so safe to run unconditionally on every
	// startup like the rest of this function.
	if _, err := sqlDB.Exec(`
		UPDATE user_servers SET is_default = 1
		WHERE id IN (
			SELECT MIN(id) FROM user_servers GROUP BY user_id HAVING SUM(is_default) = 0
		)
	`); err != nil {
		return fmt.Errorf("backfilling user_servers.is_default: %w", err)
	}
	// Backfill sessions.user_id for pre-migration sessions so OAuth state
	// checks, Settings > Sessions, and user deletion find them.
	if _, err := sqlDB.Exec(`
		UPDATE sessions
		SET user_id = CAST(json_extract(sess, '$.userId') AS INTEGER)
		WHERE user_id IS NULL AND json_extract(sess, '$.userId') IS NOT NULL
	`); err != nil {
		return fmt.Errorf("backfilling sessions.user_id: %w", err)
	}
	// Deduplicate any historical duplicate playlist_sources rows before
	// enforcing uniqueness at the schema level.
	if _, err := sqlDB.Exec(`
		DELETE FROM playlist_sources
		WHERE id NOT IN (
			SELECT MIN(id) FROM playlist_sources GROUP BY playlist_id, source, source_url
		)
	`); err != nil {
		return fmt.Errorf("deduplicating playlist_sources: %w", err)
	}
	if _, err := sqlDB.Exec(`
		CREATE UNIQUE INDEX IF NOT EXISTS idx_playlist_sources_unique
		ON playlist_sources(playlist_id, source, source_url)
	`); err != nil {
		return fmt.Errorf("creating playlist_sources unique index: %w", err)
	}
	// Deduplicate any duplicate playlist/collection schedules before enforcing
	// at most one schedule per playlist or collection.
	if _, err := sqlDB.Exec(`
		DELETE FROM schedules
		WHERE playlist_id IS NOT NULL
		  AND id NOT IN (
			SELECT MAX(id) FROM schedules WHERE playlist_id IS NOT NULL GROUP BY playlist_id
		)
	`); err != nil {
		return fmt.Errorf("deduplicating playlist schedules: %w", err)
	}
	if _, err := sqlDB.Exec(`
		DELETE FROM schedules
		WHERE collection_id IS NOT NULL
		  AND id NOT IN (
			SELECT MAX(id) FROM schedules WHERE collection_id IS NOT NULL GROUP BY collection_id
		)
	`); err != nil {
		return fmt.Errorf("deduplicating collection schedules: %w", err)
	}
	if _, err := sqlDB.Exec(`
		CREATE UNIQUE INDEX IF NOT EXISTS idx_schedules_unique_playlist
		ON schedules(playlist_id) WHERE playlist_id IS NOT NULL
	`); err != nil {
		return fmt.Errorf("creating unique playlist schedule index: %w", err)
	}
	if _, err := sqlDB.Exec(`
		CREATE UNIQUE INDEX IF NOT EXISTS idx_schedules_unique_collection
		ON schedules(collection_id) WHERE collection_id IS NOT NULL
	`); err != nil {
		return fmt.Errorf("creating unique collection schedule index: %w", err)
	}
	// Backfill/normalize manual_matches.norm_key in Go (Unicode-aware, matching
	// RecordManualMatches) and deduplicate before enforcing uniqueness.
	if err := migrateManualMatchNormKeys(sqlDB); err != nil {
		return err
	}
	return nil
}

func migrateManualMatchNormKeys(sqlDB *sql.DB) error {
	rows, err := sqlDB.Query(`SELECT id, title, artist, COALESCE(album, ''), norm_key FROM manual_matches`)
	if err != nil {
		return fmt.Errorf("scanning manual_matches for norm_key migration: %w", err)
	}
	type normUpdate struct {
		id  int64
		key string
	}
	var updates []normUpdate
	for rows.Next() {
		var id int64
		var title, artist, album, curKey string
		if err := rows.Scan(&id, &title, &artist, &album, &curKey); err != nil {
			rows.Close()
			return fmt.Errorf("scanning manual_matches row: %w", err)
		}
		want := manualMatchNormKey(title, artist, album)
		if curKey != want {
			updates = append(updates, normUpdate{id: id, key: want})
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("reading manual_matches rows: %w", err)
	}
	rows.Close()

	if len(updates) > 0 {
		tx, err := sqlDB.Begin()
		if err != nil {
			return fmt.Errorf("starting manual_matches migration tx: %w", err)
		}
		defer tx.Rollback()
		if _, err := tx.Exec(`DROP INDEX IF EXISTS idx_manual_matches_user_norm_key`); err != nil {
			return fmt.Errorf("dropping manual_matches unique index: %w", err)
		}
		stmt, err := tx.Prepare(`UPDATE manual_matches SET norm_key = ? WHERE id = ?`)
		if err != nil {
			return fmt.Errorf("preparing manual_matches norm_key update: %w", err)
		}
		for _, u := range updates {
			if _, err := stmt.Exec(u.key, u.id); err != nil {
				stmt.Close()
				return fmt.Errorf("updating manual_matches norm_key: %w", err)
			}
		}
		stmt.Close()
		if _, err := tx.Exec(`
			DELETE FROM manual_matches
			WHERE id NOT IN (
				SELECT MAX(id) FROM manual_matches GROUP BY user_id, norm_key
			)
		`); err != nil {
			return fmt.Errorf("deduplicating manual_matches: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("committing manual_matches migration: %w", err)
		}
	}

	if _, err := sqlDB.Exec(`
		CREATE UNIQUE INDEX IF NOT EXISTS idx_manual_matches_user_norm_key
		ON manual_matches(user_id, norm_key)
	`); err != nil {
		return fmt.Errorf("creating manual_matches unique index: %w", err)
	}
	return nil
}

func hasColumn(sqlDB *sql.DB, table, column string) (bool, error) {
	rows, err := sqlDB.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return false, err
	}
	defer rows.Close()

	for rows.Next() {
		var (
			cid        int
			name       string
			ctype      string
			notNull    int
			defaultVal sql.NullString
			pk         int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &defaultVal, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}
