package handlers

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/drevilish/playlist-lab/internal/auth"
	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/services/actionqueue"
	"github.com/drevilish/playlist-lab/internal/services/mixes"
	"github.com/drevilish/playlist-lab/internal/services/notifications"
)

// TestMixesPage_DoesNotFetchGenresOrMoods pins the fix for the Generate
// modal's slow load: templates/mixes.html never reads Genres/Moods (only
// mix_advanced_form.html does, via advancedForm()), so page() must not
// block modal-open on a Plex genre/mood round-trip. The fake server fails
// any /genre or /mood request, so a regression that reintroduces the call
// here would fail this test via a bad response, not just run slow.
func TestMixesPage_DoesNotFetchGenresOrMoods(t *testing.T) {
	srv := newFakePlexServer(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/genre") || strings.HasSuffix(r.URL.Path, "/mood") {
			t.Errorf("page() must not fetch %s - templates/mixes.html doesn't use Genres/Moods", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"MediaContainer":{"machineIdentifier":"machine-1"}}`))
	})
	sqlDB := newTestDB(t)
	user := newTestUser(t, sqlDB)
	seedUserServer(t, sqlDB, user.ID, srv.URL)

	h := &MixesHandler{DB: sqlDB, Tmpl: nopTemplates(), PlexAuth: auth.NewPlexClient("c", "Playlist Lab")}
	router := testRouter(sqlDB, http.MethodGet, "/mixes", h.page)

	start := time.Now()
	rec := authedRequest(t, sqlDB, router, user, http.MethodGet, "/mixes", "", "")
	elapsed := time.Since(start)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if elapsed > 2*time.Second {
		t.Errorf("page() took %v, want well under the 5s genre/mood fetch deadline - it shouldn't be fetching them at all", elapsed)
	}
}

func TestQuickSettingsForm_UsesSavedMixDefaults(t *testing.T) {
	sqlDB := newTestDB(t)
	user := newTestUser(t, sqlDB)
	if err := db.SaveMixSettingsJSON(sqlDB, user.ID, `{"weeklyMix":{"TopArtists":17,"TracksPerArtist":8}}`); err != nil {
		t.Fatalf("SaveMixSettingsJSON: %v", err)
	}
	h := &MixesHandler{
		DB:            sqlDB,
		PlexAuth:      &auth.PlexClient{ClientID: "cid"},
		Tmpl:          nopTemplates(),
		Notifications: notifications.NewStore(),
	}
	router := testRouter(sqlDB, http.MethodGet, "/mixes/quick-settings/{mixType}", h.quickSettingsForm)
	rec := authedRequest(t, sqlDB, router, user, http.MethodGet, "/mixes/quick-settings/weekly", "", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `value="17"`) || !strings.Contains(rec.Body.String(), `value="8"`) {
		t.Fatalf("quickSettingsForm status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestGenerateMix_RejectsEmptyMoodAndUnderTwoGenres(t *testing.T) {
	sqlDB := newTestDB(t)
	user := newTestUser(t, sqlDB)
	srv := newFakePlexServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected Plex call on invalid mix submission: %s", r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	})
	seedUserServer(t, sqlDB, user.ID, srv.URL)

	store := notifications.NewStore()
	h := &MixesHandler{
		DB:            sqlDB,
		PlexAuth:      auth.NewPlexClient("cid", "Playlist Lab"),
		Tmpl:          nopTemplates(),
		Notifications: store,
		Queue:         actionqueue.New(store),
		Mixes:         mixes.New(),
	}
	router := testRouter(sqlDB, http.MethodPost, "/mixes/generate", h.generate)

	for _, tc := range []struct {
		name string
		form url.Values
		want string
	}{
		{"empty mood", url.Values{"mixType": {"mood"}}, "at least one mood"},
		{"one genre", url.Values{"mixType": {"genre-blend"}, "genres": {"Rock"}}, "at least two genres"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := authedRequest(t, sqlDB, router, user, http.MethodPost, "/mixes/generate", tc.form.Encode(), "application/x-www-form-urlencoded")
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			n := waitForNotification(t, store, user.ID)
			if n.Status != notifications.StatusError || !strings.Contains(n.Detail, tc.want) {
				t.Fatalf("notification = %+v, want error containing %q", n, tc.want)
			}
			store.Clear(user.ID, false)
		})
	}
}
