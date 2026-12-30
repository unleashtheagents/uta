package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/web/assets"
)

type stubPrivacyController struct {
	mu          sync.Mutex
	status      *PrivacyStatusView
	statusErr   error
	models      []PrivacyModelView
	modelsErr   error
	testFn      func(ctx context.Context, text, mode string) (*PrivacyTestView, error)
	setupFn     func(ctx context.Context, modelID, runtime string) (*PrivacySetupView, error)
	lastTest    struct{ text, mode string }
	lastSetup   struct{ modelID, runtime string }
	setupCalls  int
	testCalls   int
}

func (c *stubPrivacyController) Status(_ context.Context) (*PrivacyStatusView, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.statusErr != nil {
		return nil, c.statusErr
	}
	if c.status == nil {
		return nil, nil
	}
	cp := *c.status
	return &cp, nil
}

func (c *stubPrivacyController) Models(_ context.Context) ([]PrivacyModelView, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.modelsErr != nil {
		return nil, c.modelsErr
	}
	out := make([]PrivacyModelView, len(c.models))
	copy(out, c.models)
	return out, nil
}

func (c *stubPrivacyController) TestMask(ctx context.Context, text, mode string) (*PrivacyTestView, error) {
	c.mu.Lock()
	c.lastTest.text = text
	c.lastTest.mode = mode
	c.testCalls++
	fn := c.testFn
	c.mu.Unlock()
	if fn != nil {
		return fn(ctx, text, mode)
	}
	masked := strings.ReplaceAll(text, "alice@acme.example", "__UTA_7F3A_EMAIL_1__")
	restored := strings.ReplaceAll(masked, "__UTA_7F3A_EMAIL_1__", "alice@acme.example")
	counts := map[string]int{}
	if masked != text {
		counts["EMAIL"] = 1
	}
	return &PrivacyTestView{
		Mode:           mode,
		Masked:         masked,
		Restored:       restored,
		RoundTripOK:    restored == text,
		CategoryCounts: counts,
		Warnings:       []string{},
	}, nil
}

func (c *stubPrivacyController) SetupModel(ctx context.Context, modelID, runtime string) (*PrivacySetupView, error) {
	c.mu.Lock()
	c.lastSetup.modelID = modelID
	c.lastSetup.runtime = runtime
	c.setupCalls++
	fn := c.setupFn
	c.mu.Unlock()
	if fn != nil {
		return fn(ctx, modelID, runtime)
	}
	return &PrivacySetupView{
		ModelID:          modelID,
		RepoID:           "osmosis-ai/Osmosis-Structure-0.6B",
		Revision:         "7986fe308790",
		LocalPath:        "/tmp/uta/models/" + modelID + "/jsonsft-0.6b.Q4_K_M.gguf",
		SHA256:           "9465e63a11223344556677889900aabbccddeeff00112233445566778899aabb",
		BytesDownloaded:  415970099,
		OllamaRegistered: runtime == "ollama" || runtime == "auto",
		Runtime:          runtime,
	}, nil
}

func TestPrivacyEndpoints_Unconfigured501AndFallback(t *testing.T) {
	deps, _ := newTestDeps(t)
	deps.Privacy = nil
	handler := NewHandler(deps)

	// GET /api/privacy/status returns graceful degraded 200 with available=false.
	stRec := doWebReq(t, handler, http.MethodGet, "/api/privacy/status", "", "")
	if stRec.Code != http.StatusOK {
		t.Fatalf("GET /api/privacy/status unset = %d: %s", stRec.Code, stRec.Body.String())
	}
	var st PrivacyStatusView
	if err := json.Unmarshal(stRec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if st.Available || st.Mode != PrivacyModeOff || !st.FailClosed || st.InstalledModels == nil || st.ConfigSources == nil {
		t.Fatalf("unexpected degraded status: %+v", st)
	}

	// GET /api/privacy/models returns curated fallback catalog with available=false.
	modRec := doWebReq(t, handler, http.MethodGet, "/api/privacy/models", "", "")
	if modRec.Code != http.StatusOK {
		t.Fatalf("GET /api/privacy/models unset = %d: %s", modRec.Code, modRec.Body.String())
	}
	var modResp struct {
		Available bool               `json:"available"`
		Models    []PrivacyModelView `json:"models"`
		Count     int                `json:"count"`
	}
	if err := json.Unmarshal(modRec.Body.Bytes(), &modResp); err != nil {
		t.Fatalf("decode models: %v", err)
	}
	if modResp.Available || modResp.Count != 4 || len(modResp.Models) != 4 {
		t.Fatalf("unexpected degraded models response: %+v", modResp)
	}
	seen := map[string]bool{}
	for _, m := range modResp.Models {
		seen[m.ID] = true
		if m.License != "apache-2.0" && m.License != "mit" {
			t.Errorf("curated model %s has non-permissive license %q", m.ID, m.License)
		}
	}
	for _, wantID := range []string{"osmosis-0.6b", "qwen3-0.6b", "nuextract-tiny", "qwen3-1.7b"} {
		if !seen[wantID] {
			t.Errorf("fallback curated models missing %q", wantID)
		}
	}

	// POST /api/privacy/test and /api/privacy/setup return 501 when Deps.Privacy == nil.
	testRec := doWebReq(t, handler, http.MethodPost, "/api/privacy/test", `{"text":"hello alice@acme.example","mode":"deterministic"}`, "http://127.0.0.1:8080")
	if testRec.Code != http.StatusNotImplemented {
		t.Fatalf("POST /api/privacy/test unset = %d, want 501 (%s)", testRec.Code, testRec.Body.String())
	}

	setupRec := doWebReq(t, handler, http.MethodPost, "/api/privacy/setup", `{"model":"osmosis-0.6b","runtime":"auto"}`, "http://127.0.0.1:8080")
	if setupRec.Code != http.StatusNotImplemented {
		t.Fatalf("POST /api/privacy/setup unset = %d, want 501 (%s)", setupRec.Code, setupRec.Body.String())
	}
}

func TestPrivacyEndpoints_StatusModelsTestAndSetup(t *testing.T) {
	deps, _ := newTestDeps(t)
	ctrl := &stubPrivacyController{
		status: &PrivacyStatusView{
			Mode:             PrivacyModeHybrid,
			VaultMode:        "ephemeral",
			FailClosed:       true,
			ModelPreset:      "osmosis-0.6b",
			Runtime:          "ollama",
			OllamaAvailable:  true,
			LlamaServerPath:  "/usr/local/bin/llama-server",
			InstalledModels:  []string{"osmosis-0.6b"},
			CustomTermsCount: 4,
			ConfigSources:    []string{"/repo/.uta/privacy.yaml"},
		},
		models: []PrivacyModelView{
			{
				ID:             "osmosis-0.6b",
				Name:           "Osmosis Structure 0.6B (Q4_K_M)",
				RepoID:         "osmosis-ai/Osmosis-Structure-0.6B",
				Revision:       "7986fe308790",
				Filename:       "jsonsft-0.6b.Q4_K_M.gguf",
				License:        "apache-2.0",
				SizeBytes:      415970099,
				Installed:      true,
				VerifiedSHA256: "9465e63a11223344556677889900aabbccddeeff00112233445566778899aabb",
				Default:        true,
				Description:    "Strict structured JSON span extractor.",
			},
			{
				ID:          "qwen3-0.6b",
				Name:        "Qwen3 0.6B (Q4_K_M)",
				RepoID:      "unsloth/Qwen3-0.6B-GGUF",
				Revision:    "50968a4468ef",
				Filename:    "Qwen3-0.6B-Q4_K_M.gguf",
				License:     "apache-2.0",
				SizeBytes:   415970099,
				Installed:   false,
				Description: "Fast general 0.6B SLM.",
			},
		},
	}
	deps.Privacy = ctrl
	handler := NewHandler(deps)

	// 1. GET /api/privacy/status
	stRec := doWebReq(t, handler, http.MethodGet, "/api/privacy/status", "", "")
	if stRec.Code != http.StatusOK {
		t.Fatalf("GET /api/privacy/status = %d: %s", stRec.Code, stRec.Body.String())
	}
	var st PrivacyStatusView
	if err := json.Unmarshal(stRec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if !st.Available || st.Mode != PrivacyModeHybrid || !st.OllamaAvailable || !st.FailClosed ||
		st.CustomTermsCount != 4 || len(st.InstalledModels) != 1 || st.LlamaServerPath != "/usr/local/bin/llama-server" {
		t.Fatalf("unexpected status view: %+v", st)
	}

	// 2. GET /api/privacy/models
	modRec := doWebReq(t, handler, http.MethodGet, "/api/privacy/models", "", "")
	if modRec.Code != http.StatusOK {
		t.Fatalf("GET /api/privacy/models = %d: %s", modRec.Code, modRec.Body.String())
	}
	var modResp struct {
		Available bool               `json:"available"`
		Models    []PrivacyModelView `json:"models"`
		Count     int                `json:"count"`
	}
	if err := json.Unmarshal(modRec.Body.Bytes(), &modResp); err != nil {
		t.Fatalf("decode models: %v", err)
	}
	if !modResp.Available || modResp.Count != 2 || !modResp.Models[0].Installed || modResp.Models[0].VerifiedSHA256 == "" {
		t.Fatalf("unexpected models response: %+v", modResp)
	}

	// 3. POST /api/privacy/test — round-trip + UTA_REDACT_PII isolation + secret scrub.
	t.Setenv("UTA_REDACT_PII", "1")
	testBody, _ := json.Marshal(map[string]string{
		"text": "Contact alice@acme.example ASAP",
		"mode": "deterministic",
	})
	testRec := doWebReq(t, handler, http.MethodPost, "/api/privacy/test", string(testBody), "http://127.0.0.1:8080")
	if testRec.Code != http.StatusOK {
		t.Fatalf("POST /api/privacy/test = %d: %s", testRec.Code, testRec.Body.String())
	}
	if cc := testRec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("POST /api/privacy/test Cache-Control = %q, want no-store", cc)
	}
	var testResp PrivacyTestView
	if err := json.Unmarshal(testRec.Body.Bytes(), &testResp); err != nil {
		t.Fatalf("decode test response: %v", err)
	}
	if !testResp.RoundTripOK || !strings.Contains(testResp.Masked, "__UTA_7F3A_EMAIL_1__") ||
		testResp.Restored != "Contact alice@acme.example ASAP" || testResp.CategoryCounts["EMAIL"] != 1 {
		t.Fatalf("unexpected test mask response: %+v", testResp)
	}

	// Hard secret accidentally echoed by a controller is still scrubbed from response!
	secretTok := webTestRedactionFixtureToken()
	ctrl.mu.Lock()
	ctrl.testFn = func(_ context.Context, text, mode string) (*PrivacyTestView, error) {
		return &PrivacyTestView{
			Mode:           mode,
			Masked:         "masked " + secretTok,
			Restored:       text,
			RoundTripOK:    true,
			CategoryCounts: map[string]int{"SECRET_ONEWAY": 1},
		}, nil
	}
	ctrl.mu.Unlock()
	secBody, _ := json.Marshal(map[string]string{"text": "token=" + secretTok, "mode": "deterministic"})
	secRec := doWebReq(t, handler, http.MethodPost, "/api/privacy/test", string(secBody), "http://127.0.0.1:8080")
	if secRec.Code != http.StatusOK {
		t.Fatalf("secret test = %d: %s", secRec.Code, secRec.Body.String())
	}
	if strings.Contains(secRec.Body.String(), secretTok) {
		t.Fatalf("POST /api/privacy/test leaked raw secret token in JSON response")
	}
	ctrl.mu.Lock()
	ctrl.testFn = nil
	ctrl.mu.Unlock()

	// Test validation: empty text -> 400.
	if rec := doWebReq(t, handler, http.MethodPost, "/api/privacy/test", `{"text":"   ","mode":"deterministic"}`, ""); rec.Code != http.StatusBadRequest {
		t.Errorf("empty text status = %d, want 400", rec.Code)
	}
	// Invalid mode -> 400.
	if rec := doWebReq(t, handler, http.MethodPost, "/api/privacy/test", `{"text":"hello","mode":"quantum"}`, ""); rec.Code != http.StatusBadRequest {
		t.Errorf("invalid mode status = %d, want 400", rec.Code)
	}
	// Text > 64 KiB -> 413.
	oversized, _ := json.Marshal(map[string]string{
		"text": strings.Repeat("a", MaxPrivacyTestTextBytes+1),
		"mode": "deterministic",
	})
	if rec := doWebReq(t, handler, http.MethodPost, "/api/privacy/test", string(oversized), ""); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized text status = %d, want 413 (%s)", rec.Code, rec.Body.String())
	}
	// Exactly 64 KiB -> 200.
	exactMax, _ := json.Marshal(map[string]string{
		"text": strings.Repeat("x", MaxPrivacyTestTextBytes),
		"mode": "deterministic",
	})
	if rec := doWebReq(t, handler, http.MethodPost, "/api/privacy/test", string(exactMax), ""); rec.Code != http.StatusOK {
		t.Errorf("exact 64KiB text status = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}

	// Fail-closed local extractor error -> 503.
	ctrl.mu.Lock()
	ctrl.testFn = func(_ context.Context, _, _ string) (*PrivacyTestView, error) {
		return nil, errors.New("local extractor unavailable (fail-closed)")
	}
	ctrl.mu.Unlock()
	if rec := doWebReq(t, handler, http.MethodPost, "/api/privacy/test", `{"text":"hello","mode":"hybrid"}`, ""); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("fail-closed unavailable status = %d, want 503", rec.Code)
	}
	ctrl.mu.Lock()
	ctrl.testFn = nil
	ctrl.mu.Unlock()

	// 4. POST /api/privacy/setup — valid + validation + error mapping.
	setupRec := doWebReq(t, handler, http.MethodPost, "/api/privacy/setup", `{"model":"osmosis-0.6b","runtime":"ollama"}`, "http://127.0.0.1:8080")
	if setupRec.Code != http.StatusOK {
		t.Fatalf("POST /api/privacy/setup = %d: %s", setupRec.Code, setupRec.Body.String())
	}
	if cc := setupRec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("POST /api/privacy/setup Cache-Control = %q, want no-store", cc)
	}
	var setupResp PrivacySetupView
	if err := json.Unmarshal(setupRec.Body.Bytes(), &setupResp); err != nil {
		t.Fatalf("decode setup response: %v", err)
	}
	if setupResp.ModelID != "osmosis-0.6b" || !setupResp.OllamaRegistered || setupResp.SHA256 == "" || setupResp.Runtime != "ollama" {
		t.Fatalf("unexpected setup response: %+v", setupResp)
	}

	// model_id fallback alias + default runtime ("auto").
	aliasRec := doWebReq(t, handler, http.MethodPost, "/api/privacy/setup", `{"model_id":"qwen3-0.6b"}`, "")
	if aliasRec.Code != http.StatusOK {
		t.Fatalf("setup model_id alias = %d: %s", aliasRec.Code, aliasRec.Body.String())
	}
	ctrl.mu.Lock()
	gotID, gotRT := ctrl.lastSetup.modelID, ctrl.lastSetup.runtime
	ctrl.mu.Unlock()
	if gotID != "qwen3-0.6b" || gotRT != "auto" {
		t.Fatalf("setup alias captured (%q, %q), want (qwen3-0.6b, auto)", gotID, gotRT)
	}

	// Invalid / missing / traversal model IDs -> 400.
	for _, body := range []string{
		`{}`,
		`{"model":""}`,
		`{"model":"../etc/passwd"}`,
		`{"model":"osmosis/0.6b"}`,
		`{"model":"bad model id"}`,
		`{"model":"osmosis-0.6b","runtime":"tensorrt"}`,
	} {
		rec := doWebReq(t, handler, http.MethodPost, "/api/privacy/setup", body, "")
		if rec.Code != http.StatusBadRequest {
			t.Errorf("POST /api/privacy/setup %s = %d, want 400 (%s)", body, rec.Code, rec.Body.String())
		}
	}

	// Controller error mapping: unknown model -> 400, offline -> 503, checksum -> 502.
	for _, tc := range []struct {
		err  error
		want int
	}{
		{errors.New("unknown model \"foo\""), http.StatusBadRequest},
		{errors.New("huggingface download blocked: UTA_OFFLINE=1"), http.StatusServiceUnavailable},
		{errors.New("sha256 checksum mismatch"), http.StatusBadGateway},
	} {
		ctrl.mu.Lock()
		ctrl.setupFn = func(_ context.Context, _, _ string) (*PrivacySetupView, error) {
			return nil, tc.err
		}
		ctrl.mu.Unlock()
		rec := doWebReq(t, handler, http.MethodPost, "/api/privacy/setup", `{"model":"osmosis-0.6b"}`, "")
		if rec.Code != tc.want {
			t.Errorf("setup err %q status = %d, want %d", tc.err, rec.Code, tc.want)
		}
	}
}

func TestPrivacyEndpoints_SecurityAuthHostCSRFAndMethods(t *testing.T) {
	deps, _ := newTestDeps(t)
	deps.Token = "privacy-secret-tok"
	deps.Privacy = &stubPrivacyController{}
	handler := NewHandler(deps)

	// Missing Bearer token -> 401 on all 4 endpoints.
	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodGet, "/api/privacy/status", ""},
		{http.MethodGet, "/api/privacy/models", ""},
		{http.MethodPost, "/api/privacy/test", `{"text":"hi"}`},
		{http.MethodPost, "/api/privacy/setup", `{"model":"osmosis-0.6b"}`},
	} {
		rec := doWebReq(t, handler, tc.method, tc.path, tc.body, "")
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("unauth %s %s = %d, want 401", tc.method, tc.path, rec.Code)
		}
	}

	doAuth := func(method, target, body, host, origin string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:8080"+target, strings.NewReader(body))
		req.Host = host
		req.Header.Set("Authorization", "Bearer privacy-secret-tok")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// DNS-rebinding Host rejected.
	if rec := doAuth(http.MethodGet, "/api/privacy/status", "", "evil.example:8080", ""); rec.Code != http.StatusForbidden {
		t.Errorf("evil host status = %d, want 403", rec.Code)
	}

	// Cross-origin CSRF rejected on mutating endpoints.
	for _, tc := range []struct {
		path, body string
	}{
		{"/api/privacy/test", `{"text":"hello"}`},
		{"/api/privacy/setup", `{"model":"osmosis-0.6b"}`},
	} {
		if rec := doAuth(http.MethodPost, tc.path, tc.body, "127.0.0.1:8080", "https://evil.example"); rec.Code != http.StatusForbidden {
			t.Errorf("CSRF POST %s = %d, want 403", tc.path, rec.Code)
		}
		if rec := doAuth(http.MethodPost, tc.path, tc.body, "127.0.0.1:8080", "http://127.0.0.1:9999"); rec.Code != http.StatusForbidden {
			t.Errorf("cross-port CSRF POST %s = %d, want 403", tc.path, rec.Code)
		}
	}

	// Wrong HTTP methods -> 405 JSON.
	for _, tc := range []struct {
		method, path string
	}{
		{http.MethodPost, "/api/privacy/status"},
		{http.MethodDelete, "/api/privacy/models"},
		{http.MethodGet, "/api/privacy/test"},
		{http.MethodGet, "/api/privacy/setup"},
	} {
		rec := doAuth(tc.method, tc.path, "", "127.0.0.1:8080", "")
		if rec.Code != http.StatusMethodNotAllowed || !strings.Contains(rec.Header().Get("Content-Type"), "application/json") {
			t.Errorf("%s %s = %d (%s), want 405 application/json", tc.method, tc.path, rec.Code, rec.Header().Get("Content-Type"))
		}
	}
}

func TestRuns_PrivacyShieldValidationAndPropagation(t *testing.T) {
	deps, _ := newTestDeps(t)
	runCtx, cancelAll := context.WithCancel(context.Background())
	deps.Context = runCtx

	reg := provider.NewRegistry()
	_ = reg.Register(&stubForkProvider{name: "stub"}, false)
	deps.Registry = reg

	var (
		mu              sync.Mutex
		capturedShields []string
		runWG           sync.WaitGroup
	)
	deps.ConfigureRun = func(_ context.Context, _ *engine.RunRequest, opts RunConfigOptions) (func(), error) {
		mu.Lock()
		capturedShields = append(capturedShields, opts.PrivacyShield)
		mu.Unlock()
		runWG.Add(1)
		return func() {
			runWG.Done()
		}, nil
	}
	t.Cleanup(func() {
		cancelAll()
		runWG.Wait()
	})

	handler := NewHandler(deps)

	// Invalid privacy_shield modes -> 400 Bad Request.
	for _, bad := range []string{"turbo", "on", "true", "local-slm"} {
		body, _ := json.Marshal(map[string]any{
			"goal":           "implement feature",
			"worker":         "stub",
			"privacy_shield": bad,
		})
		rec := doWebReq(t, handler, http.MethodPost, "/api/runs", string(body), "")
		if rec.Code != http.StatusBadRequest {
			t.Errorf("POST /api/runs privacy_shield=%q = %d, want 400 (%s)", bad, rec.Code, rec.Body.String())
		}
	}

	// Valid privacy_shield modes propagate into RunConfigOptions.PrivacyShield and response.
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"deterministic", "deterministic"},
		{"HYBRID", "hybrid"},
		{"off", "off"},
	} {
		body, _ := json.Marshal(map[string]any{
			"goal":           "privacy shielded goal " + tc.want,
			"worker":         "stub",
			"privacy_shield": tc.in,
		})
		rec := doWebReq(t, handler, http.MethodPost, "/api/runs", string(body), "http://127.0.0.1:8080")
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/runs privacy_shield=%q = %d: %s", tc.in, rec.Code, rec.Body.String())
		}
		var resp struct {
			OK            bool   `json:"ok"`
			SessionID     string `json:"session_id"`
			PrivacyShield string `json:"privacy_shield"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode run launch resp: %v", err)
		}
		if !resp.OK || resp.SessionID == "" || resp.PrivacyShield != tc.want {
			t.Fatalf("unexpected run launch resp for %q: %+v", tc.in, resp)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(capturedShields) != 3 ||
		capturedShields[0] != "deterministic" ||
		capturedShields[1] != "hybrid" ||
		capturedShields[2] != "off" {
		t.Fatalf("ConfigureRun captured PrivacyShield = %v, want [deterministic hybrid off]", capturedShields)
	}
}

func TestPrivacyAssets_WiringAndStrictCSPHygiene(t *testing.T) {
	inlineStyleRe := regexp.MustCompile(`(?i)\bstyle\s*=\s*["']`)
	inlineHandlerRe := regexp.MustCompile(`(?i)\bon[a-z]+\s*=\s*["']`)
	forbidden := []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write("}

	checks := map[string][]string{
		"js/api.js": {
			"privacyStatus:",
			"privacyModels:",
			"privacyTest:",
			"privacySetup:",
			"/api/privacy/status",
			"/api/privacy/models",
			"/api/privacy/test",
			"/api/privacy/setup",
		},
		"js/views/newrun.js": {
			"Local Privacy Shield",
			"Deterministic (Regex + PII + .uta/privacy.yaml)",
			"Hybrid (Local SLM via Ollama/llama-server)",
			"privacy_shield",
		},
		"js/views/providers.js": {
			"Local Privacy Shield & Hugging Face Models",
			"Download & Verify SHA-256",
			"Confirm Download & Verify SHA-256",
			"Dry-Run Anonymizer Tester",
			"Test Mask & Restore",
			"Outbound Masked Payload",
			"Locally Restored Output",
			"api.privacySetup",
			"api.privacyTest",
		},
		"css/components.css": {
			".privacy-models-grid",
			".privacy-model-card",
			".privacy-compare-grid",
		},
	}

	for path, needles := range checks {
		raw, err := assets.Assets.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", path, err)
		}
		src := string(raw)
		for _, want := range needles {
			if !strings.Contains(src, want) {
				t.Errorf("embedded asset %s missing expected token %q", path, want)
			}
		}
		if strings.HasSuffix(path, ".js") {
			for ln, line := range strings.Split(src, "\n") {
				trimmed := strings.TrimSpace(line)
				if strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "*") {
					continue
				}
				for _, bad := range forbidden {
					if strings.Contains(line, bad) {
						t.Errorf("%s:%d contains forbidden sink %q", path, ln+1, bad)
					}
				}
				if inlineHandlerRe.MatchString(line) {
					t.Errorf("%s:%d contains inline event handler", path, ln+1)
				}
				if inlineStyleRe.MatchString(line) {
					t.Errorf("%s:%d contains inline style attribute", path, ln+1)
				}
			}
		}
	}
}
