package jobs

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestScheduler_DisabledAndInvalidSpecsSkippedAndStartIdempotent(t *testing.T) {
	s := NewScheduler()
	s.Register(Config{Name: "disabled", Spec: "* * * * *", Enabled: false, Handler: func() error { return nil }})
	s.Register(Config{Name: "invalid", Spec: "not-a-cron", Enabled: true, Handler: func() error { return nil }})
	s.Register(Config{Name: "valid", Spec: "0 0 1 1 *", Enabled: true, Handler: func() error { return nil }})

	s.Start()
	// Second Start() must be a no-op, not duplicate entries.
	s.Start()
	defer func() { <-s.Stop().Done() }()

	if got := len(s.cron.Entries()); got != 1 {
		t.Fatalf("cron entries = %d, want 1 (disabled and invalid skipped, Start idempotent)", got)
	}
}

func TestScheduler_PanickingJobIsRecovered(t *testing.T) {
	s := NewScheduler()
	var ran atomic.Bool
	done := make(chan struct{})

	s.Register(Config{
		Name:    "panicker",
		Spec:    "@every 50ms",
		Enabled: true,
		Handler: func() error {
			if ran.CompareAndSwap(false, true) {
				defer close(done)
				panic("boom")
			}
			return nil
		},
	})
	s.Start()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for job to fire")
	}

	<-s.Stop().Done()
	if !ran.Load() {
		t.Fatal("expected panicking handler to have run and been recovered")
	}
}
