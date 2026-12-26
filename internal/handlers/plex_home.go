// Plex Home users: browse the other managed/Home users on the admin's Plex
// account and copy one of their playlists into the current user's own
// account. Surfaced as an "Import" source, since that's playlist import
// rather than playlist management; there is no per-user playlist
// management (reordering, cover upload, add/replace tracks) for Home users.
package handlers

import (
	"fmt"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/drevilish/playlist-lab/internal/auth"
	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/logging"
	"github.com/drevilish/playlist-lab/internal/services/notifications"
	"github.com/drevilish/playlist-lab/internal/services/plex"
)

func RegisterPlexHome(r chi.Router, mw *auth.Middleware, h *ImportHandler) {
	r.Group(func(r chi.Router) {
		r.Use(mw.RequireAuth)
		r.Get("/import/plex-home/users", h.plexHomeUsers)
		r.Get("/import/plex-home/users/{homeUserId}/playlists", h.plexHomeUserPlaylists)
		r.Post("/import/plex-home/playlists/{playlistId}/copy", h.plexHomeCopyPlaylist)
	})
}

func (h *ImportHandler) plexHomeUsers(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	if user.PlexToken == "" {
		// http.Error's plain-text 4xx body is dropped on the floor by
		// layout.html's htmx.config.noSwap ('4xx' is in the skip list, app-
		// wide, so raw error text never dumps into a swap target) - which
		// left this section's "Loading Plex Home users..." placeholder
		// stuck forever with no visible failure. Render the same partial's
		// error state (200, still swaps) instead so the loading text always
		// resolves to something.
		h.Tmpl.RenderPartial(w, "partials/plex_home_users.html", map[string]any{"Error": "No Plex token found."})
		return
	}
	users, err := h.PlexAuth.GetHomeUsersDetailed(user.PlexToken)
	if err != nil {
		logging.Check(err)
		h.Tmpl.RenderPartial(w, "partials/plex_home_users.html", map[string]any{"Error": "Couldn't list Plex Home users. This needs a Plex Home on plex.tv; try again later if you have one."})
		return
	}
	h.Tmpl.RenderPartial(w, "partials/plex_home_users.html", map[string]any{"Users": users})
}

func (h *ImportHandler) plexHomeUserPlaylists(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	homeUserID := chi.URLParam(r, "homeUserId")

	if user.PlexToken == "" {
		http.Error(w, "No Plex token found", http.StatusBadRequest)
		return
	}
	userServer, err := db.GetUserMusicServer(h.DB, user.ID)
	if err != nil || userServer == nil {
		httpError(w, r, err, "No Plex server configured", http.StatusBadRequest)
		return
	}

	// Prefer the home user's own token so only playlists they created show
	// up; fall back to the admin token (showing every playlist on the
	// server, unfiltered) if the switch fails, because a managed (non-guest) user's token doesn't always carry
	// separate library permissions worth failing the whole request over.
	token, err := h.PlexAuth.SwitchToManagedUser(user.PlexToken, homeUserID)
	usedAdminToken := false
	if err != nil {
		logging.Check(err)
		token = plex.ResolveToken(user.PlexToken, userServer.AccessToken.String)
		usedAdminToken = true
	}

	client := plex.NewClient(userServer.ServerURL, token, h.PlexAuth.ClientID, "Playlist Lab")
	playlists, err := client.GetPlaylists()
	if err != nil {
		httpError(w, r, err, "Failed to fetch home user playlists", http.StatusBadGateway)
		return
	}

	type playlistOption struct {
		ID, Name       string
		TrackCount     int
		SourceHomeUser string
	}
	rows := make([]playlistOption, 0, len(playlists))
	for _, p := range playlists {
		if p.PlaylistType != "audio" {
			continue
		}
		rows = append(rows, playlistOption{ID: p.RatingKey, Name: cleanPlaylistName(p.Title), TrackCount: p.LeafCount, SourceHomeUser: homeUserID})
	}

	h.Tmpl.RenderPartial(w, "partials/plex_home_playlists.html", map[string]any{
		"Playlists": rows, "UsedAdminToken": usedAdminToken,
	})
}

// plexHomeCopyPlaylist copies a home user's playlist, always into the
// current user's own account, never to a third home user.
func (h *ImportHandler) plexHomeCopyPlaylist(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	playlistID := chi.URLParam(r, "playlistId")
	logging.Check(r.ParseForm())
	sourceHomeUserID := r.FormValue("sourceHomeUserId")
	newName := r.FormValue("newName")
	if sourceHomeUserID == "" {
		http.Error(w, "sourceHomeUserId is required", http.StatusBadRequest)
		return
	}

	if user.PlexToken == "" {
		http.Error(w, "No Plex token found", http.StatusBadRequest)
		return
	}
	userServer, err := db.GetUserMusicServer(h.DB, user.ID)
	if err != nil || userServer == nil || !userServer.LibraryID.Valid {
		httpError(w, r, err, "No Plex server/library configured", http.StatusBadRequest)
		return
	}

	sourceToken, err := h.PlexAuth.SwitchToManagedUser(user.PlexToken, sourceHomeUserID)
	if err != nil {
		logging.Check(err)
		sourceToken = plex.ResolveToken(user.PlexToken, userServer.AccessToken.String)
	}
	sourceClient := plex.NewClient(userServer.ServerURL, sourceToken, h.PlexAuth.ClientID, "Playlist Lab")

	tracks, err := sourceClient.GetPlaylistTracks(playlistID)
	if err != nil {
		httpError(w, r, err, "Failed to load source playlist", http.StatusBadGateway)
		return
	}
	playlists, err := sourceClient.GetPlaylists()
	if err != nil {
		httpError(w, r, err, "Failed to load source playlist", http.StatusBadGateway)
		return
	}
	var sourceTitle, sourceComposite string
	for _, p := range playlists {
		if p.RatingKey == playlistID {
			sourceTitle, sourceComposite = p.Title, p.Composite
			break
		}
	}
	if newName == "" {
		newName = sourceTitle
	}

	machineID, err := sourceClient.GetMachineIdentifier()
	if err != nil {
		httpError(w, r, err, "Failed to reach Plex server", http.StatusBadGateway)
		return
	}
	trackURIs := make([]string, 0, len(tracks))
	for _, t := range tracks {
		if t.RatingKey != "" {
			trackURIs = append(trackURIs, sourceClient.BuildTrackURI(t.RatingKey, machineID))
		}
	}

	targetToken := plex.ResolveToken(user.PlexToken, userServer.AccessToken.String)
	targetClient := plex.NewClient(userServer.ServerURL, targetToken, h.PlexAuth.ClientID, "Playlist Lab")
	libraryURI := targetClient.BuildLibraryURI(userServer.LibraryID.String, machineID)
	newPlaylist, err := targetClient.CreatePlaylist(newName, libraryURI, trackURIs)
	if err != nil {
		httpError(w, r, err, "Failed to create playlist", http.StatusBadGateway)
		return
	}

	if sourceComposite != "" {
		if err := sourceClient.CopyPlaylistPosterTo(targetClient, newPlaylist.RatingKey, sourceComposite); err != nil {
			// Non-fatal: the playlist itself already exists with its tracks.
			slog.Warn("plex-home copy: failed to copy cover art", "error", err, "playlistId", playlistID)
		}
	}

	progress := 100
	h.Notifications.Add(user.ID, notifications.TypeImport, fmt.Sprintf("Imported from Plex Home: %s", newName), "Added", notifications.StatusSuccess, &progress)
	renderNotifications(w, h.Tmpl, h.Notifications, user.ID, http.StatusOK)
}
