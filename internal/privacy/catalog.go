package privacy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/unleashtheagents/uta/internal/paths"
)

// ModelSpec describes a pinned Hugging Face GGUF model eligible for local
// privacy-shield span extraction via Ollama or llama-server.
//
// SHA-256 pinning policy:
//   - When SHA256 is non-empty (true for every curated default model), the
//     downloader enforces an exact match against BOTH Hugging Face's
//     X-Linked-Etag LFS digest and the streaming SHA-256 of the downloaded file.
//   - When SHA256 is empty (e.g., an explicit custom Hugging Face repo spec),
//     the downloader captures and verifies against Hugging Face's commit-pinned
//     X-Linked-Etag LFS SHA-256 (or /api/models/{repo}/revision/{rev}?blobs=true)
//     and records the verified digest in <utaHome>/models/manifest.json.
type ModelSpec struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	RepoID          string `json:"repo_id"`
	Revision        string `json:"revision"`
	Filename        string `json:"filename"`
	Quant           string `json:"quant"`
	License         string `json:"license"`
	Description     string `json:"description"`
	SizeBytes       int64  `json:"size_bytes"`
	SHA256          string `json:"sha256"`
	Default         bool   `json:"default"`
	DisableThinking bool   `json:"disable_thinking"`
}

// InstalledModel describes a locally cached model weight file under
// <utaHome>/models/ along with its SHA-256 verification status.
type InstalledModel struct {
	ID          string    `json:"id"`
	RepoID      string    `json:"repo_id"`
	Revision    string    `json:"revision"`
	Filename    string    `json:"filename"`
	Path        string    `json:"path"`
	SizeBytes   int64     `json:"size_bytes"`
	SHA256      string    `json:"sha256"`
	Verified    bool      `json:"verified"`
	VerifyError string    `json:"verify_error,omitempty"`
	InstalledAt time.Time `json:"installed_at,omitempty"`
	SourceURL   string    `json:"source_url,omitempty"`
	OllamaModel string    `json:"ollama_model,omitempty"`
}

// ModelManifest is persisted at <utaHome>/models/manifest.json to record
// commit-pinned, SHA-256-verified local GGUF downloads.
type ModelManifest struct {
	Version int                      `json:"version"`
	Models  map[string]ManifestEntry `json:"models"`
}

// ManifestEntry is a single verified model record inside ModelManifest.
type ManifestEntry struct {
	ID          string    `json:"id"`
	RepoID      string    `json:"repo_id"`
	Revision    string    `json:"revision"`
	Filename    string    `json:"filename"`
	Path        string    `json:"path"`
	SizeBytes   int64     `json:"size_bytes"`
	SHA256      string    `json:"sha256"`
	SourceURL   string    `json:"source_url,omitempty"`
	OllamaModel string    `json:"ollama_model,omitempty"`
	InstalledAt time.Time `json:"installed_at"`
}

const hfManifestVersion = 1

// hfCuratedCatalog holds ONLY live-verified Apache-2.0 / MIT Hugging Face GGUF
// models with exact commit SHAs, byte sizes, and LFS SHA-256 digests verified
// directly against Hugging Face Hub's resolve HEAD (X-Linked-Etag) and
// /api/models/{repo}/revision/{rev}?blobs=true endpoints.
var hfCuratedCatalog = []ModelSpec{
	{
		ID:              "osmosis-0.6b",
		Name:            "Osmosis Structure 0.6B (Q4_K_M)",
		RepoID:          "osmosis-ai/Osmosis-Structure-0.6B",
		Revision:        "7986fe308790f94b768060255c06823445f2922c",
		Filename:        "jsonsft-0.6b.Q4_K_M.gguf",
		Quant:           "Q4_K_M",
		License:         "apache-2.0",
		Description:     "SFT-tuned 0.6B GGUF specifically trained for strict structured JSON span extraction (~396.7 MB).",
		SizeBytes:       396700288,
		SHA256:          "97dca22c1b92665f96fe020567f2e8646ebfb749ebc04b8e39602791e760ba51",
		Default:         true,
		DisableThinking: false,
	},
	{
		ID:              "qwen3-0.6b",
		Name:            "Qwen3 0.6B Instruct (Q4_K_M)",
		RepoID:          "unsloth/Qwen3-0.6B-GGUF",
		Revision:        "50968a4468ef4233ed78cd7c3de230dd1d61a56b",
		Filename:        "Qwen3-0.6B-Q4_K_M.gguf",
		Quant:           "Q4_K_M",
		License:         "apache-2.0",
		Description:     "Fast general-purpose 0.6B GGUF SLM with reasoning disabled for low-latency entity extraction (~396.7 MB).",
		SizeBytes:       396705472,
		SHA256:          "ac2d97712095a558e31573f62f466a3f9d93990898b0ec79d7c974c1780d524a",
		Default:         false,
		DisableThinking: true,
	},
	{
		ID:              "nuextract-tiny",
		Name:            "NuExtract 1.5 Tiny (Q4_K_M)",
		RepoID:          "tinyopsec/NuExtract-1.5-tiny-GGUF",
		Revision:        "ee89f452a02d8e28cbaadb4dfa131f3360dbeaf4",
		Filename:        "model-Q4_K_M.gguf",
		Quant:           "Q4_K_M",
		License:         "mit",
		Description:     "MIT-licensed Qwen2.5-0.5B extraction fine-tune optimized for structured information extraction (~397.8 MB).",
		SizeBytes:       397807872,
		SHA256:          "067f7bac27b0ea0851133759b7b8534379e4b699b2ceb09a915da09d059969f4",
		Default:         false,
		DisableThinking: false,
	},
	{
		ID:              "qwen3-1.7b",
		Name:            "Qwen3 1.7B Instruct (Q4_K_M)",
		RepoID:          "unsloth/Qwen3-1.7B-GGUF",
		Revision:        "d7f544eead698dbd1f15126ef60b45a1e1933222",
		Filename:        "Qwen3-1.7B-Q4_K_M.gguf",
		Quant:           "Q4_K_M",
		License:         "apache-2.0",
		Description:     "Higher-recall 1.7B GGUF SLM for complex org, project, and internal hostname disambiguation (~1.11 GB).",
		SizeBytes:       1107409472,
		SHA256:          "b139949c5bd74937ad8ed8c8cf3d9ffb1e99c866c823204dc42c0d91fa181897",
		Default:         false,
		DisableThinking: true,
	},
}

// hfPermissiveLicenses enumerates commercial-friendly permissive SPDX license
// identifiers allowed in curated default model presets. Non-commercial and
// no-derivatives licenses (such as cc-by-nc-nd-4.0) are strictly rejected.
var hfPermissiveLicenses = map[string]bool{
	"apache-2.0":   true,
	"mit":          true,
	"bsd-2-clause": true,
	"bsd-3-clause": true,
	"isc":          true,
	"0bsd":         true,
	"cc0-1.0":      true,
	"unlicense":    true,
}

// IsPermissiveLicense reports whether spdx is a commercially permissive SPDX
// license allowed for curated default model presets. Non-commercial (NC),
// no-derivatives (ND, e.g. cc-by-nc-nd-4.0), copyleft, and proprietary model
// terms return false.
func IsPermissiveLicense(spdx string) bool {
	norm := strings.ToLower(strings.TrimSpace(spdx))
	if norm == "" {
		return false
	}
	if strings.Contains(norm, "-nc") || strings.Contains(norm, "-nd") || strings.Contains(norm, "non-commercial") {
		return false
	}
	return hfPermissiveLicenses[norm]
}

// CuratedModels returns a copy of all curated permissive-licensed Hugging Face
// GGUF models supported out of the box.
func CuratedModels() []ModelSpec {
	out := make([]ModelSpec, 0, len(hfCuratedCatalog))
	for _, m := range hfCuratedCatalog {
		if !IsPermissiveLicense(m.License) {
			continue
		}
		out = append(out, m)
	}
	return out
}

// LookupModel finds a curated model by its preset ID (case-insensitive).
func LookupModel(id string) (ModelSpec, bool) {
	want := strings.ToLower(strings.TrimSpace(id))
	if want == "" {
		return ModelSpec{}, false
	}
	for _, m := range hfCuratedCatalog {
		if !IsPermissiveLicense(m.License) {
			continue
		}
		if strings.ToLower(m.ID) == want {
			return m, true
		}
	}
	return ModelSpec{}, false
}

// DefaultModel returns the default curated model preset (osmosis-0.6b).
func DefaultModel() ModelSpec {
	for _, m := range hfCuratedCatalog {
		if m.Default && IsPermissiveLicense(m.License) {
			return m
		}
	}
	return hfCuratedCatalog[0]
}

// OllamaModelTag returns the deterministic local Ollama model name used when
// importing a verified GGUF into Ollama.
func OllamaModelTag(spec ModelSpec) string {
	id := hfSafePathSegment(spec.ID)
	if id == "" {
		id = "custom"
	}
	return "uta-privacy-" + strings.ToLower(id)
}

// ModelsDir returns <utaHome>/models.
func ModelsDir(utaHome string) string {
	return filepath.Join(utaHome, "models")
}

// ModelManifestPath returns <utaHome>/models/manifest.json.
func ModelManifestPath(utaHome string) string {
	return filepath.Join(ModelsDir(utaHome), "manifest.json")
}

// ModelCachePath returns the local filesystem cache path for spec:
// <utaHome>/models/<spec.ID>/<spec.Filename>. Path separators and parent
// traversal sequences in ID or Filename are sanitized.
func ModelCachePath(utaHome string, spec ModelSpec) string {
	id := hfSafePathSegment(spec.ID)
	if id == "" {
		id = hfSafePathSegment(strings.ReplaceAll(spec.RepoID, "/", "--"))
	}
	if id == "" {
		id = "model"
	}
	file := hfSafeFilename(spec.Filename)
	if file == "" {
		file = "model.gguf"
	}
	return filepath.Join(ModelsDir(utaHome), id, file)
}

// LoadModelManifest reads <utaHome>/models/manifest.json. When the file does
// not exist, an empty initialized manifest is returned without error.
func LoadModelManifest(utaHome string) (*ModelManifest, error) {
	m := &ModelManifest{
		Version: hfManifestVersion,
		Models:  map[string]ManifestEntry{},
	}
	if strings.TrimSpace(utaHome) == "" {
		return m, nil
	}
	raw, err := os.ReadFile(ModelManifestPath(utaHome))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return m, nil
		}
		return nil, fmt.Errorf("read model manifest: %w", err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return m, nil
	}
	if err := json.Unmarshal(raw, m); err != nil {
		return nil, fmt.Errorf("parse model manifest: %w", err)
	}
	if m.Version == 0 {
		m.Version = hfManifestVersion
	}
	if m.Models == nil {
		m.Models = map[string]ManifestEntry{}
	}
	return m, nil
}

// SaveModelManifest atomically writes <utaHome>/models/manifest.json.
func SaveModelManifest(utaHome string, m *ModelManifest) error {
	if strings.TrimSpace(utaHome) == "" {
		return errors.New("utaHome is required")
	}
	if m == nil {
		m = &ModelManifest{Version: hfManifestVersion, Models: map[string]ManifestEntry{}}
	}
	if m.Version == 0 {
		m.Version = hfManifestVersion
	}
	if m.Models == nil {
		m.Models = map[string]ManifestEntry{}
	}
	dir := ModelsDir(utaHome)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create models dir: %w", err)
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal model manifest: %w", err)
	}
	data = append(data, '\n')
	if err := paths.WriteFileAtomic(ModelManifestPath(utaHome), data, 0o644); err != nil {
		return fmt.Errorf("write model manifest: %w", err)
	}
	return nil
}

// UpdateManifestOllamaModel records the imported Ollama model name on an
// existing manifest entry (if present).
func UpdateManifestOllamaModel(utaHome, modelID, ollamaModel string) error {
	m, err := LoadModelManifest(utaHome)
	if err != nil {
		return err
	}
	entry, ok := m.Models[modelID]
	if !ok {
		return nil
	}
	entry.OllamaModel = strings.TrimSpace(ollamaModel)
	m.Models[modelID] = entry
	return SaveModelManifest(utaHome, m)
}

// VerifyModelFile computes the streaming SHA-256 hex digest of path and, if
// expectedSHA256 is non-empty, checks that it matches exactly.
func VerifyModelFile(path, expectedSHA256 string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	buf := make([]byte, 32*1024)
	if _, err := io.CopyBuffer(h, f, buf); err != nil {
		return "", err
	}
	actual := hex.EncodeToString(h.Sum(nil))
	want := hfNormalizeSHA256(expectedSHA256)
	if want != "" && actual != want {
		return actual, fmt.Errorf("%w: expected %s, got %s", ErrHFChecksumMismatch, want, actual)
	}
	return actual, nil
}

// ListInstalledModels returns all locally cached models found in
// <utaHome>/models/manifest.json as well as any curated model files placed
// directly in their canonical cache paths (e.g., for air-gapped installs).
func ListInstalledModels(utaHome string) ([]InstalledModel, error) {
	if strings.TrimSpace(utaHome) == "" {
		return []InstalledModel{}, nil
	}
	manifest, err := LoadModelManifest(utaHome)
	if err != nil {
		return nil, err
	}

	byID := make(map[string]InstalledModel)

	for id, entry := range manifest.Models {
		modelPath := entry.Path
		if strings.TrimSpace(modelPath) == "" {
			modelPath = ModelCachePath(utaHome, ModelSpec{
				ID:       entry.ID,
				RepoID:   entry.RepoID,
				Filename: entry.Filename,
			})
		}
		st, statErr := os.Stat(modelPath)
		if statErr != nil || st.IsDir() {
			continue
		}

		item := InstalledModel{
			ID:          entry.ID,
			RepoID:      entry.RepoID,
			Revision:    entry.Revision,
			Filename:    entry.Filename,
			Path:        modelPath,
			SizeBytes:   st.Size(),
			SHA256:      hfNormalizeSHA256(entry.SHA256),
			InstalledAt: entry.InstalledAt,
			SourceURL:   entry.SourceURL,
			OllamaModel: entry.OllamaModel,
		}
		if item.ID == "" {
			item.ID = id
		}

		// Validate size and manifest/catalog SHA-256 consistency.
		switch {
		case !hfIsHexSHA256(item.SHA256):
			item.Verified = false
			item.VerifyError = "manifest entry missing valid SHA-256 digest"
		case entry.SizeBytes > 0 && st.Size() != entry.SizeBytes:
			item.Verified = false
			item.VerifyError = fmt.Sprintf("file size mismatch: expected %d bytes, found %d bytes", entry.SizeBytes, st.Size())
		default:
			if spec, ok := LookupModel(item.ID); ok && hfNormalizeSHA256(spec.SHA256) != "" {
				if item.SHA256 != hfNormalizeSHA256(spec.SHA256) {
					item.Verified = false
					item.VerifyError = fmt.Sprintf("manifest SHA-256 %s does not match pinned catalog digest %s", item.SHA256, hfNormalizeSHA256(spec.SHA256))
				} else {
					item.Verified = true
				}
			} else {
				item.Verified = true
			}
		}

		byID[item.ID] = item
	}

	// Also detect air-gapped curated GGUF files placed on disk without manifest.json.
	for _, spec := range CuratedModels() {
		if _, exists := byID[spec.ID]; exists {
			continue
		}
		p := ModelCachePath(utaHome, spec)
		st, statErr := os.Stat(p)
		if statErr != nil || st.IsDir() {
			continue
		}
		item := InstalledModel{
			ID:        spec.ID,
			RepoID:    spec.RepoID,
			Revision:  spec.Revision,
			Filename:  spec.Filename,
			Path:      p,
			SizeBytes: st.Size(),
		}
		actual, verr := VerifyModelFile(p, spec.SHA256)
		item.SHA256 = actual
		if verr != nil {
			item.Verified = false
			item.VerifyError = verr.Error()
		} else if spec.SHA256 != "" {
			item.Verified = true
		} else {
			item.Verified = false
			item.VerifyError = "unverified local file (no manifest or pinned SHA-256)"
		}
		byID[spec.ID] = item
	}

	out := make([]InstalledModel, 0, len(byID))
	for _, item := range byID {
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// FormatModelSize formats a byte count using human-readable decimal units
// matching Hugging Face Hub file sizes (e.g., 396.7 MB, 1.11 GB).
func FormatModelSize(n int64) string {
	switch {
	case n < 0:
		return "0 B"
	case n >= 1_000_000_000:
		return fmt.Sprintf("%.2f GB", float64(n)/1_000_000_000)
	case n >= 1_000_000:
		return fmt.Sprintf("%.1f MB", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1f KB", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func hfSafePathSegment(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), ".")
	if out == "" || out == "." || out == ".." {
		return ""
	}
	return out
}

func hfSafeFilename(name string) string {
	name = strings.ReplaceAll(strings.TrimSpace(name), "\\", "/")
	base := filepath.Base(name)
	if base == "." || base == ".." || base == "/" || base == "" {
		return ""
	}
	return hfSafePathSegment(base)
}

func hfNormalizeSHA256(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "W/")
	s = strings.TrimPrefix(s, "w/")
	s = strings.Trim(s, `"'`)
	s = strings.TrimPrefix(strings.ToLower(s), "sha256:")
	return strings.TrimSpace(s)
}

func hfIsHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func hfLooksLikeCommitSHA(rev string) bool {
	rev = strings.ToLower(strings.TrimSpace(rev))
	if len(rev) < 7 || len(rev) > 40 {
		return false
	}
	for i := 0; i < len(rev); i++ {
		c := rev[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}
