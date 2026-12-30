package web

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/web/assets"
)

type fakeDaemonInputCall struct {
	HostID    string
	Data      string
	Principal string
}

type fakeDaemonController struct {
	mu           sync.Mutex
	hosts        map[string]DaemonHostView
	scrollback   map[string][]byte
	streamChunks map[string][][]byte
	inputs       []fakeDaemonInputCall
	stopped      []string
	cleanupCalls int
}

func newFakeDaemonController() *fakeDaemonController {
	return &fakeDaemonController{
		hosts:        make(map[string]DaemonHostView),
		scrollback:   make(map[string][]byte),
		streamChunks: make(map[string][][]byte),
	}
}

func (f *fakeDaemonController) ListHosts(_ context.Context) ([]DaemonHostView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]DaemonHostView, 0, len(f.hosts))
	for _, h := range f.hosts {
		out = append(out, h)
	}
	return out, nil
}

func (f *fakeDaemonController) Scrollback(_ context.Context, hostID string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.hosts[hostID]; !ok {
		return nil, os.ErrNotExist
	}
	return append([]byte(nil), f.scrollback[hostID]...), nil
}

func (f *fakeDaemonController) Stream(_ context.Context, hostID string) (<-chan []byte, func(), error) {
	f.mu.Lock()
	if _, ok := f.hosts[hostID]; !ok {
		f.mu.Unlock()
		return nil, nil, errors.New("host not found")
	}
	chunks := append([][]byte(nil), f.streamChunks[hostID]...)
	f.mu.Unlock()

	ch := make(chan []byte, len(chunks))
	for _, c := range chunks {
		ch <- c
	}
	close(ch)
	cleanup := func() {
		f.mu.Lock()
		f.cleanupCalls++
		f.mu.Unlock()
	}
	return ch, cleanup, nil
}

func (f *fakeDaemonController) SendInput(_ context.Context, hostID string, data []byte, caller string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.hosts[hostID]; !ok {
		return errors.New("host not found")
	}
	f.inputs = append(f.inputs, fakeDaemonInputCall{
		HostID:    hostID,
		Data:      string(data),
		Principal: caller,
	})
	return nil
}

func (f *fakeDaemonController) StopHost(_ context.Context, hostID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	h, ok := f.hosts[hostID]
	if !ok {
		return errors.New("host not found")
	}
	h.Status = "stopped"
	f.hosts[hostID] = h
	f.stopped = append(f.stopped, hostID)
	return nil
}

func TestTerminal_DaemonHostsStreamAuditedInputAndStop(t *testing.T) {
	t.Setenv(principal.EnvVar, "alice@uta.local")

	// 1. Graceful degradation when Daemon controller is nil.
	depsNil, _ := newTestDeps(t)
	hNil := NewHandler(depsNil)
	nilList := doWebReq(t, hNil, http.MethodGet, "/api/daemon/hosts", "", "")
	if nilList.Code != http.StatusOK || !strings.Contains(nilList.Body.String(), `"available": false`) {
		t.Fatalf("GET /api/daemon/hosts with nil controller = %d: %s", nilList.Code, nilList.Body.String())
	}
	if r := doWebReq(t, hNil, http.MethodPost, "/api/daemon/hosts/h-1/input", `{"input":"ls\n"}`, ""); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("POST input with nil controller = %d, want 503", r.Code)
	}

	// 2. Wired DaemonController with ANSI + secrets in scrollback/stream.
	secret := webTestRedactionFixtureToken()
	ctrl := newFakeDaemonController()
	ctrl.hosts["host-1"] = DaemonHostView{
		ID:        "host-1",
		Name:      "worker-pty",
		Command:   "claude --headless",
		PID:       9876,
		Status:    "running",
		StartedAt: time.Now().UTC(),
	}
	ctrl.scrollback["host-1"] = []byte("\x1b[32mboot ok\x1b[0m\r\nsecret=" + secret + "\n")
	ctrl.streamChunks["host-1"] = [][]byte{
		[]byte("\x1b[1;34mstep 1\x1b[0m running\n"),
		[]byte("token=" + secret + " done\n"),
	}

	deps, tmp := newTestDeps(t)
	deps.Daemon = ctrl
	handler := NewHandler(deps)

	// List hosts.
	listRec := doWebReq(t, handler, http.MethodGet, "/api/daemon/hosts", "", "")
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/daemon/hosts = %d: %s", listRec.Code, listRec.Body.String())
	}
	var listResp struct {
		Available bool             `json:"available"`
		Hosts     []DaemonHostView `json:"hosts"`
		Count     int              `json:"count"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil || !listResp.Available || listResp.Count != 1 {
		t.Fatalf("unexpected hosts response: %s", listRec.Body.String())
	}

	// SSE stream: scrollback + live chunks + eof, ANSI stripped, secrets redacted, cleanup invoked.
	ts := httptest.NewServer(handler)
	defer ts.Close()
	sseResp, err := http.Get(ts.URL + "/api/daemon/hosts/host-1/stream")
	if err != nil {
		t.Fatalf("GET stream: %v", err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("stream status = %d, want 200", sseResp.StatusCode)
	}
	if ct := sseResp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Errorf("stream Content-Type = %q, want text/event-stream", ct)
	}
	var sb strings.Builder
	scanner := bufio.NewScanner(sseResp.Body)
	for scanner.Scan() {
		sb.WriteString(scanner.Text())
		sb.WriteByte('\n')
	}
	sseBody := sb.String()
	if strings.Contains(sseBody, secret) {
		t.Fatalf("SSE stream leaked unredacted secret: %s", sseBody)
	}
	if strings.Contains(sseBody, "\x1b[") {
		t.Fatalf("SSE stream failed to strip ANSI sequences: %q", sseBody)
	}
	for _, want := range []string{"event: scrollback", "boot ok", "event: chunk", "step 1 running", "event: eof"} {
		if !strings.Contains(sseBody, want) {
			t.Errorf("SSE body missing %q:\n%s", want, sseBody)
		}
	}
	ctrl.mu.Lock()
	cleanups := ctrl.cleanupCalls
	ctrl.mu.Unlock()
	if cleanups != 1 {
		t.Errorf("stream cleanup calls = %d, want 1", cleanups)
	}

	// Unknown host stream -> 404.
	if r := doWebReq(t, handler, http.MethodGet, "/api/daemon/hosts/no-such-host/stream", "", ""); r.Code != http.StatusNotFound {
		t.Errorf("unknown host stream = %d, want 404", r.Code)
	}

	// POST stdin input: CSRF denied, empty rejected, oversized rejected, valid attributed + audited.
	if r := doWebReq(t, handler, http.MethodPost, "/api/daemon/hosts/host-1/input", `{"input":"hi\n"}`, "https://evil.example"); r.Code != http.StatusForbidden {
		t.Errorf("cross-origin input = %d, want 403", r.Code)
	}
	if r := doWebReq(t, handler, http.MethodPost, "/api/daemon/hosts/host-1/input", `{"input":""}`, ""); r.Code != http.StatusBadRequest {
		t.Errorf("empty input = %d, want 400", r.Code)
	}
	hugeInput, _ := json.Marshal(map[string]string{"input": strings.Repeat("a", maxDaemonInputBytes+8)})
	if r := doWebReq(t, handler, http.MethodPost, "/api/daemon/hosts/host-1/input", string(hugeInput), ""); r.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized input = %d, want 413", r.Code)
	}

	inPayload, _ := json.Marshal(map[string]string{"input": "echo " + secret + "\n"})
	inRec := doWebReq(t, handler, http.MethodPost, "/api/daemon/hosts/host-1/input", string(inPayload), "http://127.0.0.1:8080")
	if inRec.Code != http.StatusOK {
		t.Fatalf("POST input = %d: %s", inRec.Code, inRec.Body.String())
	}
	ctrl.mu.Lock()
	if len(ctrl.inputs) != 1 || ctrl.inputs[0].Principal != "web:alice@uta.local" || ctrl.inputs[0].HostID != "host-1" {
		t.Fatalf("unexpected SendInput record: %+v", ctrl.inputs)
	}
	ctrl.mu.Unlock()

	// POST stop host.
	stopRec := doWebReq(t, handler, http.MethodPost, "/api/daemon/hosts/host-1/stop", `{}`, "http://127.0.0.1:8080")
	if stopRec.Code != http.StatusOK {
		t.Fatalf("POST stop = %d: %s", stopRec.Code, stopRec.Body.String())
	}
	if r := doWebReq(t, handler, http.MethodPost, "/api/daemon/hosts/missing/stop", `{}`, ""); r.Code != http.StatusNotFound {
		t.Errorf("stop unknown host = %d, want 404", r.Code)
	}

	// Verify durable audit log in <stateDir>/daemon-audit.jsonl with secret redacted!
	auditRaw, err := os.ReadFile(filepath.Join(tmp, "daemon-audit.jsonl"))
	if err != nil {
		t.Fatalf("read daemon-audit.jsonl: %v", err)
	}
	auditStr := string(auditRaw)
	if strings.Contains(auditStr, secret) {
		t.Fatalf("daemon-audit.jsonl leaked unredacted secret: %s", auditStr)
	}
	if !strings.Contains(auditStr, `"action":"daemon_input"`) ||
		!strings.Contains(auditStr, `"action":"daemon_stop"`) ||
		!strings.Contains(auditStr, `"principal":"web:alice@uta.local"`) {
		t.Fatalf("daemon-audit.jsonl missing expected attributed audit entries:\n%s", auditStr)
	}
}

// TestEmbeddedAssets_StrictCSPHygiene enforces that every embedded .js and
// index.html asset contains ZERO innerHTML, outerHTML, insertAdjacentHTML,
// or inline on*= HTML handlers.
func TestEmbeddedAssets_StrictCSPHygiene(t *testing.T) {
	inlineHTMLHandlerRe := regexp.MustCompile(`(?i)\bon[a-z]+\s*=\s*["']`)
	forbiddenJS := []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write("}

	err := fs.WalkDir(assets.Assets, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !strings.HasSuffix(p, ".js") && !strings.HasSuffix(p, ".html") {
			return nil
		}
		raw, rerr := assets.Assets.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		src := string(raw)
		for lnNo, line := range strings.Split(src, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "*") {
				continue
			}
			for _, bad := range forbiddenJS {
				if strings.Contains(line, bad) {
					t.Errorf("asset %s:%d contains forbidden DOM sink %q", p, lnNo+1, bad)
				}
			}
			if inlineHTMLHandlerRe.MatchString(line) {
				t.Errorf("asset %s:%d contains inline HTML event handler %q", p, lnNo+1, trimmed)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir(assets): %v", err)
	}
}
