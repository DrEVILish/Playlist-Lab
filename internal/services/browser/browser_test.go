package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
)

func TestProviderURLs(t *testing.T) {
	for _, test := range []struct {
		url  string
		want bool
	}{
		{"https://music.apple.com/us/playlist/example", true},
		{"https://is1-ssl.mzstatic.com/image/example", true},
		{"https://example.org/", false},
		{"http://music.apple.com/us/playlist/example", false},
	} {
		if got := AllowedURL(test.url, []string{"apple.com", "mzstatic.com"}); got != test.want {
			t.Errorf("allow %q = %v, want %v", test.url, got, test.want)
		}
	}
}

func TestAllowedURL_RejectsPortsAndUserinfo(t *testing.T) {
	for _, tc := range []struct {
		url  string
		want bool
	}{
		{"https://music.apple.com/gb/playlist/foo/pl.123", true},
		{"https://music.apple.com:443/gb/playlist/foo/pl.123", true},
		{"https://apple.com/x", true},
		{"https://evilapple.com/x", false},
		{"https://user@music.apple.com/x", false},
		{"https://music.apple.com:8443/x", false},
		{"http://music.apple.com/x", false},
		{"javascript:alert(1)", false},
	} {
		if got := AllowedURL(tc.url, []string{"apple.com"}); got != tc.want {
			t.Errorf("AllowedURL(%q) = %v, want %v", tc.url, got, tc.want)
		}
	}
}

func TestResetServerOnlyClearsMatchingInstance(t *testing.T) {
	inst1 := &serverInstance{done: make(chan struct{})}
	inst2 := &serverInstance{done: make(chan struct{})}
	close(inst1.done)
	close(inst2.done)

	browserMu.Lock()
	activeServer = inst1
	browserMu.Unlock()
	t.Cleanup(Close)

	resetServer(inst2)
	browserMu.Lock()
	got := activeServer
	browserMu.Unlock()
	if got != inst1 {
		t.Fatalf("resetServer(inst2) unexpectedly cleared activeServer")
	}

	resetServer(inst1)
	browserMu.Lock()
	got = activeServer
	browserMu.Unlock()
	if got != nil {
		t.Fatalf("resetServer(inst1) left activeServer=%v, want nil", got)
	}
}

type cdpReq struct {
	ID        int64           `json:"id"`
	SessionID string          `json:"sessionId"`
	Method    string          `json:"method"`
	Params    json.RawMessage `json:"params"`
}

func writeServerCDPJSON(mu *sync.Mutex, conn net.Conn, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	_ = wsutil.WriteServerText(conn, data)
}

func TestCDPScrapeAndFetchInterception(t *testing.T) {
	const expectedToken = "0123456789abcdef0123456789abcdef"

	var (
		mu             sync.Mutex
		gotAuth        string
		gotMethods     []string
		gotWaitUntil   string
		gotNavURL      string
		fetchDecisions = make(map[string]string)
		fetchDone      = make(chan struct{})
		fetchCount     atomic.Int32
		selectorPolls  atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		mu.Unlock()

		conn, _, _, err := ws.UpgradeHTTP(r, w)
		if err != nil {
			return
		}
		defer conn.Close()

		var wmu sync.Mutex
		for {
			payload, err := wsutil.ReadClientText(conn)
			if err != nil {
				return
			}
			var req cdpReq
			if err := json.Unmarshal(payload, &req); err != nil {
				continue
			}

			mu.Lock()
			gotMethods = append(gotMethods, req.Method)
			mu.Unlock()

			switch req.Method {
			case "Target.createTarget":
				writeServerCDPJSON(&wmu, conn, map[string]any{
					"id":     req.ID,
					"result": map[string]any{"targetId": "target-1"},
				})
			case "Target.attachToTarget":
				writeServerCDPJSON(&wmu, conn, map[string]any{
					"id":     req.ID,
					"result": map[string]any{"sessionId": "session-1"},
				})
			case "Emulation.setDeviceMetricsOverride", "Network.enable", "Network.setExtraHTTPHeaders", "Fetch.enable", "Target.closeTarget":
				writeServerCDPJSON(&wmu, conn, map[string]any{
					"id":     req.ID,
					"result": map[string]any{},
				})
			case "Page.navigate":
				var p struct {
					URL       string `json:"url"`
					WaitUntil string `json:"waitUntil"`
				}
				_ = json.Unmarshal(req.Params, &p)
				mu.Lock()
				gotNavURL = p.URL
				gotWaitUntil = p.WaitUntil
				mu.Unlock()

				events := []map[string]any{
					{
						"method":    "Fetch.requestPaused",
						"sessionId": req.SessionID,
						"params": map[string]any{
							"requestId":           "req-1",
							"resourceType":        "Script",
							"responseErrorReason": nil,
							"responseStatusCode":  nil,
							"responseHeaders":     nil,
							"request":             map[string]any{"url": "https://music.apple.com/app.js"},
						},
					},
					{
						"method":    "Fetch.requestPaused",
						"sessionId": req.SessionID,
						"params": map[string]any{
							"requestId":           "req-2",
							"resourceType":        "Script",
							"responseErrorReason": nil,
							"request":             map[string]any{"url": "https://evil.example/a.js"},
						},
					},
					{
						"method":    "Fetch.requestPaused",
						"sessionId": req.SessionID,
						"params": map[string]any{
							"requestId":           "req-3",
							"resourceType":        "Image",
							"responseErrorReason": nil,
							"request":             map[string]any{"url": "https://is1-ssl.mzstatic.com/cover.jpg"},
						},
					},
				}
				for _, ev := range events {
					writeServerCDPJSON(&wmu, conn, ev)
				}
				select {
				case <-fetchDone:
				case <-time.After(3 * time.Second):
				}
				writeServerCDPJSON(&wmu, conn, map[string]any{
					"id":     req.ID,
					"result": map[string]any{"frameId": "frame-1"},
				})
			case "Fetch.continueRequest":
				var p struct {
					RequestID string `json:"requestId"`
				}
				_ = json.Unmarshal(req.Params, &p)
				mu.Lock()
				fetchDecisions[p.RequestID] = "continue"
				mu.Unlock()
				if fetchCount.Add(1) == 3 {
					close(fetchDone)
				}
			case "Fetch.failRequest":
				var p struct {
					RequestID   string `json:"requestId"`
					ErrorReason string `json:"errorReason"`
				}
				_ = json.Unmarshal(req.Params, &p)
				mu.Lock()
				fetchDecisions[p.RequestID] = "fail:" + p.ErrorReason
				mu.Unlock()
				if fetchCount.Add(1) == 3 {
					close(fetchDone)
				}
			case "Runtime.evaluate":
				var p struct {
					Expression string `json:"expression"`
				}
				_ = json.Unmarshal(req.Params, &p)
				switch {
				case strings.Contains(p.Expression, "document.querySelector"):
					found := selectorPolls.Add(1) >= 2
					writeServerCDPJSON(&wmu, conn, map[string]any{
						"id": req.ID,
						"result": map[string]any{
							"result": map[string]any{"type": "boolean", "value": found},
						},
					})
				case p.Expression == "window.init = 1":
					writeServerCDPJSON(&wmu, conn, map[string]any{
						"id": req.ID,
						"result": map[string]any{
							"result": map[string]any{"type": "object", "value": map[string]any{"k": 1}},
						},
					})
				case p.Expression == "getObj()":
					writeServerCDPJSON(&wmu, conn, map[string]any{
						"id": req.ID,
						"result": map[string]any{
							"result": map[string]any{"type": "object", "value": map[string]any{"name": "Test", "count": 2}},
						},
					})
				case p.Expression == "throwErr()":
					writeServerCDPJSON(&wmu, conn, map[string]any{
						"id": req.ID,
						"result": map[string]any{
							"result": map[string]any{"type": "object"},
							"exceptionDetails": map[string]any{
								"text":      "Uncaught",
								"exception": map[string]any{"description": "ReferenceError: boom"},
							},
						},
					})
				default:
					writeServerCDPJSON(&wmu, conn, map[string]any{
						"id": req.ID,
						"result": map[string]any{
							"result": map[string]any{"type": "string", "value": "hello"},
						},
					})
				}
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/browser"
	fakeInst := &serverInstance{
		done:  make(chan struct{}),
		wsURL: wsURL,
		token: expectedToken,
	}
	browserMu.Lock()
	activeServer = fakeInst
	browserMu.Unlock()
	t.Cleanup(func() {
		browserMu.Lock()
		if activeServer == fakeInst {
			activeServer = nil
		}
		if idleTimer != nil {
			idleTimer.Stop()
			idleTimer = nil
		}
		browserMu.Unlock()
	})

	var (
		obj struct {
			Name  string `json:"name"`
			Count int    `json:"count"`
		}
		str    string
		errMsg error
	)
	err := Scrape(context.Background(), "Apple Music Browser", 5*time.Second, "https://music.apple.com/us/playlist/pl.123", []string{"apple.com", "mzstatic.com"},
		func(ctx context.Context, p *Page) error {
			if err := p.WaitSelector(ctx, ".track-row", 2*time.Second); err != nil {
				return err
			}
			if err := p.Eval(ctx, "window.init = 1", nil); err != nil {
				return err
			}
			if err := p.Eval(ctx, "getObj()", &obj); err != nil {
				return err
			}
			if err := p.Eval(ctx, "getStr()", &str); err != nil {
				return err
			}
			errMsg = p.Eval(ctx, "throwErr()", &str)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("Scrape failed: %v", err)
	}

	if obj.Name != "Test" || obj.Count != 2 {
		t.Fatalf("decoded obj = %+v, want {Name:Test Count:2}", obj)
	}
	if str != "hello" {
		t.Fatalf("decoded str = %q, want hello", str)
	}
	if errMsg == nil || !strings.Contains(errMsg.Error(), "ReferenceError: boom") {
		t.Fatalf("exception error = %v, want ReferenceError: boom", errMsg)
	}

	mu.Lock()
	defer mu.Unlock()
	if gotAuth != "Bearer "+expectedToken {
		t.Fatalf("Authorization header = %q, want Bearer %s", gotAuth, expectedToken)
	}
	if gotWaitUntil != "load" || gotNavURL != "https://music.apple.com/us/playlist/pl.123" {
		t.Fatalf("Page.navigate = (%q, waitUntil=%q)", gotNavURL, gotWaitUntil)
	}
	wantDecisions := map[string]string{
		"req-1": "continue",
		"req-2": "fail:BlockedByClient",
		"req-3": "fail:BlockedByClient",
	}
	for id, want := range wantDecisions {
		if got := fetchDecisions[id]; got != want {
			t.Errorf("fetch decision %s = %q, want %q", id, got, want)
		}
	}
	if selectorPolls.Load() < 2 {
		t.Errorf("WaitSelector polls = %d, want >= 2", selectorPolls.Load())
	}
	for _, required := range []string{
		"Target.createTarget",
		"Target.attachToTarget",
		"Emulation.setDeviceMetricsOverride",
		"Network.enable",
		"Network.setExtraHTTPHeaders",
		"Fetch.enable",
		"Page.navigate",
		"Runtime.evaluate",
		"Target.closeTarget",
	} {
		found := false
		for _, m := range gotMethods {
			if m == required {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing expected CDP method %s (got %v)", required, gotMethods)
		}
	}
}

func TestSupervisorStartRetryAndIdleClose(t *testing.T) {
	origEuid := getEuid
	origIdle := idleDelay
	getEuid = func() int { return 1000 }
	idleDelay = 80 * time.Millisecond
	t.Cleanup(func() {
		Close()
		SetBinaryPath("")
		getEuid = origEuid
		idleDelay = origIdle
	})

	var connNum atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, _, err := ws.UpgradeHTTP(r, w)
		if err != nil {
			return
		}
		defer conn.Close()

		n := connNum.Add(1)
		var wmu sync.Mutex
		for {
			payload, err := wsutil.ReadClientText(conn)
			if err != nil {
				return
			}
			var req cdpReq
			if err := json.Unmarshal(payload, &req); err != nil {
				continue
			}
			switch req.Method {
			case "Target.createTarget":
				if n == 1 {
					writeServerCDPJSON(&wmu, conn, map[string]any{
						"id":    req.ID,
						"error": map[string]any{"code": -32000, "message": "simulated setup failure"},
					})
					return
				}
				writeServerCDPJSON(&wmu, conn, map[string]any{
					"id":     req.ID,
					"result": map[string]any{"targetId": "t-1"},
				})
			case "Target.attachToTarget":
				writeServerCDPJSON(&wmu, conn, map[string]any{
					"id":     req.ID,
					"result": map[string]any{"sessionId": "s-1"},
				})
			case "Runtime.evaluate":
				writeServerCDPJSON(&wmu, conn, map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"result": map[string]any{"type": "string", "value": "ok"},
					},
				})
			default:
				writeServerCDPJSON(&wmu, conn, map[string]any{
					"id":     req.ID,
					"result": map[string]any{},
				})
			}
		}
	}))
	defer srv.Close()

	_, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatalf("SplitHostPort(%q): %v", srv.URL, err)
	}

	tmpDir := t.TempDir()
	startsFile := filepath.Join(tmpDir, "starts.log")
	stopsFile := filepath.Join(tmpDir, "stops.log")
	fakeBin := filepath.Join(tmpDir, "obscura")
	script := fmt.Sprintf(`#!/bin/sh
ready_file=""
while [ $# -gt 0 ]; do
  case "$1" in
    --ready-file)
      ready_file="$2"
      shift 2
      ;;
    *)
      shift
      ;;
  esac
done
echo start >> %q
cat > "$ready_file" <<EOF
{"pid":$$,"host":"127.0.0.1","port":%s,"websocket_path":"/devtools/browser"}
EOF
pid=""
trap 'echo stop >> %q; [ -n "$pid" ] && kill "$pid" 2>/dev/null; exit 0' TERM INT
sleep 30 >/dev/null 2>&1 &
pid=$!
wait "$pid"
`, startsFile, port, stopsFile)
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake obscura: %v", err)
	}
	SetBinaryPath(fakeBin)

	var out string
	err = Scrape(context.Background(), "Supervisor Test", 5*time.Second, "https://music.apple.com/us/playlist/pl.1", []string{"apple.com"},
		func(ctx context.Context, p *Page) error {
			return p.Eval(ctx, "'ok'", &out)
		},
	)
	if err != nil {
		t.Fatalf("Scrape failed after retry: %v", err)
	}
	if out != "ok" {
		t.Fatalf("out = %q, want ok", out)
	}

	startsData, err := os.ReadFile(startsFile)
	if err != nil {
		t.Fatalf("read startsFile: %v", err)
	}
	if got := len(strings.Fields(string(startsData))); got != 2 {
		t.Fatalf("server starts = %d, want 2", got)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		browserMu.Lock()
		running := activeServer
		browserMu.Unlock()
		stopsData, _ := os.ReadFile(stopsFile)
		if running == nil && len(strings.Fields(string(stopsData))) == 2 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}

	stopsData, _ := os.ReadFile(stopsFile)
	t.Fatalf("idle reaper did not stop second server (stops=%d)", len(strings.Fields(string(stopsData))))
}

func TestBuildServerEnvStripsSecrets(t *testing.T) {
	t.Setenv("SESSION_SECRET", "super-secret-session")
	t.Setenv("SPOTIFY_CLIENT_SECRET", "super-secret-spotify")
	t.Setenv("DEEMIX_ARL", "super-secret-arl")
	env := buildServerEnv("tok-123")
	got := map[string]string{}
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			got[k] = v
		}
	}
	for _, forbidden := range []string{"SESSION_SECRET", "SPOTIFY_CLIENT_SECRET", "DEEMIX_ARL"} {
		if _, leaked := got[forbidden]; leaked {
			t.Errorf("buildServerEnv leaked secret env var %s", forbidden)
		}
	}
	if got["OBSCURA_CDP_TOKEN"] != "tok-123" {
		t.Errorf("OBSCURA_CDP_TOKEN = %q, want tok-123", got["OBSCURA_CDP_TOKEN"])
	}
}

func TestCDPRejectsOversizedMessage(t *testing.T) {
	origLimit := cdpMaxMessageSize
	cdpMaxMessageSize = 1024
	t.Cleanup(func() { cdpMaxMessageSize = origLimit })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, _, err := ws.UpgradeHTTP(r, w)
		if err != nil {
			return
		}
		defer conn.Close()

		payload, err := wsutil.ReadClientText(conn)
		if err != nil {
			return
		}
		var req cdpReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return
		}
		huge, _ := json.Marshal(map[string]any{
			"id":     req.ID,
			"result": map[string]any{"blob": strings.Repeat("x", 2048)},
		})
		_ = wsutil.WriteServerText(conn, huge)
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/browser"
	c, err := dialCDP(context.Background(), wsURL, "", nil)
	if err != nil {
		t.Fatalf("dialCDP: %v", err)
	}
	defer c.close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err = c.call(ctx, "", "Runtime.evaluate", nil, nil)
	if !errors.Is(err, wsutil.ErrMessageTooLarge) {
		t.Fatalf("oversized reply err = %v, want wsutil.ErrMessageTooLarge", err)
	}
}
