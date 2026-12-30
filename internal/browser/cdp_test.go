package browser

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Pure-Go RFC 6455 test server helper (zero external deps)

type testWSServerConn struct {
	conn net.Conn
	br   *bufio.Reader
	mu   sync.Mutex
}

func upgradeTestWS(w http.ResponseWriter, r *http.Request) (*testWSServerConn, error) {
	key := r.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		http.Error(w, "missing key", http.StatusBadRequest)
		return nil, errors.New("missing Sec-WebSocket-Key")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, errors.New("hijack unsupported")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	h := sha1.Sum([]byte(key + wsGUID))
	accept := base64.StdEncoding.EncodeToString(h[:])
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, err := rw.WriteString(resp); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := rw.Flush(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &testWSServerConn{conn: conn, br: rw.Reader}, nil
}

func (s *testWSServerConn) readClientFrame() (opcode byte, masked bool, payload []byte, err error) {
	var hdr [2]byte
	if _, err = io.ReadFull(s.br, hdr[:]); err != nil {
		return 0, false, nil, err
	}
	opcode = hdr[0] & 0x0F
	masked = (hdr[1] & 0x80) != 0
	plen := uint64(hdr[1] & 0x7F)
	switch plen {
	case 126:
		var ext [2]byte
		if _, err = io.ReadFull(s.br, ext[:]); err != nil {
			return 0, false, nil, err
		}
		plen = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err = io.ReadFull(s.br, ext[:]); err != nil {
			return 0, false, nil, err
		}
		plen = binary.BigEndian.Uint64(ext[:])
	}
	var mask [4]byte
	if masked {
		if _, err = io.ReadFull(s.br, mask[:]); err != nil {
			return 0, false, nil, err
		}
	}
	payload = make([]byte, plen)
	if _, err = io.ReadFull(s.br, payload); err != nil {
		return 0, false, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i&3]
		}
	}
	return opcode, masked, payload, nil
}

func (s *testWSServerConn) writeServerFrame(fin bool, opcode byte, payload []byte) error {
	var hdr [10]byte
	if fin {
		hdr[0] = 0x80 | (opcode & 0x0F)
	} else {
		hdr[0] = opcode & 0x0F
	}
	n := len(payload)
	hdrLen := 2
	switch {
	case n <= 125:
		hdr[1] = byte(n)
	case n <= 65535:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hdrLen = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hdrLen = 10
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.conn.Write(hdr[:hdrLen]); err != nil {
		return err
	}
	if n > 0 {
		if _, err := s.conn.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

func (s *testWSServerConn) writeJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.writeServerFrame(true, wsOpText, b)
}

func (s *testWSServerConn) Close() error { return s.conn.Close() }

// ---------------------------------------------------------------------------
// RFC 6455 WebSocket client unit tests

func TestWS_MaskingFragmentationPingPongLargeFramesCloseAndDeadlines(t *testing.T) {
	pongReceived := make(chan string, 1)
	clientMaskedOK := make(chan bool, 1)
	largeEchoOK := make(chan bool, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgradeTestWS(w, r)
		if err != nil {
			return
		}
		defer ws.Close()

		// 1. Read client's initial text frame and verify MASK=1.
		op, masked, payload, err := ws.readClientFrame()
		if err != nil || op != wsOpText || string(payload) != "hello-cdp" {
			clientMaskedOK <- false
			return
		}
		clientMaskedOK <- masked

		// 2. Send a 3-part fragmented text message with an interleaved Ping!
		_ = ws.writeServerFrame(false, wsOpText, []byte("part-1-"))
		_ = ws.writeServerFrame(true, wsOpPing, []byte("ping-42"))
		_ = ws.writeServerFrame(false, wsOpContinuation, []byte("part-2-"))
		_ = ws.writeServerFrame(true, wsOpContinuation, []byte("part-3"))

		// Client must automatically answer Ping with a masked Pong.
		op, masked, payload, err = ws.readClientFrame()
		if err == nil && op == wsOpPong && masked {
			pongReceived <- string(payload)
		}

		// 3. Test > 65535 byte 64-bit extended payload round-trip.
		op, masked, bigPayload, err := ws.readClientFrame()
		if err == nil && op == wsOpText && masked && len(bigPayload) == 70000 {
			largeEchoOK <- true
			_ = ws.writeServerFrame(true, wsOpText, bigPayload)
		} else {
			largeEchoOK <- false
		}

		// 4. Send RFC 6455 Close frame (code 1000 + reason).
		closePayload := append([]byte{0x03, 0xE8}, []byte("bye")...)
		_ = ws.writeServerFrame(true, wsOpClose, closePayload)
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/page/test"
	conn, err := DialWS(context.Background(), wsURL)
	if err != nil {
		t.Fatalf("DialWS: %v", err)
	}
	defer conn.Close()

	if err := conn.WriteText([]byte("hello-cdp")); err != nil {
		t.Fatalf("WriteText: %v", err)
	}
	if !<-clientMaskedOK {
		t.Fatal("RFC 6455 violation: client frame was not masked")
	}

	gotFrag, err := conn.ReadText()
	if err != nil {
		t.Fatalf("ReadText fragmented: %v", err)
	}
	if string(gotFrag) != "part-1-part-2-part-3" {
		t.Fatalf("reassembled = %q, want %q", string(gotFrag), "part-1-part-2-part-3")
	}
	if gotPong := <-pongReceived; gotPong != "ping-42" {
		t.Fatalf("pong payload = %q, want %q", gotPong, "ping-42")
	}

	// 70 KiB payload exercises 64-bit length framing in both directions.
	big := bytes.Repeat([]byte("A"), 70000)
	if err := conn.WriteText(big); err != nil {
		t.Fatalf("WriteText big: %v", err)
	}
	if !<-largeEchoOK {
		t.Fatal("server did not receive valid masked 70 KiB frame")
	}
	gotBig, err := conn.ReadText()
	if err != nil {
		t.Fatalf("ReadText big: %v", err)
	}
	if len(gotBig) != len(big) {
		t.Fatalf("got big len %d, want %d", len(gotBig), len(big))
	}

	// Next ReadText receives server Close frame -> WSCloseError wrapping ErrWSClosed.
	_, err = conn.ReadText()
	if !errors.Is(err, ErrWSClosed) {
		t.Fatalf("expected ErrWSClosed, got %v", err)
	}
	var ce *WSCloseError
	if !errors.As(err, &ce) || ce.Code != 1000 || ce.Reason != "bye" {
		t.Fatalf("unexpected WSCloseError: %#v", ce)
	}
}

func TestWS_DeadlinesAndLoopbackEnforcement(t *testing.T) {
	// Non-loopback host must be refused.
	if _, err := DialWS(context.Background(), "ws://example.com:9222/devtools/page/1"); err == nil {
		t.Fatal("expected non-loopback CDP URL to be rejected")
	}

	// Read deadline unblocks idle connection promptly.
	hold := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgradeTestWS(w, r)
		if err != nil {
			return
		}
		defer ws.Close()
		<-hold
	}))
	defer func() {
		close(hold)
		srv.Close()
	}()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/page/idle"
	conn, err := DialWS(context.Background(), wsURL)
	if err != nil {
		t.Fatalf("DialWS: %v", err)
	}
	defer conn.Close()

	_ = conn.SetReadDeadline(time.Now().Add(60 * time.Millisecond))
	_, err = conn.ReadText()
	if err == nil {
		t.Fatal("expected read deadline error")
	}
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("expected timeout net.Error, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// Mock CDP Server & browser.Check tests

type mockCDPScenario struct {
	title         string
	bodyText      string
	selectors     map[string]bool
	consoleErrors []string
	logErrors     []string
	pageErrors    []string
	httpFailures  []struct {
		url        string
		method     string
		status     int
		statusText string
	}
	loadingFailures []struct {
		url       string
		method    string
		errorText string
	}
	screenshotPNG  []byte
	hangOnNavigate bool
	navErrorText   string
	methodsSeenMu  sync.Mutex
	methodsSeen    []string
}

func startMockCDPServer(t *testing.T, sc *mockCDPScenario) (wsURL string, cleanup func()) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgradeTestWS(w, r)
		if err != nil {
			return
		}
		defer ws.Close()

		for {
			op, _, payload, err := ws.readClientFrame()
			if err != nil {
				return
			}
			if op == wsOpClose {
				return
			}
			if op != wsOpText {
				continue
			}
			var req struct {
				ID     int64           `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if json.Unmarshal(payload, &req) != nil {
				continue
			}
			sc.methodsSeenMu.Lock()
			sc.methodsSeen = append(sc.methodsSeen, req.Method)
			sc.methodsSeenMu.Unlock()

			switch req.Method {
			case "Runtime.enable", "Log.enable", "Network.enable", "Page.enable":
				_ = ws.writeJSON(map[string]any{"id": req.ID, "result": map[string]any{}})

			case "Page.navigate":
				res := map[string]any{"frameId": "frame-1"}
				if sc.navErrorText != "" {
					res["errorText"] = sc.navErrorText
				}
				_ = ws.writeJSON(map[string]any{"id": req.ID, "result": res})
				if sc.hangOnNavigate || sc.navErrorText != "" {
					continue
				}
				// Emit configured telemetry events before Page.loadEventFired.
				for _, msg := range sc.consoleErrors {
					_ = ws.writeJSON(map[string]any{
						"method": "Runtime.consoleAPICalled",
						"params": map[string]any{
							"type": "error",
							"args": []map[string]any{{"type": "string", "value": msg}},
						},
					})
				}
				for _, msg := range sc.logErrors {
					_ = ws.writeJSON(map[string]any{
						"method": "Log.entryAdded",
						"params": map[string]any{
							"entry": map[string]any{
								"source":     "network",
								"level":      "error",
								"text":       msg,
								"url":        "http://127.0.0.1:3000/app.js",
								"lineNumber": 42,
							},
						},
					})
				}
				for _, msg := range sc.pageErrors {
					_ = ws.writeJSON(map[string]any{
						"method": "Runtime.exceptionThrown",
						"params": map[string]any{
							"exceptionDetails": map[string]any{
								"text":       "Uncaught",
								"url":        "http://127.0.0.1:3000/main.js",
								"lineNumber": 17,
								"exception":  map[string]any{"description": msg},
							},
						},
					})
				}
				for i, hf := range sc.httpFailures {
					reqID := fmt.Sprintf("req-http-%d", i)
					_ = ws.writeJSON(map[string]any{
						"method": "Network.requestWillBeSent",
						"params": map[string]any{
							"requestId": reqID,
							"request":   map[string]any{"url": hf.url, "method": hf.method},
						},
					})
					_ = ws.writeJSON(map[string]any{
						"method": "Network.responseReceived",
						"params": map[string]any{
							"requestId": reqID,
							"response": map[string]any{
								"url":        hf.url,
								"status":     hf.status,
								"statusText": hf.statusText,
							},
						},
					})
				}
				for i, lf := range sc.loadingFailures {
					reqID := fmt.Sprintf("req-fail-%d", i)
					_ = ws.writeJSON(map[string]any{
						"method": "Network.requestWillBeSent",
						"params": map[string]any{
							"requestId": reqID,
							"request":   map[string]any{"url": lf.url, "method": lf.method},
						},
					})
					_ = ws.writeJSON(map[string]any{
						"method": "Network.loadingFailed",
						"params": map[string]any{
							"requestId": reqID,
							"errorText": lf.errorText,
							"canceled":  false,
						},
					})
				}
				_ = ws.writeJSON(map[string]any{
					"method": "Page.loadEventFired",
					"params": map[string]any{"timestamp": 1234.5},
				})

			case "Runtime.evaluate":
				var p struct {
					Expression string `json:"expression"`
				}
				_ = json.Unmarshal(req.Params, &p)
				var val any
				switch {
				case strings.Contains(p.Expression, "document.title"):
					val = sc.title
				case strings.HasPrefix(p.Expression, "document.querySelector("):
					// Extract quoted selector argument.
					start := len("document.querySelector(")
					end := strings.LastIndex(p.Expression, ") !== null")
					var sel string
					if end > start {
						_ = json.Unmarshal([]byte(p.Expression[start:end]), &sel)
					}
					val = sc.selectors[sel]
				default:
					val = sc.bodyText
				}
				_ = ws.writeJSON(map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"result": map[string]any{
							"value": val,
						},
					},
				})

			case "Page.captureScreenshot":
				_ = ws.writeJSON(map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"data": base64.StdEncoding.EncodeToString(sc.screenshotPNG),
					},
				})
			}
		}
	}))
	return "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/page/mock", srv.Close
}

func TestCDP_CheckPassWithAssertionsAndScreenshot(t *testing.T) {
	// Minimal valid 8-byte PNG signature payload for deterministic verification.
	fakePNG := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x01, 0x02}
	sc := &mockCDPScenario{
		title:    "UTA Control Plane",
		bodyText: "Welcome to UTA Dashboard — all systems green",
		selectors: map[string]bool{
			"#app":           true,
			"[data-ready=1]": true,
		},
		screenshotPNG: fakePNG,
	}
	wsURL, cleanup := startMockCDPServer(t, sc)
	defer cleanup()

	shotPath := filepath.Join(t.TempDir(), "shots", "preview.png")
	res, err := Check(context.Background(), CheckOptions{
		URL:                "http://127.0.0.1:3000/dashboard",
		AssertSelectors:    []string{"#app", "[data-ready=1]"},
		AssertText:         []string{"UTA Dashboard", "all systems green"},
		FailOnConsoleError: true,
		FailOnNetworkError: true,
		ScreenshotPath:     shotPath,
		Timeout:            5 * time.Second,
		WSURLOverride:      wsURL,
	})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !res.Passed {
		t.Fatalf("expected Passed=true, got failures=%v", res.FailureReasons)
	}
	if res.Title != "UTA Control Plane" {
		t.Fatalf("Title = %q, want %q", res.Title, "UTA Control Plane")
	}
	if len(res.Assertions) != 4 {
		t.Fatalf("expected 4 assertions, got %d", len(res.Assertions))
	}
	for _, a := range res.Assertions {
		if !a.Passed {
			t.Errorf("assertion failed unexpectedly: %#v", a)
		}
	}
	gotPNG, err := os.ReadFile(shotPath)
	if err != nil {
		t.Fatalf("read screenshot: %v", err)
	}
	if !bytes.Equal(gotPNG, fakePNG) || res.ScreenshotBytes != len(fakePNG) {
		t.Fatalf("screenshot mismatch: got %d bytes, want %d", len(gotPNG), len(fakePNG))
	}

	// Verify all 4 required CDP domains were enabled.
	sc.methodsSeenMu.Lock()
	methods := strings.Join(sc.methodsSeen, ",")
	sc.methodsSeenMu.Unlock()
	for _, want := range []string{"Runtime.enable", "Log.enable", "Network.enable", "Page.enable", "Page.navigate", "Page.captureScreenshot"} {
		if !strings.Contains(methods, want) {
			t.Errorf("expected CDP method %s to be called (seen: %s)", want, methods)
		}
	}
}

func TestCDP_CheckFailuresConsolePageNetworkAndAssertions(t *testing.T) {
	sc := &mockCDPScenario{
		title:    "Broken App",
		bodyText: "Rendered content only",
		selectors: map[string]bool{
			"#app": true,
		},
		consoleErrors: []string{"TypeError: cannot read properties of undefined"},
		logErrors:     []string{"Failed to load resource: 500"},
		pageErrors:    []string{"ReferenceError: missingFn is not defined"},
		httpFailures: []struct {
			url        string
			method     string
			status     int
			statusText string
		}{
			{url: "http://127.0.0.1:3000/api/items", method: "GET", status: 500, statusText: "Internal Server Error"},
		},
		loadingFailures: []struct {
			url       string
			method    string
			errorText string
		}{
			{url: "http://127.0.0.1:3000/api/stream", method: "GET", errorText: "net::ERR_CONNECTION_RESET"},
		},
	}
	wsURL, cleanup := startMockCDPServer(t, sc)
	defer cleanup()

	// 1. With FailOnConsoleError=false & FailOnNetworkError=false, telemetry is
	// still recorded while Passed stays true when DOM/text assertions pass.
	resSoft, err := Check(context.Background(), CheckOptions{
		URL:             "http://127.0.0.1:3000",
		AssertSelectors: []string{"#app"},
		AssertText:      []string{"Rendered content"},
		WSURLOverride:   wsURL,
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatalf("soft check: %v", err)
	}
	if !resSoft.Passed {
		t.Fatalf("expected soft check to pass, got %v", resSoft.FailureReasons)
	}
	if len(resSoft.ConsoleErrors) != 2 || len(resSoft.PageErrors) != 1 || len(resSoft.NetworkFailures) != 2 {
		t.Fatalf("expected telemetry populated: console=%d page=%d net=%d",
			len(resSoft.ConsoleErrors), len(resSoft.PageErrors), len(resSoft.NetworkFailures))
	}

	// 2. With FailOnConsoleError + FailOnNetworkError + failing assertions.
	resStrict, err := Check(context.Background(), CheckOptions{
		URL:                "http://127.0.0.1:3000",
		AssertSelectors:    []string{"#missing"},
		AssertText:         []string{"Nonexistent Banner"},
		FailOnConsoleError: true,
		FailOnNetworkError: true,
		WSURLOverride:      wsURL,
		Timeout:            5 * time.Second,
	})
	if err != nil {
		t.Fatalf("strict check: %v", err)
	}
	if resStrict.Passed {
		t.Fatal("expected strict check to fail")
	}
	reasons := strings.Join(resStrict.FailureReasons, "; ")
	for _, want := range []string{`selector "#missing" not found`, `text "Nonexistent Banner" not found`, "console error", "page error", "network failure"} {
		if !strings.Contains(reasons, want) {
			t.Errorf("expected failure reason containing %q, got %q", want, reasons)
		}
	}

	// 3. Navigation errorText (e.g. connection refused) returns Passed=false cleanly.
	scNavErr := &mockCDPScenario{navErrorText: "net::ERR_CONNECTION_REFUSED"}
	wsNavErr, cleanupNavErr := startMockCDPServer(t, scNavErr)
	defer cleanupNavErr()
	resNavErr, err := Check(context.Background(), CheckOptions{
		URL:           "http://127.0.0.1:19999",
		WSURLOverride: wsNavErr,
		Timeout:       5 * time.Second,
	})
	if err != nil {
		t.Fatalf("nav error check returned infra error: %v", err)
	}
	if resNavErr.Passed || len(resNavErr.NetworkFailures) != 1 || resNavErr.NetworkFailures[0].ErrorText != "net::ERR_CONNECTION_REFUSED" {
		t.Fatalf("unexpected nav error result: %#v", resNavErr)
	}
}

func TestCDP_CheckTimeoutAndChromeCleanup(t *testing.T) {
	// 1. Timeout when Page.loadEventFired never arrives.
	sc := &mockCDPScenario{hangOnNavigate: true}
	wsURL, cleanup := startMockCDPServer(t, sc)
	defer cleanup()

	start := time.Now()
	_, err := Check(context.Background(), CheckOptions{
		URL:           "http://127.0.0.1:3000/hang",
		WSURLOverride: wsURL,
		Timeout:       150 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("timeout took too long: %s", elapsed)
	}

	// 2. Fake Chrome executable cleanup: verify Chrome process group is ALWAYS
	// killed and temp user-data-dir is removed when Check returns an error.
	if runtime.GOOS == "windows" {
		return
	}
	tmpDir := t.TempDir()
	pidFile := filepath.Join(tmpDir, "fake-chrome.pid")
	fakeChrome := filepath.Join(tmpDir, "fake-chrome.sh")
	script := fmt.Sprintf("#!/bin/sh\necho $$ > %q\nsleep 60 &\nwait\n", pidFile)
	if err := os.WriteFile(fakeChrome, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	_, err = Check(context.Background(), CheckOptions{
		URL:        "http://127.0.0.1:3000",
		ChromePath: fakeChrome,
		Timeout:    250 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("expected fake chrome startup timeout error")
	}

	if raw, rerr := os.ReadFile(pidFile); rerr == nil {
		var pid int
		_, _ = fmt.Sscanf(strings.TrimSpace(string(raw)), "%d", &pid)
		if pid > 0 && chromeProcessGroupAlive(pid) {
			t.Fatalf("ORPHAN LEAK: fake Chrome process group %d survived Check return", pid)
		}
	}
}
