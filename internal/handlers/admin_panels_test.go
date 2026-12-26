package handlers

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/services/notifications"
)

type stubTransport int

func (s stubTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: int(s), Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}}, nil
}

// TestKeyPanels_RenderAndSave pins each external-list provider's admin key
// panel: its GET render and a POST save (valid, rejected, cleared), with the
// key landing under the right admin_config key.
func TestKeyPanels_RenderAndSave(t *testing.T) {
	orig := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = orig })

	cases := []struct {
		slug, configKey, label, hint, button string
		saved, rejected, cleared             string // "" = no notice/alert expected
	}{
		{"tmdb", "tmdb_api_key", "API Key", "API in your TMDb account", "Save TMDb Config",
			"API key saved and validated - it&#39;s working.", "Saved, but this API key doesn&#39;t look valid", "API key cleared."},
		{"tvdb", "tvdb_api_key", "API Key", "thetvdb.com/api-information", "Save TVDb Config", "", "", ""},
		{"trakt", "trakt_api_key", "Client ID", "trakt.tv/oauth/applications", "Save Trakt Config",
			"Client ID saved and validated - it&#39;s working.", "Saved, but this Client ID doesn&#39;t look valid", "Client ID cleared."},
	}
	for _, c := range cases {
		t.Run(c.slug, func(t *testing.T) {
			sqlDB := newTestDB(t)
			h := &AdminHandler{DB: sqlDB, Tmpl: nopTemplates(), Notifications: notifications.NewStore()}
			router, admin := newAdminRouter(t, sqlDB, h)

			get := authedRequest(t, sqlDB, router, admin, http.MethodGet, "/admin/"+c.slug, "", "")
			body := get.Body.String()
			for _, want := range []string{`hx-post="/admin/` + c.slug + `/config"`, `#settings-panel-admin-` + c.slug, `name="apiKey"`, c.label, c.hint, c.button} {
				if !strings.Contains(body, want) {
					t.Fatalf("GET panel missing %q; body=%s", want, body)
				}
			}
			if strings.Contains(body, "Remove ") {
				t.Fatalf("Remove button shown with no saved key; body=%s", body)
			}

			post := func(form string) string {
				return authedRequest(t, sqlDB, router, admin, http.MethodPost, "/admin/"+c.slug+"/config", form, "application/x-www-form-urlencoded").Body.String()
			}
			check := func(body, want, wantKey string) {
				t.Helper()
				if want != "" && !strings.Contains(body, want) {
					t.Fatalf("want %q in body=%s", want, body)
				}
				if want == "" && (strings.Contains(body, "alert-success") || strings.Contains(body, "alert-danger")) {
					t.Fatalf("unexpected notice/alert in body=%s", body)
				}
				if got, _, _ := db.GetAdminConfig(sqlDB, c.configKey); got != wantKey {
					t.Fatalf("%s = %q, want %q", c.configKey, got, wantKey)
				}
			}

			http.DefaultTransport = stubTransport(http.StatusOK)
			body = post("apiKey=good")
			check(body, c.saved, "good")
			if !strings.Contains(body, "Remove ") {
				t.Fatalf("Remove button missing once a key is saved; body=%s", body)
			}

			http.DefaultTransport = stubTransport(http.StatusUnauthorized)
			check(post("apiKey=bad"), c.rejected, "bad")

			check(post("apiKey="), c.rejected, "bad") // blank keeps the saved key
			check(post("clear=1"), c.cleared, "")
		})
	}
}

// TestAdminUserActions covers the self-guards and a success path for each
// user-management action.
func TestAdminUserActions(t *testing.T) {
	sqlDB := newTestDB(t)
	h := &AdminHandler{DB: sqlDB, Tmpl: nopTemplates(), Notifications: notifications.NewStore()}
	router, admin := newAdminRouter(t, sqlDB, h)
	other, err := db.CreateUser(sqlDB, "plex-other", "other-user", "tok", "")
	if err != nil {
		t.Fatal(err)
	}
	post := func(id int64, action string) string {
		return authedRequest(t, sqlDB, router, admin, http.MethodPost, "/admin/users/"+itoa(id)+"/"+action, "", "").Body.String()
	}

	for action, msg := range map[string]string{
		"disable": "Cannot disable your own account",
		"demote":  "Cannot revoke your own admin access",
		"delete":  "Cannot delete your own account",
	} {
		if body := post(admin.ID, action); !strings.Contains(body, msg) {
			t.Errorf("%s self: want %q, body=%s", action, msg, body)
		}
	}
	if body := post(admin.ID, "enable"); strings.Contains(body, "Cannot") {
		t.Errorf("enable self should not be guarded, body=%s", body)
	}
	if body := authedRequest(t, sqlDB, router, admin, http.MethodPost, "/admin/users/abc/promote", "", "").Body.String(); !strings.Contains(body, "Invalid user ID") {
		t.Errorf("bad id: body=%s", body)
	}

	isAdmin := func() bool { ok, _ := db.IsAdmin(sqlDB, other.ID); return ok }
	post(other.ID, "promote")
	if !isAdmin() {
		t.Fatal("promote did not make the user an admin")
	}
	if body := post(other.ID, "disable"); !strings.Contains(body, "Revoke admin access") {
		t.Fatalf("disabling another admin should be rejected, body=%s", body)
	}
	if u, _ := db.GetUserByID(sqlDB, other.ID); u == nil || !u.IsEnabled {
		t.Fatalf("admin should remain enabled after rejected disable: %+v", u)
	}
	post(other.ID, "demote")
	if isAdmin() {
		t.Fatal("demote did not remove admin")
	}
	post(other.ID, "disable")
	if u, _ := db.GetUserByID(sqlDB, other.ID); u == nil || u.IsEnabled {
		t.Fatalf("disable: user = %+v", u)
	}
	// Promoting a disabled user enables them so UI state stays consistent with auth.
	post(other.ID, "promote")
	if u, _ := db.GetUserByID(sqlDB, other.ID); u == nil || !u.IsEnabled || !isAdmin() {
		t.Fatalf("promote disabled user: user=%+v isAdmin=%v, want enabled admin", u, isAdmin())
	}
	post(other.ID, "demote")
	post(other.ID, "enable")
	if u, _ := db.GetUserByID(sqlDB, other.ID); u == nil || !u.IsEnabled {
		t.Fatalf("enable: user = %+v", u)
	}
	post(other.ID, "delete")
	if u, _ := db.GetUserByID(sqlDB, other.ID); u != nil {
		t.Fatal("delete left the user in place")
	}
	var titles []string
	for _, n := range h.Notifications.List(admin.ID) {
		titles = append(titles, n.Title+":"+n.Detail)
	}
	if got := strings.Join(titles, ","); !strings.Contains(got, "Promote to admin:other-user") || !strings.Contains(got, "Delete user:") {
		t.Errorf("notifications = %s", got)
	}
}
