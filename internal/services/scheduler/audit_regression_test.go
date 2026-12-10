package scheduler

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/db/dbtest"
	"github.com/drevilish/playlist-lab/internal/services/plex"
)

func TestNextRun_AnchorsWeeklyAndFortnightlyToStartWeekday(t *testing.T) {
	loc := time.UTC
	// Start on Sunday 2026-09-06 at 09:00.
	// Manual run happened on Wednesday 2026-09-09 at 12:00.
	// Weekly next run must still be Sunday 2026-09-13 09:00 (not Wednesday 09-16).
	manualWed := time.Date(2026, 9, 9, 12, 0, 0, 0, loc)

	weeklyNext, ok := NextRun(db.Schedule{
		StartDate: "2026-09-06",
		Frequency: "weekly",
		Config:    sql.NullString{String: `{"run_time":"09:00"}`, Valid: true},
		LastRun:   sql.NullInt64{Int64: manualWed.Unix(), Valid: true},
	}, manualWed.Add(time.Hour))
	if !ok {
		t.Fatal("expected NextRun ok for weekly")
	}
	wantWeekly := time.Date(2026, 9, 13, 9, 0, 0, 0, loc)
	if !weeklyNext.Equal(wantWeekly) {
		t.Fatalf("weekly NextRun = %v, want %v", weeklyNext, wantWeekly)
	}

	// Fortnightly starting Sunday 2026-09-06, manual run Wednesday 2026-09-09:
	// next aligned fortnightly run is Sunday 2026-09-20 09:00.
	fortNext, ok := NextRun(db.Schedule{
		StartDate: "2026-09-06",
		Frequency: "fortnightly",
		Config:    sql.NullString{String: `{"run_time":"09:00"}`, Valid: true},
		LastRun:   sql.NullInt64{Int64: manualWed.Unix(), Valid: true},
	}, manualWed.Add(time.Hour))
	if !ok {
		t.Fatal("expected NextRun ok for fortnightly")
	}
	wantFort := time.Date(2026, 9, 20, 9, 0, 0, 0, loc)
	if !fortNext.Equal(wantFort) {
		t.Fatalf("fortnightly NextRun = %v, want %v", fortNext, wantFort)
	}
}

func TestGenerateDynamicCollections_SingleScanAndDeleteCollectionErrorGuard(t *testing.T) {
	sqlDB := dbtest.New(t)

	user, err := db.CreateUser(sqlDB, "dyn-u", "dynuser", "tok", "")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	var libraryScans atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/library/sections/1/all":
			libraryScans.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"totalSize": 2,
					"Metadata": []map[string]any{
						{"ratingKey": "m1", "Genre": []map[string]string{{"tag": "Comedy"}}},
						{"ratingKey": "m2", "Genre": []map[string]string{{"tag": "Drama"}}},
					},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/library/collections":
			title := r.URL.Query().Get("title")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"Metadata": []map[string]any{{"ratingKey": "col-" + title, "title": title}},
				},
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/items"):
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": []any{}}})
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/items"):
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodDelete && r.URL.Path == "/library/collections/col-stale":
			http.Error(w, "plex delete failed", http.StatusInternalServerError)
		default:
			t.Errorf("unexpected Plex request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	server, err := db.AddUserServer(sqlDB, user.ID, "Plex", "cid-1", srv.URL, "1", "Movies", "tok", false)
	if err != nil {
		t.Fatalf("AddUserServer: %v", err)
	}
	dyn, err := db.CreateDynamicCollection(sqlDB, user.ID, server.ID, "1", "movie", "By Genre", "genre", "<<key_name>>", "", "", "sync")
	if err != nil {
		t.Fatalf("CreateDynamicCollection: %v", err)
	}
	// Seed a stale generated row whose Plex deletion will fail.
	staleRow, err := db.CreateGeneratedCollection(sqlDB, *dyn, "Horror", "", "Horror", `[{"field":"genre","operator":"is","value":"Horror"}]`)
	if err != nil {
		t.Fatalf("CreateGeneratedCollection: %v", err)
	}
	if err := db.UpdateCollectionPlexID(sqlDB, staleRow.ID, "col-stale"); err != nil {
		t.Fatalf("UpdateCollectionPlexID: %v", err)
	}

	client := plex.NewClient(srv.URL, "tok", "cid-1", "Playlist Lab")
	created, refreshed, removed, errs := GenerateDynamicCollections(sqlDB, client, dyn, server, true)
	if libraryScans.Load() != 1 {
		t.Fatalf("library scans = %d, want exactly 1 scan across all facets", libraryScans.Load())
	}
	if created != 2 || refreshed != 0 || removed != 0 {
		t.Fatalf("created=%d refreshed=%d removed=%d, want 2/0/0 (errs=%v)", created, refreshed, removed, errs)
	}
	if len(errs) != 1 {
		t.Fatalf("expected 1 DeleteCollection error, got %v", errs)
	}
	// Stale DB row must be preserved because Plex DeleteCollection failed.
	kept, err := db.GetCollectionByID(sqlDB, staleRow.ID)
	if err != nil || kept == nil {
		t.Fatalf("expected stale collection row preserved when Plex delete fails, got %v err=%v", kept, err)
	}
}
