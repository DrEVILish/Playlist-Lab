package ai

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGeminiAndGrokErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		wantAuth bool
	}{
		{"401 is auth error", http.StatusUnauthorized, true},
		{"403 is auth error", http.StatusForbidden, true},
		{"400 is not auth error", http.StatusBadRequest, false},
		{"500 is not auth error", http.StatusInternalServerError, false},
	} {
		t.Run("gemini/"+tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"error":"bad"}`))
			}))
			defer srv.Close()
			restore := SetAPIBasesForTest(srv.URL, srv.URL)
			defer restore()

			_, err := TestGemini(context.Background(), "key")
			if err == nil {
				t.Fatal("expected error")
			}
			var authErr *AuthError
			if got := errors.As(err, &authErr); got != tc.wantAuth {
				t.Fatalf("errors.As(AuthError) = %t, want %t (err=%v)", got, tc.wantAuth, err)
			}
		})

		t.Run("grok/"+tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"error":"bad"}`))
			}))
			defer srv.Close()
			restore := SetAPIBasesForTest(srv.URL, srv.URL)
			defer restore()

			_, err := TestGrok(context.Background(), "key")
			if err == nil {
				t.Fatal("expected error")
			}
			var authErr *AuthError
			if got := errors.As(err, &authErr); got != tc.wantAuth {
				t.Fatalf("errors.As(AuthError) = %t, want %t (err=%v)", got, tc.wantAuth, err)
			}
		})
	}
}
