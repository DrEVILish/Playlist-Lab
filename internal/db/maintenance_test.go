package db

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestMaintainVacuumsOnlyWhenMostlyFree(t *testing.T) {
	sqlDB, err := Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { sqlDB.Close() })

	if vacuumed, err := Maintain(sqlDB); err != nil || vacuumed {
		t.Fatalf("fresh db: vacuumed=%v err=%v, want false/nil", vacuumed, err)
	}

	blob := strings.Repeat("x", 4000)
	if _, err := sqlDB.Exec("CREATE TABLE filler (b TEXT)"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 500; i++ {
		if _, err := sqlDB.Exec("INSERT INTO filler VALUES (?)", blob); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := sqlDB.Exec("DELETE FROM filler"); err != nil {
		t.Fatal(err)
	}
	if vacuumed, err := Maintain(sqlDB); err != nil || !vacuumed {
		t.Fatalf("after mass delete: vacuumed=%v err=%v, want true/nil", vacuumed, err)
	}
	var free int64
	if err := sqlDB.QueryRow("PRAGMA freelist_count").Scan(&free); err != nil || free != 0 {
		t.Fatalf("freelist after vacuum = %d (err %v), want 0", free, err)
	}
}
