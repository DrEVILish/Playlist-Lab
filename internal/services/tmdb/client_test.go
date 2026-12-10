package tmdb

import (
	"errors"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestExtractListID(t *testing.T) {
	cases := map[string]string{
		"12345":   "12345",
		" 12345 ": "12345",
		"https://www.themoviedb.org/list/8493-a-list": "8493",
		"themoviedb.org/list/8493":                    "8493",
		"not-a-list":                                  "",
	}
	for in, want := range cases {
		if got := extractListID(in); got != want {
			t.Errorf("extractListID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestValidateKeyRequiresKey(t *testing.T) {
	if err := NewClient("").ValidateKey(); err == nil {
		t.Error("expected error for empty API key")
	}
}

func TestDecodeCollectionSearchResponse(t *testing.T) {
	raw := []byte(`{"results":[{"id":1241,"name":"Harry Potter Collection"},{"id":10,"name":"Star Wars Collection"}]}`)
	results, err := decodeCollectionSearchResponse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 || results[0].ID != 1241 || results[0].Name != "Harry Potter Collection" {
		t.Errorf("unexpected results: %+v", results)
	}
}

func TestGetChartValidation(t *testing.T) {
	c := NewClient("dummy")
	if _, err := c.GetChart("movie", "trending", 10); err == nil {
		t.Error("expected error for unsupported chart")
	}
	if _, err := c.GetChart("album", "popular", 10); err == nil {
		t.Error("expected error for unsupported media type")
	}
}

func TestClient_ScrubsAPIKeyFromURLError(t *testing.T) {
	const secretKey = "super-secret-tmdb-api-key"
	c := NewClient(secretKey)
	c.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return nil, errors.New("dial tcp: lookup failed")
	})}

	if _, err := c.GetListItems("12345"); err == nil {
		t.Fatal("expected error from failing transport")
	} else if strings.Contains(err.Error(), secretKey) || strings.Contains(err.Error(), "api_key=") {
		t.Fatalf("GetListItems leaked secret URL query in error: %q", err.Error())
	}

	if err := c.ValidateKey(); err == nil {
		t.Fatal("expected error from failing transport")
	} else if strings.Contains(err.Error(), secretKey) || strings.Contains(err.Error(), "api_key=") {
		t.Fatalf("ValidateKey leaked secret URL query in error: %q", err.Error())
	}
}
