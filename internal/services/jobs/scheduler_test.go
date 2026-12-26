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
	var runs atomic.Int32
	secondRun := make(chan struct{})

	s.Register(Config{
		Name:    "panicker",
		Spec:    "@every 50ms",
		Enabled: true,
		Handler: func() error {
			n := runs.Add(1)
			if n == 1 {
				panic("boom")
			}
			if n == 2 {
				close(secondRun)
			}
			return nil
		},
	})
	s.Start()

	select {
	case <-secondRun:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for job to fire again after panic (runs=%d)", runs.Load())
	}

	<-s.Stop().Done()
	if got := runs.Load(); got < 2 {
		t.Fatalf("runs = %d, want >= 2 (job must keep running after a panic)", got)
	}
}
