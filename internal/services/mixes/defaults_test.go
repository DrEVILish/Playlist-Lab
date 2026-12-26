package mixes

import "testing"

func TestDefaultsFromJSONAppliesSavedValues(t *testing.T) {
	got := DefaultsFromJSON(`{"timeCapsule":{"TrackCount":100},"newMusic":{"AlbumCount":7}}`).Settings()
	if got.TimeCapsule != (TimeCapsuleSettings{TrackCount: 100, DaysAgo: 365, MaxPerArtist: 3}) ||
		got.NewMusic != (NewMusicSettings{AlbumCount: 7, TracksPerAlbum: 3}) ||
		got.Weekly != (WeeklyMixSettings{TopArtists: 10, TracksPerArtist: 5}) {
		t.Fatalf("settings = %+v", got)
	}
}
