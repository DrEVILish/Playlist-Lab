package deemix

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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

func TestGWPHPJSONQuirks(t *testing.T) {
	t.Run("fallback empty array and numeric gain", func(t *testing.T) {
		var tr gwTrack
		raw := `{"SNG_ID":"1","SNG_TITLE":"Song","GAIN":-8.5,"FALLBACK":[],"SNG_CONTRIBUTORS":[]}`
		if err := json.Unmarshal([]byte(raw), &tr); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}
		if tr.GAIN.String() != "-8.5" {
			t.Fatalf("GAIN = %q, want -8.5", tr.GAIN.String())
		}
		if tr.FALLBACK.Ptr() != nil {
			t.Fatalf("expected nil FALLBACK for [], got %#v", tr.FALLBACK.Ptr())
		}
	})

	t.Run("fallback object and string gain", func(t *testing.T) {
		var tr gwTrack
		raw := `{"SNG_ID":"1","GAIN":"-6.2","FALLBACK":{"SNG_ID":"999"}}`
		if err := json.Unmarshal([]byte(raw), &tr); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}
		if tr.GAIN.String() != "-6.2" {
			t.Fatalf("GAIN = %q, want -6.2", tr.GAIN.String())
		}
		if tr.FALLBACK.Ptr() == nil || tr.FALLBACK.Ptr().SNG_ID.String() != "999" {
			t.Fatalf("FALLBACK = %#v, want SNG_ID=999", tr.FALLBACK.Ptr())
		}
	})

	t.Run("expired ARL with OPTIONS as empty array reports clear ARL error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"error":[],"results":{"checkForm":"","USER":{"USER_ID":0,"OPTIONS":[]}}}`))
		}))
		defer server.Close()
		c := newDZClient("expired-arl")
		c.gwLightURL = server.URL
		err := c.login()
		if err == nil || !strings.Contains(err.Error(), "rejected DEEMIX_ARL") {
			t.Fatalf("login() error = %v, want rejected DEEMIX_ARL", err)
		}
	})
}

func TestDZClientConcurrentLoginDeduplicated(t *testing.T) {
	var logins int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("method") == "deezer.getUserData" {
			atomic.AddInt32(&logins, 1)
			time.Sleep(25 * time.Millisecond)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{},
				"results": map[string]any{
					"checkForm": "tok-1",
					"USER":      map[string]any{"USER_ID": "1", "OPTIONS": map[string]any{"license_token": "lic-1"}},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{}, "results": map[string]any{"SNG_ID": "42"}})
	}))
	defer server.Close()

	c := newDZClient("test-arl")
	c.gwLightURL = server.URL
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.gwCall("song.getData", map[string]any{"SNG_ID": "42"}); err != nil {
				t.Errorf("gwCall: %v", err)
			}
		}()
	}
	wg.Wait()
	if got := atomic.LoadInt32(&logins); got != 1 {
		t.Fatalf("concurrent logins = %d, want 1", got)
	}
}

func TestGetTrackURLRefreshesExpiredLicenseAndDetectsExpiredTrackToken(t *testing.T) {
	var logins int32
	gwServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&logins, 1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{},
			"results": map[string]any{
				"checkForm": fmt.Sprintf("tok-%d", n),
				"USER": map[string]any{
					"USER_ID": "1",
					"OPTIONS": map[string]any{
						"license_token": fmt.Sprintf("lic-%d", n),
						"web_hq":        true,
						"web_lossless":  true,
					},
				},
			},
		})
	}))
	defer gwServer.Close()

	var mediaCalls int32
	mediaServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := atomic.AddInt32(&mediaCalls, 1)
		var req struct {
			LicenseToken string   `json:"license_token"`
			TrackTokens  []string `json:"track_tokens"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.TrackTokens[0] == "expired-track-token" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"errors": []map[string]any{{"code": 2000}}}},
			})
			return
		}
		if call == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"errors": []map[string]any{{"code": 2001}}}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"media": []map[string]any{{"sources": []map[string]any{{"url": "https://cdn.example/track.flac"}}}}}},
		})
	}))
	defer mediaServer.Close()

	c := newDZClient("test-arl")
	c.gwLightURL = gwServer.URL
	c.mediaURL = mediaServer.URL

	// Lazy login + 2001 license token refresh retry
	u, err := c.getTrackURL("valid-track-token", "FLAC")
	if err != nil || u != "https://cdn.example/track.flac" {
		t.Fatalf("getTrackURL = (%q, %v), want url and nil err", u, err)
	}
	if atomic.LoadInt32(&logins) != 2 {
		t.Fatalf("expected 2 logins (initial + refresh), got %d", atomic.LoadInt32(&logins))
	}

	// 2000 returns errTrackTokenExpired
	_, err = c.getTrackURL("expired-track-token", "FLAC")
	if !errors.Is(err, errTrackTokenExpired) {
		t.Fatalf("expected errTrackTokenExpired, got %v", err)
	}
}

func TestPublicAPIGetRetriesQuotaAndHTTP429(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		switch n {
		case 1:
			w.WriteHeader(http.StatusTooManyRequests)
		case 2:
			_, _ = w.Write([]byte(`{"error":{"type":"Exception","message":"Quota limit exceeded","code":4}}`))
		default:
			_, _ = w.Write([]byte(`{"bpm":128}`))
		}
	}))
	defer server.Close()

	var out struct {
		BPM float64 `json:"bpm"`
	}
	if err := publicAPIGet(server.URL, &out); err != nil {
		t.Fatalf("publicAPIGet failed: %v", err)
	}
	if out.BPM != 128 || atomic.LoadInt32(&calls) != 3 {
		t.Fatalf("out.BPM=%v calls=%d, want 128 and 3", out.BPM, calls)
	}
}
