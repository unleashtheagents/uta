package otel

import (
	"encoding/base64"
	"fmt"
	"os"
	"strings"
)

// PresetConfig describes a resolved OTLP/HTTP traces destination and the
// HTTP headers derived strictly from documented environment variables.
// No credentials are ever hardcoded.
type PresetConfig struct {
	Name     string
	Endpoint string
	Headers  map[string]string
	EnvVars  []string
}

const (
	defaultOTLPEndpoint       = "http://localhost:4318"
	defaultLangfuseBaseURL    = "https://cloud.langfuse.com"
	defaultBraintrustAPIURL   = "https://api.braintrust.dev"
	defaultArizeAXEndpoint    = "https://otlp.arize.com/v1/traces"
	defaultPhoenixLocalBase   = "http://localhost:6006"
	langfuseOTLPRelativePath  = "/api/public/otel/v1/traces"
	braintrustOTLPPath        = "/otel/v1/traces"
	standardOTLPTracesRelPath = "/v1/traces"
)

// PresetNames returns the sorted list of supported observability preset names.
func PresetNames() []string {
	return []string{"arize", "braintrust", "langfuse", "otlp"}
}

// ResolveFromEnv checks whether live OTLP streaming is configured via
// UTA_OTEL_PRESET or OTEL_EXPORTER_OTLP(_TRACES)_ENDPOINT. Returns
// (cfg, true, nil) when configured, (zero, false, nil) when telemetry
// streaming is unset, or an actionable error when a preset is misconfigured.
func ResolveFromEnv(lookupEnv func(string) string) (PresetConfig, bool, error) {
	if lookupEnv == nil {
		lookupEnv = os.Getenv
	}
	get := func(k string) string { return strings.TrimSpace(lookupEnv(k)) }

	if preset := get("UTA_OTEL_PRESET"); preset != "" {
		cfg, err := ResolvePreset(preset, lookupEnv)
		if err != nil {
			return PresetConfig{}, false, err
		}
		return cfg, true, nil
	}
	if get("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") != "" || get("OTEL_EXPORTER_OTLP_ENDPOINT") != "" {
		cfg, err := ResolvePreset("otlp", lookupEnv)
		if err != nil {
			return PresetConfig{}, false, err
		}
		return cfg, true, nil
	}
	return PresetConfig{}, false, nil
}

// ResolvePreset builds an OTLP/HTTP endpoint and auth header map for the named
// backend preset using lookupEnv (defaults to os.Getenv when nil). Missing
// credentials for authenticated vendor presets produce an actionable error
// naming the required environment variables.
func ResolvePreset(name string, lookupEnv func(string) string) (PresetConfig, error) {
	if lookupEnv == nil {
		lookupEnv = os.Getenv
	}
	get := func(k string) string { return strings.TrimSpace(lookupEnv(k)) }

	switch strings.ToLower(strings.TrimSpace(name)) {
	case "langfuse":
		return resolveLangfuse(get)
	case "braintrust":
		return resolveBraintrust(get)
	case "arize":
		return resolveArize(get)
	case "otlp":
		return resolveOTLP(get)
	default:
		return PresetConfig{}, fmt.Errorf("unknown otel preset %q (available: %s)",
			name, strings.Join(PresetNames(), ", "))
	}
}

func resolveLangfuse(get func(string) string) (PresetConfig, error) {
	pub := get("LANGFUSE_PUBLIC_KEY")
	sec := get("LANGFUSE_SECRET_KEY")
	var missing []string
	if pub == "" {
		missing = append(missing, "LANGFUSE_PUBLIC_KEY")
	}
	if sec == "" {
		missing = append(missing, "LANGFUSE_SECRET_KEY")
	}
	if len(missing) > 0 {
		return PresetConfig{}, fmt.Errorf("otel preset \"langfuse\": missing required env var(s): %s",
			strings.Join(missing, ", "))
	}

	base := get("LANGFUSE_BASE_URL")
	if base == "" {
		base = defaultLangfuseBaseURL
	}
	endpoint := ensurePath(base, "/api/public/otel", langfuseOTLPRelativePath)
	token := base64.StdEncoding.EncodeToString([]byte(pub + ":" + sec))
	return PresetConfig{
		Name:     "langfuse",
		Endpoint: endpoint,
		Headers: map[string]string{
			"Authorization": "Basic " + token,
		},
		EnvVars: []string{"LANGFUSE_BASE_URL", "LANGFUSE_PUBLIC_KEY", "LANGFUSE_SECRET_KEY"},
	}, nil
}

func resolveBraintrust(get func(string) string) (PresetConfig, error) {
	key := get("BRAINTRUST_API_KEY")
	if key == "" {
		return PresetConfig{}, fmt.Errorf("otel preset \"braintrust\": missing required env var: BRAINTRUST_API_KEY")
	}

	base := get("BRAINTRUST_API_URL")
	if base == "" {
		base = defaultBraintrustAPIURL
	}
	endpoint := ensurePath(base, "/otel", braintrustOTLPPath)
	headers := map[string]string{
		"Authorization": "Bearer " + key,
	}
	if parent := get("BRAINTRUST_PARENT"); parent != "" {
		headers["x-bt-parent"] = parent
	}
	return PresetConfig{
		Name:     "braintrust",
		Endpoint: endpoint,
		Headers:  headers,
		EnvVars:  []string{"BRAINTRUST_API_URL", "BRAINTRUST_API_KEY", "BRAINTRUST_PARENT"},
	}, nil
}

func resolveArize(get func(string) string) (PresetConfig, error) {
	arizeKey := get("ARIZE_API_KEY")
	phoenixKey := get("PHOENIX_API_KEY")
	if arizeKey == "" && phoenixKey == "" {
		return PresetConfig{}, fmt.Errorf("otel preset \"arize\": missing required env var: set ARIZE_API_KEY or PHOENIX_API_KEY")
	}

	override := get("PHOENIX_COLLECTOR_ENDPOINT")
	headers := map[string]string{}
	var endpoint string
	if phoenixKey != "" {
		headers["Authorization"] = "Bearer " + phoenixKey
		if override != "" {
			endpoint = ensureTracesPath(override)
		} else {
			endpoint = ensureTracesPath(defaultPhoenixLocalBase)
		}
	} else {
		headers["api_key"] = arizeKey
		if spaceID := get("ARIZE_SPACE_ID"); spaceID != "" {
			headers["arize-space-id"] = spaceID
		}
		if override != "" {
			endpoint = ensureTracesPath(override)
		} else {
			endpoint = defaultArizeAXEndpoint
		}
	}

	return PresetConfig{
		Name:     "arize",
		Endpoint: endpoint,
		Headers:  headers,
		EnvVars:  []string{"PHOENIX_COLLECTOR_ENDPOINT", "ARIZE_API_KEY", "ARIZE_SPACE_ID", "PHOENIX_API_KEY"},
	}, nil
}

func resolveOTLP(get func(string) string) (PresetConfig, error) {
	endpoint := get("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")
	if endpoint == "" {
		base := get("OTEL_EXPORTER_OTLP_ENDPOINT")
		if base == "" {
			base = defaultOTLPEndpoint
		}
		endpoint = ensureTracesPath(base)
	}

	headers, err := parseOTLPHeaders(get("OTEL_EXPORTER_OTLP_HEADERS"))
	if err != nil {
		return PresetConfig{}, fmt.Errorf("otel preset \"otlp\": %w", err)
	}
	return PresetConfig{
		Name:     "otlp",
		Endpoint: endpoint,
		Headers:  headers,
		EnvVars:  []string{"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_HEADERS"},
	}, nil
}

func ensureTracesPath(raw string) string {
	u := strings.TrimRight(raw, "/")
	if strings.HasSuffix(u, standardOTLPTracesRelPath) {
		return u
	}
	return u + standardOTLPTracesRelPath
}

func ensurePath(raw, midPrefix, fullSuffix string) string {
	u := strings.TrimRight(raw, "/")
	if strings.HasSuffix(u, standardOTLPTracesRelPath) {
		return u
	}
	if strings.HasSuffix(u, midPrefix) {
		return u + standardOTLPTracesRelPath
	}
	return u + fullSuffix
}

// parseOTLPHeaders parses the OpenTelemetry comma-separated key=value header
// list format (OTEL_EXPORTER_OTLP_HEADERS).
func parseOTLPHeaders(raw string) (map[string]string, error) {
	headers := map[string]string{}
	if raw == "" {
		return headers, nil
	}
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		k, v, ok := strings.Cut(entry, "=")
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if !ok || k == "" {
			return nil, fmt.Errorf("malformed OTEL_EXPORTER_OTLP_HEADERS entry %q (want key=value)", entry)
		}
		headers[k] = v
	}
	return headers, nil
}
