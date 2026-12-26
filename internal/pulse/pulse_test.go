package pulse

import "testing"

func TestSignal(t *testing.T) {
	var s Signal
	s.Notify() // nobody listening

	a, stopA := s.Subscribe()
	b, stopB := s.Subscribe()
	defer stopB()
	s.Notify()
	s.Notify()
	if len(a) != 1 || len(b) != 1 {
		t.Fatalf("pending wake-ups = %d and %d, want one each", len(a), len(b))
	}
	<-a
	stopA()
	s.Notify()
	if len(a) != 0 {
		t.Fatal("woken after unsubscribing")
	}
}
