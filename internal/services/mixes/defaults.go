package mixes

import (
	"encoding/json"

	"github.com/drevilish/playlist-lab/internal/logging"
)

// Defaults is the per-user mix defaults stored as user_settings.mix_settings
// JSON (Settings > Mixes), used by manual, generate-all and scheduled mixes.
type Defaults struct {
	WeeklyMix   struct{ TopArtists, TracksPerArtist int }                                     `json:"weeklyMix"`
	DailyMix    struct{ RecentTracks, RelatedTracks, RediscoveryTracks, RediscoveryDays int } `json:"dailyMix"`
	TimeCapsule struct{ TrackCount, DaysAgo, MaxPerArtist int }                               `json:"timeCapsule"`
	NewMusic    struct{ AlbumCount, TracksPerAlbum int }                                      `json:"newMusic"`
}

// DefaultsFromJSON fills anything raw doesn't set with the built-in values.
func DefaultsFromJSON(raw string) Defaults {
	var d Defaults
	d.WeeklyMix.TopArtists, d.WeeklyMix.TracksPerArtist = 10, 5
	d.DailyMix.RecentTracks, d.DailyMix.RelatedTracks, d.DailyMix.RediscoveryTracks, d.DailyMix.RediscoveryDays = 20, 15, 15, 90
	d.TimeCapsule.TrackCount, d.TimeCapsule.DaysAgo, d.TimeCapsule.MaxPerArtist = 50, 365, 3
	d.NewMusic.AlbumCount, d.NewMusic.TracksPerAlbum = 10, 3
	if raw != "" {
		logging.Check(json.Unmarshal([]byte(raw), &d))
	}
	return d
}

func (d Defaults) Settings() AllMixSettings {
	return AllMixSettings{
		Weekly:      WeeklyMixSettings(d.WeeklyMix),
		Daily:       DailyMixSettings(d.DailyMix),
		TimeCapsule: TimeCapsuleSettings(d.TimeCapsule),
		NewMusic:    NewMusicSettings(d.NewMusic),
	}
}
