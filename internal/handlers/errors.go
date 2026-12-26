package handlers

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/drevilish/playlist-lab/internal/auth"
)

// Recoverer replaces chi/middleware.Recoverer with one that renders the
// themed error page instead of chi's plain-text 500, while
// keeping the same "log the panic + stack trace, then answer 500" behavior.
// Registered in cmd/server/main.go in place of middleware.Recoverer.
type startedResponseWriter struct {
	http.ResponseWriter
	started bool
}

func (w *startedResponseWriter) WriteHeader(code int) {
	w.started = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *startedResponseWriter) Write(b []byte) (int, error) {
	w.started = true
	return w.ResponseWriter.Write(b)
}

func (w *startedResponseWriter) Flush() {
	w.started = true
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *startedResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func Recoverer(tmpl *Templates) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sw := &startedResponseWriter{ResponseWriter: w}
			defer func() {
				if rvr := recover(); rvr != nil {
					if rvr == http.ErrAbortHandler {
						panic(rvr)
					}
					slog.Error("panic recovered", "error", rvr, "path", r.URL.Path, "stack", string(debug.Stack()))
					if !sw.started {
						tmpl.RenderErrorPage(w, r, http.StatusInternalServerError, "Something went wrong",
							"An unexpected error occurred. Try again, or head back home.")
					}
				}
			}()
			next.ServeHTTP(sw, r)
		})
	}
}

type failure struct {
	err error
	at  string
}

type failureKey struct{}

// httpError answers like http.Error and hands the underlying error to
// LogFailures: the user sees the short message, the log line gets the cause.
func httpError(w http.ResponseWriter, r *http.Request, err error, msg string, code int) {
	if f, ok := r.Context().Value(failureKey{}).(*failure); ok {
		f.err = err
		if _, file, line, ok := runtime.Caller(1); ok {
			f.at = filepath.Base(file) + ":" + strconv.Itoa(line)
		}
	}
	http.Error(w, msg, code)
}

// LogFailures records HTTP request outcomes via slog: 5xx as Error, 4xx
// (excluding 401/404 that no error caused) as Warn, slow non-SSE requests (>2s) as Warn,
// and normal 2xx/3xx requests as Debug. Skips static assets and favicon.
func LogFailures(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/static/") || r.URL.Path == "/favicon.ico" {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		body := &cappedBuffer{max: 300}
		ww.Tee(body)
		var cause failure
		next.ServeHTTP(ww, r.WithContext(context.WithValue(r.Context(), failureKey{}, &cause)))
		status := ww.Status()
		if status == 0 {
			status = http.StatusOK
		}
		durMs := time.Since(start).Milliseconds()
		isStream := strings.HasSuffix(r.URL.Path, "/stream")
		attrs := []any{
			"component", "http",
			"method", r.Method,
			"path", r.URL.Path,
			"status", status,
			"bytes", ww.BytesWritten(),
			"durationMs", durMs,
		}
		if u := auth.CurrentUser(r); u != nil {
			attrs = append(attrs, "userId", u.ID)
		}
		hasCause := cause.err != nil && !errors.Is(cause.err, sql.ErrNoRows)
		if hasCause {
			attrs = append(attrs, "error", cause.err, "at", cause.at)
		}
		routine := status == http.StatusUnauthorized || status == http.StatusNotFound
		if status >= 400 && (hasCause || !routine) {
			if msg := strings.TrimSpace(body.String()); msg != "" && !strings.HasPrefix(msg, "<") {
				attrs = append(attrs, "message", msg)
			}
			if status >= 500 {
				slog.Error("request failed", attrs...)
			} else {
				slog.Warn("request rejected", attrs...)
			}
			return
		}
		if !isStream && durMs >= 2000 {
			slog.Warn("slow request", attrs...)
			return
		}
		slog.Debug("request", attrs...)
	})
}

type cappedBuffer struct {
	bytes.Buffer
	max int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.Len(); room > 0 {
		if len(p) > room {
			b.Buffer.Write(p[:room])
		} else {
			b.Buffer.Write(p)
		}
	}
	return len(p), nil
}

// clientError receives browser-side failures (script errors, htmx network
// failures, rejected requests) posted by layout.html, so problems a user
// only saw as a toast are also in the server log.
func clientError(w http.ResponseWriter, r *http.Request) {
	var report struct {
		Kind    string `json:"kind"`
		Message string `json:"message"`
		Page    string `json:"page"`
		Source  string `json:"source"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&report); err != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if strings.TrimSpace(report.Kind) == "" && strings.TrimSpace(report.Message) == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	clip := func(s string) string {
		r := []rune(s)
		if len(r) > 500 {
			return string(r[:500])
		}
		return s
	}
	var userID int64
	if u := auth.CurrentUser(r); u != nil {
		userID = u.ID
	}
	slog.Warn("client error", "kind", clip(report.Kind), "message", clip(report.Message),
		"page", clip(report.Page), "source", clip(report.Source), "userId", userID)
	w.WriteHeader(http.StatusNoContent)
}

// RegisterClientErrors mounts the browser error sink for signed-in users.
func RegisterClientErrors(r chi.Router, mw *auth.Middleware) {
	r.With(mw.RequireAuth).Post("/client-errors", clientError)
}
