// Package handlers: cross_import.go imports a Plex playlist into an external
// service (the page always targets YouTube; see defaultTargetID). Progress during matching is reported
// through the shared notification bell like every other background job in
// this app (actionqueue + notifications.Store); the extra per-track review
// step (override a match, mark a track skipped, then execute) needs a
// small session store of its own - see internal/services/crossimport for
// why that's not just another notification.
package handlers

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/go-chi/chi/v5"

	"github.com/drevilish/playlist-lab/internal/adapters"
	"github.com/drevilish/playlist-lab/internal/auth"
	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/logging"
	"github.com/drevilish/playlist-lab/internal/services/actionqueue"
	"github.com/drevilish/playlist-lab/internal/services/crossimport"
	"github.com/drevilish/playlist-lab/internal/services/notifications"
	"github.com/drevilish/playlist-lab/internal/session"
)

type CrossImportHandler struct {
	DB            *sql.DB
	Tmpl          *Templates
	Notifications *notifications.Store
	Queue         *actionqueue.Queue
	Registry      *adapters.Registry
	Sessions      *crossimport.Store
	Store         *session.Store
}

func RegisterCrossImport(r chi.Router, mw *auth.Middleware, h *CrossImportHandler) {
	r.Group(func(r chi.Router) {
		r.Use(mw.RequireAuth)
		r.Get("/cross-import", h.page)
		r.Get("/cross-import/playlists", h.playlists)
		r.Post("/cross-import/match", h.startMatch)
		r.Get("/cross-import/match/{sessionId}/status", h.matchStatus)
		r.Get("/cross-import/match/{sessionId}/stream", h.matchStream)
		r.Post("/cross-import/match/{sessionId}/cancel", h.cancelMatch)
		r.Post("/cross-import/review/{sessionId}/track/{idx}/skip", h.toggleSkip)
		r.Get("/cross-import/review/{sessionId}/track/{idx}/search", h.searchCandidates)
		r.Post("/cross-import/review/{sessionId}/track/{idx}/select", h.selectCandidate)
		r.Post("/cross-import/execute/{sessionId}", h.execute)
		r.Get("/cross-import/history", h.history)

		r.Get("/cross-import/oauth/services", h.oauthServices)
		r.Get("/cross-import/oauth/{service}", h.oauthStart)
		r.Get("/cross-import/oauth/{service}/callback", h.oauthCallback)
		r.Delete("/cross-import/oauth/{service}", h.oauthRevoke)
	})
}

// defaultTargetID is fixed for now: Spotify is also registered as a target,
// but only for its OAuth connection, so the page offers YouTube alone. Kept
// as a registry lookup so offering a second target only needs a form field
// in templates/cross_import.html, not a rewrite of the handler.
const defaultTargetID = "youtube"

func (h *CrossImportHandler) page(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	target, ok := h.Registry.GetTarget(defaultTargetID)

	connected := false
	if ok {
		if oauth, ok := target.(adapters.OAuthCapable); ok {
			connected = logging.Value(oauth.HasValidConnection(r.Context(), user.ID))
		}
	}

	userServer := logging.Value(db.GetUserMusicServer(h.DB, user.ID))
	var plexPlaylists []adapters.PlaylistInfo
	if userServer != nil && h.Registry != nil {
		if src, ok := h.Registry.GetSource("plex"); ok {
			if lister, ok := src.(adapters.PlaylistLister); ok {
				plexPlaylists = logging.Value(lister.ListPlaylists(r.Context(), user.ID))
				for i := range plexPlaylists {
					plexPlaylists[i].CoverURL = ImageProxyURL(plexPlaylists[i].CoverURL)
				}
			}
		}
	}

	h.Tmpl.RenderPage(w, r, "cross_import", map[string]any{
		"User": user, "HasServer": userServer != nil,
		"TargetConnected": connected,
		"PlexPlaylists":   plexPlaylists,
	})
}

func (h *CrossImportHandler) playlists(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	source, ok := h.Registry.GetSource("plex")
	if !ok {
		http.Error(w, "source adapter not available", http.StatusInternalServerError)
		return
	}
	lister, ok := source.(adapters.PlaylistLister)
	if !ok {
		http.Error(w, "source does not support listing playlists", http.StatusBadRequest)
		return
	}
	playlists, err := lister.ListPlaylists(r.Context(), user.ID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	for i := range playlists {
		playlists[i].CoverURL = ImageProxyURL(playlists[i].CoverURL)
	}
	h.Tmpl.RenderPartial(w, "partials/cross_import_playlists.html", map[string]any{"Playlists": playlists})
}

// startMatch enqueues fetch+match as a background action-queue job (same
// pattern as mixes.go's generate) and hands back a progress partial that
// follows matchStream until the job reaches the review phase.
func (h *CrossImportHandler) startMatch(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	playlistID := r.FormValue("playlistId")
	if playlistID == "" {
		http.Error(w, "playlistId is required", http.StatusBadRequest)
		return
	}

	source, ok := h.Registry.GetSource("plex")
	if !ok {
		http.Error(w, "source adapter not available", http.StatusInternalServerError)
		return
	}
	target, ok := h.Registry.GetTarget(defaultTargetID)
	if !ok {
		http.Error(w, "target adapter not available", http.StatusInternalServerError)
		return
	}

	jobID, err := db.CreateCrossImportJob(h.DB, user.ID, "plex", playlistID, defaultTargetID)
	if err != nil {
		httpError(w, r, err, "failed to create job", http.StatusInternalServerError)
		return
	}

	sessionID := rand.Text()
	sess := h.Sessions.New(sessionID, jobID, defaultTargetID, user.ID)
	sess.SetProgress(crossimport.Progress{Phase: crossimport.PhaseFetching})

	// The background job outlives this request (the handler returns well
	// before matching finishes), so it must not inherit r.Context() - that
	// gets cancelled the moment this response is written.
	notificationID := h.Queue.Enqueue(user.ID, "Cross-import: "+playlistID, notifications.TypeImport, func(notificationID string) error {
		return h.runMatch(context.Background(), user.ID, jobID, playlistID, source, target, sess, notificationID)
	})
	sess.SetMatchNotification(notificationID)

	h.Tmpl.RenderPartial(w, "partials/cross_import_live.html", map[string]any{
		"SessionID": sessionID, "Progress": sess.GetProgress(),
	})
}

// runMatch is the background job body: fetch the source playlist's tracks,
// then run them through the target adapter's matcher, updating both the
// session (for the review page) and the notification feed (for the bell) as
// it goes.
func (h *CrossImportHandler) runMatch(ctx context.Context, userID, jobID int64, playlistID string, source adapters.SourceAdapter, target adapters.TargetAdapter, sess *crossimport.Session, notificationID string) error {
	ctx, cancel, ok := sess.MatchContext(ctx)
	if !ok {
		return nil
	}
	defer cancel()

	playlist, tracks, err := source.FetchTracks(ctx, playlistID, userID)
	if sess.IsCancelled() {
		return nil
	}
	if err != nil {
		sess.SetProgress(crossimport.Progress{Phase: crossimport.PhaseError, Message: err.Error()})
		logging.Check(db.UpdateCrossImportJobStatus(h.DB, jobID, "failed"))
		return err
	}
	logging.Check(db.UpdateCrossImportJobPlaylist(h.DB, jobID, playlist.Name, len(tracks)))
	sess.SetPlaylistName(playlist.Name)

	sess.SetProgress(crossimport.Progress{Phase: crossimport.PhaseMatching, Total: len(tracks), PlaylistName: playlist.Name})
	detail := "Matching tracks..."
	h.Notifications.Update(userID, notificationID, notifications.Patch{Detail: &detail})

	progress := func(current, total int) {
		sess.SetProgress(crossimport.Progress{Phase: crossimport.PhaseMatching, Current: current, Total: total, PlaylistName: playlist.Name})
	}
	results, err := target.MatchTracks(ctx, tracks, userID, progress, sess.IsCancelled)
	if sess.IsCancelled() {
		return nil
	}
	if err != nil {
		sess.SetProgress(crossimport.Progress{Phase: crossimport.PhaseError, Message: err.Error()})
		logging.Check(db.UpdateCrossImportJobStatus(h.DB, jobID, "failed"))
		return err
	}

	logging.Check(db.UpdateCrossImportJobStatus(h.DB, jobID, "review"))

	matched := 0
	for _, res := range results {
		if res.Matched {
			matched++
		}
	}
	status := notifications.StatusSuccess
	doneDetail := fmt.Sprintf("Matched %d of %d tracks - ready to review", matched, len(results))
	h.Notifications.Update(userID, notificationID, notifications.Patch{Status: &status, Detail: &doneDetail})
	sess.SetResults(results)
	return nil
}

// matchStatus answers the progress panel's fallback polling, used only while
// matchStream is not connected.
func (h *CrossImportHandler) matchStatus(w http.ResponseWriter, r *http.Request) {
	sessionID := chi.URLParam(r, "sessionId")
	sess, _ := h.Sessions.Get(sessionID, auth.CurrentUser(r).ID)
	h.renderMatch(w, sessionID, sess)
}

// matchStream pushes the progress panel, then the review table once
// matching is done.
func (h *CrossImportHandler) matchStream(w http.ResponseWriter, r *http.Request) {
	sessionID := chi.URLParam(r, "sessionId")
	sess, _ := h.Sessions.Get(sessionID, auth.CurrentUser(r).ID)
	var changes <-chan struct{}
	if sess != nil {
		ch, unsubscribe := sess.Changed.Subscribe()
		defer unsubscribe()
		changes = ch
	}
	streamFragment(w, r, changes, func(w http.ResponseWriter) bool { return h.renderMatch(w, sessionID, sess) })
}

// renderMatch draws the session's current state and reports whether matching
// is over. A nil session is one lost to a server restart or its age limit.
func (h *CrossImportHandler) renderMatch(w http.ResponseWriter, sessionID string, sess *crossimport.Session) (done bool) {
	progress := crossimport.Progress{Phase: crossimport.PhaseError, Message: "this export is no longer available. Choose a playlist to start again."}
	if sess != nil {
		progress = sess.GetProgress()
	}
	if progress.Phase == crossimport.PhaseReview {
		h.renderReview(w, sessionID, sess)
		return true
	}
	h.Tmpl.RenderPartial(w, "partials/cross_import_progress.html", map[string]any{
		"SessionID": sessionID, "Progress": progress,
	})
	return progress.Phase != crossimport.PhaseFetching && progress.Phase != crossimport.PhaseMatching
}

func (h *CrossImportHandler) cancelMatch(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	sessionID := chi.URLParam(r, "sessionId")
	sess, ok := h.Sessions.Get(sessionID, user.ID)
	if !ok {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}
	if notificationID, changed := sess.Cancel(); changed {
		h.Notifications.Dismiss(user.ID, notificationID)
		h.Notifications.Add(user.ID, notifications.TypeImport, "Export to YouTube", "Matching canceled", notifications.StatusSuccess, nil)
		if err := db.DeleteCrossImportJob(h.DB, sess.JobID); err != nil {
			slog.Error("failed to discard canceled cross-import", "jobId", sess.JobID, "error", err)
		}
	}
	progress := sess.GetProgress()
	if progress.Phase != crossimport.PhaseCancelled {
		http.Error(w, "matching has already ended", http.StatusConflict)
		return
	}
	h.Tmpl.RenderPartial(w, "partials/cross_import_progress.html", map[string]any{"Progress": progress})
}

func (h *CrossImportHandler) trackIndex(r *http.Request) (int, error) {
	return strconv.Atoi(chi.URLParam(r, "idx"))
}

func (h *CrossImportHandler) toggleSkip(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	sessionID := chi.URLParam(r, "sessionId")
	sess, ok := h.Sessions.Get(sessionID, user.ID)
	if !ok {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}
	idx, err := h.trackIndex(r)
	if err != nil {
		http.Error(w, "invalid track index", http.StatusBadRequest)
		return
	}
	if !sess.Update(idx, func(m *adapters.MatchResult) { m.Skipped = !m.Skipped }) {
		http.Error(w, "track is no longer available to review", http.StatusConflict)
		return
	}
	h.renderReview(w, sessionID, sess)
}

// renderReview also tallies matched/unmatched/skipped counts for the review
// table's summary bar - Go templates have no arithmetic-over-a-slice
// primitive, so it's cheaper to count once here than to reimplement a loop
// three times in the template.
func (h *CrossImportHandler) renderReview(w http.ResponseWriter, sessionID string, sess *crossimport.Session) {
	results := sess.GetResults()
	matched, skipped := 0, 0
	for _, res := range results {
		switch {
		case res.Skipped:
			skipped++
		case res.Matched:
			matched++
		}
	}
	h.Tmpl.RenderPartial(w, "partials/cross_import_review.html", map[string]any{
		"SessionID": sessionID, "Results": results, "PlaylistName": sess.GetPlaylistName(),
		"MatchedCount": matched, "SkippedCount": skipped,
		"UnmatchedCount": len(results) - matched - skipped, "TotalCount": len(results),
	})
}

// searchCandidates lets the review page re-search the target catalog for a
// track the automatic match got wrong, mirroring POST /api/cross-import/search.
func (h *CrossImportHandler) searchCandidates(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	sessionID := chi.URLParam(r, "sessionId")
	sess, ok := h.Sessions.Get(sessionID, user.ID)
	if !ok {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}
	if sess.GetProgress().Phase != crossimport.PhaseReview {
		http.Error(w, "this export is no longer available to review", http.StatusConflict)
		return
	}
	idx, err := h.trackIndex(r)
	if err != nil {
		http.Error(w, "invalid track index", http.StatusBadRequest)
		return
	}
	query := r.URL.Query().Get("q")
	if query == "" {
		http.Error(w, "q is required", http.StatusBadRequest)
		return
	}
	target, ok := h.Registry.GetTarget(sess.TargetID)
	if !ok {
		http.Error(w, "target adapter not available", http.StatusInternalServerError)
		return
	}
	results, err := target.SearchCatalog(r.Context(), query, user.ID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	h.Tmpl.RenderPartial(w, "partials/cross_import_candidates.html", map[string]any{
		"SessionID": sessionID, "Index": idx, "Candidates": results,
	})
}

func (h *CrossImportHandler) selectCandidate(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	sessionID := chi.URLParam(r, "sessionId")
	sess, ok := h.Sessions.Get(sessionID, user.ID)
	if !ok {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}
	idx, err := h.trackIndex(r)
	if err != nil {
		http.Error(w, "invalid track index", http.StatusBadRequest)
		return
	}
	trackID := r.FormValue("targetTrackId")
	title := r.FormValue("targetTitle")
	artist := r.FormValue("targetArtist")
	if trackID == "" {
		http.Error(w, "targetTrackId is required", http.StatusBadRequest)
		return
	}
	if !sess.Update(idx, func(m *adapters.MatchResult) {
		m.TargetTrackID = trackID
		m.TargetTitle = title
		m.TargetArtist = artist
		m.Matched = true
		m.Skipped = false
		m.Confidence = 100
	}) {
		http.Error(w, "track is no longer available to review", http.StatusConflict)
		return
	}
	h.renderReview(w, sessionID, sess)
}

// execute creates the target playlist from the session's current (possibly
// user-edited) results.
func (h *CrossImportHandler) execute(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	sessionID := chi.URLParam(r, "sessionId")
	sess, ok := h.Sessions.Get(sessionID, user.ID)
	if !ok {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}
	playlistName := strings.TrimSpace(r.FormValue("playlistName"))
	if playlistName == "" {
		http.Error(w, "playlistName is required", http.StatusBadRequest)
		return
	}
	target, ok := h.Registry.GetTarget(sess.TargetID)
	if !ok {
		http.Error(w, "target adapter not available", http.StatusInternalServerError)
		return
	}
	results, ok := sess.BeginExecution()
	if !ok {
		http.Error(w, "this export is no longer available to create", http.StatusConflict)
		return
	}
	jobID := sess.JobID

	h.Queue.Enqueue(user.ID, "Import: "+playlistName, notifications.TypeImport, func(notificationID string) error {
		created := false
		defer func() {
			sess.FinishExecution(created)
			if created {
				h.Sessions.Delete(sessionID)
			}
		}()
		playlistID, name, added, err := target.CreatePlaylist(context.Background(), playlistName, results, user.ID)
		created = err == nil || playlistID != ""
		if err != nil {
			logging.Check(db.UpdateCrossImportJobStatus(h.DB, jobID, "failed"))
			return err
		}

		matched, unmatched, skipped := 0, 0, 0
		var unmatchedTracks []map[string]string
		for _, res := range results {
			switch {
			case res.Skipped:
				skipped++
			case res.Matched:
				matched++
			default:
				unmatched++
				unmatchedTracks = append(unmatchedTracks, map[string]string{
					"title": res.SourceTrack.Title, "artist": res.SourceTrack.Artist,
				})
			}
		}
		unmatchedJSON, _ := json.Marshal(unmatchedTracks)
		if err := db.CompleteCrossImportJob(h.DB, jobID, user.ID, name, added, unmatched, skipped, len(results), string(unmatchedJSON)); err != nil {
			return err
		}

		status := notifications.StatusSuccess
		detail := fmt.Sprintf("Imported %d tracks", added)
		if added < matched {
			status = notifications.StatusError
			detail = fmt.Sprintf("Imported %d of %d matched tracks. The target did not add the rest.", added, matched)
		}
		pct := 100
		h.Notifications.Update(user.ID, notificationID, notifications.Patch{Status: &status, Detail: &detail, Progress: &pct})
		return nil
	})

	renderNotifications(w, h.Tmpl, h.Notifications, user.ID, http.StatusOK)
}

func (h *CrossImportHandler) history(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	jobs, err := db.GetCrossImportJobs(h.DB, user.ID)
	if err != nil {
		httpError(w, r, err, "internal error", http.StatusInternalServerError)
		return
	}
	h.Tmpl.RenderPartial(w, "partials/cross_import_history.html", map[string]any{"Jobs": jobs})
}

// oauthStart/oauthCallback run the OAuth connect flow for whichever target
// adapters implement OAuthCapable (YouTube and Spotify - see main.go's
// registry wiring).
func (h *CrossImportHandler) oauthStart(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	service := chi.URLParam(r, "service")
	target, ok := h.Registry.GetTarget(service)
	if !ok {
		http.Error(w, "unknown service", http.StatusNotFound)
		return
	}
	oauth, ok := target.(adapters.OAuthCapable)
	if !ok {
		http.Error(w, "service does not support OAuth", http.StatusBadRequest)
		return
	}
	redirectURI := fmt.Sprintf("%s://%s/cross-import/oauth/%s/callback", schemeOf(r), r.Host, service)
	authURL, err := oauth.GetOAuthURL(r.Context(), user.ID, redirectURI)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Overwrite whatever `state` the adapter embedded with a random,
	// session-bound nonce checked back in oauthCallback - without this, an
	// attacker can start their own OAuth grant, capture the resulting
	// `code`, and get a logged-in victim to hit this callback URL so the
	// server links the attacker's OAuth account to the victim's session.
	nonce, err := session.NewSessionID()
	if err != nil {
		httpError(w, r, err, "failed to start OAuth flow", http.StatusInternalServerError)
		return
	}
	sid := auth.SessionID(r)
	if err := h.Store.SetOAuthState(sid, user.ID, service+":"+nonce); err != nil {
		httpError(w, r, err, "failed to start OAuth flow", http.StatusInternalServerError)
		return
	}

	parsed, err := url.Parse(authURL)
	if err != nil {
		http.Error(w, "invalid authorization URL", http.StatusInternalServerError)
		return
	}
	q := parsed.Query()
	q.Set("state", nonce)
	parsed.RawQuery = q.Encode()

	http.Redirect(w, r, parsed.String(), http.StatusFound)
}

func (h *CrossImportHandler) oauthCallback(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	service := chi.URLParam(r, "service")
	target, ok := h.Registry.GetTarget(service)
	if !ok {
		http.Error(w, "unknown service", http.StatusNotFound)
		return
	}
	oauth, ok := target.(adapters.OAuthCapable)
	if !ok {
		http.Error(w, "service does not support OAuth", http.StatusBadRequest)
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		http.Error(w, "missing code", http.StatusBadRequest)
		return
	}

	// Single-use nonce check - see oauthStart. A mismatch (or a session
	// with no nonce pending at all) means this callback wasn't the one this
	// browser's own oauthStart initiated, so it's rejected outright rather
	// than trusting the code.
	state := r.URL.Query().Get("state")
	sid := auth.SessionID(r)
	if state == "" || h.Store.ConsumeOAuthState(sid, user.ID, service+":"+state) != nil {
		http.Error(w, "invalid or expired OAuth state", http.StatusBadRequest)
		return
	}

	redirectURI := fmt.Sprintf("%s://%s/cross-import/oauth/%s/callback", schemeOf(r), r.Host, service)
	if err := oauth.HandleOAuthCallback(r.Context(), code, user.ID, redirectURI); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, "/cross-import", http.StatusFound)
}

// oauthServices lists every registered target that supports OAuth, with whether the current
// user has a valid connection. Shared by both Settings' "Connected
// Services" section and Cross-Import's reconnect/disconnect control so
// there's one source of truth for "what's connected" instead of two.
type oauthServiceStatus struct {
	ID, Name  string
	Connected bool
}

func (h *CrossImportHandler) oauthServices(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	var services []oauthServiceStatus
	for _, target := range h.Registry.ListTargets() {
		oauth, ok := target.(adapters.OAuthCapable)
		if !ok {
			continue
		}
		connected := logging.Value(oauth.HasValidConnection(r.Context(), user.ID))
		services = append(services, oauthServiceStatus{ID: target.Meta().ID, Name: target.Meta().Name, Connected: connected})
	}
	h.Tmpl.RenderPartial(w, "partials/oauth_services.html", map[string]any{"Services": services})
}

// oauthRevoke removes the
// stored OAuth connection, then re-renders the same services list so
// whichever page called it (Settings or Cross-Import) sees the updated
// connect/disconnect state immediately.
func (h *CrossImportHandler) oauthRevoke(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	service := chi.URLParam(r, "service")
	target, ok := h.Registry.GetTarget(service)
	if !ok {
		http.Error(w, "unknown service", http.StatusNotFound)
		return
	}
	oauth, ok := target.(adapters.OAuthCapable)
	if !ok {
		http.Error(w, "service does not support OAuth revocation", http.StatusBadRequest)
		return
	}
	if err := oauth.RevokeConnection(r.Context(), user.ID); err != nil {
		h.Notifications.Add(user.ID, notifications.TypeAction, "Disconnect "+service, err.Error(), notifications.StatusError, nil)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.Notifications.Add(user.ID, notifications.TypeAction, "Disconnect "+service, "Disconnected", notifications.StatusSuccess, nil)
	h.oauthServices(w, r)
}

var trustedProxies atomic.Pointer[[]netip.Prefix]

// SetTrustedProxies configures which reverse-proxy peer prefixes may supply
// forwarded headers such as X-Forwarded-Proto. Passing nil disables proxy
// header trust.
func SetTrustedProxies(prefixes []netip.Prefix) {
	if len(prefixes) == 0 {
		trustedProxies.Store(nil)
		return
	}
	cp := append([]netip.Prefix(nil), prefixes...)
	trustedProxies.Store(&cp)
}

func isTrustedProxyPeer(r *http.Request) bool {
	p := trustedProxies.Load()
	if p == nil || len(*p) == 0 {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap().WithZone("")
	for _, prefix := range *p {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// schemeOf reports the scheme the client actually used, even when this
// process itself only ever speaks plain HTTP behind a TLS-terminating
// reverse proxy - r.TLS is nil in that case, so a trusted proxy is expected
// to forward what it saw via X-Forwarded-Proto.
func schemeOf(r *http.Request) string {
	if isTrustedProxyPeer(r) {
		if vals := r.Header.Values("X-Forwarded-Proto"); len(vals) > 0 {
			raw := vals[len(vals)-1]
			if i := strings.LastIndexByte(raw, ','); i >= 0 {
				raw = raw[i+1:]
			}
			switch strings.ToLower(strings.TrimSpace(raw)) {
			case "https":
				return "https"
			case "http":
				return "http"
			}
		}
	}
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

// baseURLOf builds this request's own scheme://host, for constructing a
// redirect/callback URL that will actually resolve back to whatever
// hostname the client used (LAN IP, public domain, etc.) instead of a
// single statically-configured value that can only ever be right for one
// of them - see auth.go's login flow, which hit exactly this bug via a
// PUBLIC_URL config default of http://127.0.0.1:3001.
func baseURLOf(r *http.Request) string {
	return schemeOf(r) + "://" + r.Host
}
