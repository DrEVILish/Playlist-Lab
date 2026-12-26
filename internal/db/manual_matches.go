package db

import (
	"database/sql"
	"strings"
	"time"
)

type ManualMatch struct {
	Title         string
	Artist        string
	Album         sql.NullString
	PlexRatingKey string
}

func GetUserManualMatches(sqlDB *sql.DB, userID int64) ([]ManualMatch, error) {
	rows, err := sqlDB.Query("SELECT title, artist, album, plex_rating_key FROM manual_matches WHERE user_id = ?", userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ManualMatch
	for rows.Next() {
		var m ManualMatch
		if err := rows.Scan(&m.Title, &m.Artist, &m.Album, &m.PlexRatingKey); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// RecordManualMatch remembers a user's explicit "use this Plex track"
// choice for one source track - see RecordManualMatches.
func RecordManualMatch(sqlDB *sql.DB, userID int64, title, artist, album, plexRatingKey string) error {
	return RecordManualMatches(sqlDB, userID, []ManualMatchInput{{Title: title, Artist: artist, Album: album, PlexRatingKey: plexRatingKey}})
}

// ManualMatchInput is one row for RecordManualMatches.
type ManualMatchInput struct {
	Title, Artist, Album, PlexRatingKey string
}

func manualMatchNormKey(title, artist, album string) string {
	norm := func(s string) string { return strings.ToLower(strings.TrimSpace(s)) }
	return norm(title) + "\x00" + norm(artist) + "\x00" + norm(album)
}

// RecordManualMatches is RecordManualMatch batched into a single
// transaction - matching.RememberMatches calls this once per matching run
// instead of calling RecordManualMatch once per track, so remembering a
// large playlist's worth of matches does one BEGIN/COMMIT (one fsync)
// instead of one per track.
func RecordManualMatches(sqlDB *sql.DB, userID int64, matches []ManualMatchInput) error {
	if len(matches) == 0 {
		return nil
	}
	tx, err := sqlDB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmt, err := tx.Prepare(`
		INSERT INTO manual_matches (user_id, title, artist, album, plex_rating_key, created_at, updated_at, norm_key)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_id, norm_key) DO UPDATE SET
			plex_rating_key = excluded.plex_rating_key,
			updated_at = excluded.updated_at
		WHERE manual_matches.plex_rating_key != excluded.plex_rating_key
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	now := time.Now().Unix()
	for _, m := range matches {
		normKey := manualMatchNormKey(m.Title, m.Artist, m.Album)
		if _, err := stmt.Exec(userID, m.Title, m.Artist, nullIfEmpty(m.Album), m.PlexRatingKey, now, now, normKey); err != nil {
			return err
		}
	}
	return tx.Commit()
}
