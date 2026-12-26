// Package handlers: status.go is the status-reports page, built entirely from data other handlers
// already load: Plex playlists (for the per-source/track/duration tallies),
// db.GetUserMissingTracks (missing count) and db.GetUserRecentExecutions
// (schedule run history), all summed server-side.
package handlers

import (
	"database/sql"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/drevilish/playlist-lab/internal/auth"
	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/logging"
)

type StatusHandler struct {
	DB       *sql.DB
	PlexAuth *auth.PlexClient
	Tmpl     *Templates
}

func RegisterStatus(r chi.Router, mw *auth.Middleware, h *StatusHandler) {
	r.Group(func(r chi.Router) {
		r.Use(mw.RequireAuth)
		r.Get("/status", h.page)
	})
}

type sourceCount struct {
	Label string
	Count int
}

type freqCount struct {
	Freq  string
	Count int
}

// formatDurationHM formats total
// playlist duration in ms as "Nd Nh" (days omitted once under 24h).
func formatDurationHM(ms int64) string {
	totalHours := ms / 3600000
	days := totalHours / 24
	hours := totalHours % 24
	if days > 0 {
		return fmt.Sprintf("%dd %dh", days, hours)
	}
	return fmt.Sprintf("%dh", hours)
}

func (h *StatusHandler) page(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	isAdmin := logging.Value(db.IsAdmin(h.DB, user.ID))
	data := map[string]any{"User": user, "IsAdmin": isAdmin}
	render := func() {
		if IsModalRequest(r) {
			h.Tmpl.RenderModal(w, r, "status", "Status and reports", data)
			return
		}
		h.Tmpl.RenderPage(w, r, "status", data)
	}

	userServer, err := db.GetUserMusicServer(h.DB, user.ID)
	if err != nil || userServer == nil || !userServer.LibraryID.Valid {
		logging.Check(err)
		render()
		return
	}

	data["HasPlexServer"] = true
	client := plexClient(h.PlexAuth.ClientID, user, userServer)
	plexPlaylists, err := client.GetPlaylists()
	if err != nil {
		logging.Check(err)
		data["PlexError"] = true
		render()
		return
	}

	tracked := logging.Value(db.GetUserPlaylists(h.DB, user.ID))
	sourceByPlexID := make(map[string]string, len(tracked))
	for _, p := range tracked {
		sourceByPlexID[p.PlexPlaylistID] = p.Source
	}

	var totalPlaylists, totalTracks, smartCount int
	var totalDuration int64
	bySource := map[string]int{}
	for _, p := range plexPlaylists {
		if p.PlaylistType != "audio" {
			continue
		}
		totalPlaylists++
		totalTracks += p.LeafCount
		totalDuration += p.Duration
		if p.Smart {
			smartCount++
		}
		label := "Made in Plex"
		if s, ok := sourceByPlexID[p.RatingKey]; ok && s != "" && s != "plex" {
			label = strings.ToUpper(s[:1]) + s[1:]
			if l, ok := sourceLabels[s]; ok {
				label = l
			}
		}
		bySource[label]++
	}
	sourceList := make([]sourceCount, 0, len(bySource))
	for label, count := range bySource {
		sourceList = append(sourceList, sourceCount{label, count})
	}
	sort.Slice(sourceList, func(i, j int) bool {
		if sourceList[i].Count != sourceList[j].Count {
			return sourceList[i].Count > sourceList[j].Count
		}
		return sourceList[i].Label < sourceList[j].Label // stable across reloads
	})

	missingTracks := logging.Value(db.GetUserMissingTracks(h.DB, user.ID))

	schedules := logging.Value(db.GetUserSchedules(h.DB, user.ID))
	byFreq := map[string]int{}
	for _, s := range schedules {
		byFreq[s.Frequency]++
	}
	freqList := make([]freqCount, 0, len(byFreq))
	for freq, count := range byFreq {
		freqList = append(freqList, freqCount{freq, count})
	}
	sort.Slice(freqList, func(i, j int) bool {
		if freqList[i].Count != freqList[j].Count {
			return freqList[i].Count > freqList[j].Count
		}
		return freqList[i].Freq < freqList[j].Freq
	})

	executions := logging.Value(db.GetUserRecentExecutions(h.DB, user.ID, 100))
	var succeeded, failed int
	for _, e := range executions {
		switch e.Status {
		case "success":
			succeeded++
		case "failed":
			failed++
		}
	}

	data["TotalPlaylists"] = totalPlaylists
	data["TotalTracks"] = totalTracks
	data["TotalDuration"] = formatDurationHM(totalDuration)
	data["MissingCount"] = len(missingTracks)
	data["BySource"] = sourceList
	data["TotalSchedules"] = len(schedules)
	data["ByFrequency"] = freqList
	data["Succeeded"] = succeeded
	data["Failed"] = failed
	data["SmartCount"] = smartCount
	render()
}
