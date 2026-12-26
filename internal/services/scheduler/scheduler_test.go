package scheduler

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/drevilish/playlist-lab/internal/adapters"
	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/db/dbtest"
	"github.com/drevilish/playlist-lab/internal/services/mixes"
	"github.com/drevilish/playlist-lab/internal/services/plex"
)

func TestIsDue(t *testing.T) {
	now := time.Date(2026, 9, 5, 14, 30, 0, 0, time.UTC)

	tests := []struct {
		name string
		s    db.Schedule
		want bool
	}{
		{
			name: "first run, start date in future",
			s:    db.Schedule{StartDate: "2026-09-10", Frequency: "daily"},
			want: false,
		},
		{
			name: "first run, start date today, no run_time",
			s:    db.Schedule{StartDate: "2026-09-05", Frequency: "daily"},
			want: true,
		},
		{
			name: "first run, run_time already passed today",
			s:    db.Schedule{StartDate: "2026-09-01", Frequency: "daily", Config: sql.NullString{String: `{"run_time":"10:00"}`, Valid: true}},
			want: true,
		},
		{
			name: "first run, run_time later today",
			s:    db.Schedule{StartDate: "2026-09-01", Frequency: "daily", Config: sql.NullString{String: `{"run_time":"18:00"}`, Valid: true}},
			want: false,
		},
		{
			name: "daily frequency not yet met",
			s: db.Schedule{
				Frequency: "daily",
				LastRun:   sql.NullInt64{Int64: now.Add(-12 * time.Hour).Unix(), Valid: true},
			},
			want: false,
		},
		{
			name: "daily frequency met, no run_time",
			s: db.Schedule{
				Frequency: "daily",
				LastRun:   sql.NullInt64{Int64: now.Add(-25 * time.Hour).Unix(), Valid: true},
			},
			want: true,
		},
		{
			name: "weekly frequency met but run_time not reached yet today",
			s: db.Schedule{
				Frequency: "weekly",
				LastRun:   sql.NullInt64{Int64: now.Add(-8 * 24 * time.Hour).Unix(), Valid: true},
				Config:    sql.NullString{String: `{"run_time":"20:00"}`, Valid: true},
			},
			want: false,
		},
		{
			name: "unknown frequency",
			s: db.Schedule{
				Frequency: "hourly",
				LastRun:   sql.NullInt64{Int64: now.Add(-25 * time.Hour).Unix(), Valid: true},
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsDue(tt.s, now); got != tt.want {
				t.Errorf("IsDue() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestResolveTargetPlaylistID: a refresh/mix-generation run must
// write into the playlist it already tracks by ratingKey, only falling back
// to a Plex name search when that ratingKey is missing or a "pending-..."
// placeholder left by an interrupted first import.
func TestResolveTargetPlaylistID(t *testing.T) {
	var searched bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/playlists/deleted-789":
			http.NotFound(w, r)
			return
		case "/playlists/empty-790":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[]}}`))
			return
		case "/playlists/broken-000":
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		case "/playlists":
			searched = true
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"MediaContainer": map[string]any{
				"Metadata": []map[string]any{
					{"ratingKey": "found-123", "title": "My Playlist"},
				},
			},
		})
	}))
	defer srv.Close()
	client := plex.NewClient(srv.URL, "token", "client-id", "Playlist Lab")

	t.Run("uses the tracked ratingKey without a name search", func(t *testing.T) {
		searched = false
		got, err := resolveTargetPlaylistID(client, "already-tracked-456", "My Playlist")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "already-tracked-456" {
			t.Fatalf("got %q, want the tracked ratingKey unchanged", got)
		}
		if searched {
			t.Fatal("must not search by name when a real ratingKey is already tracked")
		}
	})

	t.Run("a playlist deleted in Plex is created again, not swapped for a namesake", func(t *testing.T) {
		for _, id := range []string{"deleted-789", "empty-790"} {
			searched = false
			got, err := resolveTargetPlaylistID(client, id, "My Playlist")
			if err != nil || got != "" || searched {
				t.Fatalf("%s: got %q, %v, searched=%v, want empty without a search", id, got, err, searched)
			}
		}
	})

	t.Run("a Plex error is not a deleted playlist", func(t *testing.T) {
		if _, err := resolveTargetPlaylistID(client, "broken-000", "My Playlist"); err == nil {
			t.Fatal("want an error, otherwise every outage creates a duplicate")
		}
	})

	t.Run("falls back to a name search for a pending placeholder", func(t *testing.T) {
		searched = false
		got, err := resolveTargetPlaylistID(client, "pending-abc", "My Playlist")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "found-123" {
			t.Fatalf("got %q, want the ratingKey found by name search", got)
		}
		if !searched {
			t.Fatal("expected a Plex playlist search for a pending placeholder")
		}
	})

	t.Run("falls back to a name search for an empty tracked id", func(t *testing.T) {
		searched = false
		got, err := resolveTargetPlaylistID(client, "", "My Playlist")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "found-123" {
			t.Fatalf("got %q, want the ratingKey found by name search", got)
		}
	})

	t.Run("returns empty when no playlist in Plex matches the name", func(t *testing.T) {
		got, err := resolveTargetPlaylistID(client, "", "Some Other Name")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "" {
			t.Fatalf("got %q, want empty (no match -> caller creates a new playlist)", got)
		}
	})
}

func TestDiffCollectionMembership(t *testing.T) {
	current := []plex.Track{{RatingKey: "1"}, {RatingKey: "2"}, {RatingKey: "3"}}

	t.Run("sync mode adds new and removes stale", func(t *testing.T) {
		toAdd, toRemove := diffCollectionMembership(current, []string{"2", "3", "4"}, "sync")
		if len(toAdd) != 1 || toAdd[0] != "4" {
			t.Fatalf("toAdd = %v, want [4]", toAdd)
		}
		if len(toRemove) != 1 || toRemove[0] != "1" {
			t.Fatalf("toRemove = %v, want [1]", toRemove)
		}
	})

	t.Run("add_only never removes", func(t *testing.T) {
		toAdd, toRemove := diffCollectionMembership(current, []string{"4"}, "add_only")
		if len(toAdd) != 1 || toAdd[0] != "4" {
			t.Fatalf("toAdd = %v, want [4]", toAdd)
		}
		if len(toRemove) != 0 {
			t.Fatalf("toRemove = %v, want none (add_only)", toRemove)
		}
	})

	t.Run("already in sync makes no changes", func(t *testing.T) {
		toAdd, toRemove := diffCollectionMembership(current, []string{"1", "2", "3"}, "sync")
		if len(toAdd) != 0 || len(toRemove) != 0 {
			t.Fatalf("toAdd = %v, toRemove = %v, want both empty", toAdd, toRemove)
		}
	})
}

func TestDailyScheduleKeepsConfiguredTime(t *testing.T) {
	scheduledAt := time.Date(2026, 11, 18, 9, 0, 0, 0, time.UTC)
	s := db.Schedule{
		Frequency: "daily",
		StartDate: "2026-11-18",
		Config:    sql.NullString{String: `{"run_time":"09:00"}`, Valid: true},
		LastRun:   sql.NullInt64{Int64: scheduledAt.Add(15 * time.Second).Unix(), Valid: true},
	}
	nextDay := scheduledAt.AddDate(0, 0, 1)
	if got, ok := NextRun(s, nextDay); !ok || !got.Equal(nextDay) || !IsDue(s, nextDay) {
		t.Fatalf("expected due at %v, got next run %v", nextDay, got)
	}
}

func TestReplacePlaylistKeepsOriginalOnFailedAdd(t *testing.T) {
	var deleted atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"original","playlistItemID":7}]}}`))
		case http.MethodPut:
			http.Error(w, "Plex temporarily unavailable", http.StatusBadGateway)
		case http.MethodDelete:
			deleted.Store(true)
		}
	}))
	defer srv.Close()
	client := plex.NewClient(srv.URL, "token", "client-id", "Playlist Lab")
	err := replacePlaylistTracks(client, "playlist", []string{plex.BuildTrackURI("server", "replacement")})
	if err == nil || deleted.Load() {
		t.Fatalf("failed add should preserve original tracks, deletion=%v, err=%v", deleted.Load(), err)
	}
}

func TestReplacePlaylistRejectsNoTracksWithoutMutation(t *testing.T) {
	var touched atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		touched.Store(true)
		w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"original","playlistItemID":7}]}}`))
	}))
	defer srv.Close()
	client := plex.NewClient(srv.URL, "token", "client-id", "Playlist Lab")
	err := replacePlaylistTracks(client, "playlist", nil)
	if err == nil || touched.Load() {
		t.Fatalf("empty replacement should be rejected, Plex called=%v, err=%v", touched.Load(), err)
	}
}

func TestScheduledPlaylistKeepsOriginalServerAfterDefaultChanges(t *testing.T) {
	sqlDB := dbtest.New(t)
	user, err := db.CreateUser(sqlDB, "test-user", "Listener", "fake-token", "")
	if err != nil {
		t.Fatal(err)
	}
	first, err := db.AddUserServer(sqlDB, user.ID, "First", "server-a", "http://example.invalid", "1", "Music", "", false)
	if err != nil {
		t.Fatal(err)
	}
	other, err := db.AddUserServer(sqlDB, user.ID, "Other", "server-b", "http://example.invalid", "2", "Music", "", false)
	if err != nil {
		t.Fatal(err)
	}
	playlist, err := db.CreatePlaylistRowForServer(sqlDB, user.ID, first.ServerClientID, "42", "First", "spotify", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetDefaultServer(sqlDB, user.ID, other.ID); err != nil {
		t.Fatal(err)
	}
	got, err := playlistServer(Deps{DB: sqlDB}, user, playlist)
	if err != nil || got == nil || got.ID != first.ID {
		t.Fatalf("want original server %d, got %v, %v", first.ID, got, err)
	}
}

func TestNextRun_MonthlyMonthEndClampingAndDailyEarlyRun(t *testing.T) {
	// Monthly schedule anchored on the 31st rolling into February (non-leap 2026)
	// must clamp to Feb 28, not spill into March.
	jan31 := time.Date(2026, 1, 31, 9, 5, 0, 0, time.UTC)
	monthly := db.Schedule{
		Frequency: "monthly",
		StartDate: "2026-01-31",
		Config:    sql.NullString{String: `{"run_time":"09:00"}`, Valid: true},
		LastRun:   sql.NullInt64{Int64: jan31.Unix(), Valid: true},
	}
	got, ok := NextRun(monthly, jan31)
	want := time.Date(2026, 2, 28, 9, 0, 0, 0, time.UTC)
	if !ok || !got.Equal(want) {
		t.Fatalf("monthly Feb clamp = (%v, %t), want (%v, true)", got, ok, want)
	}

	// Daily manual run earlier in the day before configured run_time must still
	// allow that day's scheduled run at run_time.
	early := time.Date(2026, 5, 10, 6, 0, 0, 0, time.UTC)
	daily := db.Schedule{
		Frequency: "daily",
		StartDate: "2026-05-01",
		Config:    sql.NullString{String: `{"run_time":"09:00"}`, Valid: true},
		LastRun:   sql.NullInt64{Int64: early.Unix(), Valid: true},
	}
	got, ok = NextRun(daily, early)
	wantDaily := time.Date(2026, 5, 10, 9, 0, 0, 0, time.UTC)
	if !ok || !got.Equal(wantDaily) {
		t.Fatalf("daily early manual run = (%v, %t), want (%v, true)", got, ok, wantDaily)
	}
}

func TestRun_ScheduledCollectionRefreshDoesNotSelfContend(t *testing.T) {
	sqlDB := dbtest.New(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/library/collections/coll-99/children":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"101"}]}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/library/sections/1/collections":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"coll-99","title":"Sci-Fi"}]}}`))
		default:
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[]}}`))
		}
	}))
	defer srv.Close()

	user, err := db.CreateUser(sqlDB, "u-coll", "Owner", "tok", "")
	if err != nil {
		t.Fatal(err)
	}
	server, err := db.AddUserServer(sqlDB, user.ID, "MyPlex", "cid-1", srv.URL, "1", "Movies", "", true)
	if err != nil {
		t.Fatal(err)
	}
	res, err := sqlDB.Exec(
		`INSERT INTO collections (user_id, server_id, library_section_id, library_type, plex_collection_id, name, builder_type, manual_items, sync_mode, created_at, updated_at)
		 VALUES (?, ?, '1', 'movie', 'coll-99', 'Sci-Fi', 'manual', '["101"]', 'sync', 1, 1)`,
		user.ID, server.ID,
	)
	if err != nil {
		t.Fatal(err)
	}
	collID, _ := res.LastInsertId()

	schedRes, err := sqlDB.Exec(
		`INSERT INTO schedules (user_id, collection_id, schedule_type, frequency, start_date, created_at)
		 VALUES (?, ?, 'collection_refresh', 'daily', '2026-01-01', 1)`,
		user.ID, collID,
	)
	if err != nil {
		t.Fatal(err)
	}
	schedID, _ := schedRes.LastInsertId()
	sched, err := db.GetScheduleByID(sqlDB, schedID)
	if err != nil || sched == nil {
		t.Fatalf("GetScheduleByID: %v", err)
	}

	if err := Run(Deps{DB: sqlDB, ClientID: "test-cid"}, *sched); err != nil {
		t.Fatalf("Run(collection_refresh) failed (possible runningTasks self-contention): %v", err)
	}
}

func TestExecutePlaylistRefreshRecreatesDeletedPlaylist(t *testing.T) {
	const hit = `{"ratingKey":"rk-1","title":"Creep","grandparentTitle":"Radiohead","parentTitle":"Pablo Honey","type":"track"}`
	var created atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/playlists/gone-42":
			http.NotFound(w, r)
		case r.Method == http.MethodPost && r.URL.Path == "/playlists":
			created.Add(1)
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"recreated-99","title":"My Hits"}]}}`))
		case r.Method == http.MethodPut && r.URL.Path == "/playlists/recreated-99/items":
			_, _ = w.Write([]byte(`{"MediaContainer":{}}`))
		default:
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[` + hit + `],"Hub":[{"type":"track","Metadata":[` + hit + `]}]}}`))
		}
	}))
	defer srv.Close()

	sqlDB := dbtest.New(t)
	u, err := db.CreateUser(sqlDB, "u-del", "Listener", "tok", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddUserServer(sqlDB, u.ID, "S", "server-a", srv.URL, "1", "Music", "", false); err != nil {
		t.Fatal(err)
	}
	pl, err := db.CreatePlaylistRowForServer(sqlDB, u.ID, "server-a", "gone-42", "My Hits", "spotify", "https://open.spotify.com/playlist/1")
	if err != nil {
		t.Fatal(err)
	}
	sched, err := db.CreateSchedule(sqlDB, u.ID, pl.ID, 0, "playlist_refresh", "daily", "2026-01-01", `{"updateMode":"replace"}`)
	if err != nil {
		t.Fatal(err)
	}
	reg := adapters.NewRegistry()
	reg.RegisterSource(&stubMergedSource{id: "spotify", tracks: []adapters.TrackInfo{{Title: "Creep", Artist: "Radiohead"}}})

	if err := executePlaylistRefresh(Deps{DB: sqlDB, Registry: reg, ClientID: "cid"}, *sched); err != nil {
		t.Fatalf("executePlaylistRefresh: %v", err)
	}
	if created.Load() != 1 {
		t.Fatalf("created = %d, want 1", created.Load())
	}
	updated, err := db.GetPlaylistByID(sqlDB, pl.ID)
	if err != nil || updated.PlexPlaylistID != "recreated-99" {
		t.Fatalf("updated playlist = %+v, %v, want plex_playlist_id=recreated-99", updated, err)
	}
}

func TestExecuteMixGenerationUsesSavedMixSettings(t *testing.T) {
	var requestedContainerSize string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/library/sections/1/recentlyAdded":
			requestedContainerSize = r.Header.Get("X-Plex-Container-Size")
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"alb-1","title":"A1"},{"ratingKey":"alb-2","title":"A2"}]}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/library/metadata/alb-1/children":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"tr-1","title":"T1"},{"ratingKey":"tr-2","title":"T2"}]}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/library/metadata/alb-2/children":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"tr-3","title":"T3"},{"ratingKey":"tr-4","title":"T4"}]}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/playlists":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[]}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/playlists":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"mix-77","title":"New Music Mix"}]}}`))
		default:
			_, _ = w.Write([]byte(`{"MediaContainer":{}}`))
		}
	}))
	defer srv.Close()

	sqlDB := dbtest.New(t)
	u, err := db.CreateUser(sqlDB, "u-mix", "Listener", "tok", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddUserServer(sqlDB, u.ID, "S", "server-a", srv.URL, "1", "Music", "", false); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveMixSettingsJSON(sqlDB, u.ID, `{"newMusic":{"AlbumCount":2,"TracksPerAlbum":1}}`); err != nil {
		t.Fatal(err)
	}
	sched, err := db.CreateSchedule(sqlDB, u.ID, 0, 0, "mix_generation", "weekly", "2026-01-01", `{"mixType":"newmusic","playlistName":"New Music Mix"}`)
	if err != nil {
		t.Fatal(err)
	}
	if err := executeMixGeneration(Deps{DB: sqlDB, Mixes: mixes.New(), ClientID: "cid"}, *sched); err != nil {
		t.Fatalf("executeMixGeneration: %v", err)
	}
	if requestedContainerSize != "2" {
		t.Fatalf("recentlyAdded X-Plex-Container-Size = %q, want saved AlbumCount=2", requestedContainerSize)
	}
	execs, err := db.GetScheduleExecutions(sqlDB, sched.ID, 5)
	if err != nil || len(execs) != 1 || execs[0].Status != "success" || execs[0].TracksMatched != 2 {
		t.Fatalf("executions = %+v, %v, want 1 success with 2 tracks (2 albums x 1 track)", execs, err)
	}
}
