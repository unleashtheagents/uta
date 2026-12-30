package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/unleashtheagents/uta/internal/redact"
)

const (
	// MaxPrivacyTestTextBytes caps POST /api/privacy/test input payloads at 64 KiB.
	MaxPrivacyTestTextBytes = 64 * 1024

	// Privacy shield modes accepted by POST /api/privacy/test and POST /api/runs.
	PrivacyModeOff           = "off"
	PrivacyModeDeterministic = "deterministic"
	PrivacyModeHybrid        = "hybrid"
)

var safePrivacyModelIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// PrivacyStatusView describes Local Privacy Shield readiness, active
// configuration, and local runtime availability for GET /api/privacy/status.
// It intentionally never exposes raw vaulted values or secrets.
type PrivacyStatusView struct {
	Available        bool     `json:"available"`
	Mode             string   `json:"mode"`
	VaultMode        string   `json:"vault_mode"`
	FailClosed       bool     `json:"fail_closed"`
	ModelPreset      string   `json:"model_preset"`
	Runtime          string   `json:"runtime"`
	OllamaAvailable  bool     `json:"ollama_available"`
	LlamaServerPath  string   `json:"llama_server_path"`
	InstalledModels  []string `json:"installed_models"`
	CustomTermsCount int      `json:"custom_terms_count"`
	ConfigSources    []string `json:"config_sources"`
}

// PrivacyModelView describes one curated Hugging Face GGUF model entry
// surfaced by GET /api/privacy/models.
type PrivacyModelView struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	RepoID         string `json:"repo_id"`
	Revision       string `json:"revision"`
	Filename       string `json:"filename"`
	License        string `json:"license"`
	SizeBytes      int64  `json:"size_bytes"`
	Installed      bool   `json:"installed"`
	VerifiedSHA256 string `json:"verified_sha256"`
	Default        bool   `json:"default"`
	Description    string `json:"description"`
}

// PrivacyTestView describes a local dry-run anonymize + restore round-trip
// returned by POST /api/privacy/test.
type PrivacyTestView struct {
	Mode           string         `json:"mode"`
	Masked         string         `json:"masked"`
	Restored       string         `json:"restored"`
	RoundTripOK    bool           `json:"round_trip_ok"`
	CategoryCounts map[string]int `json:"category_counts"`
	Warnings       []string       `json:"warnings"`
}

// PrivacySetupView describes the verified result of an explicit user-triggered
// Hugging Face model download and runtime registration via POST /api/privacy/setup.
type PrivacySetupView struct {
	ModelID          string `json:"model_id"`
	RepoID           string `json:"repo_id"`
	Revision         string `json:"revision"`
	LocalPath        string `json:"local_path"`
	SHA256           string `json:"sha256"`
	BytesDownloaded  int64  `json:"bytes_downloaded"`
	OllamaRegistered bool   `json:"ollama_registered"`
	Runtime          string `json:"runtime"`
}

// PrivacyController is the optional host hook on web.Deps that Wave 2 wires
// to internal/privacy for Local Privacy Shield status, curated Hugging Face
// model catalog/setup, and interactive local dry-run anonymization tests.
type PrivacyController interface {
	Status(ctx context.Context) (*PrivacyStatusView, error)
	Models(ctx context.Context) ([]PrivacyModelView, error)
	TestMask(ctx context.Context, text, mode string) (*PrivacyTestView, error)
	SetupModel(ctx context.Context, modelID, runtime string) (*PrivacySetupView, error)
}

func (s *Server) registerPrivacyRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/privacy/status", s.handlePrivacyStatus)
	mux.HandleFunc("GET /api/privacy/models", s.handlePrivacyModels)
	mux.HandleFunc("POST /api/privacy/test", s.handlePrivacyTest)
	mux.HandleFunc("POST /api/privacy/setup", s.handlePrivacySetup)
}

// normalizePrivacyShieldMode validates and normalizes optional privacy_shield
// mode values ("", "off", "deterministic", "hybrid").
func normalizePrivacyShieldMode(raw string) (string, bool) {
	m := strings.ToLower(strings.TrimSpace(raw))
	switch m {
	case "", PrivacyModeOff, PrivacyModeDeterministic, PrivacyModeHybrid:
		return m, true
	default:
		return "", false
	}
}

func normalizePrivacyRuntime(raw string) (string, bool) {
	rt := strings.ToLower(strings.TrimSpace(raw))
	switch rt {
	case "":
		return "auto", true
	case "auto", "ollama", "llama-server":
		return rt, true
	default:
		return "", false
	}
}

func isSafePrivacyModelID(id string) bool {
	id = strings.TrimSpace(id)
	if !isSafeID(id) {
		return false
	}
	return safePrivacyModelIDRe.MatchString(id)
}

func defaultCuratedPrivacyModels() []PrivacyModelView {
	return []PrivacyModelView{
		{
			ID:          "osmosis-0.6b",
			Name:        "Osmosis Structure 0.6B (Q4_K_M)",
			RepoID:      "osmosis-ai/Osmosis-Structure-0.6B",
			Revision:    "7986fe308790",
			Filename:    "jsonsft-0.6b.Q4_K_M.gguf",
			License:     "apache-2.0",
			SizeBytes:   415970099,
			Default:     true,
			Description: "SFT-tuned specifically for strict structured JSON entity span extraction (default preset).",
		},
		{
			ID:          "qwen3-0.6b",
			Name:        "Qwen3 0.6B (Q4_K_M)",
			RepoID:      "unsloth/Qwen3-0.6B-GGUF",
			Revision:    "50968a4468ef",
			Filename:    "Qwen3-0.6B-Q4_K_M.gguf",
			License:     "apache-2.0",
			SizeBytes:   415970099,
			Description: "Fast general 0.6B SLM with thinking disabled for low-latency JSON span extraction.",
		},
		{
			ID:          "nuextract-tiny",
			Name:        "NuExtract 1.5 Tiny (Q4_K_M)",
			RepoID:      "tinyopsec/NuExtract-1.5-tiny-GGUF",
			Revision:    "ee89f452a02d",
			Filename:    "model-Q4_K_M.gguf",
			License:     "mit",
			SizeBytes:   417123532,
			Description: "Compact MIT-licensed extraction fine-tune derived from Qwen2.5-0.5B.",
		},
		{
			ID:          "qwen3-1.7b",
			Name:        "Qwen3 1.7B (Q4_K_M)",
			RepoID:      "unsloth/Qwen3-1.7B-GGUF",
			Revision:    "d7f544eead69",
			Filename:    "Qwen3-1.7B-Q4_K_M.gguf",
			License:     "apache-2.0",
			SizeBytes:   1161193062,
			Description: "Higher-recall 1.7B SLM for complex code/business entity disambiguation.",
		},
	}
}

func (s *Server) handlePrivacyStatus(w http.ResponseWriter, r *http.Request) {
	if s.deps.Privacy == nil {
		writeJSONRedacted(w, http.StatusOK, PrivacyStatusView{
			Available:        false,
			Mode:             PrivacyModeOff,
			VaultMode:        "ephemeral",
			FailClosed:       true,
			ModelPreset:      "osmosis-0.6b",
			Runtime:          "auto",
			OllamaAvailable:  false,
			LlamaServerPath:  "",
			InstalledModels:  []string{},
			CustomTermsCount: 0,
			ConfigSources:    []string{},
		})
		return
	}

	st, err := s.deps.Privacy.Status(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "privacy status failed: "+err.Error())
		return
	}
	var out PrivacyStatusView
	if st != nil {
		out = *st
	}
	out.Available = true
	if strings.TrimSpace(out.Mode) == "" {
		out.Mode = PrivacyModeOff
	}
	if strings.TrimSpace(out.VaultMode) == "" {
		out.VaultMode = "ephemeral"
	}
	if strings.TrimSpace(out.Runtime) == "" {
		out.Runtime = "auto"
	}
	if out.InstalledModels == nil {
		out.InstalledModels = []string{}
	}
	if out.ConfigSources == nil {
		out.ConfigSources = []string{}
	}
	writeJSONRedacted(w, http.StatusOK, out)
}

func (s *Server) handlePrivacyModels(w http.ResponseWriter, r *http.Request) {
	if s.deps.Privacy == nil {
		defaults := defaultCuratedPrivacyModels()
		writeJSONRedacted(w, http.StatusOK, map[string]any{
			"available": false,
			"models":    defaults,
			"count":     len(defaults),
		})
		return
	}

	models, err := s.deps.Privacy.Models(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "privacy models failed: "+err.Error())
		return
	}
	if models == nil {
		models = []PrivacyModelView{}
	}
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"available": true,
		"models":    models,
		"count":     len(models),
	})
}

// writeJSONSecretRedacted writes a JSON response scrubbing hard secrets via
// redact.String without applying optional env-wide PII redaction, so the local
// dry-run anonymizer tester can display round-tripped sample PII accurately.
func writeJSONSecretRedacted(w http.ResponseWriter, status int, v any) {
	clean, _ := redact.String(jsonDump(v))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, clean)
}

func classifyPrivacyErrStatus(err error) int {
	if err == nil {
		return http.StatusOK
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return http.StatusGatewayTimeout
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "unknown model"),
		strings.Contains(msg, "invalid mode"),
		strings.Contains(msg, "invalid runtime"),
		strings.Contains(msg, "invalid model"),
		strings.Contains(msg, "unsupported license"):
		return http.StatusBadRequest
	case strings.Contains(msg, "offline"),
		strings.Contains(msg, "unavailable"),
		strings.Contains(msg, "fail-closed"),
		strings.Contains(msg, "fail closed"):
		return http.StatusServiceUnavailable
	case strings.Contains(msg, "checksum"),
		strings.Contains(msg, "sha256"),
		strings.Contains(msg, "sha-256"):
		return http.StatusBadGateway
	default:
		return http.StatusInternalServerError
	}
}

func (s *Server) handlePrivacyTest(w http.ResponseWriter, r *http.Request) {
	if !s.isSameOriginRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	if s.deps.Privacy == nil {
		writeJSONError(w, http.StatusNotImplemented, "local privacy shield controller is not configured on this server")
		return
	}

	var req struct {
		Text string `json:"text"`
		Mode string `json:"mode"`
	}
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		writeDecodeJSONError(w, err)
		return
	}
	if len(req.Text) > MaxPrivacyTestTextBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("text exceeds maximum length (%d bytes / 64 KiB)", MaxPrivacyTestTextBytes))
		return
	}
	if strings.TrimSpace(req.Text) == "" {
		writeJSONError(w, http.StatusBadRequest, "text is required")
		return
	}
	mode, ok := normalizePrivacyShieldMode(req.Mode)
	if !ok {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid mode %q: must be off, deterministic, or hybrid", req.Mode))
		return
	}

	res, err := s.deps.Privacy.TestMask(r.Context(), req.Text, mode)
	if err != nil {
		writeJSONError(w, classifyPrivacyErrStatus(err), "privacy test failed: "+err.Error())
		return
	}
	var out PrivacyTestView
	if res != nil {
		out = *res
	}
	if out.Mode == "" {
		out.Mode = mode
	}
	if out.CategoryCounts == nil {
		out.CategoryCounts = map[string]int{}
	}
	if out.Warnings == nil {
		out.Warnings = []string{}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSONSecretRedacted(w, http.StatusOK, out)
}

func (s *Server) handlePrivacySetup(w http.ResponseWriter, r *http.Request) {
	if !s.isSameOriginRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	if s.deps.Privacy == nil {
		writeJSONError(w, http.StatusNotImplemented, "local privacy shield controller is not configured on this server")
		return
	}

	var req struct {
		Model   string `json:"model"`
		ModelID string `json:"model_id"`
		Runtime string `json:"runtime"`
	}
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		writeDecodeJSONError(w, err)
		return
	}
	modelID := strings.TrimSpace(req.Model)
	if modelID == "" {
		modelID = strings.TrimSpace(req.ModelID)
	}
	if !isSafePrivacyModelID(modelID) {
		writeJSONError(w, http.StatusBadRequest, "invalid or missing model ID")
		return
	}
	runtime, ok := normalizePrivacyRuntime(req.Runtime)
	if !ok {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid runtime %q: must be auto, ollama, or llama-server", req.Runtime))
		return
	}

	res, err := s.deps.Privacy.SetupModel(r.Context(), modelID, runtime)
	if err != nil {
		writeJSONError(w, classifyPrivacyErrStatus(err), "privacy model setup failed: "+err.Error())
		return
	}
	var out PrivacySetupView
	if res != nil {
		out = *res
	}
	if out.ModelID == "" {
		out.ModelID = modelID
	}
	if out.Runtime == "" {
		out.Runtime = runtime
	}
	s.hub.Notify()
	w.Header().Set("Cache-Control", "no-store")
	writeJSONRedacted(w, http.StatusOK, out)
}
