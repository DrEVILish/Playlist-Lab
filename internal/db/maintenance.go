package db

import (
	"database/sql"
	"fmt"
)

// vacuumFreeRatio is the share of free pages above which Maintain rebuilds
// the file. Below it the space is reused by later writes anyway.
const vacuumFreeRatio = 0.25

// Maintain refreshes the query planner's statistics, folds the WAL back
// into the main file and truncates it, and VACUUMs when enough of the file
// is free pages (cache prunes leave large holes). It reports whether a
// VACUUM ran.
func Maintain(sqlDB *sql.DB) (vacuumed bool, err error) {
	var pages, free int64
	if err := sqlDB.QueryRow("PRAGMA page_count").Scan(&pages); err != nil {
		return false, fmt.Errorf("page_count: %w", err)
	}
	if err := sqlDB.QueryRow("PRAGMA freelist_count").Scan(&free); err != nil {
		return false, fmt.Errorf("freelist_count: %w", err)
	}
	if pages > 0 && float64(free)/float64(pages) > vacuumFreeRatio {
		if _, err := sqlDB.Exec("VACUUM"); err != nil {
			return false, fmt.Errorf("vacuum: %w", err)
		}
		vacuumed = true
	}
	if _, err := sqlDB.Exec("PRAGMA optimize"); err != nil {
		return vacuumed, fmt.Errorf("optimize: %w", err)
	}
	if _, err := sqlDB.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		return vacuumed, fmt.Errorf("wal_checkpoint: %w", err)
	}
	return vacuumed, nil
}
