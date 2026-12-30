package privacy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func hfTestSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestCatalogCuratedModelsPermissiveAndPinned(t *testing.T) {
	models := CuratedModels()
	if len(models) != 4 {
		t.Fatalf("CuratedModels len = %d, want 4", len(models))
	}

	wantIDs := map[string]struct {
		repo            string
		revPrefix       string
		file            string
		license         string
		def             bool
		disableThinking bool
	}{
		"osmosis-0.6b": {
			repo:            "osmosis-ai/Osmosis-Structure-0.6B",
			revPrefix:       "7986fe308790",
			file:            "jsonsft-0.6b.Q4_K_M.gguf",
			license:         "apache-2.0",
			def:             true,
			disableThinking: false,
		},
		"qwen3-0.6b": {
			repo:            "unsloth/Qwen3-0.6B-GGUF",
			revPrefix:       "50968a4468ef",
			file:            "Qwen3-0.6B-Q4_K_M.gguf",
			license:         "apache-2.0",
			def:             false,
			disableThinking: true,
		},
		"nuextract-tiny": {
			repo:            "tinyopsec/NuExtract-1.5-tiny-GGUF",
			revPrefix:       "ee89f452a02d",
			file:            "model-Q4_K_M.gguf",
			license:         "mit",
			def:             false,
			disableThinking: false,
		},
		"qwen3-1.7b": {
			repo:            "unsloth/Qwen3-1.7B-GGUF",
			revPrefix:       "d7f544eead69",
			file:            "Qwen3-1.7B-Q4_K_M.gguf",
			license:         "apache-2.0",
			def:             false,
			disableThinking: true,
		},
	}

	defaultCount := 0
	for _, m := range models {
		w, ok := wantIDs[m.ID]
		if !ok {
			t.Fatalf("unexpected curated model ID %q", m.ID)
		}
		if m.RepoID != w.repo {
			t.Errorf("%s RepoID = %q, want %q", m.ID, m.RepoID, w.repo)
		}
		if !strings.HasPrefix(m.Revision, w.revPrefix) {
			t.Errorf("%s Revision = %q, want prefix %q", m.ID, m.Revision, w.revPrefix)
		}
		if m.Filename != w.file {
			t.Errorf("%s Filename = %q, want %q", m.ID, m.Filename, w.file)
		}
		if m.License != w.license {
			t.Errorf("%s License = %q, want %q", m.ID, m.License, w.license)
		}
		if !IsPermissiveLicense(m.License) {
			t.Errorf("%s License %q failed IsPermissiveLicense", m.ID, m.License)
		}
		if m.Default != w.def {
			t.Errorf("%s Default = %v, want %v", m.ID, m.Default, w.def)
		}
		if m.Default {
			defaultCount++
		}
		if m.DisableThinking != w.disableThinking {
			t.Errorf("%s DisableThinking = %v, want %v", m.ID, m.DisableThinking, w.disableThinking)
		}
		if m.SizeBytes <= 0 {
			t.Errorf("%s SizeBytes = %d, want > 0", m.ID, m.SizeBytes)
		}
		if !hfIsHexSHA256(m.SHA256) {
			t.Errorf("%s SHA256 = %q, want valid 64-hex digest", m.ID, m.SHA256)
		}
	}
	if defaultCount != 1 {
		t.Fatalf("default model count = %d, want 1", defaultCount)
	}

	def := DefaultModel()
	if def.ID != "osmosis-0.6b" {
		t.Fatalf("DefaultModel().ID = %q, want osmosis-0.6b", def.ID)
	}

	// Mutating returned slice must not affect catalog.
	models[0].ID = "mutated"
	if got, ok := LookupModel("OSMOSIS-0.6B"); !ok || got.ID != "osmosis-0.6b" {
		t.Fatalf("LookupModel(OSMOSIS-0.6B) = (%+v, %v), want osmosis-0.6b", got, ok)
	}
	if _, ok := LookupModel("nonexistent-model"); ok {
		t.Fatalf("LookupModel(nonexistent-model) unexpectedly succeeded")
	}
}

func TestCatalogIsPermissiveLicense(t *testing.T) {
	allowed := []string{"apache-2.0", "Apache-2.0", "MIT", "mit", "bsd-2-clause", "bsd-3-clause", "isc", "0bsd", "cc0-1.0", "unlicense"}
	for _, lic := range allowed {
		if !IsPermissiveLicense(lic) {
			t.Errorf("IsPermissiveLicense(%q) = false, want true", lic)
		}
	}

	rejected := []string{"", "cc-by-nc-nd-4.0", "CC-BY-NC-ND-4.0", "cc-by-nc-4.0", "cc-by-nd-4.0", "gemma", "llama3", "nvidia-open-model-license", "gpl-3.0", "agpl-3.0"}
	for _, lic := range rejected {
		if IsPermissiveLicense(lic) {
			t.Errorf("IsPermissiveLicense(%q) = true, want false", lic)
		}
	}
}

func TestCatalogModelCachePathAndListInstalled(t *testing.T) {
	home := t.TempDir()
	spec := DefaultModel()
	got := ModelCachePath(home, spec)
	want := filepath.Join(home, "models", "osmosis-0.6b", "jsonsft-0.6b.Q4_K_M.gguf")
	if got != want {
		t.Fatalf("ModelCachePath = %q, want %q", got, want)
	}

	// Sanitize path traversal inputs.
	unsafe := ModelCachePath(home, ModelSpec{ID: "../../etc", Filename: "../../passwd"})
	if !strings.HasPrefix(unsafe, filepath.Join(home, "models")+string(filepath.Separator)) {
		t.Fatalf("unsafe ModelCachePath escaped models dir: %q", unsafe)
	}

	// Populate a manifest entry + file on disk and verify ListInstalledModels.
	payload := []byte("fake gguf model content for manifest check")
	digest := hfTestSHA256(payload)
	customPath := ModelCachePath(home, ModelSpec{ID: "custom-model", Filename: "custom.gguf"})
	if err := os.MkdirAll(filepath.Dir(customPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(customPath, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	m := &ModelManifest{
		Version: 1,
		Models: map[string]ManifestEntry{
			"custom-model": {
				ID:          "custom-model",
				RepoID:      "org/custom",
				Revision:    "1234567890ab",
				Filename:    "custom.gguf",
				Path:        customPath,
				SizeBytes:   int64(len(payload)),
				SHA256:      digest,
				InstalledAt: time.Now().UTC(),
			},
		},
	}
	if err := SaveModelManifest(home, m); err != nil {
		t.Fatalf("SaveModelManifest: %v", err)
	}

	installed, err := ListInstalledModels(home)
	if err != nil {
		t.Fatalf("ListInstalledModels: %v", err)
	}
	if len(installed) != 1 || !installed[0].Verified || installed[0].SHA256 != digest {
		t.Fatalf("ListInstalledModels = %+v, want 1 verified custom-model", installed)
	}

	// Corrupt size on disk -> Verified must flip to false.
	if err := os.WriteFile(customPath, append(payload, 'X'), 0o644); err != nil {
		t.Fatal(err)
	}
	installed, err = ListInstalledModels(home)
	if err != nil {
		t.Fatalf("ListInstalledModels after size change: %v", err)
	}
	if len(installed) != 1 || installed[0].Verified {
		t.Fatalf("expected unverified after size mismatch, got %+v", installed)
	}
}

func TestHFProbeCapturesLinkedHeadersWithoutFollowingRedirect(t *testing.T) {
	t.Setenv("UTA_OFFLINE", "")
	t.Setenv("HF_TOKEN", "")

	payload := bytes.Repeat([]byte("GGUF-PAYLOAD-DATA-"), 200)
	digest := hfTestSHA256(payload)
	fullCommit := "7986fe308790f94b768060255c06823445f2922c"

	var cdnHits atomic.Int32
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cdnHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer cdnSrv.Close()

	var gotAuth string
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead {
			t.Errorf("expected HEAD probe, got %s", r.Method)
		}
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Location", cdnSrv.URL+"/xet-bridge/blob.gguf")
		w.Header().Set("X-Repo-Commit", fullCommit)
		w.Header().Set("X-Linked-Etag", fmt.Sprintf("%q", digest))
		w.Header().Set("X-Linked-Size", strconv.Itoa(len(payload)))
		w.Header().Set("Accept-Ranges", "bytes")
		// Simulate HF 302 tiny redirect body Content-Length (must NOT override X-Linked-Size!).
		w.Header().Set("Content-Length", "1080")
		w.WriteHeader(http.StatusFound)
	}))
	defer hubSrv.Close()

	dl := &HFDownloader{
		BaseURL: hubSrv.URL,
		Token:   "hf_probe_secret",
	}
	spec := ModelSpec{
		ID:       "test-model",
		RepoID:   "osmosis-ai/Osmosis-Structure-0.6B",
		Revision: "7986fe308790",
		Filename: "jsonsft-0.6b.Q4_K_M.gguf",
		SHA256:   digest,
	}

	probe, err := dl.Probe(context.Background(), spec)
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if cdnHits.Load() != 0 {
		t.Fatalf("CDN was hit %d times during Probe; redirect must not be followed", cdnHits.Load())
	}
	if gotAuth != "Bearer hf_probe_secret" {
		t.Fatalf("HF Hub Authorization = %q, want Bearer token", gotAuth)
	}
	if probe.StatusCode != http.StatusFound {
		t.Errorf("StatusCode = %d, want 302", probe.StatusCode)
	}
	if probe.LinkedETag != digest {
		t.Errorf("LinkedETag = %q, want %q", probe.LinkedETag, digest)
	}
	if probe.ExpectedSHA != digest {
		t.Errorf("ExpectedSHA = %q, want %q", probe.ExpectedSHA, digest)
	}
	if probe.RepoCommit != fullCommit {
		t.Errorf("RepoCommit = %q, want %q", probe.RepoCommit, fullCommit)
	}
	if probe.SizeBytes != int64(len(payload)) {
		t.Errorf("SizeBytes = %d, want %d (must prefer X-Linked-Size over 302 Content-Length)", probe.SizeBytes, len(payload))
	}
	if !probe.AcceptRanges {
		t.Errorf("AcceptRanges = false, want true")
	}
	if probe.DownloadURL != cdnSrv.URL+"/xet-bridge/blob.gguf" {
		t.Errorf("DownloadURL = %q, want %q", probe.DownloadURL, cdnSrv.URL+"/xet-bridge/blob.gguf")
	}
}

func TestHFProbeRejectsPinnedDigestOrCommitMismatch(t *testing.T) {
	t.Setenv("UTA_OFFLINE", "")
	t.Setenv("HF_TOKEN", "")

	realSHA := hfTestSHA256([]byte("real"))
	wrongSHA := hfTestSHA256([]byte("tampered"))

	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Repo-Commit", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
		w.Header().Set("X-Linked-Etag", fmt.Sprintf("%q", wrongSHA))
		w.Header().Set("X-Linked-Size", "4")
		w.Header().Set("Location", "https://cdn.example.invalid/blob")
		w.WriteHeader(http.StatusFound)
	}))
	defer hubSrv.Close()

	dl := &HFDownloader{BaseURL: hubSrv.URL}

	// Mismatched SHA-256.
	_, err := dl.Probe(context.Background(), ModelSpec{
		ID:       "m1",
		RepoID:   "org/repo",
		Revision: "aaaaaaaaaaaa",
		Filename: "m.gguf",
		SHA256:   realSHA,
	})
	if !errors.Is(err, ErrHFChecksumMismatch) {
		t.Fatalf("Probe with mismatched SHA256 err = %v, want ErrHFChecksumMismatch", err)
	}

	// Mismatched pinned commit SHA.
	_, err = dl.Probe(context.Background(), ModelSpec{
		ID:       "m2",
		RepoID:   "org/repo",
		Revision: "bbbbbbbbbbbb",
		Filename: "m.gguf",
		SHA256:   wrongSHA,
	})
	if !errors.Is(err, ErrHFChecksumMismatch) {
		t.Fatalf("Probe with mismatched commit err = %v, want ErrHFChecksumMismatch", err)
	}
}

func TestHFDownloadStripsAuthHeaderOnCrossOriginCDNRedirect(t *testing.T) {
	t.Setenv("UTA_OFFLINE", "")
	t.Setenv("HF_TOKEN", "")

	payload := bytes.Repeat([]byte("VERIFIED-GGUF-WEIGHTS-0123456789"), 256)
	digest := hfTestSHA256(payload)

	// Two-hop cross-origin CDN chain (Hub -> CDN1 -> CDN2) to prove Authorization
	// is stripped both on the initial cross-origin GET AND on secondary hops.
	var cdn2Auth string
	cdn2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cdn2Auth = r.Header.Get("Authorization")
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer cdn2.Close()

	var cdn1Auth string
	cdn1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cdn1Auth = r.Header.Get("Authorization")
		http.Redirect(w, r, cdn2.URL+"/final.gguf", http.StatusTemporaryRedirect)
	}))
	defer cdn1.Close()

	var hubAuth string
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hubAuth = r.Header.Get("Authorization")
		w.Header().Set("Location", cdn1.URL+"/hop1.gguf")
		w.Header().Set("X-Repo-Commit", "7986fe308790f94b768060255c06823445f2922c")
		w.Header().Set("X-Linked-Etag", fmt.Sprintf("%q", digest))
		w.Header().Set("X-Linked-Size", strconv.Itoa(len(payload)))
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusFound)
	}))
	defer hub.Close()

	home := t.TempDir()
	dl := &HFDownloader{
		BaseURL: hub.URL,
		Token:   "hf_super_secret_token",
	}
	spec := ModelSpec{
		ID:       "osmosis-0.6b",
		RepoID:   "osmosis-ai/Osmosis-Structure-0.6B",
		Revision: "7986fe308790",
		Filename: "jsonsft-0.6b.Q4_K_M.gguf",
		SHA256:   digest,
	}

	var stages []string
	res, err := dl.Download(context.Background(), spec, home, func(p DownloadProgress) {
		stages = append(stages, p.Stage)
	})
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if hubAuth != "Bearer hf_super_secret_token" {
		t.Errorf("hub Authorization = %q, want Bearer token", hubAuth)
	}
	if cdn1Auth != "" {
		t.Fatalf("SECURITY FAILURE: HF_TOKEN leaked to CDN hop 1: %q", cdn1Auth)
	}
	if cdn2Auth != "" {
		t.Fatalf("SECURITY FAILURE: HF_TOKEN leaked to CDN hop 2: %q", cdn2Auth)
	}
	if res.SHA256 != digest || res.SizeBytes != int64(len(payload)) || res.FromCache || res.Resumed {
		t.Fatalf("unexpected DownloadResult: %+v", res)
	}
	if _, err := os.Stat(res.LocalPath + ".part"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected .part file to be removed after atomic install")
	}
	gotBytes, err := os.ReadFile(res.LocalPath)
	if err != nil || !bytes.Equal(gotBytes, payload) {
		t.Fatalf("installed file content mismatch: err=%v len=%d", err, len(gotBytes))
	}

	manifest, err := LoadModelManifest(home)
	if err != nil {
		t.Fatalf("LoadModelManifest: %v", err)
	}
	entry, ok := manifest.Models["osmosis-0.6b"]
	if !ok || entry.SHA256 != digest || entry.Revision != "7986fe308790f94b768060255c06823445f2922c" {
		t.Fatalf("manifest entry = %+v (ok=%v), want verified digest & full commit", entry, ok)
	}
	if len(stages) == 0 || stages[len(stages)-1] != "complete" {
		t.Errorf("progress stages = %v, want terminal 'complete'", stages)
	}
}

func TestHFDownloadResumePartialFileWithRange206(t *testing.T) {
	t.Setenv("UTA_OFFLINE", "")
	t.Setenv("HF_TOKEN", "")

	payload := bytes.Repeat([]byte("RESUME-CHUNK-0123456789ABCDEF-"), 500)
	digest := hfTestSHA256(payload)
	partialLen := len(payload) / 3

	var gotRange string
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRange = r.Header.Get("Range")
		if gotRange != fmt.Sprintf("bytes=%d-", partialLen) {
			t.Errorf("Range header = %q, want bytes=%d-", gotRange, partialLen)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		rest := payload[partialLen:]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", partialLen, len(payload)-1, len(payload)))
		w.Header().Set("Content-Length", strconv.Itoa(len(rest)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(rest)
	}))
	defer cdn.Close()

	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", cdn.URL+"/weights.gguf")
		w.Header().Set("X-Repo-Commit", "50968a4468ef4233ed78cd7c3de230dd1d61a56b")
		w.Header().Set("X-Linked-Etag", fmt.Sprintf("%q", digest))
		w.Header().Set("X-Linked-Size", strconv.Itoa(len(payload)))
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusFound)
	}))
	defer hub.Close()

	home := t.TempDir()
	spec := ModelSpec{
		ID:       "qwen3-0.6b",
		RepoID:   "unsloth/Qwen3-0.6B-GGUF",
		Revision: "50968a4468ef",
		Filename: "Qwen3-0.6B-Q4_K_M.gguf",
		SHA256:   digest,
	}

	destPath := ModelCachePath(home, spec)
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destPath+".part", payload[:partialLen], 0o600); err != nil {
		t.Fatal(err)
	}

	dl := &HFDownloader{BaseURL: hub.URL}
	res, err := dl.Download(context.Background(), spec, home, nil)
	if err != nil {
		t.Fatalf("Download resume: %v", err)
	}
	if !res.Resumed {
		t.Errorf("Resumed = false, want true")
	}
	wantRemaining := int64(len(payload) - partialLen)
	if res.BytesDownloaded != wantRemaining {
		t.Errorf("BytesDownloaded = %d, want %d", res.BytesDownloaded, wantRemaining)
	}
	if res.SHA256 != digest {
		t.Errorf("SHA256 = %q, want %q", res.SHA256, digest)
	}
	gotData, err := os.ReadFile(destPath)
	if err != nil || !bytes.Equal(gotData, payload) {
		t.Fatalf("resumed file bytes mismatch: err=%v", err)
	}
}

func TestHFDownloadChecksumMismatchDeletesPartFile(t *testing.T) {
	t.Setenv("UTA_OFFLINE", "")
	t.Setenv("HF_TOKEN", "")

	expectedPayload := []byte("expected authentic gguf bytes")
	corruptPayload := []byte("corrupted tampered gguf bytes")
	expectedSHA := hfTestSHA256(expectedPayload)

	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(corruptPayload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(corruptPayload)
	}))
	defer cdn.Close()

	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", cdn.URL+"/corrupt.gguf")
		w.Header().Set("X-Repo-Commit", "ee89f452a02d8e28cbaadb4dfa131f3360dbeaf4")
		w.Header().Set("X-Linked-Etag", fmt.Sprintf("%q", expectedSHA))
		w.Header().Set("X-Linked-Size", strconv.Itoa(len(expectedPayload)))
		w.WriteHeader(http.StatusFound)
	}))
	defer hub.Close()

	home := t.TempDir()
	spec := ModelSpec{
		ID:       "nuextract-tiny",
		RepoID:   "tinyopsec/NuExtract-1.5-tiny-GGUF",
		Revision: "ee89f452a02d",
		Filename: "model-Q4_K_M.gguf",
		SHA256:   expectedSHA,
	}

	dl := &HFDownloader{BaseURL: hub.URL}
	_, err := dl.Download(context.Background(), spec, home, nil)
	if !errors.Is(err, ErrHFChecksumMismatch) {
		t.Fatalf("Download corrupt err = %v, want ErrHFChecksumMismatch", err)
	}

	destPath := ModelCachePath(home, spec)
	if _, serr := os.Stat(destPath + ".part"); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("corrupt .part file was NOT deleted: %v", serr)
	}
	if _, serr := os.Stat(destPath); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("corrupt destination file must not exist: %v", serr)
	}
}

func TestHFDownloadOfflineBlocksUncachedAllowsVerifiedCache(t *testing.T) {
	t.Setenv("HF_TOKEN", "")
	payload := []byte("offline-safe-verified-gguf-payload")
	digest := hfTestSHA256(payload)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Method == http.MethodHead {
			w.Header().Set("X-Linked-Etag", fmt.Sprintf("%q", digest))
			w.Header().Set("X-Linked-Size", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	home := t.TempDir()
	spec := ModelSpec{
		ID:       "offline-test",
		RepoID:   "org/offline-test",
		Revision: "112233445566",
		Filename: "model.gguf",
		SHA256:   digest,
	}

	// 1. Offline struct flag refuses uncached download with zero HTTP calls.
	t.Setenv("UTA_OFFLINE", "")
	dlOffline := &HFDownloader{BaseURL: srv.URL, Offline: true}
	if _, err := dlOffline.Download(context.Background(), spec, home, nil); !errors.Is(err, ErrHFOffline) {
		t.Fatalf("offline Download err = %v, want ErrHFOffline", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("offline Download made %d HTTP calls, want 0", hits.Load())
	}

	// 2. UTA_OFFLINE=1 env var also refuses uncached download with zero HTTP calls.
	t.Setenv("UTA_OFFLINE", "1")
	dlEnv := &HFDownloader{BaseURL: srv.URL}
	if _, err := dlEnv.Download(context.Background(), spec, home, nil); !errors.Is(err, ErrHFOffline) {
		t.Fatalf("UTA_OFFLINE=1 Download err = %v, want ErrHFOffline", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("UTA_OFFLINE=1 made %d HTTP calls, want 0", hits.Load())
	}

	// 3. Download once online to populate verified local cache.
	t.Setenv("UTA_OFFLINE", "")
	dlOnline := &HFDownloader{BaseURL: srv.URL}
	if _, err := dlOnline.Download(context.Background(), spec, home, nil); err != nil {
		t.Fatalf("online Download: %v", err)
	}
	hitsAfterOnline := hits.Load()

	// 4. Subsequent offline Download succeeds immediately from verified cache with zero HTTP calls!
	t.Setenv("UTA_OFFLINE", "1")
	res, err := dlOffline.Download(context.Background(), spec, home, nil)
	if err != nil {
		t.Fatalf("offline cached Download: %v", err)
	}
	if !res.FromCache || res.BytesDownloaded != 0 || res.SHA256 != digest {
		t.Fatalf("unexpected cached DownloadResult: %+v", res)
	}
	if hits.Load() != hitsAfterOnline {
		t.Fatalf("offline cached Download made network calls (before=%d after=%d)", hitsAfterOnline, hits.Load())
	}
}

func TestHFDownloadUnpinnedSpecUsesBlobsAPIFallback(t *testing.T) {
	t.Setenv("UTA_OFFLINE", "")
	t.Setenv("HF_TOKEN", "")

	payload := []byte("custom-repo-unpinned-gguf-content")
	digest := hfTestSHA256(payload)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead && strings.Contains(r.URL.Path, "/resolve/"):
			// Intentionally omit X-Linked-Etag to exercise /api/models/.../revision/...?blobs=true fallback.
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/models/"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"siblings": []map[string]any{
					{
						"rfilename": "custom.gguf",
						"size":      len(payload),
						"lfs": map[string]any{
							"sha256": digest,
							"size":   len(payload),
						},
					},
				},
			})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/resolve/"):
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	home := t.TempDir()
	spec := ModelSpec{
		ID:       "custom-unpinned",
		RepoID:   "acme/custom-gguf",
		Revision: "abcdef123456",
		Filename: "custom.gguf",
		SHA256:   "", // unpinned custom spec
	}

	dl := &HFDownloader{BaseURL: srv.URL}
	res, err := dl.Download(context.Background(), spec, home, nil)
	if err != nil {
		t.Fatalf("Download unpinned custom spec: %v", err)
	}
	if res.SHA256 != digest {
		t.Fatalf("SHA256 = %q, want %q", res.SHA256, digest)
	}

	// Now offline mode MUST trust the verified manifest entry!
	dl.Offline = true
	cached, err := dl.Download(context.Background(), spec, home, nil)
	if err != nil {
		t.Fatalf("offline Download after manifest record: %v", err)
	}
	if !cached.FromCache || cached.SHA256 != digest {
		t.Fatalf("expected verified cache hit, got %+v", cached)
	}
}

func TestRuntimeProbeOllama(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/tags" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"models": []map[string]any{
				{"name": "uta-privacy-osmosis-0.6b:latest"},
				{"name": "qwen3:0.6b"},
			},
		})
	}))
	defer srv.Close()

	ok, models := ProbeOllama(context.Background(), srv.URL)
	if !ok {
		t.Fatalf("ProbeOllama = false, want true")
	}
	if len(models) != 2 || models[0] != "uta-privacy-osmosis-0.6b:latest" {
		t.Fatalf("ProbeOllama models = %v, want 2 models", models)
	}

	// Closed server -> returns (false, nil).
	srv.Close()
	ok, models = ProbeOllama(context.Background(), srv.URL)
	if ok || len(models) != 0 {
		t.Fatalf("ProbeOllama on closed server = (%v, %v), want (false, nil)", ok, models)
	}
}

func TestRuntimeImportGGUFToOllamaUploadAndSkipExisting(t *testing.T) {
	payload := []byte("MOCK-GGUF-BINARY-CONTENT-FOR-OLLAMA-BLOB-UPLOAD")
	digest := hfTestSHA256(payload)
	tmpFile := filepath.Join(t.TempDir(), "model.gguf")
	if err := os.WriteFile(tmpFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		mu             sync.Mutex
		blobs          = map[string][]byte{}
		uploadCount    int
		lastCreateBody map[string]any
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		switch {
		case strings.HasPrefix(r.URL.Path, "/api/blobs/"):
			ref := strings.TrimPrefix(r.URL.Path, "/api/blobs/")
			if r.Method == http.MethodHead {
				if _, exists := blobs[ref]; exists {
					w.WriteHeader(http.StatusOK)
				} else {
					w.WriteHeader(http.StatusNotFound)
				}
				return
			}
			if r.Method == http.MethodPost {
				body, _ := io.ReadAll(r.Body)
				blobs[ref] = body
				uploadCount++
				w.WriteHeader(http.StatusCreated)
				return
			}
		case r.URL.Path == "/api/create" && r.Method == http.MethodPost:
			var req map[string]any
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			lastCreateBody = req
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"success"}` + "\n"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	// 1. First import uploads the blob and registers model via /api/create.
	if err := ImportGGUFToOllama(context.Background(), srv.URL, "uta-privacy-qwen3-0.6b", tmpFile, digest, true); err != nil {
		t.Fatalf("ImportGGUFToOllama (first): %v", err)
	}

	mu.Lock()
	if uploadCount != 1 {
		t.Fatalf("uploadCount = %d, want 1", uploadCount)
	}
	if !bytes.Equal(blobs["sha256:"+digest], payload) {
		t.Fatalf("uploaded blob bytes mismatch")
	}
	filesMap, _ := lastCreateBody["files"].(map[string]any)
	if filesMap["model.gguf"] != "sha256:"+digest {
		t.Fatalf("create files map = %#v, want sha256:%s", filesMap, digest)
	}
	if sys, _ := lastCreateBody["system"].(string); !strings.Contains(sys, "/no_think") {
		t.Fatalf("expected disableThinking /no_think system prompt, got %q", sys)
	}
	mu.Unlock()

	// 2. Second import sees HEAD 200 and skips blob upload!
	if err := ImportGGUFToOllama(context.Background(), srv.URL, "uta-privacy-qwen3-0.6b", tmpFile, "", false); err != nil {
		t.Fatalf("ImportGGUFToOllama (second): %v", err)
	}
	mu.Lock()
	if uploadCount != 1 {
		t.Fatalf("second import unexpectedly re-uploaded blob (uploadCount=%d)", uploadCount)
	}
	mu.Unlock()
}

func TestRuntimePullHFViaOllamaStreamsNDJSON(t *testing.T) {
	var gotModel string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/pull" || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var body struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		gotModel = body.Model
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = io.WriteString(w, `{"status":"pulling manifest"}`+"\n")
		_, _ = io.WriteString(w, `{"status":"downloading","completed":512,"total":1024}`+"\n")
		_, _ = io.WriteString(w, `{"status":"verifying sha256 digest","completed":1024,"total":1024}`+"\n")
		_, _ = io.WriteString(w, `{"status":"success"}`+"\n")
	}))
	defer srv.Close()

	var events []string
	var maxDone int64
	err := PullHFViaOllama(context.Background(), srv.URL, "osmosis-ai/Osmosis-Structure-0.6B:Q4_K_M", func(status string, completed, total int64) {
		events = append(events, status)
		if completed > maxDone {
			maxDone = completed
		}
	})
	if err != nil {
		t.Fatalf("PullHFViaOllama: %v", err)
	}
	if gotModel != "hf.co/osmosis-ai/Osmosis-Structure-0.6B:Q4_K_M" {
		t.Errorf("pull model = %q, want hf.co/ prefix", gotModel)
	}
	if len(events) != 4 || events[len(events)-1] != "success" || maxDone != 1024 {
		t.Errorf("events = %v, maxDone = %d", events, maxDone)
	}

	// NDJSON error line must surface cleanly.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"error":"manifest not found"}`+"\n")
	}))
	defer errSrv.Close()
	if err := PullHFViaOllama(context.Background(), errSrv.URL, "hf.co/bad/repo", nil); err == nil || !strings.Contains(err.Error(), "manifest not found") {
		t.Fatalf("expected NDJSON error to surface, got %v", err)
	}
}

func TestRuntimeFindLlamaServerPrefersUTAHomeBin(t *testing.T) {
	origLookPath := rtLookPath
	t.Cleanup(func() { rtLookPath = origLookPath })

	rtLookPath = func(file string) (string, error) {
		return "/usr/local/bin/" + file, nil
	}

	home := t.TempDir()
	got, ok := FindLlamaServer(home)
	if !ok || !strings.HasPrefix(got, "/usr/local/bin/llama-server") {
		t.Fatalf("FindLlamaServer fallback = (%q, %v), want PATH match", got, ok)
	}

	binName := "llama-server"
	if runtime.GOOS == "windows" {
		binName = "llama-server.exe"
	}
	homeBin := filepath.Join(home, "bin", binName)
	if err := os.MkdirAll(filepath.Dir(homeBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(homeBin, []byte("fake-bin"), 0o755); err != nil {
		t.Fatal(err)
	}

	got, ok = FindLlamaServer(home)
	if !ok || got != homeBin {
		t.Fatalf("FindLlamaServer home override = (%q, %v), want %q", got, ok, homeBin)
	}
}

const hfMockLlamaServerSource = `package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"time"
)

func main() {
	var host, port, model string
	var offline bool
	for i := 1; i < len(os.Args); i++ {
		switch os.Args[i] {
		case "--host":
			if i+1 < len(os.Args) {
				host = os.Args[i+1]
				i++
			}
		case "--port":
			if i+1 < len(os.Args) {
				port = os.Args[i+1]
				i++
			}
		case "-m":
			if i+1 < len(os.Args) {
				model = os.Args[i+1]
				i++
			}
		case "--offline":
			offline = true
		}
	}
	if host == "" || port == "" || model == "" || !offline {
		fmt.Fprintf(os.Stderr, "invalid args: host=%q port=%q model=%q offline=%v\n", host, port, model, offline)
		os.Exit(2)
	}

	var calls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "{\"error\":{\"code\":503,\"message\":\"Loading model\"}}")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "{\"status\":\"ok\"}")
	})

	ln, err := net.Listen("tcp", net.JoinHostPort(host, port))
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen failed: %v\n", err)
		os.Exit(3)
	}
	srv := &http.Server{Handler: mux}
	go func() {
		_ = srv.Serve(ln)
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	<-sigCh
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}
`

func TestRuntimeStartLlamaServerHealthAndClose(t *testing.T) {
	tmpDir := t.TempDir()
	srcPath := filepath.Join(tmpDir, "main.go")
	if err := os.WriteFile(srcPath, []byte(hfMockLlamaServerSource), 0o644); err != nil {
		t.Fatal(err)
	}
	binName := "mock-llama-server"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(tmpDir, binName)
	buildCmd := exec.Command("go", "build", "-o", binPath, srcPath)
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build mock llama-server: %v\n%s", err, out)
	}

	modelFile := filepath.Join(tmpDir, "verified.gguf")
	if err := os.WriteFile(modelFile, []byte("GGUF"), 0o644); err != nil {
		t.Fatal(err)
	}

	var stderr bytes.Buffer
	srv, err := StartLlamaServer(context.Background(), LlamaServerOptions{
		BinPath:        binPath,
		ModelPath:      modelFile,
		Host:           "127.0.0.1",
		Port:           0,
		Offline:        true,
		StartupTimeout: 10 * time.Second,
		Stderr:         &stderr,
	})
	if err != nil {
		t.Fatalf("StartLlamaServer: %v (stderr=%s)", err, stderr.String())
	}
	t.Cleanup(func() { _ = srv.Close() })

	ep := srv.Endpoint()
	if !strings.HasPrefix(ep, "http://127.0.0.1:") {
		t.Fatalf("Endpoint() = %q, want http://127.0.0.1:<port>", ep)
	}
	if srv.OpenAIEndpoint() != ep+"/v1" {
		t.Errorf("OpenAIEndpoint() = %q, want %q", srv.OpenAIEndpoint(), ep+"/v1")
	}

	resp, err := http.Get(ep + "/health")
	if err != nil {
		t.Fatalf("GET /health: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /health status = %d, want 200", resp.StatusCode)
	}

	if err := srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Idempotent second Close.
	if err := srv.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	// Verify server stopped listening.
	client := &http.Client{Timeout: 300 * time.Millisecond}
	if r, gerr := client.Get(ep + "/health"); gerr == nil {
		r.Body.Close()
		t.Fatalf("llama-server still reachable after Close()")
	}
}

func TestRuntimeDetectRuntimeStatus(t *testing.T) {
	origLookPath := rtLookPath
	t.Cleanup(func() { rtLookPath = origLookPath })
	rtLookPath = func(string) (string, error) { return "", errors.New("not found") }

	home := t.TempDir()

	// Case 1: Nothing installed, Ollama unreachable -> deterministic / none.
	deadSrv := httptest.NewServer(http.NotFoundHandler())
	deadURL := deadSrv.URL
	deadSrv.Close()

	st := DetectRuntimeStatus(context.Background(), home, deadURL)
	if st.OllamaAvailable || st.LlamaServerFound || st.RecommendedRuntime != "none" || st.RecommendedMode != "deterministic" {
		t.Fatalf("unexpected empty RuntimeStatus: %+v", st)
	}

	// Case 2: Ollama reachable with a model -> hybrid / ollama.
	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"models":[{"name":"uta-privacy-osmosis-0.6b:latest"}]}`)
	}))
	defer ollamaSrv.Close()

	st = DetectRuntimeStatus(context.Background(), home, ollamaSrv.URL)
	if !st.OllamaAvailable || st.RecommendedRuntime != "ollama" || st.RecommendedMode != "hybrid" {
		t.Fatalf("unexpected Ollama RuntimeStatus: %+v", st)
	}

	// Case 3: Ollama unreachable, llama-server found + verified local GGUF -> hybrid / llama-server.
	rtLookPath = func(file string) (string, error) { return "/opt/bin/" + file, nil }
	payload := []byte("verified gguf")
	digest := hfTestSHA256(payload)
	modelPath := ModelCachePath(home, ModelSpec{ID: "local-gguf", Filename: "local.gguf"})
	if err := os.MkdirAll(filepath.Dir(modelPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(modelPath, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SaveModelManifest(home, &ModelManifest{
		Version: 1,
		Models: map[string]ManifestEntry{
			"local-gguf": {
				ID:        "local-gguf",
				RepoID:    "org/local",
				Revision:  "1234567890ab",
				Filename:  "local.gguf",
				Path:      modelPath,
				SizeBytes: int64(len(payload)),
				SHA256:    digest,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	st = DetectRuntimeStatus(context.Background(), home, deadURL)
	if st.OllamaAvailable || !st.LlamaServerFound || st.RecommendedRuntime != "llama-server" || st.RecommendedMode != "hybrid" {
		t.Fatalf("unexpected llama-server RuntimeStatus: %+v", st)
	}
}
