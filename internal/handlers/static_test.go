package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"
)

func TestStaticHandlerCaching(t *testing.T) {
	fsys := fstest.MapFS{"app.js": {Data: []byte("x")}}
	get := func(h http.Handler, url, inm string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, url, nil)
		if inm != "" {
			req.Header.Set("If-None-Match", inm)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	h := staticHandler(fsys, "v3-abc1234")
	rec := get(h, "/static/app.js?v=v3-abc1234", "")
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("versioned: code=%d cc=%q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	rec = get(h, "/static/app.js", "")
	if rec.Header().Get("Cache-Control") != "no-cache" || rec.Header().Get("ETag") != `W/"v3-abc1234"` {
		t.Fatalf("unversioned: cc=%q etag=%q", rec.Header().Get("Cache-Control"), rec.Header().Get("ETag"))
	}
	if rec = get(h, "/static/app.js", `W/"v3-abc1234"`); rec.Code != http.StatusNotModified {
		t.Fatalf("matching If-None-Match: code=%d, want 304", rec.Code)
	}
	if rec = get(h, "/static/app.js", `W/"v3-old0000"`); rec.Code != 200 {
		t.Fatalf("stale If-None-Match: code=%d, want 200", rec.Code)
	}

	for _, v := range []string{"dev", "v3-abc1234-dirty"} {
		rec = get(staticHandler(fsys, v), "/static/app.js?v="+v, "")
		if rec.Header().Get("Cache-Control") != "no-cache" || rec.Header().Get("ETag") != "" {
			t.Fatalf("%s build: cc=%q etag=%q", v, rec.Header().Get("Cache-Control"), rec.Header().Get("ETag"))
		}
	}
}
