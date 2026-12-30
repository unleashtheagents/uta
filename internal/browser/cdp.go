package browser

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultCheckTimeout bounds browser launch, navigation, assertions, and
	// screenshot capture when CheckOptions.Timeout is unset.
	DefaultCheckTimeout = 30 * time.Second

	maxTrackedNetworkRequests = 10000
	maxChromeStderrBytes      = 8192
)

// ErrChromeNotFound is returned when no Chrome or Chromium binary could be
// discovered and WSURLOverride was not provided.
var ErrChromeNotFound = errors.New("browser: Chrome/Chromium binary not found (install Chrome/Chromium or pass --chrome)")

// CheckOptions configures a headless CDP browser verification check.
type CheckOptions struct {
	URL                string
	ChromePath         string
	AssertSelectors    []string
	AssertText         []string
	FailOnConsoleError bool
	FailOnNetworkError bool
	ScreenshotPath     string
	Timeout            time.Duration
	WSURLOverride      string
}

// ConsoleMessage captures a console.error or Log.entryAdded error event.
type ConsoleMessage struct {
	Level  string `json:"level"`
	Text   string `json:"text"`
	Source string `json:"source,omitempty"`
	URL    string `json:"url,omitempty"`
	Line   int    `json:"line,omitempty"`
}

// NetworkFailure captures an HTTP >= 400 response or failed network load.
type NetworkFailure struct {
	URL        string `json:"url"`
	Method     string `json:"method,omitempty"`
	Status     int    `json:"status,omitempty"`
	StatusText string `json:"status_text,omitempty"`
	ErrorText  string `json:"error_text,omitempty"`
}

// AssertionResult captures the outcome of a selector or text assertion.
type AssertionResult struct {
	Kind   string `json:"kind"` // "selector" | "text"
	Target string `json:"target"`
	Passed bool   `json:"passed"`
	Detail string `json:"detail,omitempty"`
}

// CheckResult is the structured verification outcome returned by Check.
type CheckResult struct {
	URL             string            `json:"url"`
	Passed          bool              `json:"passed"`
	Title           string            `json:"title,omitempty"`
	DurationMS      int64             `json:"duration_ms"`
	ConsoleErrors   []ConsoleMessage  `json:"console_errors,omitempty"`
	PageErrors      []string          `json:"page_errors,omitempty"`
	NetworkFailures []NetworkFailure  `json:"network_failures,omitempty"`
	Assertions      []AssertionResult `json:"assertions,omitempty"`
	FailureReasons  []string          `json:"failure_reasons,omitempty"`
	ScreenshotPath  string            `json:"screenshot_path,omitempty"`
	ScreenshotBytes int               `json:"screenshot_bytes,omitempty"`
}

// Check runs a headless CDP verification gate against opts.URL.
//
// When opts.WSURLOverride is set, Check connects directly to that loopback CDP
// WebSocket URL (used for deterministic mock-CDP tests or an already running
// Chrome target). Otherwise Check launches headless Chrome/Chromium on an
// ephemeral loopback debugging port and ALWAYS terminates the Chrome process
// group and removes its temporary profile directory before returning.
func Check(ctx context.Context, opts CheckOptions) (*CheckResult, error) {
	start := time.Now()
	targetURL := strings.TrimSpace(opts.URL)
	if targetURL == "" {
		return nil, errors.New("browser: URL is required")
	}
	parsedURL, err := url.Parse(targetURL)
	if err != nil {
		return nil, fmt.Errorf("browser: invalid URL %q: %w", targetURL, err)
	}
	scheme := strings.ToLower(parsedURL.Scheme)
	if scheme != "http" && scheme != "https" && scheme != "about" && scheme != "data" {
		return nil, fmt.Errorf("browser: unsupported URL scheme %q (expected http:// or https://)", parsedURL.Scheme)
	}
	if (scheme == "http" || scheme == "https") && strings.TrimSpace(parsedURL.Host) == "" {
		return nil, fmt.Errorf("browser: URL %q is missing host", targetURL)
	}

	if ctx == nil {
		ctx = context.Background()
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultCheckTimeout
	}
	checkCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	wsURL := strings.TrimSpace(opts.WSURLOverride)
	var chromeProc *chromeProcess
	if wsURL == "" {
		chromeBin, err := FindChrome(opts.ChromePath)
		if err != nil {
			return nil, err
		}
		proc, discoveredWS, err := launchHeadlessChrome(checkCtx, chromeBin)
		if err != nil {
			return nil, err
		}
		chromeProc = proc
		defer chromeProc.Close()
		wsURL = discoveredWS
	}

	wsConn, err := DialWS(checkCtx, wsURL)
	if err != nil {
		return nil, fmt.Errorf("browser: connect CDP %s: %w", wsURL, err)
	}

	sess := newCDPSession(wsConn)
	defer sess.Close()

	// Unblock any pending WebSocket read immediately if checkCtx expires.
	stopWatch := make(chan struct{})
	go func() {
		select {
		case <-checkCtx.Done():
			_ = wsConn.SetDeadline(time.Now())
		case <-stopWatch:
		}
	}()
	defer close(stopWatch)

	// Enable CDP domains before navigation so every console, exception,
	// network, and lifecycle event is captured from the first byte.
	for _, method := range []string{"Runtime.enable", "Log.enable", "Network.enable", "Page.enable"} {
		if _, err := sess.Call(checkCtx, method, nil); err != nil {
			return nil, fmt.Errorf("browser: %s: %w", method, err)
		}
	}

	res := &CheckResult{
		URL:    targetURL,
		Passed: true,
	}

	// Navigate to target URL.
	navRaw, err := sess.Call(checkCtx, "Page.navigate", map[string]any{"url": targetURL})
	if err != nil {
		return nil, fmt.Errorf("browser: Page.navigate %s: %w", targetURL, err)
	}
	var navResp struct {
		FrameID   string `json:"frameId"`
		ErrorText string `json:"errorText"`
	}
	_ = json.Unmarshal(navRaw, &navResp)
	if navResp.ErrorText != "" {
		res.Passed = false
		res.NetworkFailures = append(res.NetworkFailures, NetworkFailure{
			URL:       targetURL,
			Method:    http.MethodGet,
			ErrorText: navResp.ErrorText,
		})
		res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("navigation failed: %s", navResp.ErrorText))
		sess.collectTelemetry(res)
		res.DurationMS = time.Since(start).Milliseconds()
		return res, nil
	}

	// Wait for Page.loadEventFired.
	if err := sess.WaitForLoad(checkCtx); err != nil {
		return nil, fmt.Errorf("browser: wait for page load %s: %w", targetURL, err)
	}

	// Best-effort document.title capture.
	if titleVal, evalErr := sess.Evaluate(checkCtx, "document.title || ''"); evalErr == nil {
		if s, ok := titleVal.(string); ok {
			res.Title = s
		}
	}

	// Evaluate CSS selector assertions: document.querySelector(...) !== null.
	for _, sel := range opts.AssertSelectors {
		expr := fmt.Sprintf("document.querySelector(%s) !== null", jsQuote(sel))
		val, evalErr := sess.Evaluate(checkCtx, expr)
		ar := AssertionResult{
			Kind:   "selector",
			Target: sel,
		}
		if evalErr != nil {
			ar.Passed = false
			ar.Detail = evalErr.Error()
		} else if matched, ok := val.(bool); ok && matched {
			ar.Passed = true
		} else {
			ar.Passed = false
			ar.Detail = "selector matched no element"
		}
		res.Assertions = append(res.Assertions, ar)
		if !ar.Passed {
			res.Passed = false
			res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("selector %q not found", sel))
		}
	}

	// Evaluate text assertions against rendered document text.
	if len(opts.AssertText) > 0 {
		const textExpr = "((document.body && (document.body.innerText || document.body.textContent)) || (document.documentElement && document.documentElement.textContent) || '')"
		bodyVal, bodyErr := sess.Evaluate(checkCtx, textExpr)
		bodyText, isStr := bodyVal.(string)
		for _, want := range opts.AssertText {
			ar := AssertionResult{
				Kind:   "text",
				Target: want,
			}
			switch {
			case bodyErr != nil:
				ar.Passed = false
				ar.Detail = bodyErr.Error()
			case !isStr:
				ar.Passed = false
				ar.Detail = "could not read page text"
			case strings.Contains(bodyText, want):
				ar.Passed = true
			default:
				ar.Passed = false
				ar.Detail = "text not found on page"
			}
			res.Assertions = append(res.Assertions, ar)
			if !ar.Passed {
				res.Passed = false
				res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("text %q not found", want))
			}
		}
	}

	// Optional PNG screenshot capture.
	if shotPath := strings.TrimSpace(opts.ScreenshotPath); shotPath != "" {
		shotRaw, err := sess.Call(checkCtx, "Page.captureScreenshot", map[string]any{"format": "png"})
		if err != nil {
			return nil, fmt.Errorf("browser: Page.captureScreenshot: %w", err)
		}
		var shotResp struct {
			Data string `json:"data"`
		}
		if err := json.Unmarshal(shotRaw, &shotResp); err != nil {
			return nil, fmt.Errorf("browser: parse screenshot response: %w", err)
		}
		pngBytes, err := base64.StdEncoding.DecodeString(shotResp.Data)
		if err != nil {
			return nil, fmt.Errorf("browser: decode screenshot PNG: %w", err)
		}
		if dir := filepath.Dir(shotPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("browser: create screenshot directory: %w", err)
			}
		}
		if err := os.WriteFile(shotPath, pngBytes, 0o644); err != nil {
			return nil, fmt.Errorf("browser: write screenshot %s: %w", shotPath, err)
		}
		res.ScreenshotPath = shotPath
		res.ScreenshotBytes = len(pngBytes)
	}

	// Snapshot recorded telemetry into CheckResult and apply failure gates.
	sess.collectTelemetry(res)

	if opts.FailOnConsoleError {
		if len(res.ConsoleErrors) > 0 {
			res.Passed = false
			res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("%d console error(s)", len(res.ConsoleErrors)))
		}
		if len(res.PageErrors) > 0 {
			res.Passed = false
			res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("%d uncaught page error(s)", len(res.PageErrors)))
		}
	}
	if opts.FailOnNetworkError && len(res.NetworkFailures) > 0 {
		res.Passed = false
		res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("%d network failure(s)", len(res.NetworkFailures)))
	}

	res.DurationMS = time.Since(start).Milliseconds()
	return res, nil
}

// FindChrome locates a local Chrome or Chromium executable. If explicitPath is
// non-empty it is validated directly.
func FindChrome(explicitPath string) (string, error) {
	if p := strings.TrimSpace(explicitPath); p != "" {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
		if resolved, err := exec.LookPath(p); err == nil {
			return resolved, nil
		}
		return "", fmt.Errorf("%w: explicit path %q not found", ErrChromeNotFound, p)
	}

	for _, envKey := range []string{"UTA_CHROME_PATH", "CHROME_PATH"} {
		if p := strings.TrimSpace(os.Getenv(envKey)); p != "" {
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return p, nil
			}
			if resolved, err := exec.LookPath(p); err == nil {
				return resolved, nil
			}
		}
	}

	var candidates []string
	switch runtime.GOOS {
	case "darwin":
		candidates = []string{
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
			"/Applications/Brave Browser.app/Contents/MacOS/Brave Browser",
			"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
			"google-chrome",
			"chromium",
			"chromium-browser",
		}
	case "windows":
		if localApp := os.Getenv("LOCALAPPDATA"); localApp != "" {
			candidates = append(candidates,
				filepath.Join(localApp, "Google", "Chrome", "Application", "chrome.exe"),
				filepath.Join(localApp, "Chromium", "Application", "chrome.exe"),
			)
		}
		candidates = append(candidates,
			`C:\Program Files\Google\Chrome\Application\chrome.exe`,
			`C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`,
			`C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`,
			"chrome.exe",
			"msedge.exe",
		)
	default:
		candidates = []string{
			"google-chrome",
			"google-chrome-stable",
			"chromium",
			"chromium-browser",
			"/usr/bin/google-chrome",
			"/usr/bin/google-chrome-stable",
			"/usr/bin/chromium",
			"/usr/bin/chromium-browser",
		}
	}

	for _, cand := range candidates {
		if filepath.IsAbs(cand) {
			if st, err := os.Stat(cand); err == nil && !st.IsDir() {
				return cand, nil
			}
			continue
		}
		if resolved, err := exec.LookPath(cand); err == nil {
			return resolved, nil
		}
	}
	return "", ErrChromeNotFound
}

// ---------------------------------------------------------------------------
// Headless Chrome lifecycle

type chromeProcess struct {
	cmd         *exec.Cmd
	userDataDir string
	stderr      *cappedBuffer
	done        chan struct{}
	closeOnce   sync.Once
}

func (p *chromeProcess) Close() {
	if p == nil {
		return
	}
	p.closeOnce.Do(func() {
		if p.cmd != nil && p.cmd.Process != nil {
			killChromeProcessGroup(p.cmd.Process.Pid, p.done)
		}
		if p.userDataDir != "" {
			_ = os.RemoveAll(p.userDataDir)
		}
	})
}

func launchHeadlessChrome(ctx context.Context, chromeBin string) (*chromeProcess, string, error) {
	port, err := allocateLoopbackPort()
	if err != nil {
		return nil, "", fmt.Errorf("browser: allocate debugging port: %w", err)
	}
	userDataDir, err := os.MkdirTemp("", "uta-chrome-*")
	if err != nil {
		return nil, "", fmt.Errorf("browser: create temp profile dir: %w", err)
	}

	args := []string{
		"--headless=new",
		"--disable-gpu",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-networking",
		"--disable-extensions",
		"--disable-sync",
		"--metrics-recording-only",
		"--mute-audio",
		"--remote-debugging-address=127.0.0.1",
		"--remote-debugging-port=" + strconv.Itoa(port),
		"--user-data-dir=" + userDataDir,
	}
	if runtime.GOOS == "darwin" {
		// Prevent macOS Keychain prompts from stalling headless Chrome under
		// synthetic or temporary HOME directories.
		args = append(args, "--use-mock-keychain")
	}
	args = append(args, "about:blank")

	cmd := exec.Command(chromeBin, args...)
	prepareChromeProcessGroup(cmd)
	stderr := &cappedBuffer{max: maxChromeStderrBytes}
	cmd.Stdout = io.Discard
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(userDataDir)
		return nil, "", fmt.Errorf("browser: start Chrome %q: %w", chromeBin, err)
	}

	proc := &chromeProcess{
		cmd:         cmd,
		userDataDir: userDataDir,
		stderr:      stderr,
		done:        make(chan struct{}),
	}
	go func() {
		_ = cmd.Wait()
		close(proc.done)
	}()

	wsURL, err := waitForChromeDebugTarget(ctx, proc, port)
	if err != nil {
		proc.Close()
		return nil, "", err
	}
	return proc, wsURL, nil
}

func waitForChromeDebugTarget(ctx context.Context, proc *chromeProcess, port int) (string, error) {
	targetAddr := fmt.Sprintf("127.0.0.1:%d", port)
	dialer := &net.Dialer{Timeout: 1 * time.Second}
	client := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{
			DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(dctx, "tcp", targetAddr)
			},
			DisableKeepAlives: true,
		},
	}

	listURL := fmt.Sprintf("http://127.0.0.1:%d/json/list", port)
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	type cdpTarget struct {
		Type                 string `json:"type"`
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}

	discover := func() string {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, listURL, nil)
		if err != nil {
			return ""
		}
		resp, err := client.Do(req)
		if err != nil {
			return ""
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return ""
		}
		var targets []cdpTarget
		if err := json.Unmarshal(body, &targets); err != nil {
			return ""
		}
		for _, t := range targets {
			if t.Type == "page" && strings.TrimSpace(t.WebSocketDebuggerURL) != "" {
				return strings.TrimSpace(t.WebSocketDebuggerURL)
			}
		}
		// Some Chromium builds start with zero page targets until /json/new is called.
		newURL := fmt.Sprintf("http://127.0.0.1:%d/json/new?about:blank", port)
		for _, method := range []string{http.MethodPut, http.MethodGet} {
			nreq, nerr := http.NewRequestWithContext(ctx, method, newURL, nil)
			if nerr != nil {
				continue
			}
			nresp, nerr := client.Do(nreq)
			if nerr != nil {
				continue
			}
			nbody, _ := io.ReadAll(io.LimitReader(nresp.Body, 64*1024))
			_ = nresp.Body.Close()
			if nresp.StatusCode != http.StatusOK {
				continue
			}
			var created cdpTarget
			if json.Unmarshal(nbody, &created) == nil && strings.TrimSpace(created.WebSocketDebuggerURL) != "" {
				return strings.TrimSpace(created.WebSocketDebuggerURL)
			}
		}
		return ""
	}

	if wsURL := discover(); wsURL != "" {
		return wsURL, nil
	}
	for {
		select {
		case <-proc.done:
			msg := strings.TrimSpace(proc.stderr.String())
			if msg != "" {
				return "", fmt.Errorf("browser: Chrome exited before DevTools endpoint became ready:\n%s", msg)
			}
			return "", errors.New("browser: Chrome exited before DevTools endpoint became ready")
		case <-ctx.Done():
			msg := strings.TrimSpace(proc.stderr.String())
			if msg != "" {
				return "", fmt.Errorf("browser: timed out waiting for Chrome DevTools endpoint: %w\n%s", ctx.Err(), msg)
			}
			return "", fmt.Errorf("browser: timed out waiting for Chrome DevTools endpoint: %w", ctx.Err())
		case <-ticker.C:
			if wsURL := discover(); wsURL != "" {
				return wsURL, nil
			}
		}
	}
}

func allocateLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port, nil
}

// ---------------------------------------------------------------------------
// CDP JSON-RPC session over WSConn

type cdpRequest struct {
	ID     int64  `json:"id"`
	Method string `json:"method"`
	Params any    `json:"params,omitempty"`
}

type cdpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    string `json:"data,omitempty"`
}

func (e *cdpRPCError) Error() string {
	if e.Data != "" {
		return fmt.Sprintf("CDP error %d: %s (%s)", e.Code, e.Message, e.Data)
	}
	return fmt.Sprintf("CDP error %d: %s", e.Code, e.Message)
}

type cdpInbound struct {
	ID     int64           `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *cdpRPCError    `json:"error"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type cdpResponse struct {
	result json.RawMessage
	err    error
}

type trackedRequest struct {
	url    string
	method string
}

type cdpSession struct {
	ws     *WSConn
	nextID atomic.Int64

	pendingMu sync.Mutex
	pending   map[int64]chan cdpResponse

	evMu            sync.Mutex
	consoleErrors   []ConsoleMessage
	pageErrors      []string
	networkFailures []NetworkFailure
	requests        map[string]trackedRequest

	loadOnce  sync.Once
	loadFired chan struct{}

	readDone  chan struct{}
	readErrMu sync.Mutex
	readErr   error

	closeOnce sync.Once
}

func newCDPSession(ws *WSConn) *cdpSession {
	s := &cdpSession{
		ws:        ws,
		pending:   make(map[int64]chan cdpResponse),
		requests:  make(map[string]trackedRequest),
		loadFired: make(chan struct{}),
		readDone:  make(chan struct{}),
	}
	go s.readLoop()
	return s
}

func (s *cdpSession) Close() {
	s.closeOnce.Do(func() {
		_ = s.ws.Close()
		<-s.readDone
	})
}

func (s *cdpSession) getReadErr() error {
	s.readErrMu.Lock()
	defer s.readErrMu.Unlock()
	if s.readErr != nil {
		return s.readErr
	}
	return ErrWSClosed
}

func (s *cdpSession) readLoop() {
	defer close(s.readDone)
	for {
		raw, err := s.ws.ReadText()
		if err != nil {
			s.readErrMu.Lock()
			s.readErr = err
			s.readErrMu.Unlock()
			s.failPending(err)
			return
		}
		var msg cdpInbound
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		if msg.ID > 0 {
			s.pendingMu.Lock()
			ch, ok := s.pending[msg.ID]
			if ok {
				delete(s.pending, msg.ID)
			}
			s.pendingMu.Unlock()
			if ok {
				var resp cdpResponse
				if msg.Error != nil {
					resp.err = msg.Error
				} else {
					resp.result = msg.Result
				}
				ch <- resp
			}
			continue
		}
		if msg.Method != "" {
			s.handleEvent(msg.Method, msg.Params)
		}
	}
}

func (s *cdpSession) failPending(err error) {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	for id, ch := range s.pending {
		delete(s.pending, id)
		ch <- cdpResponse{err: err}
	}
}

func (s *cdpSession) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := s.nextID.Add(1)
	payload, err := json.Marshal(cdpRequest{
		ID:     id,
		Method: method,
		Params: params,
	})
	if err != nil {
		return nil, err
	}

	ch := make(chan cdpResponse, 1)
	s.pendingMu.Lock()
	select {
	case <-s.readDone:
		s.pendingMu.Unlock()
		return nil, s.getReadErr()
	default:
		s.pending[id] = ch
	}
	s.pendingMu.Unlock()

	if dl, ok := ctx.Deadline(); ok {
		_ = s.ws.SetWriteDeadline(dl)
	}
	if err := s.ws.WriteText(payload); err != nil {
		s.pendingMu.Lock()
		delete(s.pending, id)
		s.pendingMu.Unlock()
		return nil, err
	}

	select {
	case resp := <-ch:
		return resp.result, resp.err
	case <-s.readDone:
		select {
		case resp := <-ch:
			return resp.result, resp.err
		default:
			return nil, s.getReadErr()
		}
	case <-ctx.Done():
		s.pendingMu.Lock()
		delete(s.pending, id)
		s.pendingMu.Unlock()
		return nil, ctx.Err()
	}
}

func (s *cdpSession) WaitForLoad(ctx context.Context) error {
	select {
	case <-s.loadFired:
		return nil
	case <-s.readDone:
		select {
		case <-s.loadFired:
			return nil
		default:
			return s.getReadErr()
		}
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *cdpSession) Evaluate(ctx context.Context, expression string) (any, error) {
	raw, err := s.Call(ctx, "Runtime.evaluate", map[string]any{
		"expression":    expression,
		"returnByValue": true,
	})
	if err != nil {
		return nil, err
	}
	var evalResp struct {
		Result struct {
			Type        string `json:"type"`
			Value       any    `json:"value"`
			Description string `json:"description"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception *struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &evalResp); err != nil {
		return nil, err
	}
	if evalResp.ExceptionDetails != nil {
		msg := evalResp.ExceptionDetails.Text
		if evalResp.ExceptionDetails.Exception != nil && evalResp.ExceptionDetails.Exception.Description != "" {
			msg = evalResp.ExceptionDetails.Exception.Description
		}
		if msg == "" {
			msg = "JavaScript evaluation exception"
		}
		return nil, errors.New(msg)
	}
	return evalResp.Result.Value, nil
}

func (s *cdpSession) handleEvent(method string, params json.RawMessage) {
	switch method {
	case "Page.loadEventFired":
		s.loadOnce.Do(func() { close(s.loadFired) })

	case "Runtime.consoleAPICalled":
		var ev struct {
			Type string `json:"type"`
			Args []struct {
				Type                string `json:"type"`
				Value               any    `json:"value"`
				Description         string `json:"description"`
				UnserializableValue string `json:"unserializableValue"`
			} `json:"args"`
		}
		if json.Unmarshal(params, &ev) != nil {
			return
		}
		level := strings.ToLower(strings.TrimSpace(ev.Type))
		if level != "error" && level != "assert" {
			return
		}
		parts := make([]string, 0, len(ev.Args))
		for _, arg := range ev.Args {
			switch {
			case arg.Value != nil:
				if str, ok := arg.Value.(string); ok {
					parts = append(parts, str)
				} else if b, err := json.Marshal(arg.Value); err == nil {
					parts = append(parts, string(b))
				}
			case arg.Description != "":
				parts = append(parts, arg.Description)
			case arg.UnserializableValue != "":
				parts = append(parts, arg.UnserializableValue)
			}
		}
		text := strings.TrimSpace(strings.Join(parts, " "))
		if text == "" {
			text = "console." + level
		}
		s.evMu.Lock()
		s.consoleErrors = append(s.consoleErrors, ConsoleMessage{
			Level:  level,
			Text:   text,
			Source: "console",
		})
		s.evMu.Unlock()

	case "Log.entryAdded":
		var ev struct {
			Entry struct {
				Source     string `json:"source"`
				Level      string `json:"level"`
				Text       string `json:"text"`
				URL        string `json:"url"`
				LineNumber int    `json:"lineNumber"`
			} `json:"entry"`
		}
		if json.Unmarshal(params, &ev) != nil {
			return
		}
		if !strings.EqualFold(strings.TrimSpace(ev.Entry.Level), "error") {
			return
		}
		s.evMu.Lock()
		s.consoleErrors = append(s.consoleErrors, ConsoleMessage{
			Level:  "error",
			Text:   ev.Entry.Text,
			Source: ev.Entry.Source,
			URL:    ev.Entry.URL,
			Line:   ev.Entry.LineNumber,
		})
		s.evMu.Unlock()

	case "Runtime.exceptionThrown":
		var ev struct {
			ExceptionDetails struct {
				Text       string `json:"text"`
				URL        string `json:"url"`
				LineNumber int    `json:"lineNumber"`
				Exception  *struct {
					Description string `json:"description"`
					Value       any    `json:"value"`
				} `json:"exception"`
			} `json:"exceptionDetails"`
		}
		if json.Unmarshal(params, &ev) != nil {
			return
		}
		msg := strings.TrimSpace(ev.ExceptionDetails.Text)
		if ev.ExceptionDetails.Exception != nil {
			if desc := strings.TrimSpace(ev.ExceptionDetails.Exception.Description); desc != "" {
				msg = desc
			} else if ev.ExceptionDetails.Exception.Value != nil {
				msg = fmt.Sprint(ev.ExceptionDetails.Exception.Value)
			}
		}
		if msg == "" {
			msg = "uncaught page exception"
		}
		if ev.ExceptionDetails.URL != "" {
			msg = fmt.Sprintf("%s (%s:%d)", msg, ev.ExceptionDetails.URL, ev.ExceptionDetails.LineNumber)
		}
		s.evMu.Lock()
		s.pageErrors = append(s.pageErrors, msg)
		s.evMu.Unlock()

	case "Network.requestWillBeSent":
		var ev struct {
			RequestID string `json:"requestId"`
			Request   struct {
				URL    string `json:"url"`
				Method string `json:"method"`
			} `json:"request"`
		}
		if json.Unmarshal(params, &ev) != nil || ev.RequestID == "" {
			return
		}
		s.evMu.Lock()
		if len(s.requests) < maxTrackedNetworkRequests {
			s.requests[ev.RequestID] = trackedRequest{
				url:    ev.Request.URL,
				method: ev.Request.Method,
			}
		}
		s.evMu.Unlock()

	case "Network.responseReceived":
		var ev struct {
			RequestID string `json:"requestId"`
			Response  struct {
				URL        string `json:"url"`
				Status     int    `json:"status"`
				StatusText string `json:"statusText"`
			} `json:"response"`
		}
		if json.Unmarshal(params, &ev) != nil {
			return
		}
		if ev.Response.Status < 400 {
			return
		}
		s.evMu.Lock()
		req := s.requests[ev.RequestID]
		u := ev.Response.URL
		if u == "" {
			u = req.url
		}
		s.networkFailures = append(s.networkFailures, NetworkFailure{
			URL:        u,
			Method:     req.method,
			Status:     ev.Response.Status,
			StatusText: ev.Response.StatusText,
		})
		s.evMu.Unlock()

	case "Network.loadingFailed":
		var ev struct {
			RequestID string `json:"requestId"`
			ErrorText string `json:"errorText"`
			Canceled  bool   `json:"canceled"`
		}
		if json.Unmarshal(params, &ev) != nil || ev.Canceled {
			return
		}
		s.evMu.Lock()
		req := s.requests[ev.RequestID]
		s.networkFailures = append(s.networkFailures, NetworkFailure{
			URL:       req.url,
			Method:    req.method,
			ErrorText: ev.ErrorText,
		})
		s.evMu.Unlock()
	}
}

func (s *cdpSession) collectTelemetry(res *CheckResult) {
	s.evMu.Lock()
	defer s.evMu.Unlock()
	if len(s.consoleErrors) > 0 {
		res.ConsoleErrors = append(res.ConsoleErrors, s.consoleErrors...)
	}
	if len(s.pageErrors) > 0 {
		res.PageErrors = append(res.PageErrors, s.pageErrors...)
	}
	if len(s.networkFailures) > 0 {
		res.NetworkFailures = append(res.NetworkFailures, s.networkFailures...)
	}
}

func jsQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

type cappedBuffer struct {
	mu  sync.Mutex
	max int
	buf bytes.Buffer
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rem := b.max - b.buf.Len()
	if rem > 0 {
		if len(p) <= rem {
			b.buf.Write(p)
		} else {
			b.buf.Write(p[:rem])
		}
	}
	return len(p), nil
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
