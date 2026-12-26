package handlers

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/drevilish/playlist-lab/internal/db"
)

func TestBuildScheduleTrendChartSharesYScale(t *testing.T) {
	chart := buildScheduleTrendChart([]db.ScheduleExecutionTrend{
		{Day: "2026-05-01", Succeeded: 100, Failed: 0},
		{Day: "2026-05-02", Succeeded: 0, Failed: 1},
	})
	if chart.Max != 100 {
		t.Fatalf("Max = %d, want 100", chart.Max)
	}
	// Failed count of 1 against a shared max of 100 must NOT plot at y=0.0.
	if strings.HasSuffix(chart.FailedPoints, ",0.0") {
		t.Fatalf("FailedPoints scaled independently to top of chart: %q", chart.FailedPoints)
	}
}

func TestSchemeOfValidatesForwardedProto(t *testing.T) {
	t.Cleanup(func() { SetTrustedProxies(nil) })

	req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	req.RemoteAddr = "192.168.10.120:41234"
	req.Header.Set("X-Forwarded-Proto", "https")

	SetTrustedProxies(nil)
	if got := schemeOf(req); got != "http" {
		t.Fatalf("schemeOf with no trusted proxies = %q, want http", got)
	}

	SetTrustedProxies([]netip.Prefix{netip.MustParsePrefix("192.168.10.120/32")})
	if got := schemeOf(req); got != "https" {
		t.Fatalf("schemeOf from trusted proxy = %q, want https", got)
	}

	untrusted := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	untrusted.RemoteAddr = "192.168.10.88:55555"
	untrusted.Header.Set("X-Forwarded-Proto", "https")
	if got := schemeOf(untrusted); got != "http" {
		t.Fatalf("schemeOf from untrusted peer = %q, want http", got)
	}

	bad := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	bad.RemoteAddr = "192.168.10.120:41234"
	bad.Header.Set("X-Forwarded-Proto", "javascript")
	if got := schemeOf(bad); got != "http" {
		t.Fatalf("schemeOf with invalid proto = %q, want http", got)
	}
}

func TestClientIPRejectsSpoofingAndTrustsConfiguredProxy(t *testing.T) {
	r := chi.NewRouter()
	r.Use(middleware.ClientIPFromXFF("192.168.10.120/32"))
	var gotIP string
	r.Get("/", func(w http.ResponseWriter, r *http.Request) {
		gotIP = clientIP(r)
		w.WriteHeader(http.StatusOK)
	})

	// Direct LAN client trying to spoof XFF, True-Client-IP, and X-Real-IP.
	direct := httptest.NewRequest(http.MethodGet, "/", nil)
	direct.RemoteAddr = "192.168.10.88:44444"
	direct.Header.Set("X-Forwarded-For", "1.2.3.4")
	direct.Header.Set("True-Client-IP", "5.6.7.8")
	direct.Header.Set("X-Real-IP", "9.9.9.9")
	r.ServeHTTP(httptest.NewRecorder(), direct)
	if gotIP != "192.168.10.88" {
		t.Fatalf("direct spoofed clientIP = %q, want 192.168.10.88", gotIP)
	}

	// Client behind trusted proxy with spoofed leftmost XFF entry: rightmost untrusted wins.
	proxied := httptest.NewRequest(http.MethodGet, "/", nil)
	proxied.RemoteAddr = "192.168.10.120:51234"
	proxied.Header.Set("X-Forwarded-For", "1.2.3.4, 203.0.113.9")
	proxied.Header.Set("True-Client-IP", "5.6.7.8")
	r.ServeHTTP(httptest.NewRecorder(), proxied)
	if gotIP != "203.0.113.9" {
		t.Fatalf("proxied clientIP = %q, want 203.0.113.9", gotIP)
	}
}
