package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/drevilish/playlist-lab/internal/adapters"
	"github.com/drevilish/playlist-lab/internal/services/scrapers"
)

// A chart card imports on one click: it posts to the background import,
// not to the review modal.
func TestPlaylistCardImportsDirectly(t *testing.T) {
	h := &ChartsHandler{Tmpl: nopTemplates()}
	rec := httptest.NewRecorder()
	h.renderCards(rec, "deezer", []scrapers.PopularPlaylist{{Name: "Top UK", URL: "https://www.deezer.com/playlist/1"}}, "")
	body := rec.Body.String()
	if !strings.Contains(body, `hx-post="/import"`) || strings.Contains(body, "/import/preview") {
		t.Fatalf("card should post to /import, got:\n%s", body)
	}
	if !strings.Contains(body, `value="https://www.deezer.com/playlist/1"`) || !strings.Contains(body, `value="deezer"`) {
		t.Fatalf("card should carry its source and link, got:\n%s", body)
	}
}

// Every source with charts gets its own panel that loads with the page and
// starts as skeleton cards; sources without charts get none.
func TestImportPagePreloadsChartPanels(t *testing.T) {
	sqlDB := newTestDB(t)
	user := newTestUser(t, sqlDB)
	seedUserServer(t, sqlDB, user.ID, "http://127.0.0.1:1")

	registry := adapters.NewRegistry()
	for _, id := range []string{"deezer", "spotify", "aria"} {
		registry.RegisterSource(&fakeSource{name: id})
	}
	h := &ImportHandler{DB: sqlDB, Tmpl: nopTemplates(), Registry: registry}
	router := testRouter(sqlDB, http.MethodGet, "/import", h.page)
	rec := authedRequest(t, sqlDB, router, user, http.MethodGet, "/import", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, id := range []string{"deezer", "spotify"} {
		if !strings.Contains(body, `hx-get="/import/charts?source=`+id+`"`) {
			t.Errorf("missing preloaded chart panel for %s", id)
		}
	}
	if strings.Contains(body, "/import/charts?source=aria") {
		t.Error("aria has no charts and should get no chart panel")
	}
	if strings.Count(body, `hx-trigger="load, change from:#import-country"`) != 2 {
		t.Error("each chart panel should load with the page and reload on country change")
	}
	if !strings.Contains(body, `class="skeleton skeleton-block"`) {
		t.Error("chart panels should start as skeleton cards")
	}
	// Source switcher must scope to radio inputs inside .segmented so hidden
	// <input name="source"> fields in forms/cards never throw a TypeError.
	if !strings.Contains(body, `.segmented input[type="radio"][name="source"]`) {
		t.Error("source switcher script must scope to .segmented radio inputs")
	}
	// Non-chart sources (e.g. aria) must have a visible URL-import section.
	if !strings.Contains(body, `data-show-for="youtube aria listenbrainz lastfm"`) {
		t.Error("non-chart sources should have a paste-URL import section")
	}
}
