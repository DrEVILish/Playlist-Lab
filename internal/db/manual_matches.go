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

	type matchKey struct{ title, artist, album string }
	type existingMatch struct {
		id        int64
		ratingKey string
	}
	norm := func(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

	existing := make(map[matchKey]existingMatch)
	rows, err := tx.Query(
		`SELECT id, title, artist, COALESCE(album, ''), plex_rating_key
		 FROM manual_matches WHERE user_id = ?`,
		userID,
	)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		var title, artist, album, ratingKey string
		if err := rows.Scan(&id, &title, &artist, &album, &ratingKey); err != nil {
			rows.Close()
			return err
		}
		existing[matchKey{title: norm(title), artist: norm(artist), album: norm(album)}] = existingMatch{
			id:        id,
			ratingKey: ratingKey,
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	now := time.Now().Unix()
	for _, m := range matches {
		k := matchKey{title: norm(m.Title), artist: norm(m.Artist), album: norm(m.Album)}
		if rec, ok := existing[k]; ok {
			if rec.ratingKey == m.PlexRatingKey {
				continue
			}
			if _, err := tx.Exec("UPDATE manual_matches SET plex_rating_key = ?, updated_at = ? WHERE id = ?", m.PlexRatingKey, now, rec.id); err != nil {
				return err
			}
			existing[k] = existingMatch{id: rec.id, ratingKey: m.PlexRatingKey}
			continue
		}
		res, err := tx.Exec(
			`INSERT INTO manual_matches (user_id, title, artist, album, plex_rating_key, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			userID, m.Title, m.Artist, nullIfEmpty(m.Album), m.PlexRatingKey, now, now,
		)
		if err != nil {
			return err
		}
		if id, err := res.LastInsertId(); err == nil {
			existing[k] = existingMatch{id: id, ratingKey: m.PlexRatingKey}
		}
	}
	return tx.Commit()
}
