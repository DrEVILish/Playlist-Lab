package scheduler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/drevilish/playlist-lab/internal/adapters"
	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/db/dbtest"
	"github.com/drevilish/playlist-lab/internal/services/importsvc"
	"github.com/drevilish/playlist-lab/internal/services/plex"
)

type stubMergedSource struct {
	id     string
	tracks []adapters.TrackInfo
	err    error
}

func (s *stubMergedSource) Meta() adapters.ServiceMeta {
	return adapters.ServiceMeta{ID: s.id, Name: s.id}
}

func (s *stubMergedSource) FetchTracks(_ context.Context, _ string, _ int64) (adapters.PlaylistInfo, []adapters.TrackInfo, error) {
	if s.err != nil {
		return adapters.PlaylistInfo{}, nil, s.err
	}
	return adapters.PlaylistInfo{Name: s.id, TrackCount: len(s.tracks)}, s.tracks, nil
}

func newStubPlexClient(t *testing.T) *plex.Client {
	t.Helper()
	tracksJSON := `[{"ratingKey":"rk-a","title":"Song A","grandparentTitle":"Artist A","parentTitle":"Album A","type":"track"},{"ratingKey":"rk-b","title":"Song B","grandparentTitle":"Artist B","parentTitle":"Album B","type":"track"},{"ratingKey":"rk-c","title":"Song C","grandparentTitle":"Artist C","parentTitle":"Album C","type":"track"}]`
	payload := `{"MediaContainer":{"Metadata":` + tracksJSON + `,"Hub":[{"type":"track","Metadata":` + tracksJSON + `}]}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(payload))
	}))
	t.Cleanup(srv.Close)
	return plex.NewClient(srv.URL, "tok", "cid", "Playlist Lab")
}

func TestImportMergedSourcesAggregatesAndDeduplicates(t *testing.T) {
	sqlDB, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	u, err := db.CreateUser(sqlDB, "u1", "tester", "tok", "")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	reg := adapters.NewRegistry()
	reg.RegisterSource(&stubMergedSource{id: "spotify", tracks: []adapters.TrackInfo{
		{Title: "Song A", Artist: "Artist A"},
		{Title: "Missing X", Artist: "Nobody"},
	}})
	reg.RegisterSource(&stubMergedSource{id: "deezer", tracks: []adapters.TrackInfo{
		{Title: "Song A", Artist: "Artist A"}, // duplicate across sources
		{Title: "Song B", Artist: "Artist B"},
		{Title: "Missing X", Artist: "Nobody"}, // duplicate unmatched
	}})
	reg.RegisterSource(&stubMergedSource{id: "billboard", tracks: []adapters.TrackInfo{
		{Title: "Song C", Artist: "Artist C"},
	}})

	sources := []db.PlaylistSource{
		{Source: "spotify", SourceURL: "https://open.spotify.com/playlist/1", Name: "S1"},
		{Source: "deezer", SourceURL: "https://www.deezer.com/playlist/2", Name: "D2"},
		{Source: "billboard", SourceURL: "https://www.billboard.com/charts/hot-100/", Name: "B3"},
	}

	res, err := importMergedSources(context.Background(), reg, sqlDB, newStubPlexClient(t), sources,
		importsvc.Options{UserID: u.ID, LibraryID: "1", StrictSearch: true})
	if err != nil {
		t.Fatalf("importMergedSources: %v", err)
	}
	if res.MatchedCount != 3 || len(res.Matched) != 3 {
		t.Fatalf("matched = %d, want 3 (deduped across 3 sources)", res.MatchedCount)
	}
	if len(res.Unmatched) != 1 {
		t.Fatalf("unmatched = %d, want 1 (deduped): %+v", len(res.Unmatched), res.Unmatched)
	}
}

func TestImportMergedSourcesFailsFastOnAnySourceError(t *testing.T) {
	sqlDB, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	u, err := db.CreateUser(sqlDB, "u1", "tester", "tok", "")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	reg := adapters.NewRegistry()
	reg.RegisterSource(&stubMergedSource{id: "spotify", tracks: []adapters.TrackInfo{{Title: "Song A", Artist: "Artist A"}}})
	reg.RegisterSource(&stubMergedSource{id: "deezer", err: errors.New("upstream 503")})
	reg.RegisterSource(&stubMergedSource{id: "billboard", tracks: []adapters.TrackInfo{{Title: "Song C", Artist: "Artist C"}}})

	sources := []db.PlaylistSource{
		{Source: "spotify", SourceURL: "https://open.spotify.com/playlist/1", Name: "S1"},
		{Source: "deezer", SourceURL: "https://www.deezer.com/playlist/2", Name: "D2"},
		{Source: "billboard", SourceURL: "https://www.billboard.com/charts/hot-100/", Name: "B3"},
	}

	_, err = importMergedSources(context.Background(), reg, sqlDB, newStubPlexClient(t), sources,
		importsvc.Options{UserID: u.ID, LibraryID: "1", StrictSearch: true})
	if err == nil {
		t.Fatal("expected error when one source fails, got nil")
	}
	if !strings.Contains(err.Error(), "D2") || !strings.Contains(err.Error(), "upstream 503") {
		t.Fatalf("error = %q, want source name and underlying failure", err.Error())
	}
}

// A Replace refresh removes what the sources no longer list, but tracks that
// never had a source must stay.
func TestRefreshKeepsHandAddedTracks(t *testing.T) {
	const items = `{"MediaContainer":{"totalSize":2,"Metadata":[{"ratingKey":"rk-a","playlistItemID":1,"title":"Song A","grandparentTitle":"Artist A","type":"track"},{"ratingKey":"hand","playlistItemID":2,"title":"Mine"}]}}`
	const hit = `{"ratingKey":"rk-a","title":"Song A","grandparentTitle":"Artist A","parentTitle":"Album A","type":"track"}`
	for _, protected := range []bool{true, false} {
		var deletes atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodDelete:
				deletes.Add(1)
			case r.URL.Path == "/playlists/42":
				_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"42","title":"Mix"}]}}`))
			case r.URL.Path == "/playlists/42/items":
				_, _ = w.Write([]byte(items))
			default:
				_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[` + hit + `],"Hub":[{"type":"track","Metadata":[` + hit + `]}]}}`))
			}
		}))
		sqlDB := dbtest.New(t)
		u, err := db.CreateUser(sqlDB, "u1", "tester", "tok", "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.AddUserServer(sqlDB, u.ID, "S", "server-a", srv.URL, "1", "Music", "", false); err != nil {
			t.Fatal(err)
		}
		pl, err := db.CreatePlaylistRowForServer(sqlDB, u.ID, "server-a", "42", "Mix", "merged", "")
		if err != nil {
			t.Fatal(err)
		}
		sources := []db.PlaylistSource{{Source: "spotify", SourceURL: "https://open.spotify.com/playlist/1"}}
		if protected {
			sources = append(sources, db.HandAddedSource())
		}
		if err := db.ReplacePlaylistSources(sqlDB, pl.ID, sources); err != nil {
			t.Fatal(err)
		}
		sched, err := db.CreateSchedule(sqlDB, u.ID, pl.ID, 0, "playlist_refresh", "daily", "2026-01-01", `{"updateMode":"replace"}`)
		if err != nil {
			t.Fatal(err)
		}
		reg := adapters.NewRegistry()
		reg.RegisterSource(&stubMergedSource{id: "spotify", tracks: []adapters.TrackInfo{{Title: "Song A", Artist: "Artist A"}}})
		if err := executePlaylistRefresh(Deps{DB: sqlDB, Registry: reg, ClientID: "cid"}, *sched); err != nil {
			t.Fatalf("refresh: %v", err)
		}
		if got := deletes.Load() > 0; got == protected {
			t.Errorf("protected=%v: removed a track = %v", protected, got)
		}
		srv.Close()
	}
}
