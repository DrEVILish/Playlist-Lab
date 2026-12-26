package handlers

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/drevilish/playlist-lab/internal/auth"
	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/logging"
	"github.com/drevilish/playlist-lab/internal/session"
)

// clientIP reads the client IP extracted by chi's ClientIPFrom* middleware
// (falling back to the direct TCP peer in r.RemoteAddr when middleware wasn't
// installed or XFF was absent).
func clientIP(r *http.Request) string {
	if ip := middleware.GetClientIP(r.Context()); ip != "" {
		return ip
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap().String()
	}
	return host
}

type AuthHandler struct {
	DB     *sql.DB
	Plex   *auth.PlexClient
	Store  *session.Store
	Secure bool
	Tmpl   *Templates
}

func RegisterAuth(r chi.Router, h *AuthHandler) {
	r.Get("/login", h.loginPage)
	r.Post("/auth/start", h.start)
	r.Post("/auth/poll", h.poll)
	r.Post("/auth/logout", h.logout)
	r.Get("/auth/callback", h.callback)
}

// callback is where Plex redirects the popup/tab after the user approves
// sign-in (the AuthURL forwardUrl built in start/poll below); without this
// route every real login 404'd. The actual
// login completion happens via /auth/poll on the original tab, not here -
// this page only has to tell the user that and get out of the way.
func (h *AuthHandler) callback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	fmt.Fprint(w, `<!doctype html><html><head><meta charset="utf-8">
<title>Signed in - Playlist Lab</title></head>
<body style="font-family:system-ui,sans-serif;background:#0a1018;color:#e8ecf1;display:flex;align-items:center;justify-content:center;min-height:100vh;margin:0">
<div style="text-align:center;max-width:22rem">
<p style="font-size:2rem">&#10003;</p>
<h1 style="font-size:1.25rem">Signed in with Plex</h1>
<p>You can close this tab and return to Playlist Lab - it will finish logging you in automatically.</p>
</div>
<script>setTimeout(function(){ window.close(); }, 1500);</script>
</body></html>`)
}

func (h *AuthHandler) loginPage(w http.ResponseWriter, r *http.Request) {
	expired := r.URL.Query().Get("expired") == "1"
	if u := auth.CurrentUser(r); u != nil {
		if !expired {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		// ?expired=1 (redirectToReauth) ends the session only when Plex
		// really does reject this user's token, so a stray link can't log
		// anyone out.
		if _, err := h.Plex.GetUserInfo(u.PlexToken); !isPlexAuthError(err) {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		if sid := auth.SessionID(r); sid != "" {
			logging.Check(h.Store.Destroy(sid))
		}
		session.ClearCookie(w, h.Secure)
	}
	h.Tmpl.RenderPage(w, r, "login", map[string]any{"User": nil, "Expired": expired})
}

// start begins the Plex PIN flow and returns an HTMX fragment: a link to
// open Plex sign-in in a new tab, plus a polling element that calls /poll
// every 2s until authenticated (driven declaratively by hx-trigger).
func (h *AuthHandler) start(w http.ResponseWriter, r *http.Request) {
	pin, err := h.Plex.StartAuth()
	if err != nil {
		slog.Error("failed to start Plex auth", "error", err)
		http.Error(w, "Failed to start authentication", http.StatusInternalServerError)
		return
	}
	authURL := h.Plex.AuthURL(pin.Code, baseURLOf(r)+"/auth/callback")
	h.Tmpl.RenderPartial(w, "partials/auth_pending.html", map[string]any{
		"AuthURL":   authURL,
		"PinID":     pin.ID,
		"Code":      pin.Code,
		"OpenPopup": true,
	})
}

func (h *AuthHandler) poll(w http.ResponseWriter, r *http.Request) {
	pinID, _ := strconv.Atoi(r.FormValue("pinId"))
	code := r.FormValue("code")
	if pinID == 0 || code == "" {
		http.Error(w, "pinId and code are required", http.StatusBadRequest)
		return
	}

	pin, err := h.Plex.PollAuth(pinID, code)
	if err != nil {
		slog.Error("failed to poll Plex auth", "error", err)
		h.Tmpl.RenderPartial(w, "partials/auth_pending.html", map[string]any{
			"AuthURL": h.Plex.AuthURL(code, baseURLOf(r)+"/auth/callback"),
			"PinID":   pinID, "Code": code, "Error": "Failed to check authentication status.",
		})
		return
	}
	if pin == nil {
		h.Tmpl.RenderPartial(w, "partials/auth_expired.html", nil)
		return
	}
	if pin.AuthToken == "" {
		// Not yet authorized - keep polling.
		h.Tmpl.RenderPartial(w, "partials/auth_pending.html", map[string]any{
			"AuthURL": h.Plex.AuthURL(code, baseURLOf(r)+"/auth/callback"),
			"PinID":   pinID, "Code": code,
		})
		return
	}

	userInfo, err := h.Plex.GetUserInfo(pin.AuthToken)
	if err != nil {
		slog.Error("failed to get Plex user info", "error", err)
		h.Tmpl.RenderPartial(w, "partials/auth_error.html", map[string]any{"Message": "Failed to complete authentication."})
		return
	}

	user, enabled, err := h.handleLogin(userInfo, pin.AuthToken)
	if err != nil {
		slog.Error("login failed", "error", err)
		h.Tmpl.RenderPartial(w, "partials/auth_error.html", map[string]any{"Message": "Failed to complete authentication."})
		return
	}
	if !enabled {
		h.Tmpl.RenderPartial(w, "partials/auth_error.html", map[string]any{
			"Message": "Your account has not been approved. Please contact the server admin.",
		})
		return
	}

	sid, err := session.NewSessionID()
	if err != nil {
		httpError(w, r, err, "internal error", http.StatusInternalServerError)
		return
	}
	data := &session.Data{
		UserID: user.ID, PlexUserID: user.PlexUserID,
		UserAgent: r.UserAgent(), IP: clientIP(r),
		CreatedAt: time.Now().Unix(), LastSeenAt: time.Now().Unix(),
	}
	if err := h.Store.Save(sid, data); err != nil {
		slog.Error("failed to save session", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	session.SetCookie(w, sid, h.Secure)

	// HTMX redirect: the client-side lib reads this response header and
	// navigates the whole page.
	w.Header().Set("HX-Redirect", "/")
	w.WriteHeader(http.StatusOK)
}

func (h *AuthHandler) logout(w http.ResponseWriter, r *http.Request) {
	sid := auth.SessionID(r)
	if sid != "" {
		logging.Check(h.Store.Destroy(sid))
	}
	session.ClearCookie(w, h.Secure)
	w.Header().Set("HX-Redirect", "/login")
	w.WriteHeader(http.StatusOK)
}

// handleLogin completes a login: create/update the
// user, auto-admin the first ever user, and re-verify Plex Home/friend
// membership for every non-admin login.
func (h *AuthHandler) handleLogin(userInfo *auth.PlexUser, token string) (*db.User, bool, error) {
	plexUserID := strconv.Itoa(userInfo.ID)
	username := userInfo.DisplayName()

	user, err := db.GetUserByPlexID(h.DB, plexUserID)
	isNew := errors.Is(err, db.ErrUserNotFound)
	if isNew {
		user, err = db.CreateLoginUser(h.DB, plexUserID, username, token, userInfo.Thumb)
		if err != nil {
			return nil, false, err
		}
		slog.Info("new user created", "plexUserId", plexUserID, "username", username)
	} else if err != nil {
		return nil, false, err
	} else {
		logging.Check(db.UpdateUserLogin(h.DB, user.ID))
		logging.Check(db.UpdateUserToken(h.DB, user.ID, token))
		user.PlexToken = token
		logging.Check(db.UpdateUserProfile(h.DB, user.ID, username, userInfo.Thumb))
		slog.Info("user logged in", "plexUserId", plexUserID, "username", username)
	}

	isAdmin := logging.Value(db.IsAdmin(h.DB, user.ID))
	if !isAdmin && !user.AccessManaged {
		admin, err := db.GetFirstAdmin(h.DB)
		if err != nil {
			return nil, false, err
		}
		if err := h.reverifyMembership(admin, user, userInfo.ID); err != nil {
			return nil, false, err
		}
	}

	user, err = db.GetUserByID(h.DB, user.ID)
	if err != nil {
		return nil, false, err
	}
	isAdmin = logging.Value(db.IsAdmin(h.DB, user.ID))
	return user, user.IsEnabled || isAdmin, nil
}

// Either Plex list can grant access. Both must succeed before revoking it.
func (h *AuthHandler) reverifyMembership(admin, user *db.User, plexUserID int) error {
	homeUsers, homeErr := h.Plex.GetHomeUsers(admin.PlexToken)
	approved := slices.Contains(homeUsers, plexUserID)
	if !approved {
		friends, friendsErr := h.Plex.GetFriends(admin.PlexToken)
		approved = slices.Contains(friends, plexUserID)
		if !approved && (homeErr != nil || friendsErr != nil) {
			slog.Warn("could not verify Plex membership", "homeError", homeErr, "friendsError", friendsErr, "userId", user.ID)
			return nil
		}
	}
	if err := db.SetUserMembershipAccess(h.DB, user.ID, approved); err != nil {
		return err
	}
	if approved {
		if servers, err := db.GetUserServers(h.DB, user.ID); err == nil && len(servers) == 0 {
			// Resolve the friend's own server access tokens from plex.tv before
			// copying so Plex Media Server doesn't 401 on their account token.
			// If we can't resolve them, skip copying and let /setup run.
			if friendServers, serr := h.Plex.GetServers(user.PlexToken); serr == nil && len(friendServers) > 0 {
				tokens := make(map[string]string, len(friendServers))
				for _, fs := range friendServers {
					if fs.ClientIdentifier != "" && fs.AccessToken != "" {
						tokens[fs.ClientIdentifier] = fs.AccessToken
					}
				}
				if len(tokens) > 0 {
					if err := db.CopyServerConfigWithTokens(h.DB, admin.ID, user.ID, tokens); err != nil {
						slog.Warn("could not copy Plex server configuration", "error", err, "userId", user.ID)
					}
				}
			}
		}
	}
	return nil
}
