package handlers

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"time"
)

// liveMinGap spaces out pushed fragments: fast progress would otherwise
// redraw the page many times a second.
const liveMinGap = 500 * time.Millisecond

const liveKeepAlive = 25 * time.Second

// fragmentWriter collects what a render func would have sent as a response.
type fragmentWriter struct {
	bytes.Buffer
	header http.Header
	status int
}

func (f *fragmentWriter) Header() http.Header    { return f.header }
func (f *fragmentWriter) WriteHeader(status int) { f.status = status }

// streamFragment keeps one page fragment current over Server-Sent Events:
// it sends what render draws now, then again after each change that alters
// it. render reports whether this was the last state worth showing; the
// client is then told to hang up through a "done" event (hx-sse:close).
func streamFragment(w http.ResponseWriter, r *http.Request, changes <-chan struct{}, render func(http.ResponseWriter) (done bool)) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	keepAlive := time.NewTicker(liveKeepAlive)
	defer keepAlive.Stop()

	last := ""
	for {
		frag := &fragmentWriter{header: http.Header{}}
		done := render(frag)
		switch html := frag.String(); {
		case frag.status >= 400:
			slog.Error("live update could not be drawn", "path", r.URL.Path, "status", frag.status, "response", html)
		case html != last:
			if writeSSEEvent(w, html) != nil {
				return // the browser left
			}
			last = html
		}
		if done {
			fmt.Fprint(w, "event: done\ndata: done\n\n")
			flusher.Flush()
			return
		}
		flusher.Flush()

		select {
		case <-r.Context().Done():
			return
		case <-time.After(liveMinGap):
		}
		for waiting := true; waiting; {
			select {
			case <-changes:
				waiting = false
			case <-keepAlive.C:
				if _, err := fmt.Fprint(w, ": keep-alive\n\n"); err != nil {
					return
				}
				flusher.Flush()
			case <-r.Context().Done():
				return
			}
		}
	}
}
