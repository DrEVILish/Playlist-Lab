package db

import "testing"

func TestRecordManualMatches_UnicodeAndNoOpUpdate(t *testing.T) {
	sqlDB := newTestDB(t)
	u, err := CreateUser(sqlDB, "plex-mm", "u-mm", "tok", "")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	if err := RecordManualMatches(sqlDB, u.ID, []ManualMatchInput{
		{Title: "Café del Mar", Artist: "Energy 52", Album: "Singles", PlexRatingKey: "rk-100"},
	}); err != nil {
		t.Fatalf("first RecordManualMatches: %v", err)
	}

	var idBefore, updatedBefore int64
	if err := sqlDB.QueryRow(`SELECT id, updated_at FROM manual_matches WHERE user_id = ?`, u.ID).Scan(&idBefore, &updatedBefore); err != nil {
		t.Fatalf("select before: %v", err)
	}

	// Same Unicode key + same ratingKey: must not insert a duplicate row or run an UPDATE.
	if _, err := sqlDB.Exec(`UPDATE manual_matches SET updated_at = 1000 WHERE id = ?`, idBefore); err != nil {
		t.Fatalf("reset updated_at: %v", err)
	}
	if err := RecordManualMatches(sqlDB, u.ID, []ManualMatchInput{
		{Title: "  CAFÉ DEL MAR ", Artist: "energy 52", Album: "singles", PlexRatingKey: "rk-100"},
	}); err != nil {
		t.Fatalf("second RecordManualMatches: %v", err)
	}

	var count int
	var updatedAfter int64
	if err := sqlDB.QueryRow(`SELECT COUNT(*), MAX(updated_at) FROM manual_matches WHERE user_id = ?`, u.ID).Scan(&count, &updatedAfter); err != nil {
		t.Fatalf("select after: %v", err)
	}
	if count != 1 {
		t.Fatalf("count = %d, want 1 (Unicode case fold must match existing row)", count)
	}
	if updatedAfter != 1000 {
		t.Fatalf("updated_at = %d, want 1000 (unchanged ratingKey must skip UPDATE)", updatedAfter)
	}

	// Changing ratingKey must update the existing row in place.
	if err := RecordManualMatches(sqlDB, u.ID, []ManualMatchInput{
		{Title: "café del mar", Artist: "ENERGY 52", Album: "SINGLES", PlexRatingKey: "rk-200"},
	}); err != nil {
		t.Fatalf("third RecordManualMatches: %v", err)
	}
	var gotKey string
	if err := sqlDB.QueryRow(`SELECT COUNT(*), MAX(plex_rating_key), MAX(updated_at) FROM manual_matches WHERE user_id = ?`, u.ID).Scan(&count, &gotKey, &updatedAfter); err != nil {
		t.Fatalf("select after change: %v", err)
	}
	if count != 1 || gotKey != "rk-200" || updatedAfter <= 1000 {
		t.Fatalf("count=%d key=%q updated=%d, want 1 / rk-200 / >1000", count, gotKey, updatedAfter)
	}
}
