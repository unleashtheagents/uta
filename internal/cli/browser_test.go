package cli

import (
	"bufio"
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/unleashtheagents/uta/internal/browser"
)

func startCLIMockCDPServer(t *testing.T, withErrors bool) (string, func()) {
	t.Helper()
	const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	fakePNG := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x42}

	writeFrame := func(w io.Writer, payload []byte) error {
		var hdr [10]byte
		hdr[0] = 0x81 // FIN + text
		n := len(payload)
		hlen := 2
		switch {
		case n <= 125:
			hdr[1] = byte(n)
		case n <= 65535:
			hdr[1] = 126
			binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
			hlen = 4
		default:
			hdr[1] = 127
			binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
			hlen = 10
		}
		if _, err := w.Write(hdr[:hlen]); err != nil {
			return err
		}
		_, err := w.Write(payload)
		return err
	}

	readFrame := func(br *bufio.Reader) (byte, []byte, error) {
		var hdr [2]byte
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			return 0, nil, err
		}
		op := hdr[0] & 0x0F
		masked := (hdr[1] & 0x80) != 0
		plen := uint64(hdr[1] & 0x7F)
		switch plen {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(br, ext[:]); err != nil {
				return 0, nil, err
			}
			plen = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(br, ext[:]); err != nil {
				return 0, nil, err
			}
			plen = binary.BigEndian.Uint64(ext[:])
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(br, mask[:]); err != nil {
				return 0, nil, err
			}
		}
		buf := make([]byte, plen)
		if _, err := io.ReadFull(br, buf); err != nil {
			return 0, nil, err
		}
		if masked {
			for i := range buf {
				buf[i] ^= mask[i&3]
			}
		}
		return op, buf, nil
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Sec-WebSocket-Key")
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()

		h := sha1.Sum([]byte(key + wsGUID))
		accept := base64.StdEncoding.EncodeToString(h[:])
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n")
		_ = rw.Flush()

		sendJSON := func(v any) {
			b, _ := json.Marshal(v)
			_ = writeFrame(conn, b)
		}

		for {
			op, payload, err := readFrame(rw.Reader)
			if err != nil || op == 0x8 {
				return
			}
			if op != 0x1 {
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
			switch req.Method {
			case "Runtime.enable", "Log.enable", "Network.enable", "Page.enable":
				sendJSON(map[string]any{"id": req.ID, "result": map[string]any{}})
			case "Page.navigate":
				sendJSON(map[string]any{"id": req.ID, "result": map[string]any{"frameId": "f1"}})
				if withErrors {
					sendJSON(map[string]any{
						"method": "Runtime.consoleAPICalled",
						"params": map[string]any{
							"type": "error",
							"args": []map[string]any{{"type": "string", "value": "Uncaught kaboom"}},
						},
					})
					sendJSON(map[string]any{
						"method": "Network.responseReceived",
						"params": map[string]any{
							"requestId": "r1",
							"response": map[string]any{
								"url":        "http://127.0.0.1:3000/api/broken",
								"status":     502,
								"statusText": "Bad Gateway",
							},
						},
					})
				}
				sendJSON(map[string]any{"method": "Page.loadEventFired", "params": map[string]any{}})
			case "Runtime.evaluate":
				var p struct {
					Expression string `json:"expression"`
				}
				_ = json.Unmarshal(req.Params, &p)
				var val any
				switch {
				case strings.Contains(p.Expression, "document.title"):
					val = "Preview Title"
				case strings.HasPrefix(p.Expression, "document.querySelector("):
					val = strings.Contains(p.Expression, `"#app, .main"`)
				default:
					val = "Hello, world! Ready to ship."
				}
				sendJSON(map[string]any{
					"id":     req.ID,
					"result": map[string]any{"result": map[string]any{"value": val}},
				})
			case "Page.captureScreenshot":
				sendJSON(map[string]any{
					"id":     req.ID,
					"result": map[string]any{"data": base64.StdEncoding.EncodeToString(fakePNG)},
				})
			}
		}
	}))
	return "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/page/cli", srv.Close
}

func TestBrowserCmd_CheckPassTextJSONAndScreenshot(t *testing.T) {
	wsURL, cleanup := startCLIMockCDPServer(t, false)
	defer cleanup()

	shotPath := filepath.Join(t.TempDir(), "shot.png")

	// 1. JSON mode with comma-containing selector & text (verifies StringArrayVar).
	cmd := newBrowserCmd()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{
		"check", "http://127.0.0.1:3000",
		"--assert-selector", "#app, .main",
		"--assert-text", "Hello, world!",
		"--fail-on-console",
		"--fail-on-network",
		"--screenshot", shotPath,
		"--timeout", "5s",
		"--ws-url", wsURL,
		"--json",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("browser check --json failed: %v (stderr=%s)", err, stderr.String())
	}

	var res browser.CheckResult
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("decode JSON output: %v\nraw:\n%s", err, stdout.String())
	}
	if !res.Passed || res.Title != "Preview Title" || len(res.Assertions) != 2 {
		t.Fatalf("unexpected CheckResult: %#v", res)
	}
	if _, err := os.Stat(shotPath); err != nil {
		t.Fatalf("expected screenshot file at %s: %v", shotPath, err)
	}

	// 2. Human-readable mode.
	cmdText := newBrowserCmd()
	stdout.Reset()
	cmdText.SetOut(&stdout)
	cmdText.SetErr(&stderr)
	cmdText.SetArgs([]string{
		"check", "http://127.0.0.1:3000",
		"--assert-selector", "#app, .main",
		"--ws-url", wsURL,
	})
	if err := cmdText.Execute(); err != nil {
		t.Fatalf("browser check text mode failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "[browser] PASS") {
		t.Fatalf("expected PASS report, got:\n%s", stdout.String())
	}
}

func TestBrowserCmd_CheckFailureExitsWithCode1(t *testing.T) {
	wsURL, cleanup := startCLIMockCDPServer(t, true)
	defer cleanup()

	cmd := newBrowserCmd()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{
		"check", "http://127.0.0.1:3000",
		"--assert-selector", "#does-not-exist",
		"--fail-on-console",
		"--fail-on-network",
		"--ws-url", wsURL,
		"--json",
	})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected non-nil exitError on failed browser check")
	}
	var ee *exitError
	if !errors.As(err, &ee) || ee.code != 1 {
		t.Fatalf("expected exit code 1, got %T (%v)", err, err)
	}

	var res browser.CheckResult
	if jerr := json.Unmarshal(stdout.Bytes(), &res); jerr != nil {
		t.Fatalf("decode JSON failure output: %v\nraw:\n%s", jerr, stdout.String())
	}
	if res.Passed {
		t.Fatal("expected JSON result passed=false")
	}
	if len(res.ConsoleErrors) != 1 || len(res.NetworkFailures) != 1 {
		t.Fatalf("expected console and network failures recorded: %#v", res)
	}
}
