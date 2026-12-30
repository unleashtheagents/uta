package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/unleashtheagents/uta/internal/privacy"
)

func testPrivacySHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func runPrivacyCmd(t *testing.T, app *App, stdin string, args ...string) (string, string, error) {
	t.Helper()
	cmd := newPrivacyCmd(app)
	var outBuf, errBuf bytes.Buffer
	cmd.SetOut(&outBuf)
	cmd.SetErr(&errBuf)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(args)
	err := cmd.Execute()
	return outBuf.String(), errBuf.String(), err
}

func TestPrivacyModelsCommand(t *testing.T) {
	t.Setenv("UTA_OFFLINE", "")
	home := t.TempDir()
	app := &App{GlobalHome: home, StateDir: home}

	// 1. Human table output lists all 4 curated permissive models.
	out, _, err := runPrivacyCmd(t, app, "", "models")
	if err != nil {
		t.Fatalf("privacy models: %v", err)
	}
	for _, want := range []string{
		"osmosis-0.6b",
		"qwen3-0.6b",
		"nuextract-tiny",
		"qwen3-1.7b",
		"apache-2.0",
		"mit",
		"not installed",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("privacy models output missing %q:\n%s", want, out)
		}
	}

	// 2. JSON output reflects local installation + verification status.
	payload := []byte("verified-custom-weights")
	digest := testPrivacySHA256(payload)
	customPath := privacy.ModelCachePath(home, privacy.ModelSpec{ID: "custom-local", Filename: "custom.gguf"})
	if err := os.MkdirAll(filepath.Dir(customPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(customPath, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := privacy.SaveModelManifest(home, &privacy.ModelManifest{
		Version: 1,
		Models: map[string]privacy.ManifestEntry{
			"custom-local": {
				ID:        "custom-local",
				RepoID:    "acme/custom-local",
				Revision:  "1234567890ab",
				Filename:  "custom.gguf",
				Path:      customPath,
				SizeBytes: int64(len(payload)),
				SHA256:    digest,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	jsonOut, _, err := runPrivacyCmd(t, app, "", "models", "--json")
	if err != nil {
		t.Fatalf("privacy models --json: %v", err)
	}
	var rows []privacyModelRow
	if err := json.Unmarshal([]byte(jsonOut), &rows); err != nil {
		t.Fatalf("unmarshal privacy models --json: %v\n%s", err, jsonOut)
	}
	if len(rows) != 5 {
		t.Fatalf("rows len = %d, want 5 (4 curated + 1 custom)", len(rows))
	}
	foundCustom := false
	for _, r := range rows {
		if r.ID == "custom-local" {
			foundCustom = true
			if !r.Installed || !r.Verified || r.SHA256 != digest {
				t.Errorf("custom-local row = %+v, want installed & verified", r)
			}
		}
	}
	if !foundCustom {
		t.Errorf("custom-local model missing from privacy models --json")
	}
}

func TestPrivacySetupCommandEndToEndWithMockHFAndOllama(t *testing.T) {
	t.Setenv("UTA_OFFLINE", "")
	t.Setenv("HF_TOKEN", "hf_cli_test_secret")
	t.Setenv("UTA_PRIVACY_SHIELD", "")
	t.Setenv("UTA_PRIVACY_MODEL", "")
	t.Setenv("UTA_PRIVACY_ENDPOINT", "")

	payload := bytes.Repeat([]byte("MOCK-GGUF-WEIGHTS-"), 64)
	digest := testPrivacySHA256(payload)
	commit := "abcdef1234567890abcdef1234567890abcdef12"

	var cdnAuth string
	var cdnHits atomic.Int32
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cdnHits.Add(1)
		cdnAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer cdnSrv.Close()

	var hubHits atomic.Int32
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hubHits.Add(1)
		w.Header().Set("Location", cdnSrv.URL+"/blob.gguf")
		w.Header().Set("X-Repo-Commit", commit)
		w.Header().Set("X-Linked-Etag", fmt.Sprintf("%q", digest))
		w.Header().Set("X-Linked-Size", strconv.Itoa(len(payload)))
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusFound)
	}))
	defer hubSrv.Close()

	var ollamaUploaded atomic.Int32
	var ollamaCreatedModel string
	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/tags" && r.Method == http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"models":[]}`)
		case strings.HasPrefix(r.URL.Path, "/api/blobs/") && r.Method == http.MethodHead:
			w.WriteHeader(http.StatusNotFound)
		case strings.HasPrefix(r.URL.Path, "/api/blobs/") && r.Method == http.MethodPost:
			ollamaUploaded.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusCreated)
		case r.URL.Path == "/api/create" && r.Method == http.MethodPost:
			var body struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			ollamaCreatedModel = body.Model
			_, _ = io.WriteString(w, `{"status":"success"}`+"\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ollamaSrv.Close()

	home := t.TempDir()
	app := &App{GlobalHome: home, StateDir: home}
	hfResolveURL := hubSrv.URL + "/acme/tiny-gguf/resolve/abcdef123456/tiny.gguf"

	// 1. Declining interactive confirmation aborts cleanly with zero downloads or config writes.
	out, _, err := runPrivacyCmd(t, app, "n\n", "setup", "--hf-url", hfResolveURL, "--ollama-url", ollamaSrv.URL)
	if err != nil {
		t.Fatalf("privacy setup cancel: %v", err)
	}
	if !strings.Contains(out, "cancelled") {
		t.Errorf("expected cancel notice, got:\n%s", out)
	}
	if hubHits.Load() != 0 || cdnHits.Load() != 0 {
		t.Fatalf("cancelled setup hit network: hub=%d cdn=%d", hubHits.Load(), cdnHits.Load())
	}
	if _, serr := os.Stat(filepath.Join(home, "privacy.yaml")); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("privacy.yaml must not be written when cancelled")
	}

	// 2. Confirmed --yes --json downloads, verifies SHA-256, registers in Ollama, writes privacy.yaml.
	jsonOut, _, err := runPrivacyCmd(t, app, "",
		"setup",
		"--model", "tiny-test",
		"--hf-url", hfResolveURL,
		"--ollama-url", ollamaSrv.URL,
		"--yes",
		"--json",
	)
	if err != nil {
		t.Fatalf("privacy setup --yes --json: %v", err)
	}

	var res privacySetupOutput
	if err := json.Unmarshal([]byte(jsonOut), &res); err != nil {
		t.Fatalf("unmarshal setup output: %v\n%s", err, jsonOut)
	}
	if cdnAuth != "" {
		t.Fatalf("SECURITY FAILURE: HF_TOKEN leaked to CDN: %q", cdnAuth)
	}
	if res.SHA256 != digest || !res.OllamaRegistered || !res.ConfigWritten {
		t.Fatalf("unexpected setup result: %+v", res)
	}
	if res.Mode != string(privacy.ModeHybrid) || res.Runtime != privacy.RuntimeOllama {
		t.Errorf("mode/runtime = (%q, %q), want (hybrid, ollama)", res.Mode, res.Runtime)
	}
	if ollamaUploaded.Load() != 1 || ollamaCreatedModel != "uta-privacy-tiny-test" {
		t.Errorf("ollama upload=%d created=%q", ollamaUploaded.Load(), ollamaCreatedModel)
	}

	// Verify ~/.uta/privacy.yaml was written cleanly and reloads.
	cfg, sources, err := privacy.LoadConfig("", home)
	if err != nil {
		t.Fatalf("LoadConfig after setup: %v", err)
	}
	if len(sources) != 1 || cfg.Mode != privacy.ModeHybrid || cfg.ModelPreset != "tiny-test" {
		t.Fatalf("loaded config = %+v (sources=%v)", cfg, sources)
	}

	// 3. Offline re-run succeeds from verified local cache with zero HF Hub hits!
	hitsBefore := hubHits.Load()
	offlineOut, _, err := runPrivacyCmd(t, app, "",
		"setup",
		"--model", "tiny-test",
		"--hf-url", hfResolveURL,
		"--ollama-url", ollamaSrv.URL,
		"--offline",
		"--yes",
		"--json",
	)
	if err != nil {
		t.Fatalf("offline cached setup: %v", err)
	}
	var offlineRes privacySetupOutput
	if err := json.Unmarshal([]byte(offlineOut), &offlineRes); err != nil {
		t.Fatalf("unmarshal offline setup output: %v", err)
	}
	if !offlineRes.FromCache || offlineRes.BytesDownloaded != 0 || hubHits.Load() != hitsBefore {
		t.Fatalf("expected offline verified cache hit: res=%+v hubBefore=%d hubAfter=%d", offlineRes, hitsBefore, hubHits.Load())
	}

	// 4. Offline setup on uncached curated model fails with ErrHFOffline.
	_, _, err = runPrivacyCmd(t, app, "", "setup", "--model", "osmosis-0.6b", "--offline", "--yes", "--json")
	if !errors.Is(err, privacy.ErrHFOffline) {
		t.Fatalf("offline uncached setup err = %v, want ErrHFOffline", err)
	}
}

func TestPrivacyStatusCommand(t *testing.T) {
	t.Setenv("UTA_PRIVACY_SHIELD", "")
	t.Setenv("UTA_PRIVACY_MODEL", "")
	t.Setenv("UTA_PRIVACY_ENDPOINT", "")

	home := t.TempDir()
	repo := t.TempDir()

	// Write global + repo privacy.yaml layers.
	globalCfg := privacy.DefaultConfig()
	globalCfg.Mode = privacy.ModeDeterministic
	globalCfg.ModelPreset = "osmosis-0.6b"
	if err := privacy.SaveConfig(filepath.Join(home, "privacy.yaml"), globalCfg); err != nil {
		t.Fatal(err)
	}
	repoCfg := privacy.DefaultConfig()
	repoCfg.Mode = privacy.ModeHybrid
	repoCfg.CustomTerms = []privacy.CustomTerm{
		{Value: "Project Helios", Type: "PROJECT"},
		{Value: "Acme Robotics", Type: "ORG"},
	}
	if err := privacy.SaveConfig(filepath.Join(repo, ".uta", "privacy.yaml"), repoCfg); err != nil {
		t.Fatal(err)
	}

	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"models":[{"name":"uta-privacy-osmosis-0.6b:latest"}]}`)
	}))
	defer ollamaSrv.Close()

	app := &App{GlobalHome: home, StateDir: home, ProjectRoot: repo}

	jsonOut, _, err := runPrivacyCmd(t, app, "", "status", "--ollama-url", ollamaSrv.URL, "--json")
	if err != nil {
		t.Fatalf("privacy status --json: %v", err)
	}
	var st privacyStatusOutput
	if err := json.Unmarshal([]byte(jsonOut), &st); err != nil {
		t.Fatalf("unmarshal status JSON: %v\n%s", err, jsonOut)
	}
	if st.Mode != "hybrid" || st.CustomTermsCount != 2 || len(st.ConfigSources) != 2 {
		t.Fatalf("unexpected status config fields: %+v", st)
	}
	if !st.OllamaAvailable || len(st.OllamaModels) != 1 || st.RecommendedRuntime != "ollama" {
		t.Fatalf("unexpected status runtime fields: %+v", st)
	}
	// Never expose raw custom term strings in status JSON.
	if strings.Contains(jsonOut, "Project Helios") || strings.Contains(jsonOut, "Acme Robotics") {
		t.Fatalf("status JSON leaked raw custom terms:\n%s", jsonOut)
	}

	humanOut, _, err := runPrivacyCmd(t, app, "", "status", "--ollama-url", ollamaSrv.URL)
	if err != nil {
		t.Fatalf("privacy status human: %v", err)
	}
	for _, want := range []string{"Privacy Shield Status", "mode:", "hybrid", "ollama:", "available (1 models)"} {
		if !strings.Contains(humanOut, want) {
			t.Errorf("privacy status human output missing %q:\n%s", want, humanOut)
		}
	}
}

func TestPrivacyTestCommandDeterministicAndHybrid(t *testing.T) {
	t.Setenv("UTA_PRIVACY_SHIELD", "")
	t.Setenv("UTA_PRIVACY_MODEL", "")
	t.Setenv("UTA_PRIVACY_ENDPOINT", "")

	home := t.TempDir()
	app := &App{GlobalHome: home, StateDir: home}

	// 1. Deterministic dry-run: masks email/phone/host/IP reversibly & scrubs hard secret one-way!
	sample := "Email alice@acme.internal (555-234-5678) at 10.20.30.40 with token ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	jsonOut, _, err := runPrivacyCmd(t, app, "", "test", "--text", sample, "--mode", "deterministic", "--json")
	if err != nil {
		t.Fatalf("privacy test deterministic: %v", err)
	}
	var detRes privacyTestOutput
	if err := json.Unmarshal([]byte(jsonOut), &detRes); err != nil {
		t.Fatalf("unmarshal test deterministic: %v\n%s", err, jsonOut)
	}
	if detRes.Mode != "deterministic" {
		t.Errorf("mode = %q, want deterministic", detRes.Mode)
	}
	if !detRes.RoundTripOK {
		t.Errorf("round_trip_ok = false, want true (masked=%q restored=%q)", detRes.Masked, detRes.Restored)
	}
	for _, leak := range []string{"alice@acme.internal", "10.20.30.40", "ghp_ABCDEF"} {
		if strings.Contains(detRes.Masked, leak) {
			t.Errorf("masked payload leaked %q: %s", leak, detRes.Masked)
		}
	}
	if !strings.Contains(detRes.Restored, "alice@acme.internal") || !strings.Contains(detRes.Restored, "10.20.30.40") {
		t.Errorf("restored payload missing original reversible values: %s", detRes.Restored)
	}
	// Hard secret MUST stay one-way redacted even after restore!
	if strings.Contains(detRes.Restored, "ghp_ABCDEF") {
		t.Errorf("hard secret must remain one-way redacted after restore: %s", detRes.Restored)
	}
	if detRes.OneWayRedacted < 1 || detRes.SpansApplied < 2 || detRes.CategoryCounts["EMAIL"] < 1 {
		t.Errorf("unexpected stats/categories: %+v", detRes)
	}

	// 2. Hybrid dry-run against mock local Ollama/OpenAI endpoint (zero cloud calls!).
	slmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"models":[{"name":"uta-privacy-osmosis-0.6b:latest"}]}`)
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{
					{
						"message": map[string]any{
							"content": `{"entities":[{"text":"Bob Sterling","type":"PERSON"},{"text":"Acme Robotics","type":"ORG"}]}`,
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer slmSrv.Close()

	hybridInput := "Meet Bob Sterling from Acme Robotics tomorrow."
	hybridJSON, _, err := runPrivacyCmd(t, app, "",
		"test",
		"--text", hybridInput,
		"--mode", "hybrid",
		"--ollama-url", slmSrv.URL,
		"--json",
	)
	if err != nil {
		t.Fatalf("privacy test hybrid: %v", err)
	}
	var hybRes privacyTestOutput
	if err := json.Unmarshal([]byte(hybridJSON), &hybRes); err != nil {
		t.Fatalf("unmarshal test hybrid: %v\n%s", err, hybridJSON)
	}
	if hybRes.Mode != "hybrid" || !hybRes.RoundTripOK || hybRes.Restored != hybridInput {
		t.Fatalf("unexpected hybrid test output: %+v", hybRes)
	}
	if strings.Contains(hybRes.Masked, "Bob Sterling") || strings.Contains(hybRes.Masked, "Acme Robotics") {
		t.Errorf("hybrid masked payload leaked SLM entities: %s", hybRes.Masked)
	}
	if hybRes.CategoryCounts["PERSON"] != 1 || hybRes.CategoryCounts["ORG"] != 1 {
		t.Errorf("hybrid category counts = %v, want PERSON=1 ORG=1", hybRes.CategoryCounts)
	}

	// 3. Hybrid dry-run fails closed when local SLM endpoint is unreachable!
	deadSrv := httptest.NewServer(http.NotFoundHandler())
	deadURL := deadSrv.URL
	deadSrv.Close()

	_, _, err = runPrivacyCmd(t, app, "", "test", "--text", hybridInput, "--mode", "hybrid", "--ollama-url", deadURL)
	if !errors.Is(err, privacy.ErrLocalExtractorUnavailable) {
		t.Fatalf("hybrid unreachable err = %v, want ErrLocalExtractorUnavailable", err)
	}

	// 4. Default human dry-run works with zero flags.
	humanOut, _, err := runPrivacyCmd(t, app, "", "test")
	if err != nil {
		t.Fatalf("privacy test default human: %v", err)
	}
	for _, want := range []string{"Local Privacy Shield Dry-Run", "masked:", "restored:", "round-trip ok: true", "vault categories:"} {
		if !strings.Contains(humanOut, want) {
			t.Errorf("privacy test human output missing %q:\n%s", want, humanOut)
		}
	}
}
