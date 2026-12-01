package lidarr

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestSetConfigConcurrentWithRequests(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	svc := New(Config{URL: srv.URL, APIKey: "initial-key"}, nil, nil)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			svc.SetConfig(srv.URL, "rotated-key")
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			var out map[string]any
			if err := svc.do(http.MethodGet, "/system/status", nil, nil, &out); err != nil {
				t.Errorf("do failed: %v", err)
				return
			}
		}
	}()
	wg.Wait()
}
