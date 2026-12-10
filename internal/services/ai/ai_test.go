package ai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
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

			_, err := Test(context.Background(), "gemini", "key")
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

			_, err := Test(context.Background(), "grok", "key")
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

func TestGemini_ThinkingBudgetZeroAndTestMaxTokens16(t *testing.T) {
	var sentBody geminiRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&sentBody); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"OK"}]}}]}`))
	}))
	defer srv.Close()
	defer SetAPIBasesForTest(srv.URL, srv.URL)()

	got, err := Test(context.Background(), "gemini", "key")
	if err != nil {
		t.Fatalf("Test: %v", err)
	}
	if strings.TrimSpace(got) != "OK" {
		t.Fatalf("got %q, want OK", got)
	}
	if sentBody.GenerationConfig == nil {
		t.Fatal("missing generationConfig")
	}
	if sentBody.GenerationConfig.MaxOutputTokens != 16 {
		t.Fatalf("maxOutputTokens = %d, want 16", sentBody.GenerationConfig.MaxOutputTokens)
	}
	if sentBody.GenerationConfig.ThinkingConfig == nil || sentBody.GenerationConfig.ThinkingConfig.ThinkingBudget != 0 {
		t.Fatalf("thinkingConfig = %+v, want ThinkingBudget 0", sentBody.GenerationConfig.ThinkingConfig)
	}
}

func TestParseStringArray_StripsFencesAndProse(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []string
	}{
		{"plain json", `["rock","jazz"]`, []string{"rock", "jazz"}},
		{"markdown fence", "```json\n[\"80s synth\",\"post-punk\"]\n```", []string{"80s synth", "post-punk"}},
		{"surrounding prose", "Here are your queries:\n```json\n[\"queen\", \"bowie\"]\n```\nEnjoy!", []string{"queen", "bowie"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseStringArray(tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("parseStringArray() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestExtractKeywords_KeepsNonASCIILetters(t *testing.T) {
	got := extractKeywords("Songs like Beyoncé and Sigur Rós")
	want := []string{"beyoncé", "sigur", "rós"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("extractKeywords() = %v, want %v", got, want)
	}
}
