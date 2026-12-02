package db

import (
	"path/filepath"
	"testing"
)

func TestGetGeneratedCollectionCounts(t *testing.T) {
	sqlDB, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer sqlDB.Close()

	u1, err := CreateUser(sqlDB, "plex-1", "alice", "tok1", "")
	if err != nil {
		t.Fatalf("CreateUser u1: %v", err)
	}
	u2, err := CreateUser(sqlDB, "plex-2", "bob", "tok2", "")
	if err != nil {
		t.Fatalf("CreateUser u2: %v", err)
	}

	s1, err := AddUserServer(sqlDB, u1.ID, "MyPlex", "cid-1", "http://plex1", "1", "Movies", "", true)
	if err != nil {
		t.Fatalf("AddUserServer s1: %v", err)
	}
	s2, err := AddUserServer(sqlDB, u2.ID, "BobPlex", "cid-2", "http://plex2", "1", "Movies", "", true)
	if err != nil {
		t.Fatalf("AddUserServer s2: %v", err)
	}

	dyn1, err := CreateDynamicCollection(sqlDB, u1.ID, s1.ID, "1", "movie", "By Genre", "genre", "{name}", "", "", "sync")
	if err != nil {
		t.Fatalf("CreateDynamicCollection dyn1: %v", err)
	}
	dyn2, err := CreateDynamicCollection(sqlDB, u2.ID, s2.ID, "1", "movie", "Bob Genre", "genre", "{name}", "", "", "sync")
	if err != nil {
		t.Fatalf("CreateDynamicCollection dyn2: %v", err)
	}

	// Two generated collections for u1 under dyn1, one manual (dynamic_set_id NULL),
	// and one generated collection for u2 under dyn2.
	for _, tc := range []struct {
		userID, serverID int64
		name             string
		dynID            any
	}{
		{u1.ID, s1.ID, "Action", dyn1.ID},
		{u1.ID, s1.ID, "Comedy", dyn1.ID},
		{u1.ID, s1.ID, "Manual Favs", nil},
		{u2.ID, s2.ID, "Bob Action", dyn2.ID},
	} {
		if _, err := sqlDB.Exec(
			`INSERT INTO collections (user_id, server_id, library_section_id, library_type, name, builder_type, sync_mode, dynamic_set_id, created_at, updated_at)
			 VALUES (?, ?, '1', 'movie', ?, 'smart', 'sync', ?, 1, 1)`,
			tc.userID, tc.serverID, tc.name, tc.dynID,
		); err != nil {
			t.Fatalf("insert collection %s: %v", tc.name, err)
		}
	}

	counts, err := GetGeneratedCollectionCounts(sqlDB, u1.ID)
	if err != nil {
		t.Fatalf("GetGeneratedCollectionCounts: %v", err)
	}
	if len(counts) != 1 || counts[dyn1.ID] != 2 {
		t.Fatalf("counts = %v, want map[%d:2]", counts, dyn1.ID)
	}
	if _, leaked := counts[dyn2.ID]; leaked {
		t.Fatalf("u2 dynamic set %d leaked into u1 counts: %v", dyn2.ID, counts)
	}
}
