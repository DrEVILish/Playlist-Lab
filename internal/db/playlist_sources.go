package db

import (
	"database/sql"
	"strings"
	"time"
)

// PlaylistSource is one independent external source attached to a merged
// playlist (playlist_sources table). On refresh, each source is fetched
// through its own adapter and aggregated into the single Plex playlist.
type PlaylistSource struct {
	ID         int64
	PlaylistID int64
	Source     string
	SourceURL  string
	Name       string
	Position   int
	CreatedAt  int64
}

// SourceHandAdded marks a playlist holding tracks no source provides. A
// refresh of such a playlist only ever adds tracks.
const SourceHandAdded = "hand-added"

func HandAddedSource() PlaylistSource {
	return PlaylistSource{Source: SourceHandAdded, SourceURL: "hand-added", Name: "Tracks without a source"}
}

func GetPlaylistSources(sqlDB *sql.DB, playlistID int64) ([]PlaylistSource, error) {
	rows, err := sqlDB.Query(
		`SELECT id, playlist_id, source, source_url, name, position, created_at
		 FROM playlist_sources WHERE playlist_id = ? ORDER BY position ASC, id ASC`,
		playlistID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PlaylistSource
	for rows.Next() {
		var s PlaylistSource
		if err := rows.Scan(&s.ID, &s.PlaylistID, &s.Source, &s.SourceURL, &s.Name, &s.Position, &s.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// GetPlaylistSourcesByPlaylistIDs loads all constituent sources for the given
// playlist IDs in one query so the home page avoids N+1 lookups.
func GetPlaylistSourcesByPlaylistIDs(sqlDB *sql.DB, playlistIDs []int64) (map[int64][]PlaylistSource, error) {
	out := make(map[int64][]PlaylistSource)
	if len(playlistIDs) == 0 {
		return out, nil
	}
	placeholders := make([]string, len(playlistIDs))
	args := make([]any, len(playlistIDs))
	for i, id := range playlistIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	rows, err := sqlDB.Query(
		`SELECT id, playlist_id, source, source_url, name, position, created_at
		 FROM playlist_sources WHERE playlist_id IN (`+strings.Join(placeholders, ",")+`)
		 ORDER BY playlist_id ASC, position ASC, id ASC`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var s PlaylistSource
		if err := rows.Scan(&s.ID, &s.PlaylistID, &s.Source, &s.SourceURL, &s.Name, &s.Position, &s.CreatedAt); err != nil {
			return nil, err
		}
		out[s.PlaylistID] = append(out[s.PlaylistID], s)
	}
	return out, rows.Err()
}

// ReplacePlaylistSources atomically replaces all constituent sources for a
// playlist, deduplicating identical (source, source_url) pairs in order.
func ReplacePlaylistSources(sqlDB *sql.DB, playlistID int64, sources []PlaylistSource) error {
	tx, err := sqlDB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec("DELETE FROM playlist_sources WHERE playlist_id = ?", playlistID); err != nil {
		return err
	}
	now := time.Now().Unix()
	seen := make(map[string]bool, len(sources))
	pos := 0
	for _, s := range sources {
		src := strings.TrimSpace(s.Source)
		u := strings.TrimSpace(s.SourceURL)
		if src == "" || u == "" {
			continue
		}
		key := src + "\x00" + u
		if seen[key] {
			continue
		}
		seen[key] = true
		if _, err := tx.Exec(
			`INSERT INTO playlist_sources (playlist_id, source, source_url, name, position, created_at)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			playlistID, src, u, strings.TrimSpace(s.Name), pos, now,
		); err != nil {
			return err
		}
		pos++
	}
	return tx.Commit()
}

func AddPlaylistSource(sqlDB *sql.DB, playlistID int64, source, sourceURL, name string) (*PlaylistSource, error) {
	src := strings.TrimSpace(source)
	u := strings.TrimSpace(sourceURL)
	if src == "" || u == "" {
		return nil, sql.ErrNoRows
	}
	tx, err := sqlDB.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var existing PlaylistSource
	err = tx.QueryRow(
		`SELECT id, playlist_id, source, source_url, name, position, created_at
		 FROM playlist_sources WHERE playlist_id = ? AND source = ? AND source_url = ? LIMIT 1`,
		playlistID, src, u,
	).Scan(&existing.ID, &existing.PlaylistID, &existing.Source, &existing.SourceURL, &existing.Name, &existing.Position, &existing.CreatedAt)
	if err == nil {
		return &existing, nil
	}
	if err != sql.ErrNoRows {
		return nil, err
	}
	var maxPos int
	if err := tx.QueryRow("SELECT COALESCE(MAX(position), -1) FROM playlist_sources WHERE playlist_id = ?", playlistID).Scan(&maxPos); err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	trimmedName := strings.TrimSpace(name)
	res, err := tx.Exec(
		`INSERT INTO playlist_sources (playlist_id, source, source_url, name, position, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		playlistID, src, u, trimmedName, maxPos+1, now,
	)
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &PlaylistSource{
		ID: id, PlaylistID: playlistID,
		Source: src, SourceURL: u,
		Name: trimmedName, Position: maxPos + 1, CreatedAt: now,
	}, nil
}

func DeletePlaylistSource(sqlDB *sql.DB, playlistID, sourceID int64) error {
	_, err := sqlDB.Exec("DELETE FROM playlist_sources WHERE playlist_id = ? AND id = ?", playlistID, sourceID)
	return err
}
