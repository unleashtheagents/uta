package privacy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// ---------------------------------------------------------------------------
// Config Tests
// ---------------------------------------------------------------------------

func TestConfigParseMode(t *testing.T) {
	cases := []struct {
		in      string
		want    Mode
		wantErr bool
	}{
		{"", ModeOff, false},
		{"off", ModeOff, false},
		{"  OFF ", ModeOff, false},
		{"deterministic", ModeDeterministic, false},
		{"Deterministic", ModeDeterministic, false},
		{"hybrid", ModeHybrid, false},
		{" HYBRID ", ModeHybrid, false},
		{"strict", "", true},
		{"on", "", true},
		{"1", "", true},
	}
	for _, tc := range cases {
		got, err := ParseMode(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseMode(%q) = %q, nil; want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseMode(%q) unexpected error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Errorf("ParseMode(%q) = %q; want %q", tc.in, got, tc.want)
		}
	}
}

func TestConfigSanitizeCategory(t *testing.T) {
	cases := map[string]string{
		"org":                             "ORG",
		"  credit-card  ":                 "CREDIT_CARD",
		"my/weird   category!":            "MY_WEIRD_CATEGORY",
		"__double__underscore__":          "DOUBLE_UNDERSCORE",
		"":                                "CUSTOM",
		"!!!":                             "CUSTOM",
		"VERY_LONG_CATEGORY_NAME_OVER_24": "VERY_LONG_CATEGORY_NAME",
	}
	for in, want := range cases {
		got := SanitizeCategory(in)
		if got != want {
			t.Errorf("SanitizeCategory(%q) = %q; want %q", in, got, want)
		}
		if strings.Contains(got, "__") {
			t.Errorf("SanitizeCategory(%q) = %q contains double underscore", in, got)
		}
		if len(got) > coreMaxCategoryLen {
			t.Errorf("SanitizeCategory(%q) length %d > %d", in, len(got), coreMaxCategoryLen)
		}
	}
}

func TestConfigLoadMergeAndEnv(t *testing.T) {
	utaHome := t.TempDir()
	repoDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoDir, ".uta"), 0o755); err != nil {
		t.Fatal(err)
	}

	globalYAML := `
mode: deterministic
vault_mode: persisted
preserve_secrets_one_way: true
model_preset: qwen3-0.6b
runtime: ollama
fail_closed: true
custom_terms:
  - value: "GlobalCorp"
    type: "org-name"
  - value: "SharedTerm"
    type: "org"
`
	repoYAML := `
mode: hybrid
runtime: llama-server
fail_closed: false
custom_terms:
  - value: "SharedTerm"
    type: "ORG"
  - pattern: "PROJ-[0-9]{4}"
    type: "project"
categories:
  - "email"
  - "org-name"
  - "project"
`
	globalPath := filepath.Join(utaHome, "privacy.yaml")
	repoPath := filepath.Join(repoDir, ".uta", "privacy.yaml")
	if err := os.WriteFile(globalPath, []byte(globalYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(repoPath, []byte(repoYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv(EnvPrivacyShield, "deterministic")
	t.Setenv(EnvPrivacyModel, "osmosis-0.6b")
	t.Setenv(EnvPrivacyEndpoint, "http://127.0.0.1:18080")

	cfg, sources, err := LoadConfig(repoDir, utaHome)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}

	if cfg.Mode != ModeDeterministic {
		t.Errorf("Mode = %q; want %q", cfg.Mode, ModeDeterministic)
	}
	if cfg.VaultMode != VaultModePersisted {
		t.Errorf("VaultMode = %q; want %q", cfg.VaultMode, VaultModePersisted)
	}
	if cfg.ModelPreset != "osmosis-0.6b" {
		t.Errorf("ModelPreset = %q; want osmosis-0.6b", cfg.ModelPreset)
	}
	if cfg.Runtime != RuntimeLlamaServer {
		t.Errorf("Runtime = %q; want llama-server", cfg.Runtime)
	}
	if cfg.Endpoint != "http://127.0.0.1:18080" {
		t.Errorf("Endpoint = %q; want http://127.0.0.1:18080", cfg.Endpoint)
	}
	if cfg.IsFailClosed() {
		t.Errorf("IsFailClosed = true; want false from repo override")
	}
	if !cfg.PreserveSecrets() {
		t.Errorf("PreserveSecrets = false; want true")
	}
	// Deduplicated merge: GlobalCorp, SharedTerm, PROJ-[0-9]{4}
	if len(cfg.CustomTerms) != 3 {
		t.Fatalf("len(CustomTerms) = %d; want 3 (%+v)", len(cfg.CustomTerms), cfg.CustomTerms)
	}
	if cfg.CustomTerms[0].Type != "ORG_NAME" {
		t.Errorf("CustomTerms[0].Type = %q; want ORG_NAME", cfg.CustomTerms[0].Type)
	}
	if len(cfg.Categories) != 3 || !cfg.AllowsCategory("org-name") || cfg.AllowsCategory("phone") {
		t.Errorf("unexpected Categories: %+v", cfg.Categories)
	}

	wantSources := []string{
		globalPath,
		repoPath,
		"env:" + EnvPrivacyShield,
		"env:" + EnvPrivacyModel,
		"env:" + EnvPrivacyEndpoint,
	}
	if len(sources) != len(wantSources) {
		t.Fatalf("sources = %v; want %v", sources, wantSources)
	}
	for i := range wantSources {
		if sources[i] != wantSources[i] {
			t.Errorf("sources[%d] = %q; want %q", i, sources[i], wantSources[i])
		}
	}
}

func TestConfigValidationAndSave(t *testing.T) {
	dir := t.TempDir()
	// Unknown YAML field must fail cleanly.
	badPath := filepath.Join(dir, "privacy.yaml")
	if err := os.WriteFile(badPath, []byte("mode: hybrid\nfail_close: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadConfig("", dir); err == nil {
		t.Fatalf("expected error on unknown YAML field")
	}

	badConfigs := []Config{
		{Mode: "bogus"},
		{Mode: ModeDeterministic, VaultMode: "disk"},
		{Mode: ModeHybrid, Runtime: "vllm"},
		{Mode: ModeHybrid, Endpoint: "ftp://127.0.0.1:11434"},
		{Mode: ModeDeterministic, CustomTerms: []CustomTerm{{Type: "ORG"}}},
		{Mode: ModeDeterministic, CustomTerms: []CustomTerm{{Pattern: "[unclosed", Type: "ID"}}},
	}
	for i, c := range badConfigs {
		if err := c.Validate(); err == nil {
			t.Errorf("badConfigs[%d] (%+v): expected validation error", i, c)
		}
	}

	// SaveConfig round-trip and 0600 permissions.
	savePath := filepath.Join(t.TempDir(), "nested", "privacy.yaml")
	orig := DefaultConfig()
	orig.Mode = ModeHybrid
	orig.CustomTerms = []CustomTerm{{Value: "HelixStreet", Type: "org"}}
	if err := SaveConfig(savePath, orig); err != nil {
		t.Fatalf("SaveConfig failed: %v", err)
	}
	if runtime.GOOS != "windows" {
		st, err := os.Stat(savePath)
		if err != nil {
			t.Fatal(err)
		}
		if perm := st.Mode().Perm(); perm != 0o600 {
			t.Errorf("saved privacy.yaml perm = %o; want 0600", perm)
		}
	}
	loaded, _, err := LoadConfig("", filepath.Dir(savePath))
	if err != nil {
		t.Fatalf("LoadConfig after SaveConfig failed: %v", err)
	}
	if loaded.Mode != ModeHybrid || len(loaded.CustomTerms) != 1 || loaded.CustomTerms[0].Value != "HelixStreet" {
		t.Errorf("round-trip mismatch: %+v", loaded)
	}
}

// ---------------------------------------------------------------------------
// Vault Tests
// ---------------------------------------------------------------------------

func TestVaultSaltedPlaceholdersAndDeterminism(t *testing.T) {
	v1, err := NewSessionVault("sess-1", VaultOptions{})
	if err != nil {
		t.Fatalf("NewSessionVault: %v", err)
	}
	defer v1.Close()

	salt := v1.Salt()
	if !regexp.MustCompile(`^[0-9A-F]{4}$`).MatchString(salt) {
		t.Fatalf("Salt %q is not 4 uppercase hex chars", salt)
	}

	tokAcme1 := v1.Tokenize("org", "Acme Corp")
	wantAcme := fmt.Sprintf("__UTA_%s_ORG_1__", salt)
	if tokAcme1 != wantAcme {
		t.Fatalf("Tokenize(org, Acme Corp) = %q; want %q", tokAcme1, wantAcme)
	}

	// Append-only determinism: same value returns identical token (even if re-tagged).
	if got := v1.Tokenize("ORG", "Acme Corp"); got != tokAcme1 {
		t.Errorf("repeat Tokenize = %q; want %q", got, tokAcme1)
	}
	if got := v1.Tokenize("PROJECT", "Acme Corp"); got != tokAcme1 {
		t.Errorf("same-value cross-category Tokenize = %q; want %q", got, tokAcme1)
	}
	// Passing an already-issued token must not double-tokenize.
	if got := v1.Tokenize("ORG", tokAcme1); got != tokAcme1 {
		t.Errorf("re-tokenizing placeholder = %q; want %q", got, tokAcme1)
	}

	tokGlobex := v1.Tokenize("org", "Globex")
	wantGlobex := fmt.Sprintf("__UTA_%s_ORG_2__", salt)
	if tokGlobex != wantGlobex {
		t.Errorf("Tokenize(org, Globex) = %q; want %q", tokGlobex, wantGlobex)
	}

	tokEmail := v1.Tokenize("email", "alice@acme.com")
	wantEmail := fmt.Sprintf("__UTA_%s_EMAIL_1__", salt)
	if tokEmail != wantEmail {
		t.Errorf("Tokenize(email, alice@acme.com) = %q; want %q", tokEmail, wantEmail)
	}

	// Concurrent tokenization & restoration race test.
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			val := fmt.Sprintf("user-%d@acme.com", idx%4)
			tok := v1.Tokenize("EMAIL", val)
			restored, _ := v1.Restore("contact " + tok)
			if restored != "contact "+val {
				t.Errorf("concurrent restore mismatch: got %q, want %q", restored, "contact "+val)
			}
		}(i)
	}
	wg.Wait()
}

func TestVaultRestoreJSON(t *testing.T) {
	v, err := NewSessionVault("sess-json", VaultOptions{Salt: "7F3A"})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()

	trickyOrg := "Acme \"Quoted\"\nLine2\\Backslash\tTab <script>&>"
	trickyHost := "db.prod.internal"
	tokOrg := v.Tokenize("ORG", trickyOrg)
	tokHost := v.Tokenize("HOST", trickyHost)

	rawArgs := fmt.Sprintf(`{
		"company": "%s",
		"nested": {"path": "/srv/%s/data", "items": ["%s", 9007199254740993, true, null]},
		"%s": "healthy"
	}`, tokOrg, tokHost, tokOrg, tokHost)

	restored, stats, err := v.RestoreJSON(rawArgs)
	if err != nil {
		t.Fatalf("RestoreJSON failed: %v", err)
	}
	if !json.Valid([]byte(restored)) {
		t.Fatalf("RestoreJSON produced invalid JSON: %s", restored)
	}
	if stats.RestoredCount != 4 {
		t.Errorf("RestoredCount = %d; want 4", stats.RestoredCount)
	}
	if strings.Contains(restored, `\u003c`) || strings.Contains(restored, `\u0026`) {
		t.Errorf("RestoreJSON HTML-escaped < or &: %s", restored)
	}

	var decoded map[string]any
	dec := json.NewDecoder(strings.NewReader(restored))
	dec.UseNumber()
	if err := dec.Decode(&decoded); err != nil {
		t.Fatalf("unmarshal restored JSON: %v", err)
	}
	if decoded["company"] != trickyOrg {
		t.Errorf("decoded[company] = %q; want %q", decoded["company"], trickyOrg)
	}
	if decoded[trickyHost] != "healthy" {
		t.Errorf("object key restore failed: %+v", decoded)
	}
	nested := decoded["nested"].(map[string]any)
	if nested["path"] != "/srv/db.prod.internal/data" {
		t.Errorf("nested[path] = %q", nested["path"])
	}
	items := nested["items"].([]any)
	if items[0] != trickyOrg {
		t.Errorf("items[0] = %q; want %q", items[0], trickyOrg)
	}
	if num, ok := items[1].(json.Number); !ok || num.String() != "9007199254740993" {
		t.Errorf("64-bit integer precision lost: %#v", items[1])
	}

	// Non-JSON input falls back cleanly to plain Restore.
	plainIn := "plain text referencing " + tokHost + " {not json"
	plainOut, plainStats, err := v.RestoreJSON(plainIn)
	if err != nil {
		t.Fatalf("RestoreJSON fallback error: %v", err)
	}
	if !plainStats.FallbackPlain || plainOut != "plain text referencing db.prod.internal {not json" {
		t.Errorf("fallback got (%q, %+v)", plainOut, plainStats)
	}

	// Unicode-escaped placeholder inside JSON string decodes and restores cleanly.
	escapedIn := `{"org":"\u005f\u005fUTA_7F3A_ORG_1\u005f\u005f"}`
	escapedOut, escapedStats, err := v.RestoreJSON(escapedIn)
	if err != nil {
		t.Fatalf("RestoreJSON unicode-escaped error: %v", err)
	}
	if !json.Valid([]byte(escapedOut)) || escapedStats.RestoredCount != 1 {
		t.Fatalf("unicode-escaped RestoreJSON = (%q, %+v)", escapedOut, escapedStats)
	}
	var escDecoded map[string]string
	if err := json.Unmarshal([]byte(escapedOut), &escDecoded); err != nil || escDecoded["org"] != trickyOrg {
		t.Errorf("unicode-escaped decoded = %+v, err=%v", escDecoded, err)
	}

	// Valid JSON with trailing garbage also falls back cleanly.
	trailingIn := fmt.Sprintf(`{"a":"%s"} trailing`, tokHost)
	trailingOut, trailingStats, err := v.RestoreJSON(trailingIn)
	if err != nil {
		t.Fatalf("RestoreJSON trailing error: %v", err)
	}
	if !trailingStats.FallbackPlain || !strings.Contains(trailingOut, trickyHost) {
		t.Errorf("trailing fallback got (%q, %+v)", trailingOut, trailingStats)
	}
}

func TestVaultDetectDrift(t *testing.T) {
	v, err := NewSessionVault("sess-drift", VaultOptions{Salt: "7F3A"})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()

	validTok := v.Tokenize("ORG", "Acme Corp")

	// Valid token alone produces zero drift warnings.
	if got := v.DetectDrift("Deploy to " + validTok + " now."); len(got) != 0 {
		t.Fatalf("valid token triggered false drift: %v", got)
	}

	driftedSample := strings.Join([]string{
		"ok=" + validTok,
		"lower=__uta_7f3a_org_1__",
		"no_underscores=UTA_7F3A_ORG_1",
		"missing_lead=_UTA_7F3A_ORG_1__",
		"missing_trail=__UTA_7F3A_ORG_1_",
		"hyphen=UTA-7F3A-ORG-1",
		"truncated=__UTA_7F3A_ORG",
		"hallucinated=__UTA_7F3A_ORG_99__",
	}, " ")

	drifted := v.DetectDrift(driftedSample)
	want := []string{
		"__uta_7f3a_org_1__",
		"UTA_7F3A_ORG_1",
		"_UTA_7F3A_ORG_1__",
		"__UTA_7F3A_ORG_1_",
		"UTA-7F3A-ORG-1",
		"__UTA_7F3A_ORG",
		"__UTA_7F3A_ORG_99__",
	}
	if len(drifted) != len(want) {
		t.Fatalf("DetectDrift got %v (len %d); want %v (len %d)", drifted, len(drifted), want, len(want))
	}
	for i := range want {
		if drifted[i] != want[i] {
			t.Errorf("drifted[%d] = %q; want %q", i, drifted[i], want[i])
		}
	}
}

func TestVaultSummaryZeroLeakAndPersistence(t *testing.T) {
	home := t.TempDir()
	sessionID := "session/../../escape-test-42"

	v, err := NewSessionVault(sessionID, VaultOptions{
		Mode:    VaultModePersisted,
		UTAHome: home,
	})
	if err != nil {
		t.Fatalf("NewSessionVault persisted: %v", err)
	}

	rawOrg := "SuperSecretHoldingsLLC"
	rawEmail := "ceo@supersecretholdings.com"
	tokOrg := v.Tokenize("ORG", rawOrg)
	tokEmail := v.Tokenize("EMAIL", rawEmail)
	v.RecordOneWay("SECRET_ONEWAY", 2)
	origSalt := v.Salt()

	summary := v.Summary()
	if summary.CategoryCounts["ORG"] != 1 || summary.CategoryCounts["EMAIL"] != 1 || summary.CategoryCounts["SECRET_ONEWAY"] != 2 {
		t.Fatalf("unexpected Summary: %+v", summary)
	}
	if summary.TotalVaulted != 2 || summary.TotalOneWay != 2 {
		t.Errorf("unexpected totals: %+v", summary)
	}

	summaryBytes, err := json.Marshal(summary)
	if err != nil {
		t.Fatal(err)
	}
	summaryJSON := string(summaryBytes)
	for _, forbidden := range []string{rawOrg, rawEmail, tokOrg, tokEmail, origSalt, sessionID} {
		if strings.Contains(summaryJSON, forbidden) {
			t.Fatalf("AuditSummary leaked %q: %s", forbidden, summaryJSON)
		}
	}

	if err := v.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	// Closing again is idempotent; closed vault returns no restored secret.
	if err := v.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
	if out, st := v.Restore(tokOrg); out != tokOrg || st.RestoredCount != 0 {
		t.Errorf("closed vault unexpectedly restored: %q %+v", out, st)
	}

	vaultPath := VaultFilePath(home, sessionID)
	if filepath.Dir(vaultPath) != filepath.Join(home, "vault") {
		t.Fatalf("vault path escaped vault dir: %s", vaultPath)
	}
	if runtime.GOOS != "windows" {
		st, err := os.Stat(vaultPath)
		if err != nil {
			t.Fatalf("stat persisted vault: %v", err)
		}
		if perm := st.Mode().Perm(); perm != 0o600 {
			t.Errorf("persisted vault perm = %o; want 0600", perm)
		}
	}

	// Re-open session: must reload same salt, mappings, and sequential counters.
	v2, err := NewSessionVault(sessionID, VaultOptions{
		Mode:    VaultModePersisted,
		UTAHome: home,
	})
	if err != nil {
		t.Fatalf("reopen persisted vault: %v", err)
	}
	defer v2.Close()

	if v2.Salt() != origSalt {
		t.Fatalf("reloaded salt = %q; want %q", v2.Salt(), origSalt)
	}
	if got := v2.Tokenize("ORG", rawOrg); got != tokOrg {
		t.Errorf("reloaded Tokenize(existing) = %q; want %q", got, tokOrg)
	}
	tokOrg2 := v2.Tokenize("ORG", "SecondOrg")
	if tokOrg2 != fmt.Sprintf("__UTA_%s_ORG_2__", origSalt) {
		t.Errorf("reloaded next ORG token = %q; want ORG_2", tokOrg2)
	}
	restored, st := v2.Restore(tokOrg + " / " + tokEmail)
	if restored != rawOrg+" / "+rawEmail || st.RestoredCount != 2 {
		t.Errorf("reloaded Restore = (%q, %+v)", restored, st)
	}
}

// ---------------------------------------------------------------------------
// StreamRestorer Tests
// ---------------------------------------------------------------------------

func TestStreamRestorerEverySingleByteSplitBoundary(t *testing.T) {
	v, err := NewSessionVault("sess-stream", VaultOptions{Salt: "A1B2"})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()

	tokOrg := v.Tokenize("ORG", "Acme Corp")
	tokEmail := v.Tokenize("EMAIL", "alice@acme.com")
	tokUnderscoreVal := v.Tokenize("CUSTOM", "trail__")
	tokHost := v.Tokenize("HOST", "db.prod.internal")

	cases := []struct {
		name   string
		masked string
		want   string
	}{
		{
			name:   "single_token_in_prose",
			masked: "Hello " + tokOrg + ", please email " + tokEmail + " today!",
			want:   "Hello Acme Corp, please email alice@acme.com today!",
		},
		{
			name:   "adjacent_tokens",
			masked: tokOrg + tokEmail + tokHost,
			want:   "Acme Corpalice@acme.comdb.prod.internal",
		},
		{
			name:   "restored_value_ending_in_double_underscore",
			masked: "val=" + tokUnderscoreVal + tokOrg + "_end",
			want:   "val=trail__Acme Corp_end",
		},
		{
			name:   "leading_extra_underscores",
			masked: "foo___" + tokOrg + "___bar",
			want:   "foo___Acme Corp___bar",
		},
		{
			name:   "false_starts_and_wrong_salt",
			masked: "__init__ ____ __UTA_DEAD_ORG_1__ " + tokOrg + " __UTA_A1B2_ORG__ " + tokEmail,
			want:   "__init__ ____ __UTA_DEAD_ORG_1__ Acme Corp __UTA_A1B2_ORG__ alice@acme.com",
		},
		{
			name:   "unicode_adjacent",
			masked: "日本語" + tokOrg + "🚀" + tokEmail + "終わり",
			want:   "日本語Acme Corp🚀alice@acme.com終わり",
		},
		{
			name:   "trailing_underscore_at_eof",
			masked: "prefix " + tokOrg + " trailing__",
			want:   "prefix Acme Corp trailing__",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// 1. Every single 1-byte split boundary (2-chunk split at every index 0..len).
			for split := 0; split <= len(tc.masked); split++ {
				sr := NewStreamRestorer(v)
				got := sr.Push(tc.masked[:split]) + sr.Push(tc.masked[split:]) + sr.Flush()
				if got != tc.want {
					t.Fatalf("2-chunk split at byte %d: got %q, want %q", split, got, tc.want)
				}
			}

			// 2. Pure 1-byte-at-a-time streaming across the entire string!
			sr1 := NewStreamRestorer(v)
			var b strings.Builder
			for i := 0; i < len(tc.masked); i++ {
				b.WriteString(sr1.Push(tc.masked[i : i+1]))
			}
			b.WriteString(sr1.Flush())
			if b.String() != tc.want {
				t.Fatalf("1-byte-at-a-time stream: got %q, want %q", b.String(), tc.want)
			}

			// 3. 3-chunk splits across every pair of indices around token boundaries.
			step := 1
			if len(tc.masked) > 50 {
				step = 2
			}
			for i := 0; i <= len(tc.masked); i += step {
				for j := i; j <= len(tc.masked); j += step {
					sr3 := NewStreamRestorer(v)
					got := sr3.Push(tc.masked[:i]) + sr3.Push(tc.masked[i:j]) + sr3.Push(tc.masked[j:]) + sr3.Flush()
					if got != tc.want {
						t.Fatalf("3-chunk split (%d,%d): got %q, want %q", i, j, got, tc.want)
					}
				}
			}
		})
	}
}

func TestStreamRestorerZeroLatencyAndBoundedHoldback(t *testing.T) {
	v, err := NewSessionVault("sess-latency", VaultOptions{Salt: "C0DE"})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()

	tok := v.Tokenize("ORG", "Acme")
	sr := NewStreamRestorer(v)

	// Plain text emits immediately with zero holdback.
	if out := sr.Push("Hello world"); out != "Hello world" {
		t.Fatalf("plain chunk held back: got %q", out)
	}

	// Complete token at chunk end emits immediately (must NOT hold back trailing "__").
	if out := sr.Push(" from " + tok); out != " from Acme" {
		t.Fatalf("completed token at chunk end held back: got %q", out)
	}

	// Oversized bogus open prefix (> coreMaxPlaceholderLen = 64 bytes) flushes cleanly.
	bogus := "__UTA_C0DE_" + strings.Repeat("A", coreMaxPlaceholderLen+10)
	out := sr.Push(bogus)
	if out == "" || len(out) < 10 {
		t.Fatalf("expected oversized open token to flush rather than buffer unboundedly; got %q", out)
	}
	if full := out + sr.Flush(); full != bogus {
		t.Fatalf("oversized bogus round-trip mismatch: got %q, want %q", full, bogus)
	}

	// Nil vault acts as zero-overhead pass-through.
	nilSR := NewStreamRestorer(nil)
	if got := nilSR.Push("abc") + nilSR.Flush(); got != "abc" {
		t.Fatalf("nil vault passthrough got %q", got)
	}
}

// ---------------------------------------------------------------------------
// Extractor Tests (Stage 1 Deterministic + Overlap + Stage 2 Mock SLM)
// ---------------------------------------------------------------------------

func TestExtractorDeterministicAndOverlapPrecedence(t *testing.T) {
	det, err := NewDeterministicExtractor([]CustomTerm{
		{Value: "acme.com", Type: "ORG"},
		{Value: "Acme Corporation", Type: "ORG"},
		{Value: "Acme", Type: "ORG"},
		{Value: "cat", Type: "PROJECT"},
		{Pattern: `CUST-[0-9]{5}`, Type: "ID"},
	})
	if err != nil {
		t.Fatalf("NewDeterministicExtractor: %v", err)
	}

	text := strings.Join([]string{
		"Email alice@acme.com at Acme Corporation about CUST-12345.",
		"Hosts: db.prod.internal, api.dev.local, auth.hq.corp, gw.office.lan, public.local.example.com.",
		"IPs: 10.20.30.40, 172.16.5.9, 172.31.255.1, 192.168.1.50, 127.0.0.1, 8.8.8.8, 172.32.0.1, v10.0.0.1.",
		"Phone: (415) 555-2671, SSN: 123-45-6789, concatenate words.",
	}, "\n")

	spans, err := det.ExtractSpans(context.Background(), text)
	if err != nil {
		t.Fatalf("ExtractSpans: %v", err)
	}
	// Inject competing lower-priority SLM spans for overlap testing ("alice" inside alice@acme.com).
	aliceIdx := strings.Index(text, "alice")
	spans = append(spans, Span{
		Start:    aliceIdx,
		End:      aliceIdx + len("alice"),
		Text:     "alice",
		Type:     "PERSON",
		Priority: PriorityEntity,
	})

	resolved := ResolveSpans(spans)
	found := make(map[string]string, len(resolved))
	for _, sp := range resolved {
		found[sp.Text] = sp.Type
	}

	// alice@acme.com (EMAIL, 90) MUST beat both alice (PERSON, 50) and acme.com (CUSTOM, 60).
	if found["alice@acme.com"] != "EMAIL" {
		t.Errorf("expected alice@acme.com as EMAIL; got %+v", found)
	}
	if _, ok := found["alice"]; ok {
		t.Errorf("lower-priority overlapping 'alice' should have been dropped")
	}
	if _, ok := found["acme.com"]; ok {
		t.Errorf("lower-priority overlapping 'acme.com' should have been dropped")
	}

	// Longer same-priority custom span "Acme Corporation" MUST beat "Acme".
	if found["Acme Corporation"] != "ORG" {
		t.Errorf("expected 'Acme Corporation' as ORG; got %+v", found)
	}
	if _, ok := found["Acme"]; ok {
		t.Errorf("shorter overlapping 'Acme' should have been dropped")
	}

	// Custom regex + word boundary protection ("cat" must NOT match inside "concatenate").
	if found["CUST-12345"] != "ID" {
		t.Errorf("expected CUST-12345 as ID; got %+v", found)
	}
	if _, ok := found["cat"]; ok {
		t.Errorf("literal custom term 'cat' falsely matched inside 'concatenate'")
	}

	// Internal hosts detected; public.local.example.com NOT detected.
	for _, h := range []string{"db.prod.internal", "api.dev.local", "auth.hq.corp", "gw.office.lan"} {
		if found[h] != "HOST" {
			t.Errorf("expected internal host %q as HOST; got %+v", h, found)
		}
	}
	if _, ok := found["public.local"]; ok {
		t.Errorf("falsely matched public.local inside public.local.example.com")
	}

	// RFC1918 IPs detected; loopback, public, out-of-range, and version strings NOT detected.
	for _, ip := range []string{"10.20.30.40", "172.16.5.9", "172.31.255.1", "192.168.1.50"} {
		if found[ip] != "IP" {
			t.Errorf("expected RFC1918 IP %q as IP; got %+v", ip, found)
		}
	}
	for _, notIP := range []string{"127.0.0.1", "8.8.8.8", "172.32.0.1", "10.0.0.1"} {
		if _, ok := found[notIP]; ok {
			t.Errorf("falsely detected non-RFC1918 or version IP %q", notIP)
		}
	}

	// PII phone & SSN detected.
	if found["(415) 555-2671"] != "PHONE" || found["123-45-6789"] != "SSN" {
		t.Errorf("missing phone or SSN in %+v", found)
	}
}

func TestExtractorLocalSLM_MockServerAndAntiHallucination(t *testing.T) {
	var seenRequests int
	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "wrong path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// Verify strict json_schema and think: false are sent.
		rf, ok := req["response_format"].(map[string]any)
		if !ok || rf["type"] != "json_schema" {
			http.Error(w, "missing response_format json_schema", http.StatusBadRequest)
			return
		}
		if think, ok := req["think"].(bool); !ok || think {
			http.Error(w, "expected think: false", http.StatusBadRequest)
			return
		}
		if stream, ok := req["stream"].(bool); !ok || stream {
			http.Error(w, "expected stream: false", http.StatusBadRequest)
			return
		}

		mu.Lock()
		seenRequests++
		mu.Unlock()

		// Simulate a noisy local SLM that returns:
		//  - valid exact substrings ("Elena Vance", "Project Nightingale")
		//  - hallucinated non-substrings ("HallucinatedCorp", "Elena Smith")
		//  - bare programming keywords ("func", "return", "nil")
		//  - single-char / punctuation noise ("x", "---")
		//  - wrapped in accidental <think>...</think> and markdown fence!
		content := "<think>reasoning trace</think>\n```json\n" + `{
			"entities": [
				{"text": "Elena Vance", "type": "PERSON"},
				{"text": "Project Nightingale", "type": "PROJECT"},
				{"text": "HallucinatedCorp", "type": "ORG"},
				{"text": "Elena Smith", "type": "PERSON"},
				{"text": "func", "type": "ID"},
				{"text": "return", "type": "ORG"},
				{"text": "nil", "type": "ID"},
				{"text": "x", "type": "PERSON"},
				{"text": "---", "type": "ID"},
				{"text": "INVALID_CAT", "type": "BOGUS"}
			]
		}` + "\n```"

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": content}},
			},
		})
	}))
	defer srv.Close()

	ext := NewLocalSLMExtractor(LocalSLMOptions{
		Endpoint:      srv.URL, // base URL auto-normalized to /v1/chat/completions
		Model:         "osmosis-0.6b",
		MaxChunkBytes: 128, // force multi-chunking
	})

	input := "func deploy() error {\n\t// Owner: Elena Vance working on Project Nightingale\n\t// Repeat mention of Elena Vance in second chunk " +
		strings.Repeat("padding ", 20) + "Elena Vance owns Project Nightingale.\n\treturn nil\n}"

	spans, err := ext.ExtractSpans(context.Background(), input)
	if err != nil {
		t.Fatalf("LocalSLMExtractor.ExtractSpans failed: %v", err)
	}

	mu.Lock()
	reqs := seenRequests
	mu.Unlock()
	if reqs < 2 {
		t.Errorf("expected multi-chunk requests (>=2); got %d", reqs)
	}

	resolved := ResolveSpans(spans)
	if len(resolved) != 5 {
		t.Fatalf("expected 5 verified spans (3x Elena Vance + 2x Project Nightingale), got %d: %+v", len(resolved), resolved)
	}
	for _, sp := range resolved {
		if input[sp.Start:sp.End] != sp.Text {
			t.Errorf("span offset mismatch: input[%d:%d]=%q != %q", sp.Start, sp.End, input[sp.Start:sp.End], sp.Text)
		}
		if sp.Text != "Elena Vance" && sp.Text != "Project Nightingale" {
			t.Errorf("hallucinated or disallowed entity leaked into spans: %+v", sp)
		}
	}
}

func TestExtractorLocalSLM_ErrorsWrapUnavailable(t *testing.T) {
	srv500 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv500.Close()

	ext500 := NewLocalSLMExtractor(LocalSLMOptions{Endpoint: srv500.URL})
	if _, err := ext500.ExtractSpans(context.Background(), "hello world"); !errors.Is(err, ErrLocalExtractorUnavailable) {
		t.Errorf("HTTP 500 error = %v; want ErrLocalExtractorUnavailable", err)
	}

	srvBadJSON := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": "not json"}}},
		})
	}))
	defer srvBadJSON.Close()

	extBad := NewLocalSLMExtractor(LocalSLMOptions{Endpoint: srvBadJSON.URL})
	if _, err := extBad.ExtractSpans(context.Background(), "hello world"); !errors.Is(err, ErrLocalExtractorUnavailable) {
		t.Errorf("invalid entity JSON error = %v; want ErrLocalExtractorUnavailable", err)
	}
}

// ---------------------------------------------------------------------------
// Shield Facade End-to-End Tests
// ---------------------------------------------------------------------------

type coreStubExtractor struct {
	spans []Span
	err   error
}

func (s coreStubExtractor) ExtractSpans(_ context.Context, _ string) ([]Span, error) {
	return s.spans, s.err
}

func TestShieldDeterministicOneWaySecretsAndRoundTrip(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Mode = ModeDeterministic
	cfg.CustomTerms = []CustomTerm{
		{Value: "Project Helios", Type: "project"},
		{Value: "HelixStreet", Type: "org"},
	}

	shield, err := NewShield("sess-det-1", cfg, nil)
	if err != nil {
		t.Fatalf("NewShield: %v", err)
	}
	defer shield.Close()

	awsKey := "AKIAIOSFODNN7EXAMPLE"
	ghToken := "ghp_1234567890abcdefghijklmnopqrstuvwxyz"
	dbPass := "TopSecretDbPass99"
	input := fmt.Sprintf(
		"AWS=%s GH=%s DB=postgres://admin:%s@db.prod.internal:5432/app\nContact alice@helixstreet.io on 10.24.0.8 about Project Helios at HelixStreet.",
		awsKey, ghToken, dbPass,
	)

	masked, stats, err := shield.Anonymize(context.Background(), input)
	if err != nil {
		t.Fatalf("Anonymize: %v", err)
	}

	// Outbound masked text must contain ZERO raw secrets or reversible entities.
	for _, sensitive := range []string{awsKey, ghToken, dbPass, "db.prod.internal", "alice@helixstreet.io", "10.24.0.8", "Project Helios", "HelixStreet"} {
		if strings.Contains(masked, sensitive) {
			t.Fatalf("masked output leaked %q:\n%s", sensitive, masked)
		}
	}
	if stats.OneWayRedacted != 3 {
		t.Errorf("OneWayRedacted = %d; want 3", stats.OneWayRedacted)
	}
	if stats.SpansApplied != 5 {
		t.Errorf("SpansApplied = %d; want 5 (host, email, ip, project, org)", stats.SpansApplied)
	}

	// Deanonymize restores reversible entities while preserving one-way redacted secrets!
	restored, rst := shield.Deanonymize(masked)
	if rst.RestoredCount != 5 {
		t.Errorf("RestoredCount = %d; want 5", rst.RestoredCount)
	}
	for _, secret := range []string{awsKey, ghToken, dbPass} {
		if strings.Contains(restored, secret) {
			t.Fatalf("one-way secret %q was unexpectedly restored!", secret)
		}
	}
	for _, marker := range []string{"[REDACTED:aws-key]", "[REDACTED:github-token]", "[REDACTED:db-uri]"} {
		if !strings.Contains(restored, marker) {
			t.Errorf("expected one-way marker %q in restored output:\n%s", marker, restored)
		}
	}
	for _, reversible := range []string{"db.prod.internal", "alice@helixstreet.io", "10.24.0.8", "Project Helios", "HelixStreet"} {
		if !strings.Contains(restored, reversible) {
			t.Errorf("expected %q to restore cleanly:\n%s", reversible, restored)
		}
	}

	// Proxy adapter methods (Mask, Restore, RestoreJSON) + streaming restorer.
	masked2, err := shield.Mask(context.Background(), "Email alice@helixstreet.io about HelixStreet")
	if err != nil {
		t.Fatalf("Mask: %v", err)
	}
	if shield.Restore(masked2) != "Email alice@helixstreet.io about HelixStreet" {
		t.Errorf("Restore adapter mismatch: %q", shield.Restore(masked2))
	}
	// Idempotence: re-masking already-masked text must not double-tokenize.
	maskedAgain, err := shield.Mask(context.Background(), masked2)
	if err != nil {
		t.Fatalf("re-Mask: %v", err)
	}
	if maskedAgain != masked2 {
		t.Errorf("re-Mask was not idempotent:\nfirst:  %q\nsecond: %q", masked2, maskedAgain)
	}

	jsonIn := fmt.Sprintf(`{"target": %q}`, masked2)
	jsonOut, err := shield.RestoreJSON(jsonIn)
	if err != nil || !json.Valid([]byte(jsonOut)) || !strings.Contains(jsonOut, "alice@helixstreet.io") {
		t.Errorf("RestoreJSON adapter failed: out=%q err=%v", jsonOut, err)
	}

	sr := shield.NewStreamRestorer()
	var sb strings.Builder
	for i := 0; i < len(masked); i++ {
		sb.WriteString(sr.Push(masked[i : i+1]))
	}
	sb.WriteString(sr.Flush())
	if sb.String() != restored {
		t.Errorf("StreamRestorer mismatch:\ngot:  %q\nwant: %q", sb.String(), restored)
	}

	// AuditSummary zero-leak check.
	summary := shield.AuditSummary()
	if summary.CategoryCounts["SECRET_ONEWAY"] != 3 || summary.CategoryCounts["EMAIL"] != 1 || summary.CategoryCounts["ORG"] != 1 {
		t.Errorf("unexpected AuditSummary: %+v", summary)
	}
	sumJSON, _ := json.Marshal(summary)
	for _, raw := range []string{awsKey, ghToken, dbPass, "alice@helixstreet.io", "HelixStreet", "Project Helios", "db.prod.internal", "10.24.0.8"} {
		if strings.Contains(string(sumJSON), raw) {
			t.Fatalf("AuditSummary leaked %q: %s", raw, string(sumJSON))
		}
	}
}

func TestShieldHybridFailClosedAndFailOpen(t *testing.T) {
	// 1. Unreachable local SLM with default FailClosed: true MUST fail closed.
	deadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := deadSrv.URL
	deadSrv.Close() // immediately unreachable port

	cfgClosed := DefaultConfig()
	cfgClosed.Mode = ModeHybrid
	cfgClosed.Endpoint = deadURL

	shieldClosed, err := NewShield("sess-fail-closed", cfgClosed, nil)
	if err != nil {
		t.Fatalf("NewShield: %v", err)
	}
	defer shieldClosed.Close()

	masked, _, err := shieldClosed.Anonymize(context.Background(), "Elena Vance works at Acme Corp.")
	if !errors.Is(err, ErrLocalExtractorUnavailable) {
		t.Fatalf("expected ErrLocalExtractorUnavailable on unreachable local SLM; got masked=%q err=%v", masked, err)
	}
	if masked != "" {
		t.Errorf("fail-closed must not return partial masked payload; got %q", masked)
	}

	// 2. Explicit FailClosed: false degrades gracefully to deterministic masking.
	cfgOpen := DefaultConfig()
	cfgOpen.Mode = ModeHybrid
	cfgOpen.FailClosed = BoolPtr(false)

	shieldOpen, err := NewShield("sess-fail-open", cfgOpen, coreStubExtractor{err: errors.New("ollama down")})
	if err != nil {
		t.Fatalf("NewShield fail-open: %v", err)
	}
	defer shieldOpen.Close()

	maskedOpen, st, err := shieldOpen.Anonymize(context.Background(), "Email alice@acme.com on db.prod.internal")
	if err != nil {
		t.Fatalf("fail-open should degrade gracefully; got err=%v", err)
	}
	if !st.LocalSLMDegraded || len(st.Warnings) == 0 {
		t.Errorf("expected LocalSLMDegraded warning; got %+v", st)
	}
	if strings.Contains(maskedOpen, "alice@acme.com") || strings.Contains(maskedOpen, "db.prod.internal") {
		t.Errorf("Stage 1 deterministic masking failed during degradation: %q", maskedOpen)
	}
}

func TestShieldHybridEndToEndAndModeOff(t *testing.T) {
	// ModeOff must pass everything through unchanged.
	offShield, err := NewShield("sess-off", DefaultConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer offShield.Close()
	if out, _, err := offShield.Anonymize(context.Background(), "alice@acme.com"); err != nil || out != "alice@acme.com" {
		t.Fatalf("ModeOff altered text: %q, %v", out, err)
	}

	// ModeHybrid end-to-end with mock local SLM + Stage 1 overlap precedence.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]any{
			"choices": []map[string]any{
				{
					"message": map[string]any{
						"content": `{"entities":[
							{"text":"alice","type":"PERSON"},
							{"text":"acme.com","type":"ORG"},
							{"text":"Elena Vance","type":"PERSON"},
							{"text":"Apollo Labs","type":"ORG"},
							{"text":"NonExistentEntity","type":"ORG"}
						]}`,
					},
				},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	cfg := DefaultConfig()
	cfg.Mode = ModeHybrid
	cfg.Endpoint = srv.URL

	shield, err := NewShield("sess-hybrid-e2e", cfg, nil)
	if err != nil {
		t.Fatalf("NewShield hybrid: %v", err)
	}
	defer shield.Close()

	input := "Elena Vance emailed alice@acme.com about Apollo Labs."
	masked, stats, err := shield.Anonymize(context.Background(), input)
	if err != nil {
		t.Fatalf("hybrid Anonymize: %v", err)
	}

	// Email must stay one EMAIL token (not split into PERSON + ORG), and SLM entities vaulted.
	if stats.CategoryCounts["EMAIL"] != 1 || stats.CategoryCounts["PERSON"] != 1 || stats.CategoryCounts["ORG"] != 1 {
		t.Errorf("unexpected hybrid category counts: %+v (masked=%q)", stats.CategoryCounts, masked)
	}
	for _, raw := range []string{"Elena Vance", "alice@acme.com", "Apollo Labs"} {
		if strings.Contains(masked, raw) {
			t.Errorf("hybrid masked text leaked %q: %q", raw, masked)
		}
	}

	restored, rst := shield.Deanonymize(masked)
	if restored != input || rst.RestoredCount != 3 {
		t.Errorf("hybrid Deanonymize = (%q, %+v); want %q", restored, rst, input)
	}

	// Multi-turn append-only prompt-cache prefix stability: repeated entities keep identical tokens.
	maskedTurn2, _, err := shield.Anonymize(context.Background(), "Follow up with Elena Vance and Apollo Labs.")
	if err != nil {
		t.Fatalf("turn 2 Anonymize: %v", err)
	}
	elenaTok := shield.Vault().Tokenize("PERSON", "Elena Vance")
	apolloTok := shield.Vault().Tokenize("ORG", "Apollo Labs")
	if !strings.Contains(maskedTurn2, elenaTok) || !strings.Contains(maskedTurn2, apolloTok) {
		t.Errorf("multi-turn token drift: turn2=%q, expected %q and %q", maskedTurn2, elenaTok, apolloTok)
	}
}

func TestShieldCategoryFilterDriftAndProxyInterface(t *testing.T) {
	// Compile-time verification that *Shield satisfies ProxyMasker directly.
	var _ ProxyMasker = (*Shield)(nil)

	cfg := DefaultConfig()
	cfg.Mode = ModeDeterministic
	cfg.Categories = []string{"EMAIL", "ORG"}
	cfg.CustomTerms = []CustomTerm{{Value: "HelixStreet", Type: "ORG"}}

	shield, err := NewShield("sess-cat-filter", cfg, nil)
	if err != nil {
		t.Fatalf("NewShield: %v", err)
	}
	defer shield.Close()

	input := "Key AKIAIOSFODNN7EXAMPLE email alice@helixstreet.io org HelixStreet host db.prod.internal phone (415) 555-2671"
	masked, stats, err := shield.Anonymize(context.Background(), input)
	if err != nil {
		t.Fatalf("Anonymize: %v", err)
	}

	// Secrets stay one-way scrubbed even with Categories subset filter.
	if !strings.Contains(masked, "[REDACTED:aws-key]") || strings.Contains(masked, "AKIAIOSFODNN7EXAMPLE") {
		t.Errorf("hard secret not scrubbed one-way: %q", masked)
	}
	// Allowed categories masked.
	if strings.Contains(masked, "alice@helixstreet.io") || strings.Contains(masked, "HelixStreet") {
		t.Errorf("allowed categories not masked: %q", masked)
	}
	// Disallowed categories left untouched.
	if !strings.Contains(masked, "db.prod.internal") || !strings.Contains(masked, "(415) 555-2671") {
		t.Errorf("disallowed categories unexpectedly masked: %q", masked)
	}
	if stats.SpansApplied != 2 {
		t.Errorf("SpansApplied = %d; want 2", stats.SpansApplied)
	}

	// Drift detection via Shield facade.
	drifted := shield.DetectDrift("mangled UTA_" + strings.ToLower(shield.Vault().Salt()) + "_ORG_1 here")
	if len(drifted) != 1 {
		t.Errorf("expected 1 drift warning; got %v", drifted)
	}

	// ProxyMasker.NewStreamBuffer round-trip.
	sb := shield.NewStreamBuffer()
	half := len(masked) / 2
	streamOut := sb.Push(masked[:half]) + sb.Push(masked[half:]) + sb.Flush()
	if !strings.Contains(streamOut, "alice@helixstreet.io") || !strings.Contains(streamOut, "HelixStreet") {
		t.Errorf("NewStreamBuffer failed to restore: %q", streamOut)
	}
}
