package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
	t.Cleanup(func() { SetTrustProxy(false) })

	req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	req.Header.Set("X-Forwarded-Proto", "https")

	SetTrustProxy(false)
	if got := schemeOf(req); got != "http" {
		t.Fatalf("schemeOf with TrustProxy=false = %q, want http", got)
	}

	SetTrustProxy(true)
	if got := schemeOf(req); got != "https" {
		t.Fatalf("schemeOf with TrustProxy=true = %q, want https", got)
	}

	bad := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	bad.Header.Set("X-Forwarded-Proto", "javascript")
	if got := schemeOf(bad); got != "http" {
		t.Fatalf("schemeOf with invalid proto = %q, want http", got)
	}
}
