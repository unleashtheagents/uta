package otel

import (
	"encoding/base64"
	"strings"
	"testing"
)

func mapEnv(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestPresetNames(t *testing.T) {
	names := PresetNames()
	want := "arize,braintrust,langfuse,otlp"
	if strings.Join(names, ",") != want {
		t.Fatalf("PresetNames() = %v, want %s", names, want)
	}
	// Mutating the returned slice must not affect subsequent calls.
	names[0] = "mutated"
	if PresetNames()[0] != "arize" {
		t.Fatal("PresetNames returned a shared mutable slice")
	}
}

func TestResolvePreset_Langfuse(t *testing.T) {
	cfg, err := ResolvePreset("langfuse", mapEnv(map[string]string{
		"LANGFUSE_PUBLIC_KEY": "pk-lf-123",
		"LANGFUSE_SECRET_KEY": "sk-lf-456",
	}))
	if err != nil {
		t.Fatalf("ResolvePreset(langfuse): %v", err)
	}
	if cfg.Endpoint != "https://cloud.langfuse.com/api/public/otel/v1/traces" {
		t.Errorf("Endpoint = %q", cfg.Endpoint)
	}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("pk-lf-123:sk-lf-456"))
	if cfg.Headers["Authorization"] != wantAuth {
		t.Errorf("Authorization = %q, want %q", cfg.Headers["Authorization"], wantAuth)
	}

	// Custom self-hosted base URLs (host, mid-path, full URL).
	cases := []struct {
		base string
		want string
	}{
		{"https://langfuse.internal:3000", "https://langfuse.internal:3000/api/public/otel/v1/traces"},
		{"https://us.cloud.langfuse.com/api/public/otel/", "https://us.cloud.langfuse.com/api/public/otel/v1/traces"},
		{"https://custom.local/api/public/otel/v1/traces", "https://custom.local/api/public/otel/v1/traces"},
	}
	for _, tc := range cases {
		got, err := ResolvePreset(" LANGFUSE ", mapEnv(map[string]string{
			"LANGFUSE_BASE_URL":   tc.base,
			"LANGFUSE_PUBLIC_KEY": "pk",
			"LANGFUSE_SECRET_KEY": "sk",
		}))
		if err != nil {
			t.Fatalf("base=%s: %v", tc.base, err)
		}
		if got.Endpoint != tc.want {
			t.Errorf("base=%s: Endpoint = %q, want %q", tc.base, got.Endpoint, tc.want)
		}
	}

	// Missing creds.
	for _, tc := range []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{}, "LANGFUSE_PUBLIC_KEY, LANGFUSE_SECRET_KEY"},
		{map[string]string{"LANGFUSE_PUBLIC_KEY": "pk"}, "LANGFUSE_SECRET_KEY"},
		{map[string]string{"LANGFUSE_SECRET_KEY": "sk"}, "LANGFUSE_PUBLIC_KEY"},
	} {
		if _, err := ResolvePreset("langfuse", mapEnv(tc.env)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("env=%v: want error containing %q, got %v", tc.env, tc.want, err)
		}
	}
}

func TestResolvePreset_Braintrust(t *testing.T) {
	cfg, err := ResolvePreset("braintrust", mapEnv(map[string]string{
		"BRAINTRUST_API_KEY": "bt-secret",
		"BRAINTRUST_PARENT":  "project_id:abc",
	}))
	if err != nil {
		t.Fatalf("ResolvePreset(braintrust): %v", err)
	}
	if cfg.Endpoint != "https://api.braintrust.dev/otel/v1/traces" {
		t.Errorf("Endpoint = %q", cfg.Endpoint)
	}
	if cfg.Headers["Authorization"] != "Bearer bt-secret" {
		t.Errorf("Authorization = %q", cfg.Headers["Authorization"])
	}
	if cfg.Headers["x-bt-parent"] != "project_id:abc" {
		t.Errorf("x-bt-parent = %q", cfg.Headers["x-bt-parent"])
	}

	override, err := ResolvePreset("braintrust", mapEnv(map[string]string{
		"BRAINTRUST_API_URL": "https://api-eu.braintrust.dev/",
		"BRAINTRUST_API_KEY": "bt-eu",
	}))
	if err != nil {
		t.Fatalf("override: %v", err)
	}
	if override.Endpoint != "https://api-eu.braintrust.dev/otel/v1/traces" {
		t.Errorf("Endpoint = %q", override.Endpoint)
	}
	if _, ok := override.Headers["x-bt-parent"]; ok {
		t.Errorf("x-bt-parent must be omitted when unset")
	}

	if _, err := ResolvePreset("braintrust", mapEnv(map[string]string{})); err == nil || !strings.Contains(err.Error(), "BRAINTRUST_API_KEY") {
		t.Errorf("expected missing BRAINTRUST_API_KEY error, got %v", err)
	}
}

func TestResolvePreset_Arize(t *testing.T) {
	// Arize AX mode.
	ax, err := ResolvePreset("arize", mapEnv(map[string]string{
		"ARIZE_API_KEY":  "ax-key",
		"ARIZE_SPACE_ID": "space-9",
	}))
	if err != nil {
		t.Fatalf("ResolvePreset(arize AX): %v", err)
	}
	if ax.Endpoint != "https://otlp.arize.com/v1/traces" {
		t.Errorf("AX Endpoint = %q", ax.Endpoint)
	}
	if ax.Headers["api_key"] != "ax-key" || ax.Headers["arize-space-id"] != "space-9" {
		t.Errorf("AX Headers = %v", ax.Headers)
	}

	// Phoenix mode with custom collector endpoint.
	phx, err := ResolvePreset("arize", mapEnv(map[string]string{
		"PHOENIX_API_KEY":            "phx-token",
		"PHOENIX_COLLECTOR_ENDPOINT": "https://phoenix.internal:6006/",
	}))
	if err != nil {
		t.Fatalf("ResolvePreset(arize Phoenix): %v", err)
	}
	if phx.Endpoint != "https://phoenix.internal:6006/v1/traces" {
		t.Errorf("Phoenix Endpoint = %q", phx.Endpoint)
	}
	if phx.Headers["Authorization"] != "Bearer phx-token" {
		t.Errorf("Phoenix Headers = %v", phx.Headers)
	}

	// Phoenix default local endpoint.
	phxLocal, err := ResolvePreset("arize", mapEnv(map[string]string{
		"PHOENIX_API_KEY": "phx-token",
	}))
	if err != nil {
		t.Fatalf("ResolvePreset(arize Phoenix local): %v", err)
	}
	if phxLocal.Endpoint != "http://localhost:6006/v1/traces" {
		t.Errorf("Phoenix local Endpoint = %q", phxLocal.Endpoint)
	}

	if _, err := ResolvePreset("arize", mapEnv(map[string]string{})); err == nil ||
		!strings.Contains(err.Error(), "ARIZE_API_KEY") || !strings.Contains(err.Error(), "PHOENIX_API_KEY") {
		t.Errorf("expected missing Arize/Phoenix key error, got %v", err)
	}
}

func TestResolvePreset_OTLP(t *testing.T) {
	def, err := ResolvePreset("otlp", mapEnv(map[string]string{}))
	if err != nil {
		t.Fatalf("ResolvePreset(otlp default): %v", err)
	}
	if def.Endpoint != "http://localhost:4318/v1/traces" || len(def.Headers) != 0 {
		t.Errorf("default otlp = %+v", def)
	}

	custom, err := ResolvePreset("otlp", mapEnv(map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": "https://collector.example.com:4318",
		"OTEL_EXPORTER_OTLP_HEADERS":  "Authorization=Bearer abc==, x-tenant=team-1",
	}))
	if err != nil {
		t.Fatalf("ResolvePreset(otlp custom): %v", err)
	}
	if custom.Endpoint != "https://collector.example.com:4318/v1/traces" {
		t.Errorf("Endpoint = %q", custom.Endpoint)
	}
	if custom.Headers["Authorization"] != "Bearer abc==" || custom.Headers["x-tenant"] != "team-1" {
		t.Errorf("Headers = %v", custom.Headers)
	}

	// Signal-specific traces endpoint takes precedence verbatim.
	exact, err := ResolvePreset("otlp", mapEnv(map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT":        "https://ignored.example.com",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "https://traces.example.com/custom/ingest",
	}))
	if err != nil {
		t.Fatalf("ResolvePreset(otlp exact): %v", err)
	}
	if exact.Endpoint != "https://traces.example.com/custom/ingest" {
		t.Errorf("Endpoint = %q", exact.Endpoint)
	}

	// Malformed header entry.
	if _, err := ResolvePreset("otlp", mapEnv(map[string]string{
		"OTEL_EXPORTER_OTLP_HEADERS": "no-equals-sign",
	})); err == nil || !strings.Contains(err.Error(), "malformed") {
		t.Errorf("expected malformed header error, got %v", err)
	}
}

func TestResolvePreset_UnknownAndNilLookup(t *testing.T) {
	if _, err := ResolvePreset("datadog", mapEnv(map[string]string{})); err == nil || !strings.Contains(err.Error(), "langfuse") {
		t.Errorf("expected unknown preset error listing available presets, got %v", err)
	}

	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:4318")
	cfg, err := ResolvePreset("otlp", nil)
	if err != nil {
		t.Fatalf("ResolvePreset(otlp, nil): %v", err)
	}
	if cfg.Endpoint != "http://127.0.0.1:4318/v1/traces" {
		t.Errorf("Endpoint = %q", cfg.Endpoint)
	}
}
