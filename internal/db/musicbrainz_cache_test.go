package db

import (
	"path/filepath"
	"testing"
	"time"
)

func TestMusicBrainzCache_MissUpsertAndPrune(t *testing.T) {
	sqlDB, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer sqlDB.Close()

	// Cache miss returns (nil, nil).
	got, err := GetMusicBrainzCache(sqlDB, "mbid:missing")
	if err != nil {
		t.Fatalf("GetMusicBrainzCache miss: %v", err)
	}
	if got != nil {
		t.Fatalf("expected nil on miss, got %+v", got)
	}

	// Insert and read back.
	if err := SaveMusicBrainzCache(sqlDB, "mbid:abc", false, true); err != nil {
		t.Fatalf("SaveMusicBrainzCache insert: %v", err)
	}
	got, err = GetMusicBrainzCache(sqlDB, "mbid:abc")
	if err != nil || got == nil {
		t.Fatalf("GetMusicBrainzCache after insert: got=%+v err=%v", got, err)
	}
	if got.IsLive || !got.Found || got.CheckedAt == 0 {
		t.Fatalf("unexpected entry after insert: %+v", got)
	}

	// Upsert on conflict flips IsLive and Found.
	if err := SaveMusicBrainzCache(sqlDB, "mbid:abc", true, true); err != nil {
		t.Fatalf("SaveMusicBrainzCache upsert: %v", err)
	}
	got, err = GetMusicBrainzCache(sqlDB, "mbid:abc")
	if err != nil || got == nil {
		t.Fatalf("GetMusicBrainzCache after upsert: got=%+v err=%v", got, err)
	}
	if !got.IsLive || !got.Found {
		t.Fatalf("expected IsLive=true Found=true after upsert, got %+v", got)
	}

	// Age-based pruning removes only rows older than maxAgeDays.
	if err := SaveMusicBrainzCache(sqlDB, "isrc:stale", true, true); err != nil {
		t.Fatalf("SaveMusicBrainzCache stale: %v", err)
	}
	oldTS := time.Now().AddDate(0, 0, -100).Unix()
	if _, err := sqlDB.Exec("UPDATE musicbrainz_cache SET checked_at = ? WHERE lookup_key = ?", oldTS, "isrc:stale"); err != nil {
		t.Fatalf("backdate stale row: %v", err)
	}

	deleted, err := DeleteOldMusicBrainzCache(sqlDB, 90)
	if err != nil {
		t.Fatalf("DeleteOldMusicBrainzCache: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("deleted = %d, want 1", deleted)
	}
	if stale, err := GetMusicBrainzCache(sqlDB, "isrc:stale"); err != nil || stale != nil {
		t.Fatalf("expected stale entry deleted, got %+v err=%v", stale, err)
	}
	if fresh, err := GetMusicBrainzCache(sqlDB, "mbid:abc"); err != nil || fresh == nil {
		t.Fatalf("expected fresh entry retained, got %+v err=%v", fresh, err)
	}
}
