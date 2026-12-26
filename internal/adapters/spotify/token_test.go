package spotify

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/drevilish/playlist-lab/internal/crypto"
	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/db/dbtest"
)

const testSecret = "test-secret"

func newTestUser(t *testing.T, sqlDB *sql.DB) int64 {
	t.Helper()
	res, err := sqlDB.Exec(
		`INSERT INTO users (plex_user_id, plex_username, plex_token, created_at, last_login) VALUES (?, ?, ?, ?, ?)`,
		"plex-1", "tester", "tok", time.Now().UnixMilli(), time.Now().UnixMilli(),
	)
	if err != nil {
		t.Fatalf("insert user: %v", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("LastInsertId: %v", err)
	}
	return id
}

// GetToken's "null means not connected" contract: a user who has never gone
// through Spotify OAuth must get
// back an empty token and a nil error, not an error, so callers can tell
// "not connected" apart from "something went wrong".
func TestGetToken_NeverConnected_ReturnsEmptyNoError(t *testing.T) {
	sqlDB := dbtest.New(t)
	userID := newTestUser(t, sqlDB)

	token, err := GetToken(context.Background(), sqlDB, testSecret, userID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if token != "" {
		t.Fatalf("expected an empty token for a never-connected user, got %q", token)
	}
}

func TestGetToken_ValidUnexpiredToken_DecryptsAndReturns(t *testing.T) {
	sqlDB := dbtest.New(t)
	userID := newTestUser(t, sqlDB)

	encrypted, err := crypto.Encrypt("real-access-token", testSecret)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if err := db.SaveSpotifyTokens(sqlDB, userID, encrypted, "", time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("SaveSpotifyTokens: %v", err)
	}

	token, err := GetToken(context.Background(), sqlDB, testSecret, userID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if token != "real-access-token" {
		t.Fatalf("got %q, want the decrypted access token", token)
	}
}

// An expired token with no refresh token to fall back on is the same "not
// connected" case as never having authenticated - no error, just nothing
// usable to hand the caller.
func TestGetToken_ExpiredWithNoRefreshToken_ReturnsEmptyNoError(t *testing.T) {
	sqlDB := dbtest.New(t)
	userID := newTestUser(t, sqlDB)

	encrypted, err := crypto.Encrypt("stale-access-token", testSecret)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if err := db.SaveSpotifyTokens(sqlDB, userID, encrypted, "", time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("SaveSpotifyTokens: %v", err)
	}

	token, err := GetToken(context.Background(), sqlDB, testSecret, userID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if token != "" {
		t.Fatalf("expected an empty token for an expired, unrefreshable session, got %q", token)
	}
}

func TestGetToken_RefreshesWithin60SecondsAndClearsOnPermanent4xx(t *testing.T) {
	t.Run("proactively refreshes when expiring within 60 seconds", func(t *testing.T) {
		sqlDB := dbtest.New(t)
		userID := newTestUser(t, sqlDB)

		access, _ := crypto.Encrypt("old-access", testSecret)
		refresh, _ := crypto.Encrypt("old-refresh", testSecret)
		// Expires in 30s -> inside the 60s refresh window.
		if err := db.SaveSpotifyTokens(sqlDB, userID, access, refresh, time.Now().Add(30*time.Second)); err != nil {
			t.Fatal(err)
		}
		encCID, _ := crypto.Encrypt("cid", testSecret)
		encCSec, _ := crypto.Encrypt("csec", testSecret)
		if err := db.SaveSpotifyCredentials(sqlDB, userID, encCID, encCSec); err != nil {
			t.Fatal(err)
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"access_token":"fresh-access","refresh_token":"fresh-refresh","expires_in":3600}`))
		}))
		defer srv.Close()
		origURL := spotifyTokenURL
		spotifyTokenURL = srv.URL
		defer func() { spotifyTokenURL = origURL }()

		tok, err := GetToken(context.Background(), sqlDB, testSecret, userID)
		if err != nil {
			t.Fatalf("GetToken: %v", err)
		}
		if tok != "fresh-access" {
			t.Fatalf("got %q, want fresh-access", tok)
		}
	})

	t.Run("clears stored tokens on permanent invalid_grant", func(t *testing.T) {
		sqlDB := dbtest.New(t)
		userID := newTestUser(t, sqlDB)

		access, _ := crypto.Encrypt("stale-access", testSecret)
		refresh, _ := crypto.Encrypt("bad-refresh", testSecret)
		if err := db.SaveSpotifyTokens(sqlDB, userID, access, refresh, time.Now().Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}
		encCID, _ := crypto.Encrypt("cid", testSecret)
		encCSec, _ := crypto.Encrypt("csec", testSecret)
		if err := db.SaveSpotifyCredentials(sqlDB, userID, encCID, encCSec); err != nil {
			t.Fatal(err)
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"Refresh token revoked"}`))
		}))
		defer srv.Close()
		origURL := spotifyTokenURL
		spotifyTokenURL = srv.URL
		defer func() { spotifyTokenURL = origURL }()

		if _, err := GetToken(context.Background(), sqlDB, testSecret, userID); err == nil {
			t.Fatal("expected error on invalid_grant")
		}
		if remaining, err := db.GetSpotifyTokens(sqlDB, userID); err != nil || remaining != nil {
			t.Fatalf("expected tokens to be cleared after invalid_grant, got %+v err=%v", remaining, err)
		}
	})
}

func TestGetOAuthURL_UsesPassedRedirectURIWithFallback(t *testing.T) {
	sqlDB := dbtest.New(t)
	userID := newTestUser(t, sqlDB)
	encCID, _ := crypto.Encrypt("cid", testSecret)
	encCSec, _ := crypto.Encrypt("csec", testSecret)
	if err := db.SaveSpotifyCredentials(sqlDB, userID, encCID, encCSec); err != nil {
		t.Fatal(err)
	}

	configured := NewTarget(sqlDB, testSecret, "http://default.local/cb")
	u1, err := configured.GetOAuthURL(context.Background(), userID, "https://app.example/cb")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(u1, "http%3A%2F%2Fdefault.local%2Fcb") {
		t.Fatalf("expected configured RedirectURI to take precedence in %q", u1)
	}

	dynamic := NewTarget(sqlDB, testSecret, "")
	u2, err := dynamic.GetOAuthURL(context.Background(), userID, "https://app.example/cb")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(u2, "https%3A%2F%2Fapp.example%2Fcb") {
		t.Fatalf("expected request redirectURI fallback in %q", u2)
	}
}
