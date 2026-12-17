// Package browser runs provider scrapes in isolated pages using Obscura.
package browser

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const userAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/145.0.0.0 Safari/537.36"

// DefaultTimeout bounds one scrape end-to-end.
const (
	DefaultTimeout   = 90 * time.Second
	setupTimeout     = 20 * time.Second
	startupTimeout   = 15 * time.Second
	idleCloseDelay   = 3 * time.Minute
	waitPollInterval = 150 * time.Millisecond
)

var (
	getEuid   = os.Geteuid
	idleDelay = idleCloseDelay
)

var (
	browserMu     sync.Mutex
	binaryPath    string
	activeServer  *serverInstance
	activeScrapes int
	idleTimer     *time.Timer
)

// SetBinaryPath overrides the Obscura executable path used by the supervisor.
func SetBinaryPath(path string) {
	browserMu.Lock()
	defer browserMu.Unlock()
	binaryPath = strings.TrimSpace(path)
}

type cappedBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func newCappedBuffer(max int) *cappedBuffer {
	return &cappedBuffer{max: max}
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.max <= 0 {
		return len(p), nil
	}
	if len(p) >= b.max {
		b.buf = append(b.buf[:0], p[len(p)-b.max:]...)
		return len(p), nil
	}
	excess := len(b.buf) + len(p) - b.max
	if excess > 0 {
		copy(b.buf, b.buf[excess:])
		b.buf = b.buf[:len(b.buf)-excess]
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(string(b.buf))
}

type serverInstance struct {
	cmd      *exec.Cmd
	done     chan struct{}
	exitMu   sync.Mutex
	exitErr  error
	stderr   *cappedBuffer
	wsURL    string
	token    string
	tmpDir   string
	refs     int // guarded by browserMu
	stopOnce sync.Once
}

func (s *serverInstance) exited() bool {
	if s == nil {
		return true
	}
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

func (s *serverInstance) exitError() error {
	s.exitMu.Lock()
	defer s.exitMu.Unlock()
	return s.exitErr
}

func (s *serverInstance) stop() {
	if s == nil {
		return
	}
	s.stopOnce.Do(func() {
		if s.cmd != nil && s.cmd.Process != nil && !s.exited() {
			_ = s.cmd.Process.Signal(syscall.SIGTERM)
			timer := time.NewTimer(2 * time.Second)
			select {
			case <-s.done:
				timer.Stop()
			case <-timer.C:
				_ = s.cmd.Process.Kill()
				<-s.done
			}
		}
		if s.tmpDir != "" {
			_ = os.RemoveAll(s.tmpDir)
		}
	})
}

func resolveBinaryPathLocked() (string, error) {
	if binaryPath != "" {
		return verifyExecutable(binaryPath, "configured obscura binary")
	}
	if env := strings.TrimSpace(os.Getenv("OBSCURA_BIN")); env != "" {
		return verifyExecutable(env, "OBSCURA_BIN")
	}
	if p, err := exec.LookPath("obscura"); err == nil {
		return p, nil
	}
	if isExecutableFile("/usr/local/bin/obscura") {
		return "/usr/local/bin/obscura", nil
	}
	return "", errors.New("obscura binary not found (install obscura or set OBSCURA_BIN)")
}

func verifyExecutable(path, label string) (string, error) {
	if strings.ContainsRune(path, filepath.Separator) {
		if !isExecutableFile(path) {
			return "", fmt.Errorf("%s %q is not an executable file", label, path)
		}
		return path, nil
	}
	resolved, err := exec.LookPath(path)
	if err != nil {
		return "", fmt.Errorf("%s %q not found: %w", label, path, err)
	}
	return resolved, nil
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Mode()&0o111 != 0
}

func randomTokenHex(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func buildServerEnv(token string) []string {
	overrides := map[string]string{
		"OBSCURA_CDP_TOKEN":              token,
		"OBSCURA_NAV_TIMEOUT_MS":         "45000",
		"OBSCURA_SCRIPT_DEADLINE_MS":     "45000",
		"OBSCURA_CDP_COMMAND_TIMEOUT_MS": "60000",
		"RUST_LOG":                       "error",
	}
	allowedExact := map[string]bool{
		"PATH": true, "HOME": true, "USER": true, "LOGNAME": true,
		"TMPDIR": true, "TEMP": true, "TMP": true,
		"LANG": true, "TZ": true,
		"SSL_CERT_FILE": true, "SSL_CERT_DIR": true,
		"HTTP_PROXY": true, "HTTPS_PROXY": true, "NO_PROXY": true,
		"http_proxy": true, "https_proxy": true, "no_proxy": true,
	}
	env := make([]string, 0, len(allowedExact)+len(overrides))
	for _, entry := range os.Environ() {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, overridden := overrides[k]; overridden {
			continue
		}
		if allowedExact[k] || strings.HasPrefix(k, "LC_") || strings.HasPrefix(k, "XDG_") || strings.HasPrefix(k, "OBSCURA_") {
			env = append(env, entry)
		}
	}
	for k, v := range overrides {
		env = append(env, k+"="+v)
	}
	return env
}

func startServerLocked() (*serverInstance, error) {
	start := time.Now()
	if getEuid() == 0 {
		return nil, errors.New("browser scrapes require Playlist Lab to run as a non-root user")
	}

	bin, err := resolveBinaryPathLocked()
	if err != nil {
		return nil, err
	}

	tmpDir, err := os.MkdirTemp("", "playlist-lab-obscura-*")
	if err != nil {
		return nil, fmt.Errorf("creating obscura runtime dir: %w", err)
	}

	token, err := randomTokenHex(32)
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("generating obscura CDP token: %w", err)
	}

	readyFile := filepath.Join(tmpDir, "ready.json")
	cmd := exec.Command(bin,
		"serve",
		"--host", "127.0.0.1",
		"--port", "0",
		"--ready-file", readyFile,
		"--user-agent", userAgent,
		"--max-connections", "16",
		"--quiet",
	)
	cmd.Env = buildServerEnv(token)
	stderr := newCappedBuffer(4096)
	cmd.Stderr = stderr
	cmd.Stdout = io.Discard

	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("starting obscura server: %w", err)
	}

	inst := &serverInstance{
		cmd:    cmd,
		done:   make(chan struct{}),
		stderr: stderr,
		token:  token,
		tmpDir: tmpDir,
	}
	go func() {
		err := cmd.Wait()
		inst.exitMu.Lock()
		inst.exitErr = err
		inst.exitMu.Unlock()
		close(inst.done)
	}()

	startCtx, cancel := context.WithTimeout(context.Background(), startupTimeout)
	defer cancel()
	wsURL, err := waitForReady(startCtx, readyFile, inst)
	if err != nil {
		slog.Error("obscura failed to start", "component", "browser", "binary", bin, "durationMs", time.Since(start).Milliseconds(), "error", err)
		inst.stop()
		return nil, err
	}
	inst.wsURL = wsURL
	activeServer = inst
	slog.Info("obscura started", "component", "browser", "binary", bin, "pid", cmd.Process.Pid, "durationMs", time.Since(start).Milliseconds())
	return inst, nil
}

func waitForReady(ctx context.Context, readyFile string, inst *serverInstance) (string, error) {
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-inst.done:
			detail := inst.stderr.String()
			if detail != "" {
				return "", fmt.Errorf("obscura exited during startup (%v): %s", inst.exitError(), detail)
			}
			return "", fmt.Errorf("obscura exited during startup: %v", inst.exitError())
		default:
		}

		if data, err := os.ReadFile(readyFile); err == nil && len(data) > 0 {
			var ready struct {
				Host          string `json:"host"`
				Port          int    `json:"port"`
				WebSocketPath string `json:"websocket_path"`
			}
			if jerr := json.Unmarshal(data, &ready); jerr == nil && ready.Port > 0 {
				host := ready.Host
				if host == "" {
					host = "127.0.0.1"
				}
				wsPath := ready.WebSocketPath
				if wsPath == "" {
					wsPath = "/devtools/browser"
				}
				if !strings.HasPrefix(wsPath, "/") {
					wsPath = "/" + wsPath
				}
				return fmt.Sprintf("ws://%s:%d%s", host, ready.Port, wsPath), nil
			}
		}

		select {
		case <-inst.done:
		case <-ctx.Done():
			detail := inst.stderr.String()
			if detail != "" {
				return "", fmt.Errorf("obscura failed to become ready within %s (%w): %s", startupTimeout, ctx.Err(), detail)
			}
			return "", fmt.Errorf("obscura failed to become ready within %s: %w", startupTimeout, ctx.Err())
		case <-ticker.C:
		}
	}
}

func closeIfIdle() {
	var stale *serverInstance
	browserMu.Lock()
	if activeScrapes == 0 && activeServer != nil {
		stale = activeServer
		activeServer = nil
		idleTimer = nil
	}
	browserMu.Unlock()
	if stale != nil {
		slog.Info("obscura stopped (idle)", "component", "browser")
		stale.stop()
	}
}

func acquireServer() (*serverInstance, func(), error) {
	var dead *serverInstance
	browserMu.Lock()
	if idleTimer != nil {
		idleTimer.Stop()
		idleTimer = nil
	}
	if activeServer != nil && activeServer.exited() {
		dead = activeServer
		activeServer = nil
	}
	inst := activeServer
	if inst == nil {
		var err error
		inst, err = startServerLocked()
		if err != nil {
			browserMu.Unlock()
			if dead != nil {
				dead.stop()
			}
			return nil, nil, err
		}
	}
	inst.refs++
	activeScrapes++
	browserMu.Unlock()

	if dead != nil {
		dead.stop()
	}

	released := false
	release := func() {
		var detachedToStop *serverInstance
		browserMu.Lock()
		if released {
			browserMu.Unlock()
			return
		}
		released = true
		if inst.refs > 0 {
			inst.refs--
		}
		if activeScrapes > 0 {
			activeScrapes--
		}
		if inst != activeServer && inst.refs == 0 {
			detachedToStop = inst
		}
		if activeScrapes == 0 && activeServer != nil {
			if idleTimer != nil {
				idleTimer.Stop()
			}
			idleTimer = time.AfterFunc(idleDelay, closeIfIdle)
		}
		browserMu.Unlock()
		if detachedToStop != nil {
			detachedToStop.stop()
		}
	}
	return inst, release, nil
}

func resetServer(stale *serverInstance) {
	var toStop *serverInstance
	browserMu.Lock()
	if activeServer != nil && activeServer == stale {
		activeServer = nil
		if idleTimer != nil {
			idleTimer.Stop()
			idleTimer = nil
		}
		// Only kill immediately if no other scrape is actively using this
		// instance (or it already exited). Active scrapes will stop it once
		// their release() brings stale.refs to 0.
		if stale.refs == 0 || stale.exited() {
			toStop = stale
		}
	}
	browserMu.Unlock()
	if toStop != nil {
		toStop.stop()
	}
}

// Close terminates the managed Obscura server if running.
func Close() {
	var toStop *serverInstance
	browserMu.Lock()
	if idleTimer != nil {
		idleTimer.Stop()
		idleTimer = nil
	}
	if activeServer != nil {
		toStop = activeServer
		activeServer = nil
	}
	browserMu.Unlock()
	if toStop != nil {
		toStop.stop()
	}
}

// AllowedURL reports whether rawURL is an HTTPS URL (default/443 port, no userinfo)
// targeting one of the allowed domains or their subdomains.
func AllowedURL(rawURL string, domains []string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, domain := range domains {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

func blockedResourceType(resourceType string) bool {
	switch strings.ToLower(resourceType) {
	case "image", "media", "font":
		return true
	default:
		return false
	}
}

// Page exposes JS evaluation and selector waiting on an isolated Obscura page session.
type Page struct {
	conn      *cdpConn
	sessionID string
}

// Eval evaluates expr in the page's default execution context and decodes the JSON value into out.
func (p *Page) Eval(ctx context.Context, expr string, out any) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var res struct {
		Result struct {
			Type        string          `json:"type"`
			Subtype     string          `json:"subtype"`
			Description string          `json:"description"`
			Value       json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception *struct {
				Description string `json:"description"`
				Value       any    `json:"value"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	params := map[string]any{
		"expression":    expr,
		"returnByValue": true,
		"awaitPromise":  true,
		"timeout":       evalTimeoutMs(ctx),
	}
	if err := p.conn.call(ctx, p.sessionID, "Runtime.evaluate", params, &res); err != nil {
		return err
	}
	if res.ExceptionDetails != nil {
		msg := res.ExceptionDetails.Text
		if ex := res.ExceptionDetails.Exception; ex != nil {
			if ex.Description != "" {
				msg = ex.Description
			} else if ex.Value != nil {
				msg = fmt.Sprint(ex.Value)
			}
		}
		if msg == "" {
			msg = "uncaught exception"
		}
		return fmt.Errorf("js evaluation error: %s", msg)
	}
	if out == nil {
		return nil
	}
	if res.Result.Type == "undefined" || len(res.Result.Value) == 0 {
		return fmt.Errorf("js evaluation returned %s", res.Result.Type)
	}
	return json.Unmarshal(res.Result.Value, out)
}

func evalTimeoutMs(ctx context.Context) int64 {
	const (
		defaultMs = 30_000
		minMs     = 1_000
		maxMs     = 60_000
	)
	dl, ok := ctx.Deadline()
	if !ok {
		return defaultMs
	}
	ms := time.Until(dl).Milliseconds()
	if ms < minMs {
		return minMs
	}
	if ms > maxMs {
		return maxMs
	}
	return ms
}

// WaitSelector polls document.querySelector(selector) until an element exists or the timeout expires.
func (p *Page) WaitSelector(ctx context.Context, selector string, timeout time.Duration) error {
	waitCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	selectorJSON, err := json.Marshal(selector)
	if err != nil {
		return err
	}
	expr := fmt.Sprintf("Boolean(document.querySelector(%s))", selectorJSON)

	var found bool
	if err := p.Eval(waitCtx, expr, &found); err != nil {
		return err
	}
	if found {
		return nil
	}

	ticker := time.NewTicker(waitPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-waitCtx.Done():
			return fmt.Errorf("waiting for selector %q: %w", selector, waitCtx.Err())
		case <-ticker.C:
			found = false
			if err := p.Eval(waitCtx, expr, &found); err != nil {
				return err
			}
			if found {
				return nil
			}
		}
	}
}

// Sleep waits for d or until ctx is canceled.
func (p *Page) Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// scrapeSlots caps concurrent headless scrapes to bound CPU and RAM usage.
var scrapeSlots = make(chan struct{}, 3)

// Scrape navigates to pageURL inside an isolated Obscura target with HTTPS
// domain allowlisting and resource filtering, then invokes fn with the Page.
func Scrape(ctx context.Context, label string, timeout time.Duration, pageURL string, domains []string, fn func(context.Context, *Page) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !AllowedURL(pageURL, domains) {
		return fmt.Errorf("%s requires an HTTPS URL on the provider domain", label)
	}
	select {
	case scrapeSlots <- struct{}{}:
		defer func() { <-scrapeSlots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if timeout <= 0 {
		timeout = DefaultTimeout
	}

	inst, release, err := acquireServer()
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	setupFailed, err := scrapeOnce(ctx, inst, label, timeout, pageURL, domains, fn)
	exited := inst.exited()
	release()

	if (setupFailed || exited) && ctx.Err() == nil {
		resetServer(inst)
		inst2, release2, err2 := acquireServer()
		if err2 != nil {
			if err != nil {
				return err
			}
			return fmt.Errorf("%s: %w", label, err2)
		}
		defer release2()
		_, err = scrapeOnce(ctx, inst2, label, timeout, pageURL, domains, fn)
	}
	return err
}

func scrapeOnce(ctx context.Context, inst *serverInstance, label string, timeout time.Duration, pageURL string, domains []string, fn func(context.Context, *Page) error) (setupFailed bool, err error) {
	setupCtx, setupCancel := context.WithTimeout(ctx, setupTimeout)
	defer setupCancel()

	var (
		sessionMu sync.RWMutex
		sessionID string
		conn      *cdpConn
	)

	conn, err = dialCDP(setupCtx, inst.wsURL, inst.token, func(ev fetchPausedEvent) {
		sessionMu.RLock()
		sid := sessionID
		sessionMu.RUnlock()
		if ev.SessionID != "" && sid != "" && ev.SessionID != sid {
			return
		}
		replySID := ev.SessionID
		if replySID == "" {
			replySID = sid
		}
		if !AllowedURL(ev.URL, domains) || blockedResourceType(ev.ResourceType) {
			_ = conn.send(replySID, "Fetch.failRequest", map[string]any{
				"requestId":   ev.RequestID,
				"errorReason": "BlockedByClient",
			})
			return
		}
		_ = conn.send(replySID, "Fetch.continueRequest", map[string]any{
			"requestId": ev.RequestID,
		})
	})
	if err != nil {
		return true, fmt.Errorf("%s: %w", label, err)
	}
	defer conn.close()

	var targetRes struct {
		TargetID string `json:"targetId"`
	}
	if err := conn.call(setupCtx, "", "Target.createTarget", map[string]any{
		"url": "about:blank",
	}, &targetRes); err != nil {
		return true, fmt.Errorf("%s: %w", label, err)
	}
	if targetRes.TargetID == "" {
		return true, fmt.Errorf("%s: Target.createTarget returned empty targetId", label)
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		_ = conn.call(closeCtx, "", "Target.closeTarget", map[string]any{
			"targetId": targetRes.TargetID,
		}, nil)
	}()

	var attachRes struct {
		SessionID string `json:"sessionId"`
	}
	if err := conn.call(setupCtx, "", "Target.attachToTarget", map[string]any{
		"targetId": targetRes.TargetID,
		"flatten":  true,
	}, &attachRes); err != nil {
		return true, fmt.Errorf("%s: %w", label, err)
	}
	if attachRes.SessionID == "" {
		return true, fmt.Errorf("%s: Target.attachToTarget returned empty sessionId", label)
	}

	sessionMu.Lock()
	sessionID = attachRes.SessionID
	sessionMu.Unlock()

	if err := conn.call(setupCtx, sessionID, "Emulation.setDeviceMetricsOverride", map[string]any{
		"width":             1280,
		"height":            900,
		"deviceScaleFactor": 1,
		"mobile":            false,
	}, nil); err != nil {
		return true, fmt.Errorf("%s: %w", label, err)
	}

	if err := conn.call(setupCtx, sessionID, "Network.enable", map[string]any{}, nil); err != nil {
		return true, fmt.Errorf("%s: %w", label, err)
	}

	if err := conn.call(setupCtx, sessionID, "Network.setExtraHTTPHeaders", map[string]any{
		"headers": map[string]string{
			"Accept-Language": "en-US,en;q=0.9",
		},
	}, nil); err != nil {
		return true, fmt.Errorf("%s: %w", label, err)
	}

	if err := conn.call(setupCtx, sessionID, "Fetch.enable", map[string]any{
		"patterns": []map[string]any{
			{"urlPattern": "*"},
		},
	}, nil); err != nil {
		return true, fmt.Errorf("%s: %w", label, err)
	}

	deadlineCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var navRes struct {
		ErrorText string `json:"errorText"`
	}
	if err := conn.call(deadlineCtx, sessionID, "Page.navigate", map[string]any{
		"url":       pageURL,
		"waitUntil": "load",
	}, &navRes); err != nil {
		return false, fmt.Errorf("%s failed: %w", label, err)
	}
	if navRes.ErrorText != "" {
		return false, fmt.Errorf("%s failed: navigation error: %s", label, navRes.ErrorText)
	}

	if fn != nil {
		page := &Page{conn: conn, sessionID: sessionID}
		if err := fn(deadlineCtx, page); err != nil {
			return false, fmt.Errorf("%s failed: %w", label, err)
		}
	}
	return false, nil
}

// AssertTracksScraped distinguishes an empty scrape caused by site layout changes
// from an empty playlist when returning errors to callers.
func AssertTracksScraped(count int, sourceLabel string) error {
	if count == 0 {
		return fmt.Errorf("%s found 0 tracks - the playlist may be empty/private, or the page structure may have changed and the scraper needs updating", sourceLabel)
	}
	return nil
}
