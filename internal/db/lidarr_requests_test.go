package db

import (
	"path/filepath"
	"testing"
)

func TestFindMatchingLidarrRequestsDoesNotCrossMatchPinnedAlbums(t *testing.T) {
	sqlDB, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer sqlDB.Close()

	u, err := CreateUser(sqlDB, "plex-1", "alice", "tok", "")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	pl, err := CreatePlaylistRowForServer(sqlDB, u.ID, "srv-1", "pl-1", "Mix", "spotify", "sp-1")
	if err != nil {
		t.Fatalf("CreatePlaylistRowForServer: %v", err)
	}
	if err := AddMissingTracks(sqlDB, u.ID, pl.ID, []NewMissingTrack{
		{Title: "Track A", Artist: "Artist X", Album: "Album 1", Position: 0, Source: "spotify"},
		{Title: "Track B", Artist: "Artist X", Album: "Album 2", Position: 1, Source: "spotify"},
		{Title: "Track C", Artist: "Artist X", Album: "", Position: 2, Source: "spotify"},
	}); err != nil {
		t.Fatalf("AddMissingTracks: %v", err)
	}
	tracks, err := GetUserMissingTracks(sqlDB, u.ID)
	if err != nil || len(tracks) != 3 {
		t.Fatalf("GetUserMissingTracks = (%d, %v)", len(tracks), err)
	}

	// Track A pinned to album 101, Track B pinned to album 102, Track C unpinned (album 0).
	for i, albumID := range []int{101, 102, 0} {
		if err := UpsertLidarrRequest(sqlDB, LidarrRequest{
			UserID:         u.ID,
			MissingTrackID: tracks[i].ID,
			ArtistID:       10,
			AlbumID:        albumID,
			ArtistName:     "Artist X",
			TrackTitle:     tracks[i].Title,
		}); err != nil {
			t.Fatalf("UpsertLidarrRequest[%d]: %v", i, err)
		}
	}

	got, err := FindMatchingLidarrRequests(sqlDB, 10, 101, "Artist X")
	if err != nil {
		t.Fatalf("FindMatchingLidarrRequests: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("matched %d requests (%+v), want 2 (album 101 + unpinned album 0)", len(got), got)
	}
	for _, r := range got {
		if r.AlbumID == 102 {
			t.Fatalf("unexpectedly matched request pinned to different album 102: %+v", r)
		}
	}
}
