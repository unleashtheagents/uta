package web

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeDevServerController struct {
	mu          sync.Mutex
	servers     map[string]*DevServerView
	logs        map[string][]string
	startTarget DevServerView
	startErr    error
	stopCalled  []string
}

func newFakeDevServerController() *fakeDevServerController {
	return &fakeDevServerController{
		servers: make(map[string]*DevServerView),
		logs:    make(map[string][]string),
	}
}

func (f *fakeDevServerController) Start(_ context.Context, wtID, workdir string) (*DevServerView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.startErr != nil {
		return nil, f.startErr
	}
	v := f.startTarget
	v.WorktreeID = wtID
	v.Workdir = workdir
	if v.Status == "" {
		v.Status = "running"
	}
	if v.StartedAt.IsZero() {
		v.StartedAt = time.Now().UTC()
	}
	cp := v
	f.servers[wtID] = &cp
	return &cp, nil
}

func (f *fakeDevServerController) Stop(wtID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopCalled = append(f.stopCalled, wtID)
	delete(f.servers, wtID)
	return nil
}

func (f *fakeDevServerController) Info(wtID string) (*DevServerView, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.servers[wtID]
	if !ok || v == nil {
		return nil, false
	}
	cp := *v
	return &cp, true
}

func (f *fakeDevServerController) List() []DevServerView {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]DevServerView, 0, len(f.servers))
	for _, v := range f.servers {
		out = append(out, *v)
	}
	return out
}

func (f *fakeDevServerController) Logs(wtID string, maxLines int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	all := f.logs[wtID]
	if maxLines > 0 && len(all) > maxLines {
		all = all[len(all)-maxLines:]
	}
	return append([]string(nil), all...)
}

func TestPreview_DevServerLifecycleAndLogRedaction(t *testing.T) {
	mainDir, _ := initTempGitRepoWithWorktree(t, "preview-branch")
	deps, _ := newTestDeps(t)
	deps.ProjectRoot = mainDir
	deps.Workdir = mainDir

	// Discover feature worktree ID first.
	listHandler := NewHandler(deps)
	listRec := doWebReq(t, listHandler, http.MethodGet, "/api/worktrees", "", "")
	var listResp struct {
		Worktrees []WorktreeRow `json:"worktrees"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode worktrees: %v", err)
	}
	var featWT WorktreeRow
	for _, wt := range listResp.Worktrees {
		if !wt.IsMain {
			featWT = wt
		}
	}
	if featWT.ID == "" {
		t.Fatal("expected feature worktree")
	}

	// 1. When DevServer == nil, GET returns available:false and POST returns 501.
	getNil := doWebReq(t, listHandler, http.MethodGet, "/api/worktrees/"+featWT.ID+"/devserver", "", "")
	if getNil.Code != http.StatusOK || !strings.Contains(getNil.Body.String(), `"available": false`) {
		t.Fatalf("GET devserver with nil controller = %d: %s", getNil.Code, getNil.Body.String())
	}
	postNil := doWebReq(t, listHandler, http.MethodPost, "/api/worktrees/"+featWT.ID+"/devserver", `{"action":"start"}`, "")
	if postNil.Code != http.StatusNotImplemented {
		t.Fatalf("POST devserver with nil controller = %d, want 501", postNil.Code)
	}

	// 2. Wired controller: start, GET status + redacted logs, stop.
	ctrl := newFakeDevServerController()
	ctrl.startTarget = DevServerView{Host: "127.0.0.1", Port: 5173, Command: "npm run dev", PID: 4242, Status: "running"}
	secret := webTestRedactionFixtureToken()
	ctrl.logs[featWT.ID] = []string{"ready on http://127.0.0.1:5173", "leaked=" + secret}
	deps.DevServer = ctrl
	handler := NewHandler(deps)

	// Cross-origin CSRF blocked.
	csrfRec := doWebReq(t, handler, http.MethodPost, "/api/worktrees/"+featWT.ID+"/devserver", `{"action":"start"}`, "https://evil.example")
	if csrfRec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin devserver start = %d, want 403", csrfRec.Code)
	}

	// Invalid action -> 400.
	badAct := doWebReq(t, handler, http.MethodPost, "/api/worktrees/"+featWT.ID+"/devserver", `{"action":"restart"}`, "")
	if badAct.Code != http.StatusBadRequest {
		t.Fatalf("invalid action = %d, want 400", badAct.Code)
	}

	// Start succeeds and returns preview_url + redacted logs.
	startRec := doWebReq(t, handler, http.MethodPost, "/api/worktrees/"+featWT.ID+"/devserver", `{"action":"start"}`, "http://127.0.0.1:8080")
	if startRec.Code != http.StatusOK {
		t.Fatalf("start devserver = %d: %s", startRec.Code, startRec.Body.String())
	}
	if strings.Contains(startRec.Body.String(), secret) {
		t.Fatalf("devserver response leaked secret")
	}
	var startResp struct {
		OK         bool     `json:"ok"`
		Running    bool     `json:"running"`
		Port       int      `json:"port"`
		PreviewURL string   `json:"preview_url"`
		Logs       []string `json:"logs"`
	}
	if err := json.Unmarshal(startRec.Body.Bytes(), &startResp); err != nil {
		t.Fatalf("decode start response: %v", err)
	}
	if !startResp.OK || !startResp.Running || startResp.Port != 5173 || startResp.PreviewURL != "/preview/"+featWT.ID+"/" {
		t.Fatalf("unexpected start response: %+v", startResp)
	}

	// GET devserver reflects running state.
	getRec := doWebReq(t, handler, http.MethodGet, "/api/worktrees/"+featWT.ID+"/devserver?lines=1", "", "")
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET devserver = %d: %s", getRec.Code, getRec.Body.String())
	}
	var getResp struct {
		Running bool     `json:"running"`
		Logs    []string `json:"logs"`
	}
	_ = json.Unmarshal(getRec.Body.Bytes(), &getResp)
	if !getResp.Running || len(getResp.Logs) != 1 || strings.Contains(getResp.Logs[0], secret) {
		t.Fatalf("unexpected GET devserver: %+v", getResp)
	}

	// Stop succeeds.
	stopRec := doWebReq(t, handler, http.MethodPost, "/api/worktrees/"+featWT.ID+"/devserver", `{"action":"stop"}`, "")
	if stopRec.Code != http.StatusOK {
		t.Fatalf("stop devserver = %d: %s", stopRec.Code, stopRec.Body.String())
	}
	if _, ok := ctrl.Info(featWT.ID); ok {
		t.Fatalf("expected dev server to be removed after stop")
	}

	// Non-loopback host returned by Start is immediately rejected & stopped.
	ctrl.startTarget = DevServerView{Host: "169.254.169.254", Port: 80, Status: "running"}
	ssrfStart := doWebReq(t, handler, http.MethodPost, "/api/worktrees/"+featWT.ID+"/devserver", `{"action":"start"}`, "")
	if ssrfStart.Code != http.StatusForbidden {
		t.Fatalf("non-loopback Start = %d, want 403", ssrfStart.Code)
	}
}

func TestPreviewProxy_LoopbackForwardingHeaderStrippingAndSSRFDefense(t *testing.T) {
	// Spin up a real local loopback upstream server.
	var (
		mu             sync.Mutex
		gotMethod      string
		gotPath        string
		gotQuery       string
		gotBody        string
		gotAuth        string
		gotCookie      string
		gotFwdFor      string
		gotFwdHost     string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotBody = string(body)
		gotAuth = r.Header.Get("Authorization")
		gotCookie = r.Header.Get("Cookie")
		gotFwdFor = r.Header.Get("X-Forwarded-For")
		gotFwdHost = r.Header.Get("X-Forwarded-Host")
		mu.Unlock()

		if r.URL.Path == "/redirect-me" {
			http.Redirect(w, r, "/after-login", http.StatusFound)
			return
		}
		// Upstream tries to set a cookie and X-Frame-Options DENY — proxy must strip both!
		http.SetCookie(w, &http.Cookie{Name: TokenCookieName, Value: "attacker-fixation"})
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<h1>hello preview</h1>")
	}))
	defer upstream.Close()

	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatalf("parse upstream url: %v", err)
	}
	_, portStr, _ := net.SplitHostPort(u.Host)
	upPort, _ := strconv.Atoi(portStr)

	ctrl := newFakeDevServerController()
	const goodID = "wt-aabbccddeeff"
	const ssrfIP = "wt-111111111111"
	const ssrfDomain = "wt-222222222222"
	const badPortID = "wt-333333333333"
	const stoppedID = "wt-444444444444"

	ctrl.servers[goodID] = &DevServerView{WorktreeID: goodID, Host: "127.0.0.1", Port: upPort, Status: "running"}
	ctrl.servers[ssrfIP] = &DevServerView{WorktreeID: ssrfIP, Host: "169.254.169.254", Port: 80, Status: "running"}
	ctrl.servers[ssrfDomain] = &DevServerView{WorktreeID: ssrfDomain, Host: "evil.example.com", Port: 80, Status: "running"}
	ctrl.servers[badPortID] = &DevServerView{WorktreeID: badPortID, Host: "127.0.0.1", Port: 0, Status: "running"}
	ctrl.servers[stoppedID] = &DevServerView{WorktreeID: stoppedID, Host: "127.0.0.1", Port: upPort, Status: "stopped"}

	deps, _ := newTestDeps(t)
	deps.Token = "cockpit-secret-token"
	deps.DevServer = ctrl
	handler := NewHandler(deps)

	// 1. Auth enforced on /preview/* when UTA_WEB_TOKEN is configured.
	noAuthReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/preview/"+goodID+"/", nil)
	noAuthReq.Host = "127.0.0.1:8080"
	noAuthRec := httptest.NewRecorder()
	handler.ServeHTTP(noAuthRec, noAuthReq)
	if noAuthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /preview/ = %d, want 401", noAuthRec.Code)
	}

	doAuth := func(method, target, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:8080"+target, strings.NewReader(body))
		req.Host = "127.0.0.1:8080"
		req.Header.Set("Authorization", "Bearer cockpit-secret-token")
		req.Header.Set("Cookie", TokenCookieName+"=cockpit-secret-token; sid=abc")
		req.Header.Set("X-Forwarded-For", "1.2.3.4")
		req.Header.Set("X-Forwarded-Host", "evil.com")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 2. GET /preview/{id}/app/page?x=1 forwards cleanly and strips sensitive headers!
	rec := doAuth(http.MethodGet, "/preview/"+goodID+"/app/page?x=1", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET preview = %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "hello preview") {
		t.Fatalf("unexpected preview body: %q", rec.Body.String())
	}
	if rec.Header().Get("Set-Cookie") != "" {
		t.Errorf("preview proxy leaked upstream Set-Cookie: %q", rec.Header().Get("Set-Cookie"))
	}
	if rec.Header().Get("X-Frame-Options") != "" {
		t.Errorf("preview proxy failed to strip upstream X-Frame-Options")
	}
	if gotCSP := rec.Header().Get("Content-Security-Policy"); gotCSP != PreviewCSPHeader {
		t.Errorf("preview CSP = %q, want %q", gotCSP, PreviewCSPHeader)
	}

	mu.Lock()
	if gotMethod != http.MethodGet || gotPath != "/app/page" || gotQuery != "x=1" {
		t.Errorf("upstream got %s %s?%s", gotMethod, gotPath, gotQuery)
	}
	if gotAuth != "" || gotCookie != "" || gotFwdFor != "" || gotFwdHost != "" {
		t.Errorf("proxy failed to strip sensitive headers: auth=%q cookie=%q xff=%q xfh=%q", gotAuth, gotCookie, gotFwdFor, gotFwdHost)
	}
	mu.Unlock()

	// 3. POST /preview/{id}/submit forwards body cleanly.
	postRec := doAuth(http.MethodPost, "/preview/"+goodID+"/submit", `{"ping":true}`)
	if postRec.Code != http.StatusOK {
		t.Fatalf("POST preview = %d: %s", postRec.Code, postRec.Body.String())
	}
	mu.Lock()
	if gotMethod != http.MethodPost || gotPath != "/submit" || gotBody != `{"ping":true}` {
		t.Errorf("POST upstream got %s %s body=%q", gotMethod, gotPath, gotBody)
	}
	mu.Unlock()

	// 4. Bare /preview/{id} redirects to /preview/{id}/, and upstream redirect rewrites under /preview/{id}.
	bareRec := doAuth(http.MethodGet, "/preview/"+goodID, "")
	if bareRec.Code != http.StatusTemporaryRedirect || bareRec.Header().Get("Location") != "/preview/"+goodID+"/" {
		t.Fatalf("bare preview redirect = %d loc=%q", bareRec.Code, bareRec.Header().Get("Location"))
	}
	redirRec := doAuth(http.MethodGet, "/preview/"+goodID+"/redirect-me", "")
	if redirRec.Code != http.StatusFound || redirRec.Header().Get("Location") != "/preview/"+goodID+"/after-login" {
		t.Fatalf("upstream redirect rewrite = %d loc=%q", redirRec.Code, redirRec.Header().Get("Location"))
	}

	// 5. SSRF defenses: non-loopback host -> 403, invalid port -> 403, unknown/traversal/stopped -> 404.
	if r := doAuth(http.MethodGet, "/preview/"+ssrfIP+"/", ""); r.Code != http.StatusForbidden {
		t.Errorf("SSRF cloud metadata IP status = %d, want 403", r.Code)
	}
	if r := doAuth(http.MethodGet, "/preview/"+ssrfDomain+"/", ""); r.Code != http.StatusForbidden {
		t.Errorf("SSRF external domain status = %d, want 403", r.Code)
	}
	if r := doAuth(http.MethodGet, "/preview/"+badPortID+"/", ""); r.Code != http.StatusForbidden {
		t.Errorf("invalid port status = %d, want 403", r.Code)
	}
	for _, unknown := range []string{"wt-999999999999", "not-a-wt", "..%2F..%2Fetc", stoppedID} {
		if r := doAuth(http.MethodGet, "/preview/"+unknown+"/", ""); r.Code != http.StatusNotFound {
			t.Errorf("unknown/stopped preview %q = %d, want 404", unknown, r.Code)
		}
	}
}
