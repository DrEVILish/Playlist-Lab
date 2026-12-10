package handlers

import (
	"io/fs"
	"net/http"
	"strings"

	"github.com/drevilish/playlist-lab/internal/version"
)

// StaticHandler serves the embedded /static/ tree with cache headers.
//
// go:embed files carry a zero mtime, so http.FileServerFS emits no validator
// on its own. A release build's version changes with every commit, so it
// doubles as the ETag: unchanged assets revalidate with a 304 instead of a
// full download. URLs carrying ?v= change whenever their content does
// (appVersion or the theme manifest hash), so those are cached as immutable.
// "dev" and "-dirty" builds can change content without changing the
// version, so they keep plain no-cache revalidation and no ETag.
func StaticHandler(fsys fs.FS) http.Handler {
	return staticHandler(fsys, version.String())
}

func staticHandler(fsys fs.FS, v string) http.Handler {
	files := http.StripPrefix("/static/", http.FileServerFS(fsys))
	stable := v != "dev" && !strings.HasSuffix(v, "-dirty")
	etag := `W/"` + v + `"`
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !stable {
			w.Header().Set("Cache-Control", "no-cache")
			files.ServeHTTP(w, r)
			return
		}
		if r.URL.Query().Get("v") != "" {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		w.Header().Set("ETag", etag)
		// http.ServeContent answers If-None-Match itself once ETag is set.
		files.ServeHTTP(w, r)
	})
}
