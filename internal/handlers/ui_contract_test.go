package handlers

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/drevilish/playlist-lab/internal/adapters"
	"github.com/drevilish/playlist-lab/internal/adapters/youtube"
	"github.com/drevilish/playlist-lab/internal/auth"
	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/services/actionqueue"
	"github.com/drevilish/playlist-lab/internal/services/deemix"
	"github.com/drevilish/playlist-lab/internal/services/lidarr"
	"github.com/drevilish/playlist-lab/internal/services/mixes"
	"github.com/drevilish/playlist-lab/internal/services/notifications"
	"github.com/drevilish/playlist-lab/internal/session"
	"github.com/drevilish/playlist-lab/templates"
)

// TestUIContract_TemplatesStaticChecks catches broken HTMX trigger syntax and
// dangling #id targets across every embedded HTML template before deploy.
func TestUIContract_TemplatesStaticChecks(t *testing.T) {
	idRe := regexp.MustCompile(`\bid="([^"]+)"`)
	targetIDRe := regexp.MustCompile(`hx-target="#([a-zA-Z0-9_-]+)"`)
	triggerRe := regexp.MustCompile(`hx-trigger="([^"]+)"`)
	fromClosestSpaceRe := regexp.MustCompile(`from:closest\s+`)

	definedIDs := map[string]bool{}
	files := map[string]string{}

	err := fs.WalkDir(templates.FS, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".html") {
			return err
		}
		b, err := fs.ReadFile(templates.FS, path)
		if err != nil {
			return err
		}
		content := string(b)
		files[path] = content
		for _, m := range idRe.FindAllStringSubmatch(content, -1) {
			definedIDs[m[1]] = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk templates.FS: %v", err)
	}

	for path, content := range files {
		if strings.Contains(content, "hx-disabled-elt") {
			t.Errorf("%s: htmx 4 ignores hx-disabled-elt, use hx-disable", path)
		}
		for _, m := range targetIDRe.FindAllStringSubmatch(content, -1) {
			if !definedIDs[m[1]] {
				t.Errorf("%s: hx-target=\"#%s\" does not match any id= in templates/", path, m[1])
			}
		}
		for _, m := range triggerRe.FindAllStringSubmatch(content, -1) {
			if fromClosestSpaceRe.MatchString(m[1]) {
				t.Errorf("%s: hx-trigger=%q uses space-separated from:closest (unsupported in vendored htmx; use revealed once)", path, m[1])
			}
		}
	}

	// Every lazy-loaded panel on Settings must include "revealed" in hx-trigger
	// so both tab clicks and direct /settings#<hash> loads populate the panel.
	settingsHTML := files["settings.html"]
	lazyPanelRe := regexp.MustCompile(`hx-get="/(?:settings|admin|cross-import)/[^"]+"[^>]*hx-trigger="([^"]+)"`)
	matches := lazyPanelRe.FindAllStringSubmatch(settingsHTML, -1)
	if len(matches) < 10 {
		t.Fatalf("expected >=10 lazy panels in settings.html, found %d", len(matches))
	}
	for _, m := range matches {
		if !strings.Contains(m[1], "revealed") {
			t.Errorf("settings.html lazy panel has hx-trigger=%q without revealed", m[1])
		}
	}

	// Accessibility & UX regression guards across all templates.
	modalDivRe := regexp.MustCompile(`<div\b[^>]*class="[^"]*\bmodal\b[^"]*"[^>]*>`)
	btnCloseRe := regexp.MustCompile(`<button\b[^>]*class="[^"]*\bbtn-close\b[^"]*"[^>]*>`)
	bulkBarRe := regexp.MustCompile(`<div\b[^>]*data-bulk-bar[^>]*>`)
	for path, content := range files {
		for _, tag := range modalDivRe.FindAllString(content, -1) {
			if strings.Contains(tag, "modal-overlay") || strings.Contains(tag, "modal-header") || strings.Contains(tag, "modal-footer") || strings.Contains(tag, "modal-body") {
				continue
			}
			if !strings.Contains(tag, `role="dialog"`) || !strings.Contains(tag, `aria-modal="true"`) {
				t.Errorf("%s: modal %s missing role=\"dialog\" or aria-modal=\"true\"", path, tag)
			}
		}
		for _, tag := range btnCloseRe.FindAllString(content, -1) {
			if !strings.Contains(tag, `aria-label=`) {
				t.Errorf("%s: .btn-close missing aria-label: %s", path, tag)
			}
		}
		for _, tag := range bulkBarRe.FindAllString(content, -1) {
			if !strings.Contains(tag, " hidden") {
				t.Errorf("%s: [data-bulk-bar] must start hidden: %s", path, tag)
			}
		}
	}

	// Shell & bulk-form invariants.
	layoutHTML := files["layout.html"]
	if strings.Contains(layoutHTML, `querySelector('.tab.is-active')`) {
		t.Errorf("layout.html must use [data-tab].is-active, not .tab.is-active (breaks .segmented-item tabs)")
	}
	if !strings.Contains(layoutHTML, `dialog[open]`) {
		t.Errorf("layout.html modal keydown handler must bail out when dialog[open] is present")
	}
	if strings.Contains(files["home.html"], `action="/playlists/bulk-delete"`) {
		t.Errorf("home.html bulk form must not hardcode action=/playlists/bulk-delete")
	}
}

// TestUIContract_SettingsAndCorePagesLoad boots the real templates and router
// and verifies every core page AND every lazy-loaded Settings/Admin tab URL
// discovered in GET /settings returns 200 OK with zero template errors.
func TestUIContract_SettingsAndCorePagesLoad(t *testing.T) {
	sqlDB := newTestDB(t)
	user := newTestUser(t, sqlDB)
	if err := db.AddAdmin(sqlDB, user.ID); err != nil {
		t.Fatalf("AddAdmin: %v", err)
	}

	store := notifications.NewStore()
	queue := actionqueue.New(store)
	tmpl, err := LoadTemplates(templates.FS)
	if err != nil {
		t.Fatalf("LoadTemplates: %v", err)
	}
	tmpl.DB = sqlDB

	plexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/":
			_, _ = w.Write([]byte(`{"MediaContainer":{"machineIdentifier":"client-1"}}`))
		case r.URL.Path == "/library/sections":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Directory":[{"key":"1","title":"Music","type":"artist"},{"key":"2","title":"Movies","type":"movie"}]}}`))
		case r.URL.Path == "/playlists":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"pl-1","title":"Roadtrip","playlistType":"audio","leafCount":2}]}}`))
		default:
			_, _ = w.Write([]byte(`{"MediaContainer":{}}`))
		}
	}))
	defer plexSrv.Close()

	if _, err := db.AddUserServer(sqlDB, user.ID, "Main Plex", "client-1", plexSrv.URL, "1", "Music", "", true); err != nil {
		t.Fatalf("AddUserServer: %v", err)
	}

	plexAuth := auth.NewPlexClient("client-1", "Playlist Lab")
	sessStore := session.NewStore(sqlDB)
	mw := &auth.Middleware{DB: sqlDB, Store: sessStore}
	deemixSvc := deemix.New(deemix.Config{}, sqlDB, store)
	lidarrSvc := lidarr.New(lidarr.Config{}, sqlDB, store)
	reg := adapters.NewRegistry()

	r := chi.NewRouter()
	r.Use(mw.WithSession)
	RegisterAuth(r, &AuthHandler{DB: sqlDB, Store: sessStore, Plex: plexAuth, Tmpl: tmpl})
	RegisterPlaylists(r, mw, &PlaylistsHandler{DB: sqlDB, PlexAuth: plexAuth, Tmpl: tmpl, Notifications: store, Queue: queue})
	RegisterMissing(r, mw, &MissingHandler{DB: sqlDB, PlexAuth: plexAuth, Tmpl: tmpl, Notifications: store, Queue: queue, Deemix: deemixSvc})
	RegisterImport(r, mw, &ImportHandler{DB: sqlDB, PlexAuth: plexAuth, Registry: reg, Tmpl: tmpl, Notifications: store, Queue: queue})
	RegisterMixes(r, mw, &MixesHandler{DB: sqlDB, PlexAuth: plexAuth, Tmpl: tmpl, Notifications: store, Queue: queue, Mixes: mixes.New()})
	RegisterMixTemplates(r, mw, &MixTemplatesHandler{DB: sqlDB, PlexAuth: plexAuth, Tmpl: tmpl, Notifications: store, Queue: queue, Mixes: mixes.New()})
	RegisterCollections(r, mw, &CollectionsHandler{DB: sqlDB, PlexAuth: plexAuth, Tmpl: tmpl, Notifications: store, Queue: queue})
	RegisterDynamicCollections(r, mw, &DynamicCollectionsHandler{DB: sqlDB, PlexAuth: plexAuth, Tmpl: tmpl, Notifications: store, Queue: queue})
	RegisterDownloads(r, mw, &DownloadsHandler{DB: sqlDB, PlexAuth: plexAuth, Tmpl: tmpl, Notifications: store, Deemix: deemixSvc})
	RegisterCrossImport(r, mw, &CrossImportHandler{DB: sqlDB, Registry: reg, Tmpl: tmpl, Notifications: store, Queue: queue})
	RegisterSettings(r, mw, &SettingsHandler{DB: sqlDB, PlexAuth: plexAuth, Tmpl: tmpl, Store: sessStore, Notifications: store})
	RegisterServers(r, mw, &ServersHandler{DB: sqlDB, Plex: plexAuth, Tmpl: tmpl})
	RegisterStatus(r, mw, &StatusHandler{DB: sqlDB, PlexAuth: plexAuth, Tmpl: tmpl})
	RegisterBackup(r, mw, &BackupHandler{DB: sqlDB, PlexAuth: plexAuth, Tmpl: tmpl, Notifications: store, Queue: queue})
	ytTarget := youtube.NewTarget(sqlDB, "", "", "", "")
	RegisterAdmin(r, mw, &AdminHandler{DB: sqlDB, Tmpl: tmpl, Notifications: store, Deemix: deemixSvc, Lidarr: lidarrSvc, YouTube: ytTarget})
	RegisterAdminLogs(r, mw, &AdminLogsHandler{DB: sqlDB, Tmpl: tmpl, LogDir: t.TempDir(), Notifications: store})
	RegisterAdminSchedules(r, mw, &AdminSchedulesHandler{DB: sqlDB, Tmpl: tmpl})

	cookie := authedCookie(t, sqlDB, user)
	getPage := func(target string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200 (body: %s)", target, rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		if strings.TrimSpace(body) == "" {
			t.Fatalf("GET %s returned empty body", target)
		}
		if strings.Contains(body, "internal error") {
			t.Fatalf("GET %s rendered template error: %s", target, body)
		}
		return body
	}

	// 1. All core pages must render cleanly with real templates.
	corePages := []string{
		"/",
		"/missing",
		"/missing/list",
		"/downloads",
		"/downloads/queue",
		"/downloads/search",
		"/import",
		"/mixes",
		"/mix-templates",
		"/mix-templates/list",
		"/collections",
		"/dynamic-collections",
		"/dynamic-collections/list",
		"/cross-import",
		"/status",
		"/backup",
		"/login",
	}
	for _, p := range corePages {
		getPage(p)
	}

	// 2. Render /settings and verify EVERY lazy-loaded hx-get tab endpoint returns 200 OK.
	settingsBody := getPage("/settings")
	hxGetRe := regexp.MustCompile(`hx-get="(/(?:settings|admin)/[^"]+)"`)
	seen := map[string]bool{}
	for _, m := range hxGetRe.FindAllStringSubmatch(settingsBody, -1) {
		endpoint := m[1]
		if seen[endpoint] {
			continue
		}
		seen[endpoint] = true
		getPage(endpoint)
	}
	if len(seen) < 10 {
		t.Fatalf("expected >=10 lazy Settings/Admin endpoints in /settings HTML, found %d: %v", len(seen), seen)
	}
}

// TestUIContract_ScheduleFormRendersExistingSchedule pins the .Schedule.* scope
// fix in templates/partials/schedule_form.html so editing an existing schedule
// can never regress into a mid-stream template error.
func TestUIContract_ScheduleFormRendersExistingSchedule(t *testing.T) {
	tmpl, err := LoadTemplates(templates.FS)
	if err != nil {
		t.Fatalf("LoadTemplates: %v", err)
	}
	rec := httptest.NewRecorder()
	tmpl.RenderPartial(rec, "partials/schedule_form.html", map[string]any{
		"PlaylistID":   int64(42),
		"PlaylistName": "My Mix",
		"Schedule": scheduleView{
			Schedule: &db.Schedule{
				ID:        7,
				Frequency: "weekly",
				StartDate: "2026-12-01",
			},
			Config: db.ScheduleConfig{
				RunTime:    "04:30",
				UpdateMode: "accumulate",
			},
			Executions: []db.ScheduleExecution{
				{StartedAt: time.Now().Unix(), Status: "success"},
			},
		},
	})
	body := rec.Body.String()
	if strings.Contains(body, "internal error") {
		t.Fatalf("schedule_form.html rendered template error: %s", body)
	}
	if !strings.Contains(body, `value="04:30"`) || !strings.Contains(body, `Recent runs`) {
		t.Fatalf("schedule_form.html missing expected existing-schedule fields: %s", body)
	}
}

// TestUIContract_NavBadgeAndNotificationsLayout guards against three spacing
// regressions: .nav-item with a badge needs an explicit gap class, .btn-icon
// must never wrap a badge/spinner (it is a fixed 2.2em square), and the
// notifications popover must use ftl-themes's .popover.notifications +
// .notifications-header classes so its title never wraps mid-word.
func TestUIContract_NavBadgeAndNotificationsLayout(t *testing.T) {
	layoutBytes, err := templates.FS.ReadFile("layout.html")
	if err != nil {
		t.Fatalf("read layout.html: %v", err)
	}
	layout := string(layoutBytes)

	hasClass := func(tag, cls string) bool {
		m := regexp.MustCompile(`class="([^"]*)"`).FindStringSubmatch(tag)
		if len(m) < 2 {
			return false
		}
		for _, tok := range strings.Fields(m[1]) {
			if tok == cls {
				return true
			}
		}
		return false
	}

	bellTag := regexp.MustCompile(`<button\b[^>]*\bid="notification-bell"[^>]*>`).FindString(layout)
	if bellTag == "" {
		t.Fatalf("layout.html missing #notification-bell button")
	}
	if hasClass(bellTag, "btn-icon") {
		t.Errorf("notification-bell must not use .btn-icon while holding a badge/spinner: %s", bellTag)
	}

	panelTag := regexp.MustCompile(`<div\b[^>]*\bid="notification-panel"[^>]*>`).FindString(layout)
	if panelTag == "" {
		t.Fatalf("layout.html missing #notification-panel")
	}
	if !hasClass(panelTag, "popover") || !hasClass(panelTag, "notifications") {
		t.Errorf("notification-panel must include .popover and .notifications classes: %s", panelTag)
	}

	innerNotifTag := regexp.MustCompile(`<div\b[^>]*\bid="notifications"[^>]*>`).FindString(layout)
	if innerNotifTag == "" || !hasClass(innerNotifTag, "notifications") {
		t.Errorf("#notifications must carry .notifications so .notifications > .list matches: %s", innerNotifTag)
	}

	if !strings.Contains(layout, `nav-item is-gap-`) {
		t.Errorf("nav-item with Missing badge must include an is-gap-* class so flex does not collapse the space")
	}

	notifBytes, err := templates.FS.ReadFile("partials/notifications.html")
	if err != nil {
		t.Fatalf("read partials/notifications.html: %v", err)
	}
	if !strings.Contains(string(notifBytes), `class="notifications-header"`) {
		t.Errorf("partials/notifications.html must use .notifications-header")
	}
}

// TestUIContract_NoDeadClassesOrLayoutCollisions pins the post-ftl-themes
// overhaul invariants across every template: no dead .select-sm / .empty-state-text
// / .is-gap-m classes, no flex .cluster directly on <td>, no .page-heading-actions
// combined with .segmented, and no hardcoded pixel width="15" SVGs.
func TestUIContract_NoDeadClassesOrLayoutCollisions(t *testing.T) {
	tdClusterRe := regexp.MustCompile(`<td\b[^>]*class="[^"]*\bcluster\b`)
	svgPxRe := regexp.MustCompile(`<svg\b[^>]*\bwidth="(?:15|16)"`)
	err := fs.WalkDir(templates.FS, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".html") {
			return err
		}
		b, err := fs.ReadFile(templates.FS, path)
		if err != nil {
			return err
		}
		src := string(b)
		if strings.Contains(src, "select-sm") {
			t.Errorf("%s uses undefined .select-sm (use .select.input-sm)", path)
		}
		if strings.Contains(src, "empty-state-text") {
			t.Errorf("%s uses undefined .empty-state-text (use .empty-state-hint)", path)
		}
		if strings.Contains(src, "is-gap-m") {
			t.Errorf("%s uses undefined .is-gap-m (default gap is already --space-m)", path)
		}
		if strings.Contains(src, "page-heading-actions segmented") {
			t.Errorf("%s combines .page-heading-actions and .segmented on one element", path)
		}
		if tdClusterRe.MatchString(src) {
			t.Errorf("%s puts flex .cluster directly on <td> (wrap an inner <div> instead)", path)
		}
		if svgPxRe.MatchString(src) {
			t.Errorf("%s hardcodes pixel width on inline <svg> (use class=\"icon\")", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir templates: %v", err)
	}
}
