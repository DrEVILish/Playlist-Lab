package db

import (
	"database/sql"
	"time"
)

type MusicBrainzCacheEntry struct {
	IsLive    bool
	Found     bool
	CheckedAt int64
}

func GetMusicBrainzCache(sqlDB *sql.DB, key string) (*MusicBrainzCacheEntry, error) {
	var isLive, found int
	var checkedAt int64
	err := sqlDB.QueryRow(
		"SELECT is_live, found, checked_at FROM musicbrainz_cache WHERE lookup_key = ?",
		key,
	).Scan(&isLive, &found, &checkedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &MusicBrainzCacheEntry{
		IsLive:    isLive != 0,
		Found:     found != 0,
		CheckedAt: checkedAt,
	}, nil
}

func SaveMusicBrainzCache(sqlDB *sql.DB, key string, isLive, found bool) error {
	_, err := sqlDB.Exec(
		`INSERT INTO musicbrainz_cache (lookup_key, is_live, found, checked_at)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT(lookup_key) DO UPDATE SET
		   is_live = excluded.is_live,
		   found = excluded.found,
		   checked_at = excluded.checked_at`,
		key, boolToInt(isLive), boolToInt(found), time.Now().Unix(),
	)
	return err
}

func DeleteOldMusicBrainzCache(sqlDB *sql.DB, maxAgeDays int) (int64, error) {
	cutoff := time.Now().AddDate(0, 0, -maxAgeDays).Unix()
	res, err := sqlDB.Exec("DELETE FROM musicbrainz_cache WHERE checked_at < ?", cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
