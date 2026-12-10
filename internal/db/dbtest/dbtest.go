// Package dbtest opens a throwaway database for tests.
package dbtest

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/drevilish/playlist-lab/internal/db"
)

// New opens a fresh database in t.TempDir() and closes it when the test ends.
func New(t testing.TB) *sql.DB {
	t.Helper()
	sqlDB, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	return sqlDB
}
