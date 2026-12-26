package db

import (
	"database/sql"
	"strings"
	"time"
)

// LidarrRequest tracks a missing track sent to Lidarr so an import webhook or
// the 24-hour background fallback can reconcile it into its Plex playlist even
// across slow downloads or server restarts.
type LidarrRequest struct {
	ID             int64
	UserID         int64
	MissingTrackID int64
	ArtistID       int
	AlbumID        int
	ArtistName     string
	AlbumTitle     string
	TrackTitle     string
	CreatedAt      int64
}

func UpsertLidarrRequest(sqlDB *sql.DB, req LidarrRequest) error {
	now := time.Now().UnixMilli()
	if req.CreatedAt != 0 {
		now = req.CreatedAt
	}
	_, err := sqlDB.Exec(
		`INSERT INTO lidarr_requests (user_id, missing_track_id, artist_id, album_id, artist_name, album_title, track_title, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(missing_track_id) DO UPDATE SET
		   user_id = excluded.user_id,
		   artist_id = excluded.artist_id,
		   album_id = excluded.album_id,
		   artist_name = excluded.artist_name,
		   album_title = excluded.album_title,
		   track_title = excluded.track_title,
		   created_at = excluded.created_at`,
		req.UserID, req.MissingTrackID, req.ArtistID, req.AlbumID,
		req.ArtistName, req.AlbumTitle, req.TrackTitle, now,
	)
	return err
}

func DeleteLidarrRequestByMissingTrack(sqlDB *sql.DB, missingTrackID int64) error {
	_, err := sqlDB.Exec("DELETE FROM lidarr_requests WHERE missing_track_id = ?", missingTrackID)
	return err
}

func GetActiveLidarrRequests(sqlDB *sql.DB, maxAge time.Duration) ([]LidarrRequest, error) {
	cutoff := time.Now().Add(-maxAge).UnixMilli()
	return queryLidarrRequests(sqlDB,
		`SELECT id, user_id, missing_track_id, artist_id, album_id, artist_name, album_title, track_title, created_at
		 FROM lidarr_requests WHERE created_at >= ? ORDER BY created_at ASC`,
		cutoff,
	)
}

// FindMatchingLidarrRequests returns pending requests that match an imported
// Lidarr album/artist. When albumID is provided, artist-level fallbacks only
// match requests that were not pinned to a different album (album_id = 0).
func FindMatchingLidarrRequests(sqlDB *sql.DB, artistID, albumID int, artistName string) ([]LidarrRequest, error) {
	var artistClauses []string
	var artistArgs []any
	if artistID > 0 {
		artistClauses = append(artistClauses, "artist_id = ?")
		artistArgs = append(artistArgs, artistID)
	}
	if trimmed := strings.TrimSpace(artistName); trimmed != "" {
		artistClauses = append(artistClauses, "LOWER(artist_name) = LOWER(?)")
		artistArgs = append(artistArgs, trimmed)
	}

	var where string
	var args []any
	switch {
	case albumID > 0 && len(artistClauses) > 0:
		where = "album_id = ? OR (album_id = 0 AND (" + strings.Join(artistClauses, " OR ") + "))"
		args = append([]any{albumID}, artistArgs...)
	case albumID > 0:
		where = "album_id = ?"
		args = []any{albumID}
	case len(artistClauses) > 0:
		where = strings.Join(artistClauses, " OR ")
		args = artistArgs
	default:
		return nil, nil
	}
	q := `SELECT id, user_id, missing_track_id, artist_id, album_id, artist_name, album_title, track_title, created_at
	      FROM lidarr_requests WHERE ` + where + ` ORDER BY created_at ASC`
	return queryLidarrRequests(sqlDB, q, args...)
}

// PopExpiredLidarrRequests deletes and returns requests older than maxAge.
func PopExpiredLidarrRequests(sqlDB *sql.DB, maxAge time.Duration) ([]LidarrRequest, error) {
	cutoff := time.Now().Add(-maxAge).UnixMilli()
	tx, err := sqlDB.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query(
		`SELECT id, user_id, missing_track_id, artist_id, album_id, artist_name, album_title, track_title, created_at
		 FROM lidarr_requests WHERE created_at < ? ORDER BY created_at ASC`,
		cutoff,
	)
	if err != nil {
		return nil, err
	}
	var expired []LidarrRequest
	for rows.Next() {
		var r LidarrRequest
		if err := rows.Scan(&r.ID, &r.UserID, &r.MissingTrackID, &r.ArtistID, &r.AlbumID, &r.ArtistName, &r.AlbumTitle, &r.TrackTitle, &r.CreatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		expired = append(expired, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(expired) == 0 {
		return nil, nil
	}
	if _, err := tx.Exec("DELETE FROM lidarr_requests WHERE created_at < ?", cutoff); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return expired, nil
}

func queryLidarrRequests(sqlDB *sql.DB, query string, args ...any) ([]LidarrRequest, error) {
	rows, err := sqlDB.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LidarrRequest
	for rows.Next() {
		var r LidarrRequest
		if err := rows.Scan(&r.ID, &r.UserID, &r.MissingTrackID, &r.ArtistID, &r.AlbumID, &r.ArtistName, &r.AlbumTitle, &r.TrackTitle, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
