// Package crossimport tracks in-flight cross-service import sessions
// (Plex playlist -> another service, source/target picked by the caller
// through internal/adapters.Registry), one struct per session.
//
// Unlike mixes.go, which reuses actionqueue+notifications for
// its whole progress story, cross-import keeps its own small session store:
// after matching finishes the user reviews the full per-track match list
// and can override or skip individual tracks before the playlist is
// actually created - that reviewed, mutated result set has to live
// somewhere addressable by session ID between the "matching done" and
// "user clicked execute" requests, which the notification feed (a status
// string + one detail line) has no room for. Progress *during* matching is
// still surfaced through the same notification bell as everything else;
// this store exists only for the extra review-state need.
package crossimport

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/drevilish/playlist-lab/internal/adapters"
	"github.com/drevilish/playlist-lab/internal/pulse"
)

type Phase string

const (
	PhaseFetching  Phase = "fetching"
	PhaseMatching  Phase = "matching"
	PhaseReview    Phase = "review"
	PhaseError     Phase = "error"
	PhaseCancelled Phase = "cancelled"
	PhaseExecuting Phase = "executing"
	PhaseDone      Phase = "done"
)

type Progress struct {
	Phase        Phase
	Current      int
	Total        int
	PlaylistName string
	Message      string
}

// Session is one cross-import run: source playlist -> target service.
// Results is the live, mutable review state - overrides/skips from the
// review page are written directly into it by index.
type Session struct {
	mu sync.Mutex

	UserID       int64
	JobID        int64
	TargetID     string
	PlaylistName string
	CreatedAt    time.Time
	Changed      pulse.Signal // fires on every phase or progress change

	Progress Progress
	Results  []adapters.MatchResult

	stopMatching      context.CancelFunc
	matchNotification string
}

func (s *Session) SetProgress(p Progress) {
	s.mu.Lock()
	if s.Progress.Phase != PhaseCancelled && s.Progress.Phase != PhaseExecuting {
		s.Progress = p
		s.Changed.Notify()
	}
	s.mu.Unlock()
}

func (s *Session) GetProgress() Progress {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Progress
}

func (s *Session) SetPlaylistName(name string) {
	s.mu.Lock()
	s.PlaylistName = name
	s.mu.Unlock()
}

func (s *Session) GetPlaylistName() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.PlaylistName
}

func (s *Session) SetResults(results []adapters.MatchResult) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Progress.Phase != PhaseMatching {
		return false
	}
	s.Results = results
	s.Progress.Phase = PhaseReview
	s.Changed.Notify()
	return true
}

func (s *Session) GetResults() []adapters.MatchResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.Results)
}

// Update mutates one track's review state (override or skip) by index -
// the review table posts back the row index it rendered.
func (s *Session) Update(index int, fn func(*adapters.MatchResult)) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Progress.Phase != PhaseReview || index < 0 || index >= len(s.Results) {
		return false
	}
	fn(&s.Results[index])
	return true
}

// MatchContext lets cancellation stop a running source or target request.
// A canceled queued job never starts matching.
func (s *Session) MatchContext(ctx context.Context) (context.Context, context.CancelFunc, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Progress.Phase == PhaseCancelled {
		return nil, nil, false
	}
	ctx, cancel := context.WithCancel(ctx)
	s.stopMatching = cancel
	return ctx, cancel, true
}

func (s *Session) SetMatchNotification(id string) {
	s.mu.Lock()
	s.matchNotification = id
	s.mu.Unlock()
}

func (s *Session) Cancel() (notificationID string, changed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch s.Progress.Phase {
	case PhaseCancelled, PhaseExecuting, PhaseDone, PhaseError:
		return "", false
	}
	s.Progress.Phase = PhaseCancelled
	s.Changed.Notify()
	s.Results = nil
	if s.stopMatching != nil {
		s.stopMatching()
		s.stopMatching = nil
	}
	return s.matchNotification, true
}

func (s *Session) IsCancelled() bool {
	return s.GetProgress().Phase == PhaseCancelled
}

// BeginExecution and Cancel compete for the same phase under the same lock.
// Once execution starts, the target playlist may already have been created.
func (s *Session) BeginExecution() ([]adapters.MatchResult, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Progress.Phase != PhaseReview {
		return nil, false
	}
	s.Progress.Phase = PhaseExecuting
	return slices.Clone(s.Results), true
}

func (s *Session) FinishExecution(created bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Progress.Phase != PhaseExecuting {
		return
	}
	if created {
		s.Progress.Phase = PhaseDone
		return
	}
	s.Progress.Phase = PhaseReview
}

// Store is a plain in-memory session map, same durability tradeoff as
// notifications.Store: a session lost on restart is trivially re-run by the
// user (only the counts on cross_import_jobs survive).
type Store struct {
	mu       sync.Mutex
	sessions map[string]*Session
}

func NewStore() *Store {
	return &Store{sessions: map[string]*Session{}}
}

func (s *Store) New(sessionID string, jobID int64, targetID string, userID int64) *Session {
	sess := &Session{UserID: userID, JobID: jobID, TargetID: targetID, CreatedAt: time.Now()}
	s.mu.Lock()
	s.sessions[sessionID] = sess
	s.mu.Unlock()
	return sess
}

// Sweep removes sessions older than maxAge - these are interactive,
// minutes-long review flows with no other expiry, so an abandoned one
// (matching finished, user never returned to review/execute it) would
// otherwise stay in memory for the life of the process.
func (s *Store) Sweep(maxAge time.Duration) {
	cutoff := time.Now().Add(-maxAge)
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, sess := range s.sessions {
		if sess.CreatedAt.Before(cutoff) {
			delete(s.sessions, id)
		}
	}
}

// Get returns sessionID's session only if it belongs to userID - same
// "mismatched or unknown id both report not found" contract as
// importreview.Store.Get, so a guessed/leaked session id can't be used to
// reach another user's in-flight match/review state.
func (s *Store) Get(sessionID string, userID int64) (*Session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[sessionID]
	if !ok || sess.UserID != userID {
		return nil, false
	}
	return sess, ok
}

func (s *Store) Delete(sessionID string) {
	s.mu.Lock()
	delete(s.sessions, sessionID)
	s.mu.Unlock()
}
