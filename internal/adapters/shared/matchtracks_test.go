package shared

import (
	"context"
	"errors"
	"testing"

	"github.com/drevilish/playlist-lab/internal/adapters"
)

func TestMatchTracksBySearch_EdgeCases(t *testing.T) {
	type cand struct {
		id    string
		score float64
	}
	tracks := []adapters.TrackInfo{
		{Title: "Song A", Artist: "Artist A"},
		{Title: "Song B", Artist: "Artist B"},
		{Title: "Song C", Artist: "Artist C"},
	}

	toResult := func(src adapters.TrackInfo, best cand, score float64, matched bool) adapters.MatchResult {
		return adapters.MatchResult{
			SourceTrack:   src,
			TargetTrackID: best.id,
			TargetTitle:   src.Title,
			TargetArtist:  src.Artist,
			Matched:       matched,
			Confidence:    score,
		}
	}

	t.Run("search error continues, exact threshold matches, afterEach skips last track", func(t *testing.T) {
		afterCalls := 0
		progressEvents := 0
		results, err := MatchTracksBySearch(
			context.Background(),
			tracks,
			func(cur, total int) { progressEvents++ },
			nil,
			"test-svc",
			60, // exact threshold boundary: score == threshold must match
			func(ctx context.Context, tr adapters.TrackInfo) ([]cand, error) {
				if tr.Title == "Song B" {
					return nil, errors.New("rate limited")
				}
				return []cand{{id: "id-" + tr.Title, score: 60}}, nil
			},
			func(_, _ string, c cand) float64 { return c.score },
			toResult,
			func() { afterCalls++ },
		)
		if err != nil {
			t.Fatalf("MatchTracksBySearch: %v", err)
		}
		if len(results) != 3 {
			t.Fatalf("len(results) = %d, want 3", len(results))
		}
		if !results[0].Matched || results[0].TargetTrackID == "" {
			t.Fatalf("track 0 should match at exact threshold: %+v", results[0])
		}
		if results[1].Matched || results[1].TargetTrackID != "" {
			t.Fatalf("track 1 should be unmatched on search error: %+v", results[1])
		}
		if !results[2].Matched {
			t.Fatalf("track 2 should still match after track 1 error: %+v", results[2])
		}
		if afterCalls != 2 {
			t.Fatalf("afterEach called %d times, want 2 (between tracks only, not after last)", afterCalls)
		}
		if progressEvents != 3 {
			t.Fatalf("progress called %d times, want 3", progressEvents)
		}
	})

	t.Run("cancellation stops mid-batch without further searches or sleeps", func(t *testing.T) {
		searches := 0
		afterCalls := 0
		cancelled := false
		results, err := MatchTracksBySearch(
			context.Background(),
			tracks,
			nil,
			func() bool { return cancelled },
			"test-svc",
			50,
			func(ctx context.Context, tr adapters.TrackInfo) ([]cand, error) {
				searches++
				cancelled = true
				return []cand{{id: "1", score: 100}}, nil
			},
			func(_, _ string, c cand) float64 { return c.score },
			toResult,
			func() { afterCalls++ },
		)
		if err != nil {
			t.Fatalf("MatchTracksBySearch: %v", err)
		}
		if searches != 1 {
			t.Fatalf("searches = %d, want 1", searches)
		}
		if len(results) != 1 {
			t.Fatalf("len(results) = %d, want 1", len(results))
		}
		if afterCalls != 0 {
			t.Fatalf("afterEach = %d, want 0 when cancelled immediately", afterCalls)
		}
	})
}
