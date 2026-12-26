package auth

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/logging"
	"github.com/drevilish/playlist-lab/internal/session"
)

type contextKey int

const (
	userContextKey contextKey = iota
	sessionIDContextKey
	sessionCheckedContextKey
)

// CurrentUser returns the authenticated user attached by RequireAuth or
// OptionalAuth, or nil if the request is unauthenticated.
func CurrentUser(r *http.Request) *db.User {
	u, _ := r.Context().Value(userContextKey).(*db.User)
	return u
}

// SessionID returns the request's session cookie value, set by
// WithSession. Used by handlers that mutate the session (login, logout).
func SessionID(r *http.Request) string {
	sid, _ := r.Context().Value(sessionIDContextKey).(string)
	return sid
}

// Middleware bundles the dependencies auth checks need.
type Middleware struct {
	DB      *sql.DB
	Store   *session.Store
	Secure  bool
	DevMode bool // NODE_ENV != production
	DevAuto bool // DEV_NO_AUTH=true
}

// WithSession reads the session cookie (creating a fresh, unsaved id if
// absent) and stashes both the session id and, if present, its data's
// derived user on the request context. Must run before RequireAuth/
// RequireAdmin/OptionalAuth.
func (m *Middleware) WithSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sid := ""
		if c, err := r.Cookie(session.CookieName); err == nil {
			sid = c.Value
		}
		ctx := context.WithValue(r.Context(), sessionIDContextKey, sid)
		r = r.WithContext(ctx)
		next.ServeHTTP(w, r)
	})
}

func (m *Middleware) currentSessionData(r *http.Request) *session.Data {
	sid := SessionID(r)
	if sid == "" {
		return nil
	}
	data, err := m.Store.Get(sid)
	if err != nil {
		if !errors.Is(err, session.ErrNotFound) {
			logging.Check(err)
		}
		return nil
	}
	return data
}

func (m *Middleware) touchSession(w http.ResponseWriter, r *http.Request, data *session.Data) {
	if data == nil || data.UserID == 0 {
		return
	}
	sid := SessionID(r)
	if sid == "" {
		return
	}
	// Throttled internally (session.touchLastSeenInterval) - safe to
	// call on every request. Re-sends the cookie whenever DB expiry slides
	// forward so browser and server stay aligned.
	if m.Store.TouchLastSeen(sid, data) {
		session.SetCookie(w, sid, m.Secure)
	}
}

// RequireAuth rejects unauthenticated requests (with a dev-only auto-login
// bypass gated on DEV_NO_AUTH + non-production).
func (m *Middleware) RequireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if CurrentUser(r) != nil {
			next.ServeHTTP(w, r)
			return
		}
		var data *session.Data
		if checked, _ := r.Context().Value(sessionCheckedContextKey).(bool); !checked {
			data = m.currentSessionData(r)
		}

		if (data == nil || data.UserID == 0) && m.DevAuto && m.DevMode {
			if first, err := db.GetFirstUser(m.DB); err == nil {
				data = &session.Data{UserID: first.ID, PlexUserID: first.PlexUserID}
			}
		}

		if data == nil || data.UserID == 0 {
			slog.Debug("rejected unauthenticated request", "method", r.Method, "path", r.URL.Path, "hadCookie", SessionID(r) != "")
			redirectToLoginOrJSONError(w, r, "AUTH_REQUIRED", "Authentication required")
			return
		}

		user, err := db.GetUserByID(m.DB, data.UserID)
		if err != nil {
			if errors.Is(err, db.ErrUserNotFound) {
				slog.Warn("session references a user that no longer exists, destroying it", "userId", data.UserID)
				logging.Check(m.Store.Destroy(SessionID(r)))
				redirectToLoginOrJSONError(w, r, "AUTH_INVALID", "Invalid session")
				return
			}
			slog.Error("failed to load user for session", "userId", data.UserID, "error", err)
			writeJSONError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "Internal server error")
			return
		}

		if !m.canAccess(user) {
			slog.Warn("rejected disabled user", "userId", user.ID)
			writeJSONError(w, http.StatusForbidden, "USER_DISABLED", "Your account has been disabled. Contact the server admin.")
			return
		}

		m.touchSession(w, r, data)
		ctx := context.WithValue(r.Context(), userContextKey, user)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (m *Middleware) canAccess(user *db.User) bool {
	if user.IsEnabled {
		return true
	}
	isAdmin := logging.Value(db.IsAdmin(m.DB, user.ID))
	return isAdmin
}

// RequireAdmin must run after RequireAuth.
func (m *Middleware) RequireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := CurrentUser(r)
		if user == nil {
			writeJSONError(w, http.StatusUnauthorized, "AUTH_REQUIRED", "Authentication required")
			return
		}
		isAdmin, err := db.IsAdmin(m.DB, user.ID)
		if err != nil || !isAdmin {
			logging.Check(err)
			writeJSONError(w, http.StatusForbidden, "ADMIN_REQUIRED", "Admin privileges required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequirePlexOwner gates the Collections page to users
// whose linked Plex server they actually own - Plex's own "owned" flag on
// the account/server pairing, not this app's separate db.IsAdmin instance
// flag (which gates unrelated things like Settings' admin tabs). Must run
// after RequireAuth.
func (m *Middleware) RequirePlexOwner(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := CurrentUser(r)
		if user == nil {
			writeJSONError(w, http.StatusUnauthorized, "AUTH_REQUIRED", "Authentication required")
			return
		}
		servers, err := db.GetUserServers(m.DB, user.ID)
		owns := false
		for _, s := range servers {
			if s.IsOwner {
				owns = true
				break
			}
		}
		if err != nil || !owns {
			logging.Check(err)
			writeJSONError(w, http.StatusForbidden, "PLEX_OWNER_REQUIRED", "Only the Plex server owner can manage collections")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// OptionalAuth attaches a user if a valid session exists, without
// rejecting the request otherwise.
func (m *Middleware) OptionalAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/static/") {
			next.ServeHTTP(w, r)
			return
		}
		data := m.currentSessionData(r)
		if data == nil || data.UserID == 0 {
			r = r.WithContext(context.WithValue(r.Context(), sessionCheckedContextKey, true))
			next.ServeHTTP(w, r)
			return
		}
		if user, err := db.GetUserByID(m.DB, data.UserID); err == nil && m.canAccess(user) {
			m.touchSession(w, r, data)
			r = r.WithContext(context.WithValue(r.Context(), userContextKey, user))
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSONError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"error":{"code":"` + code + `","message":"` + message + `","statusCode":` + strconv.Itoa(status) + `}}`))
}

// redirectToLoginOrJSONError sends a browser tab loading a page straight to
// the login screen instead of the raw JSON body every other 401 in this app
// returns. Server-rendered pages have no client-side shell to fall back
// on, so a plain top-level navigation
// (GET, no HX-Request header - the header htmx adds to every request it
// makes, so its absence means this wasn't triggered by an in-app htmx call)
// gets a 302 to /login. htmx-driven requests and non-GET requests keep the
// JSON error: an in-app fetch expects a body it can react to, not a
// redirect it would just follow into a login page rendered inside a modal.
func redirectToLoginOrJSONError(w http.ResponseWriter, r *http.Request, code, message string) {
	if r.Method == http.MethodGet && r.Header.Get("HX-Request") != "true" {
		http.Redirect(w, r, "/login", http.StatusFound)
		return
	}
	writeJSONError(w, http.StatusUnauthorized, code, message)
}
