package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/privacy"
	"github.com/unleashtheagents/uta/internal/web"
)

func TestS7_RootCmd_PrivacySubcommandsAndRunFlags(t *testing.T) {
	root := NewRootCmd()

	// 1. Verify `uta privacy` is registered in the `workspace` group with all 4 subcommands.
	privCmd := findCobraSubcommand(root, "privacy")
	if privCmd == nil {
		t.Fatal("root command missing 'privacy'")
	}
	if privCmd.GroupID != "workspace" {
		t.Errorf("privacy command GroupID = %q, want \"workspace\"", privCmd.GroupID)
	}
	for _, sub := range []string{"setup", "models", "status", "test"} {
		if findCobraSubcommand(privCmd, sub) == nil {
			t.Errorf("uta privacy missing subcommand %q", sub)
		}
	}

	// 2. Verify `uta run` exposes --privacy-shield and --privacy-auto-download with safe defaults.
	runCmd := findCobraSubcommand(root, "run")
	if runCmd == nil {
		t.Fatal("root command missing 'run'")
	}
	if f := runCmd.Flags().Lookup("privacy-shield"); f == nil || f.DefValue != "" {
		t.Fatalf("run --privacy-shield flag = %+v, want default empty string", f)
	}
	if f := runCmd.Flags().Lookup("privacy-auto-download"); f == nil || f.DefValue != "false" {
		t.Fatalf("run --privacy-auto-download flag = %+v, want default false", f)
	}

	// 3. Verify --help renders cleanly for root, privacy subcommands, and run flags.
	helpCases := []struct {
		args       []string
		wantSubstr []string
	}{
		{
			args:       []string{"--help"},
			wantSubstr: []string{"privacy"},
		},
		{
			args:       []string{"privacy", "--help"},
			wantSubstr: []string{"setup", "models", "status", "test"},
		},
		{
			args:       []string{"privacy", "setup", "--help"},
			wantSubstr: []string{"--model", "--runtime", "--yes", "--offline", "--hf-url", "--ollama-url", "--json"},
		},
		{
			args:       []string{"privacy", "models", "--help"},
			wantSubstr: []string{"--json"},
		},
		{
			args:       []string{"privacy", "status", "--help"},
			wantSubstr: []string{"--ollama-url", "--json"},
		},
		{
			args:       []string{"privacy", "test", "--help"},
			wantSubstr: []string{"--text", "--mode", "--ollama-url", "--json"},
		},
		{
			args:       []string{"run", "--help"},
			wantSubstr: []string{"--privacy-shield", "--privacy-auto-download"},
		},
	}
	for _, tc := range helpCases {
		r := NewRootCmd()
		var out, errOut bytes.Buffer
		r.SetOut(&out)
		r.SetErr(&errOut)
		r.SetArgs(tc.args)
		if err := r.Execute(); err != nil {
			t.Fatalf("uta %s failed: %v (stderr=%s)", strings.Join(tc.args, " "), err, errOut.String())
		}
		combined := out.String() + errOut.String()
		for _, want := range tc.wantSubstr {
			if !strings.Contains(combined, want) {
				t.Errorf("uta %s output missing %q:\n%s", strings.Join(tc.args, " "), want, combined)
			}
		}
	}

	// 4. Verify CLI truth validator accepts all S7 invocations.
	validInvocations := []string{
		`uta privacy models --json`,
		`uta privacy status --json`,
		`uta privacy setup --model osmosis-0.6b --runtime auto --yes --json`,
		`uta privacy test --text "Email alice@acme.internal" --mode deterministic --json`,
		`uta run -g "audit auth" --privacy-shield deterministic`,
		`uta run -g "audit auth" --privacy-shield hybrid --privacy-auto-download`,
	}
	for _, line := range validInvocations {
		invs := extractREADMEUTAInvocations("```bash\n" + line + "\n```\n")
		if len(invs) != 1 {
			t.Fatalf("expected 1 invocation for %q, got %d", line, len(invs))
		}
		if err := validateUTAInvocation(root, invs[0].tokens); err != nil {
			t.Errorf("validateUTAInvocation(%q) failed: %v", line, err)
		}
	}

	// 5. Verify invalid --privacy-shield fails fast on `uta run`.
	{
		r := NewRootCmd()
		r.SetOut(&bytes.Buffer{})
		r.SetErr(&bytes.Buffer{})
		r.SetArgs([]string{"run", "-g", "check privacy validation", "--privacy-shield", "quantum"})
		err := r.Execute()
		if err == nil || !strings.Contains(err.Error(), "invalid --privacy-shield") {
			t.Fatalf("invalid --privacy-shield err = %v, want 'invalid --privacy-shield'", err)
		}
	}
}

func TestS7_ServeWeb_PrivacyEndpointsAndRunForwarding(t *testing.T) {
	t.Setenv(privacy.EnvPrivacyShield, "")
	t.Setenv(privacy.EnvPrivacyModel, "")
	t.Setenv(privacy.EnvPrivacyEndpoint, "")
	t.Setenv("UTA_OFFLINE", "")

	// Isolate Ollama probe so status check stays fast and hermetic.
	deadSrv := httptest.NewServer(http.NotFoundHandler())
	deadURL := deadSrv.URL
	deadSrv.Close()
	t.Setenv("OLLAMA_HOST", deadURL)

	app, tmp := newTestWebApp(t)
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".uta"), 0o755); err != nil {
		t.Fatal(err)
	}
	app.ProjectRoot = repoDir

	repoCfg := privacy.DefaultConfig()
	repoCfg.Mode = privacy.ModeDeterministic
	repoCfg.CustomTerms = []privacy.CustomTerm{
		{Value: "Acme BioLabs", Type: "ORG"},
	}
	if err := privacy.SaveConfig(filepath.Join(repoDir, ".uta", "privacy.yaml"), repoCfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var errOut syncBuffer
	deps, cleanup := buildWebDepsWithCleanup(ctx, app, &errOut, "")
	defer cleanup()

	if deps.Privacy == nil {
		t.Fatal("buildWebDepsWithCleanup did not wire Deps.Privacy")
	}

	srv := web.NewServer(deps)
	doReq := func(method, target, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:8080"+target, strings.NewReader(body))
		req.Host = "127.0.0.1:8080"
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", "http://127.0.0.1:8080")
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// 1. GET /api/privacy/status -> live status from internal/privacy with zero custom-term leakage.
	{
		rec := doReq(http.MethodGet, "/api/privacy/status", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/privacy/status = %d: %s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "Acme BioLabs") {
			t.Fatalf("GET /api/privacy/status leaked raw custom term: %s", rec.Body.String())
		}
		var st web.PrivacyStatusView
		if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
			t.Fatalf("decode status: %v", err)
		}
		if !st.Available || st.Mode != "deterministic" || !st.FailClosed || st.CustomTermsCount != 1 || len(st.ConfigSources) != 1 {
			t.Fatalf("unexpected privacy status: %+v", st)
		}
	}

	// 2. GET /api/privacy/models -> all 4 curated permissive models.
	{
		rec := doReq(http.MethodGet, "/api/privacy/models", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/privacy/models = %d: %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Available bool                   `json:"available"`
			Models    []web.PrivacyModelView `json:"models"`
			Count     int                    `json:"count"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode models: %v", err)
		}
		if !resp.Available || resp.Count != 4 || len(resp.Models) != 4 {
			t.Fatalf("unexpected models response: %+v", resp)
		}
		seen := map[string]bool{}
		for _, m := range resp.Models {
			seen[m.ID] = true
		}
		for _, want := range []string{"osmosis-0.6b", "qwen3-0.6b", "nuextract-tiny", "qwen3-1.7b"} {
			if !seen[want] {
				t.Errorf("GET /api/privacy/models missing %q", want)
			}
		}
	}

	// 3. POST /api/privacy/test -> live dry-run anonymize + restore + one-way secret redaction!
	{
		const rawSecret = "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
		payload, _ := json.Marshal(map[string]string{
			"text": "Notify alice@acme.internal from Acme BioLabs about 10.5.6.7 token=" + rawSecret,
			"mode": "deterministic",
		})
		rec := doReq(http.MethodPost, "/api/privacy/test", string(payload))
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/privacy/test = %d: %s", rec.Code, rec.Body.String())
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("POST /api/privacy/test Cache-Control = %q, want no-store", cc)
		}
		var res web.PrivacyTestView
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("decode privacy test: %v", err)
		}
		if !res.RoundTripOK || res.Mode != "deterministic" {
			t.Fatalf("unexpected privacy test view: %+v", res)
		}
		for _, leak := range []string{"alice@acme.internal", "Acme BioLabs", "10.5.6.7", rawSecret} {
			if strings.Contains(res.Masked, leak) {
				t.Errorf("masked text leaked %q: %s", leak, res.Masked)
			}
		}
		for _, want := range []string{"alice@acme.internal", "Acme BioLabs", "10.5.6.7"} {
			if !strings.Contains(res.Restored, want) {
				t.Errorf("restored text missing %q: %s", want, res.Restored)
			}
		}
		if strings.Contains(res.Restored, rawSecret) {
			t.Errorf("hard secret must remain one-way redacted in restored output: %s", res.Restored)
		}
		if res.CategoryCounts["EMAIL"] < 1 || res.CategoryCounts["ORG"] < 1 || res.CategoryCounts["IP"] < 1 || res.CategoryCounts["SECRET_ONEWAY"] < 1 {
			t.Errorf("unexpected category counts: %+v", res.CategoryCounts)
		}
	}

	// 4. POST /api/privacy/setup against mock HF + mock Ollama -> verified install + models refresh!
	{
		weights := bytes.Repeat([]byte("S7-WEB-GGUF-"), 32)
		digest := testPrivacySHA256(weights)
		commit := "7986fe308790f94b768060255c06823445f2922c"

		hfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.Header().Set("X-Repo-Commit", commit)
				w.Header().Set("X-Linked-Etag", fmt.Sprintf("%q", digest))
				w.Header().Set("X-Linked-Size", strconv.Itoa(len(weights)))
				w.Header().Set("Accept-Ranges", "bytes")
				w.WriteHeader(http.StatusOK)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(weights)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(weights)
		}))
		defer hfSrv.Close()

		ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/api/tags" && r.Method == http.MethodGet:
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"models":[]}`)
			case strings.HasPrefix(r.URL.Path, "/api/blobs/") && r.Method == http.MethodHead:
				w.WriteHeader(http.StatusNotFound)
			case strings.HasPrefix(r.URL.Path, "/api/blobs/") && r.Method == http.MethodPost:
				_, _ = io.Copy(io.Discard, r.Body)
				w.WriteHeader(http.StatusCreated)
			case r.URL.Path == "/api/create" && r.Method == http.MethodPost:
				_, _ = io.WriteString(w, `{"status":"success"}`+"\n")
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer ollamaSrv.Close()

		prevLookup := privacyLookupModelFn
		privacyLookupModelFn = func(id string) (privacy.ModelSpec, bool) {
			if id == "osmosis-0.6b" {
				return privacy.ModelSpec{
					ID:        "osmosis-0.6b",
					Name:      "Osmosis Test 0.6B",
					RepoID:    "osmosis-ai/Osmosis-Structure-0.6B",
					Revision:  commit,
					Filename:  "jsonsft-0.6b.Q4_K_M.gguf",
					License:   "apache-2.0",
					SizeBytes: int64(len(weights)),
					SHA256:    digest,
					Default:   true,
				}, true
			}
			return prevLookup(id)
		}
		t.Cleanup(func() { privacyLookupModelFn = prevLookup })

		adapter, ok := deps.Privacy.(*webPrivacyAdapter)
		if !ok {
			t.Fatalf("Deps.Privacy is %T, want *webPrivacyAdapter", deps.Privacy)
		}
		adapter.hfBaseURL = hfSrv.URL
		adapter.ollamaURL = ollamaSrv.URL

		rec := doReq(http.MethodPost, "/api/privacy/setup", `{"model":"osmosis-0.6b","runtime":"ollama"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/privacy/setup = %d: %s", rec.Code, rec.Body.String())
		}
		var setupResp web.PrivacySetupView
		if err := json.Unmarshal(rec.Body.Bytes(), &setupResp); err != nil {
			t.Fatalf("decode setup resp: %v", err)
		}
		if setupResp.ModelID != "osmosis-0.6b" || setupResp.SHA256 != digest || !setupResp.OllamaRegistered || setupResp.Runtime != "ollama" {
			t.Fatalf("unexpected setup response: %+v", setupResp)
		}
	}

	// 5. Verify deps.ConfigureRun forwards RunConfigOptions.PrivacyShield onto engine.RunRequest.
	{
		var runReq engine.RunRequest
		closeFn, err := deps.ConfigureRun(ctx, &runReq, web.RunConfigOptions{
			Workdir:       repoDir,
			PrivacyShield: "hybrid",
			ErrOut:        io.Discard,
		})
		if err != nil {
			t.Fatalf("ConfigureRun: %v", err)
		}
		defer closeFn()
		if runReq.PrivacyShield != "hybrid" {
			t.Fatalf("ConfigureRun did not forward PrivacyShield: got %q, want \"hybrid\"", runReq.PrivacyShield)
		}
	}
}
