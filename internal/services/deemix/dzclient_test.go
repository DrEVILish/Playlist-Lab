package deemix

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestGWCall_PersistsSessionCookieAcrossCalls pins the bug a live test just
// caught: gw-light.php requires both the arl cookie AND whatever session
// cookie (sid) Deezer's server sets back on the first response - without a
// cookiejar, every call after login got rejected with "Invalid CSRF token"
// even though the token itself was correct, because the session cookie
// never made it onto the second request.
func TestGWCall_PersistsSessionCookieAcrossCalls(t *testing.T) {
	var sawSessionCookieOnSecondCall bool
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		arl, _ := r.Cookie("arl")
		if arl == nil || arl.Value != "test-arl" {
			t.Errorf("call %d: missing/wrong arl cookie", calls)
		}
		if calls == 1 {
			// login: hand back a session cookie the client must carry
			// forward on every later call.
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "abc123"})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{},
				"results": map[string]any{
					"checkForm": "token-1",
					"USER":      map[string]any{"USER_ID": "1", "OPTIONS": map[string]any{}},
				},
			})
			return
		}
		if sid, _ := r.Cookie("sid"); sid != nil && sid.Value == "abc123" {
			sawSessionCookieOnSecondCall = true
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error":   map[string]any{},
			"results": map[string]any{"SNG_ID": "42"},
		})
	}))
	defer srv.Close()

	c := newDZClient("test-arl")
	c.gwLightURL = srv.URL // test seam - see dzclient.go
	if err := c.login(); err != nil {
		t.Fatalf("login: %v", err)
	}
	if _, err := c.gwCall("song.getData", map[string]any{"SNG_ID": "42"}); err != nil {
		t.Fatalf("gwCall: %v", err)
	}
	if !sawSessionCookieOnSecondCall {
		t.Fatal("session cookie set on login's response never made it onto the next gw call")
	}
}

func TestValidateARLDoesNotReplaceConfiguredCredential(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arl, _ := r.Cookie("arl")
		if arl == nil || arl.Value != "test-candidate" {
			t.Error("validation request did not use the candidate credential")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": map[string]any{"USER": map[string]any{"USER_ID": "0"}}})
	}))
	defer server.Close()
	svc := New(Config{ARL: "test-existing"}, nil, nil)
	svc.dz.gwLightURL = server.URL
	if result := svc.ValidateARL("test-candidate"); result.OK {
		t.Fatal("accepted a rejected credential")
	}
	if svc.ARL() != "test-existing" || svc.LastArlCheck() != nil {
		t.Fatal("candidate validation modified the configured credential or its status")
	}
}

func TestGWTrackContributorsUnmarshal(t *testing.T) {
	t.Run("object", func(t *testing.T) {
		var tr gwTrack
		if err := json.Unmarshal([]byte(`{"SNG_ID":"1","SNG_CONTRIBUTORS":{"main_artist":["Daft Punk"],"featuring":["Pharrell"]}}`), &tr); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(tr.SNG_CONTRIBUTORS["main_artist"]) != 1 || tr.SNG_CONTRIBUTORS["main_artist"][0] != "Daft Punk" {
			t.Fatalf("unexpected main_artist: %#v", tr.SNG_CONTRIBUTORS)
		}
		if len(tr.SNG_CONTRIBUTORS["featuring"]) != 1 || tr.SNG_CONTRIBUTORS["featuring"][0] != "Pharrell" {
			t.Fatalf("unexpected featuring: %#v", tr.SNG_CONTRIBUTORS)
		}
	})

	t.Run("empty array from PHP gateway", func(t *testing.T) {
		var tr gwTrack
		if err := json.Unmarshal([]byte(`{"SNG_ID":"89011885","SNG_CONTRIBUTORS":[]}`), &tr); err != nil {
			t.Fatalf("unexpected error for empty array SNG_CONTRIBUTORS: %v", err)
		}
		if len(tr.SNG_CONTRIBUTORS) != 0 {
			t.Fatalf("expected empty contributors, got %#v", tr.SNG_CONTRIBUTORS)
		}
	})

	t.Run("null", func(t *testing.T) {
		var tr gwTrack
		if err := json.Unmarshal([]byte(`{"SNG_ID":"4006595","SNG_CONTRIBUTORS":null}`), &tr); err != nil {
			t.Fatalf("unexpected error for null SNG_CONTRIBUTORS: %v", err)
		}
		if tr.SNG_CONTRIBUTORS != nil {
			t.Fatalf("expected nil contributors, got %#v", tr.SNG_CONTRIBUTORS)
		}
	})
}
