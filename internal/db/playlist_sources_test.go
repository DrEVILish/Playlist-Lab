package db

import (
	"path/filepath"
	"testing"
)

func TestPlaylistSourcesCRUDAndBatch(t *testing.T) {
	sqlDB, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { sqlDB.Close() })

	u, err := CreateUser(sqlDB, "plex-u1", "tester", "tok", "")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	pl, err := CreatePlaylistRowForServer(sqlDB, u.ID, "srv-1", "plex-pl-1", "Combined", "merged", "")
	if err != nil {
		t.Fatalf("CreatePlaylistRowForServer: %v", err)
	}

	err = ReplacePlaylistSources(sqlDB, pl.ID, []PlaylistSource{
		{Source: "spotify", SourceURL: "https://open.spotify.com/playlist/abc", Name: "Spot 1"},
		{Source: "deezer", SourceURL: "https://www.deezer.com/playlist/123", Name: "Deez 1"},
		// duplicate should be ignored
		{Source: "spotify", SourceURL: "https://open.spotify.com/playlist/abc", Name: "Spot 1 dup"},
	})
	if err != nil {
		t.Fatalf("ReplacePlaylistSources: %v", err)
	}

	got, err := GetPlaylistSources(sqlDB, pl.ID)
	if err != nil {
		t.Fatalf("GetPlaylistSources: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len = %d, want 2: %+v", len(got), got)
	}
	if got[0].Source != "spotify" || got[1].Source != "deezer" {
		t.Fatalf("order mismatch: %+v", got)
	}

	added, err := AddPlaylistSource(sqlDB, pl.ID, "billboard", "https://www.billboard.com/charts/hot-100/", "Hot 100")
	if err != nil {
		t.Fatalf("AddPlaylistSource: %v", err)
	}
	byID, err := GetPlaylistSourcesByPlaylistIDs(sqlDB, []int64{pl.ID})
	if err != nil {
		t.Fatalf("GetPlaylistSourcesByPlaylistIDs: %v", err)
	}
	if len(byID[pl.ID]) != 3 {
		t.Fatalf("batch len = %d, want 3", len(byID[pl.ID]))
	}

	if err := DeletePlaylistSource(sqlDB, pl.ID, added.ID); err != nil {
		t.Fatalf("DeletePlaylistSource: %v", err)
	}
	got, err = GetPlaylistSources(sqlDB, pl.ID)
	if err != nil || len(got) != 2 {
		t.Fatalf("after delete: len=%d err=%v", len(got), err)
	}

	// Deleting parent playlist cascades playlist_sources.
	if err := DeletePlaylistRow(sqlDB, pl.ID); err != nil {
		t.Fatalf("DeletePlaylistRow: %v", err)
	}
	got, err = GetPlaylistSources(sqlDB, pl.ID)
	if err != nil || len(got) != 0 {
		t.Fatalf("after cascade: len=%d err=%v", len(got), err)
	}
}
