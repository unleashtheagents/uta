package privacy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultHFBaseURL is the canonical Hugging Face Hub origin.
	DefaultHFBaseURL = "https://huggingface.co"

	hfUserAgent       = "uta-privacy-downloader/1.0"
	hfMaxRedirects    = 10
	hfCopyBufferBytes = 64 * 1024
)

var (
	// ErrHFOffline is returned when a network fetch is attempted while offline
	// mode (HFDownloader.Offline or UTA_OFFLINE=1) is active and no verified
	// local copy exists.
	ErrHFOffline = errors.New("huggingface download blocked: offline mode is enabled")

	// ErrHFChecksumMismatch is returned when an expected SHA-256 digest does not
	// match Hugging Face metadata or the streaming SHA-256 of the downloaded file.
	ErrHFChecksumMismatch = errors.New("huggingface checksum mismatch")

	// ErrHFInvalidSpec is returned when a ModelSpec is missing required fields or
	// contains unsafe path components.
	ErrHFInvalidSpec = errors.New("invalid huggingface model spec")

	// ErrHFMissingDigest is returned when neither the ModelSpec nor Hugging Face
	// Hub metadata provides an LFS SHA-256 digest to verify against.
	ErrHFMissingDigest = errors.New("huggingface metadata missing LFS SHA-256 digest")

	// ErrHFHTTPError wraps non-2xx HTTP status failures from Hugging Face Hub or
	// its download CDN.
	ErrHFHTTPError = errors.New("huggingface HTTP error")
)

// HFDownloader performs commit-pinned, SHA-256-verified, resumable downloads
// from Hugging Face Hub using only the Go standard library.
type HFDownloader struct {
	BaseURL string
	Token   string
	Offline bool
	Client  *http.Client
}

// NewHFDownloader returns an HFDownloader configured with DefaultHFBaseURL and
// defaults derived from HF_TOKEN and UTA_OFFLINE.
func NewHFDownloader() *HFDownloader {
	return &HFDownloader{
		BaseURL: DefaultHFBaseURL,
		Token:   strings.TrimSpace(os.Getenv("HF_TOKEN")),
		Offline: hfEnvOffline(),
	}
}

// HFProbeResult contains the metadata captured from a non-following HEAD probe
// of https://huggingface.co/{repo}/resolve/{revision}/{filename}.
type HFProbeResult struct {
	ResolveURL   string `json:"resolve_url"`
	DownloadURL  string `json:"download_url"`
	StatusCode   int    `json:"status_code"`
	RepoCommit   string `json:"repo_commit"`
	LinkedETag   string `json:"linked_etag"`
	ExpectedSHA  string `json:"expected_sha256"`
	SizeBytes    int64  `json:"size_bytes"`
	AcceptRanges bool   `json:"accept_ranges"`
	ContentType  string `json:"content_type,omitempty"`
}

// DownloadProgress reports incremental download/verification progress.
type DownloadProgress struct {
	BytesDone  int64  `json:"bytes_done"`
	BytesTotal int64  `json:"bytes_total"`
	Resumed    bool   `json:"resumed"`
	Stage      string `json:"stage"` // probing | downloading | verifying | cached | complete
}

// DownloadResult summarizes a verified local model install.
type DownloadResult struct {
	ModelID         string `json:"model_id"`
	RepoID          string `json:"repo_id"`
	Revision        string `json:"revision"`
	Filename        string `json:"filename"`
	LocalPath       string `json:"local_path"`
	SHA256          string `json:"sha256"`
	SizeBytes       int64  `json:"size_bytes"`
	BytesDownloaded int64  `json:"bytes_downloaded"`
	FromCache       bool   `json:"from_cache"`
	Resumed         bool   `json:"resumed"`
}

// Probe sends a HEAD request to {BaseURL}/{repo}/resolve/{revision}/{filename}
// with redirects disabled (http.ErrUseLastResponse) so that Hugging Face's
// X-Linked-Etag (exact LFS SHA-256), X-Repo-Commit, X-Linked-Size, and CDN
// Location headers are captured BEFORE redirecting to third-party storage CDNs.
func (d *HFDownloader) Probe(ctx context.Context, spec ModelSpec) (*HFProbeResult, error) {
	if err := hfValidateSpec(spec); err != nil {
		return nil, err
	}
	if d.hfIsOffline() {
		return nil, ErrHFOffline
	}

	resolveURL, err := d.hfResolveURL(spec)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodHead, resolveURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build HF probe request: %w", err)
	}
	req.Header.Set("User-Agent", hfUserAgent)
	if tok := d.hfEffectiveToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	probeClient := d.hfNoRedirectClient(30 * time.Second)
	resp, err := probeClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("HF probe %s: %w", resolveURL, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode >= 400 {
		hint := ""
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			hint = " (set HF_TOKEN for gated or private repositories)"
		}
		return nil, fmt.Errorf("%w: HEAD %s returned HTTP %d%s", ErrHFHTTPError, resolveURL, resp.StatusCode, hint)
	}

	isRedirect := resp.StatusCode >= 300 && resp.StatusCode < 400
	if !isRedirect && resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: HEAD %s returned unexpected HTTP %d", ErrHFHTTPError, resolveURL, resp.StatusCode)
	}

	downloadURL := resolveURL
	if isRedirect {
		loc := strings.TrimSpace(resp.Header.Get("Location"))
		if loc == "" {
			return nil, fmt.Errorf("%w: HEAD %s returned HTTP %d without Location header", ErrHFHTTPError, resolveURL, resp.StatusCode)
		}
		baseParsed, err := url.Parse(resolveURL)
		if err != nil {
			return nil, fmt.Errorf("parse resolve URL: %w", err)
		}
		locParsed, err := baseParsed.Parse(loc)
		if err != nil {
			return nil, fmt.Errorf("parse redirect Location: %w", err)
		}
		downloadURL = locParsed.String()
	}

	linkedETag := hfNormalizeSHA256(resp.Header.Get("X-Linked-Etag"))
	if linkedETag == "" {
		if etag := hfNormalizeSHA256(resp.Header.Get("ETag")); hfIsHexSHA256(etag) {
			linkedETag = etag
		}
	}

	repoCommit := strings.TrimSpace(resp.Header.Get("X-Repo-Commit"))
	if repoCommit != "" && hfLooksLikeCommitSHA(spec.Revision) {
		if !strings.HasPrefix(strings.ToLower(repoCommit), strings.ToLower(strings.TrimSpace(spec.Revision))) {
			return nil, fmt.Errorf("%w: HF X-Repo-Commit %s does not match pinned revision %s", ErrHFChecksumMismatch, repoCommit, spec.Revision)
		}
	}

	var sizeBytes int64
	if rawSize := strings.TrimSpace(resp.Header.Get("X-Linked-Size")); rawSize != "" {
		if parsed, perr := strconv.ParseInt(rawSize, 10, 64); perr == nil && parsed > 0 {
			sizeBytes = parsed
		}
	}
	// Only fall back to Content-Length on 200 OK; 302 redirect bodies carry a
	// tiny HTML/text payload length rather than the LFS blob size.
	if sizeBytes == 0 && resp.StatusCode == http.StatusOK {
		if rawCL := strings.TrimSpace(resp.Header.Get("Content-Length")); rawCL != "" {
			if parsed, perr := strconv.ParseInt(rawCL, 10, 64); perr == nil && parsed > 0 {
				sizeBytes = parsed
			}
		}
	}

	specSHA := hfNormalizeSHA256(spec.SHA256)
	if specSHA != "" && !hfIsHexSHA256(specSHA) {
		return nil, fmt.Errorf("%w: spec sha256 %q is not a valid 64-char hex digest", ErrHFInvalidSpec, spec.SHA256)
	}
	if specSHA != "" && linkedETag != "" && hfIsHexSHA256(linkedETag) && specSHA != linkedETag {
		return nil, fmt.Errorf("%w: pinned spec sha256 %s does not match HF X-Linked-Etag %s", ErrHFChecksumMismatch, specSHA, linkedETag)
	}

	expectedSHA := specSHA
	if expectedSHA == "" && hfIsHexSHA256(linkedETag) {
		expectedSHA = linkedETag
	}

	return &HFProbeResult{
		ResolveURL:   resolveURL,
		DownloadURL:  downloadURL,
		StatusCode:   resp.StatusCode,
		RepoCommit:   repoCommit,
		LinkedETag:   linkedETag,
		ExpectedSHA:  expectedSHA,
		SizeBytes:    sizeBytes,
		AcceptRanges: strings.EqualFold(strings.TrimSpace(resp.Header.Get("Accept-Ranges")), "bytes"),
		ContentType:  strings.TrimSpace(resp.Header.Get("Content-Type")),
	}, nil
}

// Download ensures spec is cached and SHA-256-verified at
// <utaHome>/models/<spec.ID>/<spec.Filename>, recording its verified digest in
// <utaHome>/models/manifest.json.
//
// Security and reliability guarantees:
//   - If already cached locally and SHA-256 verified, succeeds immediately even
//     in offline mode (Offline / UTA_OFFLINE=1).
//   - Otherwise refuses immediately with ErrHFOffline when offline mode is on.
//   - Strips Authorization headers on cross-origin redirects so HF_TOKEN never
//     leaks to third-party storage CDNs.
//   - Resumes partial .part downloads via HTTP Range when 206 Partial Content is
//     supported, then verifies streaming crypto/sha256 over the entire file from
//     byte 0 before atomic rename.
//   - Deletes any corrupt .part file and returns ErrHFChecksumMismatch on ANY
//     digest mismatch.
func (d *HFDownloader) Download(ctx context.Context, spec ModelSpec, utaHome string, progress func(DownloadProgress)) (*DownloadResult, error) {
	if err := hfValidateSpec(spec); err != nil {
		return nil, err
	}
	if strings.TrimSpace(utaHome) == "" {
		return nil, fmt.Errorf("%w: utaHome is required", ErrHFInvalidSpec)
	}
	if strings.TrimSpace(spec.ID) == "" {
		spec.ID = hfSafePathSegment(strings.ReplaceAll(spec.RepoID, "/", "--"))
	}

	destPath := ModelCachePath(utaHome, spec)
	manifest, err := LoadModelManifest(utaHome)
	if err != nil {
		return nil, err
	}

	// Fast path: check existing local file first so verified cached models work
	// cleanly in air-gapped / UTA_OFFLINE=1 environments.
	if st, statErr := os.Stat(destPath); statErr == nil && !st.IsDir() {
		expectedCacheSHA := hfNormalizeSHA256(spec.SHA256)
		if expectedCacheSHA == "" {
			if entry, ok := manifest.Models[spec.ID]; ok && entry.Filename == spec.Filename && entry.RepoID == spec.RepoID {
				expectedCacheSHA = hfNormalizeSHA256(entry.SHA256)
			}
		}
		if hfIsHexSHA256(expectedCacheSHA) {
			actualSHA, verr := VerifyModelFile(destPath, expectedCacheSHA)
			if verr == nil {
				// Ensure manifest records the verified copy.
				if _, ok := manifest.Models[spec.ID]; !ok {
					manifest.Models[spec.ID] = ManifestEntry{
						ID:          spec.ID,
						RepoID:      spec.RepoID,
						Revision:    spec.Revision,
						Filename:    spec.Filename,
						Path:        destPath,
						SizeBytes:   st.Size(),
						SHA256:      actualSHA,
						InstalledAt: time.Now().UTC(),
					}
					_ = SaveModelManifest(utaHome, manifest)
				}
				hfEmitProgress(progress, DownloadProgress{
					BytesDone:  st.Size(),
					BytesTotal: st.Size(),
					Stage:      "cached",
				})
				return &DownloadResult{
					ModelID:         spec.ID,
					RepoID:          spec.RepoID,
					Revision:        spec.Revision,
					Filename:        spec.Filename,
					LocalPath:       destPath,
					SHA256:          actualSHA,
					SizeBytes:       st.Size(),
					BytesDownloaded: 0,
					FromCache:       true,
				}, nil
			}
			// Cached file failed SHA-256 verification.
			if d.hfIsOffline() {
				return nil, fmt.Errorf("%w: local cache failed SHA-256 check (%v)", ErrHFOffline, verr)
			}
		} else if d.hfIsOffline() {
			return nil, fmt.Errorf("%w: local cache exists at %s without a pinned SHA-256 digest", ErrHFOffline, destPath)
		}
	}

	if d.hfIsOffline() {
		return nil, ErrHFOffline
	}

	hfEmitProgress(progress, DownloadProgress{Stage: "probing"})
	probe, err := d.Probe(ctx, spec)
	if err != nil {
		return nil, err
	}

	expectedSHA := probe.ExpectedSHA
	expectedSize := probe.SizeBytes
	if expectedSize == 0 && spec.SizeBytes > 0 {
		expectedSize = spec.SizeBytes
	}
	if spec.SizeBytes > 0 && probe.SizeBytes > 0 && spec.SizeBytes != probe.SizeBytes {
		return nil, fmt.Errorf("%w: pinned size %d bytes does not match HF size %d bytes", ErrHFChecksumMismatch, spec.SizeBytes, probe.SizeBytes)
	}

	// If HEAD did not return X-Linked-Etag and spec.SHA256 was empty, query the
	// revision blobs API for the exact LFS SHA-256 before downloading.
	if expectedSHA == "" {
		apiSHA, apiSize, apiErr := d.hfFetchBlobSHA256(ctx, spec)
		if apiErr == nil && hfIsHexSHA256(apiSHA) {
			expectedSHA = apiSHA
			if expectedSize == 0 && apiSize > 0 {
				expectedSize = apiSize
			}
		}
	}
	if !hfIsHexSHA256(expectedSHA) {
		return nil, fmt.Errorf("%w: %s@%s/%s", ErrHFMissingDigest, spec.RepoID, spec.Revision, spec.Filename)
	}

	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return nil, fmt.Errorf("create model cache dir: %w", err)
	}

	partPath := destPath + ".part"
	var bytesDownloaded int64
	var resumed bool

	// Check whether an existing .part file can be resumed or verified directly.
	var startOffset int64
	if pst, perr := os.Stat(partPath); perr == nil && !pst.IsDir() {
		switch {
		case expectedSize > 0 && pst.Size() == expectedSize:
			// Full size already in .part; verify SHA-256 before deciding to re-download.
			if _, verr := VerifyModelFile(partPath, expectedSHA); verr == nil {
				startOffset = pst.Size()
				resumed = true
			} else {
				_ = os.Remove(partPath)
			}
		case expectedSize > 0 && pst.Size() > expectedSize:
			_ = os.Remove(partPath)
		case pst.Size() > 0:
			startOffset = pst.Size()
		}
	}

	if expectedSize == 0 || startOffset < expectedSize {
		dlBytes, didResume, err := d.hfDownloadToPart(ctx, probe.DownloadURL, partPath, startOffset, expectedSize, progress)
		if err != nil {
			return nil, err
		}
		bytesDownloaded = dlBytes
		resumed = didResume
	}

	// Verify complete .part file from byte 0 via streaming crypto/sha256.
	hfEmitProgress(progress, DownloadProgress{
		BytesDone:  expectedSize,
		BytesTotal: expectedSize,
		Resumed:    resumed,
		Stage:      "verifying",
	})

	actualSHA, verr := VerifyModelFile(partPath, expectedSHA)
	if verr != nil {
		_ = os.Remove(partPath)
		return nil, verr
	}

	finalStat, err := os.Stat(partPath)
	if err != nil {
		_ = os.Remove(partPath)
		return nil, fmt.Errorf("stat downloaded model: %w", err)
	}
	if expectedSize > 0 && finalStat.Size() != expectedSize {
		_ = os.Remove(partPath)
		return nil, fmt.Errorf("%w: downloaded %d bytes, expected %d bytes", ErrHFChecksumMismatch, finalStat.Size(), expectedSize)
	}

	_ = os.Chmod(partPath, 0o644)
	if err := hfRenameWithRetry(partPath, destPath); err != nil {
		_ = os.Remove(partPath)
		return nil, fmt.Errorf("install verified model: %w", err)
	}

	resolvedRev := spec.Revision
	if probe.RepoCommit != "" {
		resolvedRev = probe.RepoCommit
	}

	manifest.Models[spec.ID] = ManifestEntry{
		ID:          spec.ID,
		RepoID:      spec.RepoID,
		Revision:    resolvedRev,
		Filename:    spec.Filename,
		Path:        destPath,
		SizeBytes:   finalStat.Size(),
		SHA256:      actualSHA,
		SourceURL:   probe.ResolveURL,
		InstalledAt: time.Now().UTC(),
	}
	if err := SaveModelManifest(utaHome, manifest); err != nil {
		return nil, err
	}

	hfEmitProgress(progress, DownloadProgress{
		BytesDone:  finalStat.Size(),
		BytesTotal: finalStat.Size(),
		Resumed:    resumed,
		Stage:      "complete",
	})

	return &DownloadResult{
		ModelID:         spec.ID,
		RepoID:          spec.RepoID,
		Revision:        resolvedRev,
		Filename:        spec.Filename,
		LocalPath:       destPath,
		SHA256:          actualSHA,
		SizeBytes:       finalStat.Size(),
		BytesDownloaded: bytesDownloaded,
		FromCache:       false,
		Resumed:         resumed,
	}, nil
}

func (d *HFDownloader) hfDownloadToPart(
	ctx context.Context,
	downloadURL string,
	partPath string,
	startOffset int64,
	expectedSize int64,
	progress func(DownloadProgress),
) (bytesDownloaded int64, resumed bool, err error) {
	baseURL := d.hfBaseURL()
	token := d.hfEffectiveToken()
	client := d.hfDownloadClient(baseURL)

	attempt := func(offset int64) (*http.Response, error) {
		req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
		if rerr != nil {
			return nil, fmt.Errorf("build HF download request: %w", rerr)
		}
		req.Header.Set("User-Agent", hfUserAgent)
		// Only attach Authorization if the download URL shares the exact origin
		// of BaseURL. Cross-origin CDN redirects MUST NEVER receive HF_TOKEN.
		if token != "" && hfSameOrigin(baseURL, downloadURL) {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if offset > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		}
		return client.Do(req)
	}

	resp, err := attempt(startOffset)
	if err != nil {
		return 0, false, fmt.Errorf("download model: %w", err)
	}

	// If server rejects the Range offset with 416, discard the stale .part and
	// restart cleanly from byte 0.
	if startOffset > 0 && resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		_ = os.Remove(partPath)
		startOffset = 0
		resp, err = attempt(0)
		if err != nil {
			return 0, false, fmt.Errorf("restart model download: %w", err)
		}
	}
	defer resp.Body.Close()

	var openFlags int
	switch {
	case startOffset > 0 && resp.StatusCode == http.StatusPartialContent:
		openFlags = os.O_WRONLY | os.O_APPEND
		resumed = true
	case resp.StatusCode == http.StatusOK:
		openFlags = os.O_CREATE | os.O_WRONLY | os.O_TRUNC
		startOffset = 0
		resumed = false
	default:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return 0, false, fmt.Errorf("%w: download returned HTTP %d", ErrHFHTTPError, resp.StatusCode)
	}

	totalBytes := expectedSize
	if totalBytes == 0 && resp.ContentLength > 0 {
		totalBytes = startOffset + resp.ContentLength
	}

	f, err := os.OpenFile(partPath, openFlags, 0o600)
	if err != nil {
		return 0, false, fmt.Errorf("open partial model file: %w", err)
	}

	buf := make([]byte, hfCopyBufferBytes)
	doneBytes := startOffset
	var lastEmit time.Time

	hfEmitProgress(progress, DownloadProgress{
		BytesDone:  doneBytes,
		BytesTotal: totalBytes,
		Resumed:    resumed,
		Stage:      "downloading",
	})

	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			_ = f.Close()
			return bytesDownloaded, resumed, ctxErr
		}
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			wn, werr := f.Write(buf[:n])
			if werr != nil {
				_ = f.Close()
				return bytesDownloaded, resumed, fmt.Errorf("write partial model file: %w", werr)
			}
			if wn != n {
				_ = f.Close()
				return bytesDownloaded, resumed, io.ErrShortWrite
			}
			bytesDownloaded += int64(n)
			doneBytes += int64(n)
			if progress != nil && (lastEmit.IsZero() || time.Since(lastEmit) >= 100*time.Millisecond) {
				lastEmit = time.Now()
				hfEmitProgress(progress, DownloadProgress{
					BytesDone:  doneBytes,
					BytesTotal: totalBytes,
					Resumed:    resumed,
					Stage:      "downloading",
				})
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			_ = f.Close()
			return bytesDownloaded, resumed, fmt.Errorf("read model stream: %w", rerr)
		}
	}

	if err := f.Sync(); err != nil {
		_ = f.Close()
		return bytesDownloaded, resumed, fmt.Errorf("sync partial model file: %w", err)
	}
	if err := f.Close(); err != nil {
		return bytesDownloaded, resumed, fmt.Errorf("close partial model file: %w", err)
	}

	hfEmitProgress(progress, DownloadProgress{
		BytesDone:  doneBytes,
		BytesTotal: totalBytes,
		Resumed:    resumed,
		Stage:      "downloading",
	})

	return bytesDownloaded, resumed, nil
}

// hfFetchBlobSHA256 queries {BaseURL}/api/models/{repo}/revision/{rev}?blobs=true
// as a fallback when a HEAD probe does not include X-Linked-Etag and spec.SHA256
// is empty.
func (d *HFDownloader) hfFetchBlobSHA256(ctx context.Context, spec ModelSpec) (string, int64, error) {
	apiURL := fmt.Sprintf("%s/api/models/%s/revision/%s?blobs=true",
		d.hfBaseURL(),
		hfEscapeRepoPath(spec.RepoID),
		url.PathEscape(strings.TrimSpace(spec.Revision)),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("User-Agent", hfUserAgent)
	if tok := d.hfEffectiveToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	client := d.hfNoRedirectClient(20 * time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("%w: metadata API returned HTTP %d", ErrHFHTTPError, resp.StatusCode)
	}

	var payload struct {
		Siblings []struct {
			RFilename string `json:"rfilename"`
			Size      int64  `json:"size"`
			LFS       *struct {
				SHA256 string `json:"sha256"`
				Size   int64  `json:"size"`
			} `json:"lfs"`
		} `json:"siblings"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&payload); err != nil {
		return "", 0, err
	}
	for _, s := range payload.Siblings {
		if s.RFilename == spec.Filename && s.LFS != nil {
			digest := hfNormalizeSHA256(s.LFS.SHA256)
			sz := s.LFS.Size
			if sz == 0 {
				sz = s.Size
			}
			return digest, sz, nil
		}
	}
	return "", 0, ErrHFMissingDigest
}

func (d *HFDownloader) hfBaseURL() string {
	base := strings.TrimSpace(d.BaseURL)
	if base == "" {
		base = DefaultHFBaseURL
	}
	return strings.TrimRight(base, "/")
}

func (d *HFDownloader) hfEffectiveToken() string {
	if tok := strings.TrimSpace(d.Token); tok != "" {
		return tok
	}
	return strings.TrimSpace(os.Getenv("HF_TOKEN"))
}

func (d *HFDownloader) hfIsOffline() bool {
	if d != nil && d.Offline {
		return true
	}
	return hfEnvOffline()
}

func (d *HFDownloader) hfResolveURL(spec ModelSpec) (string, error) {
	repo := hfEscapeRepoPath(spec.RepoID)
	rev := url.PathEscape(strings.TrimSpace(spec.Revision))
	file := hfEscapeRepoPath(spec.Filename)
	if repo == "" || rev == "" || file == "" {
		return "", ErrHFInvalidSpec
	}
	return fmt.Sprintf("%s/%s/resolve/%s/%s", d.hfBaseURL(), repo, rev, file), nil
}

func (d *HFDownloader) hfTransport() http.RoundTripper {
	if d != nil && d.Client != nil && d.Client.Transport != nil {
		return d.Client.Transport
	}
	return http.DefaultTransport
}

func (d *HFDownloader) hfNoRedirectClient(timeout time.Duration) *http.Client {
	if d != nil && d.Client != nil && d.Client.Timeout > 0 {
		timeout = d.Client.Timeout
	}
	return &http.Client{
		Transport: d.hfTransport(),
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (d *HFDownloader) hfDownloadClient(baseURL string) *http.Client {
	var timeout time.Duration
	if d != nil && d.Client != nil {
		timeout = d.Client.Timeout
	}
	return &http.Client{
		Transport: d.hfTransport(),
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= hfMaxRedirects {
				return errors.New("stopped after too many redirects")
			}
			// Explicitly strip Authorization on ANY cross-origin redirect so
			// HF_TOKEN never leaks to third-party storage CDNs.
			if !hfSameOrigin(baseURL, req.URL.String()) {
				req.Header.Del("Authorization")
			}
			if len(via) > 0 {
				if r := via[0].Header.Get("Range"); r != "" && req.Header.Get("Range") == "" {
					req.Header.Set("Range", r)
				}
				if ua := via[0].Header.Get("User-Agent"); ua != "" {
					req.Header.Set("User-Agent", ua)
				}
			}
			return nil
		},
	}
}

func hfEnvOffline() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("UTA_OFFLINE")))
	return v == "1" || v == "true" || v == "yes"
}

func hfValidateSpec(spec ModelSpec) error {
	repo := strings.TrimSpace(spec.RepoID)
	rev := strings.TrimSpace(spec.Revision)
	file := strings.TrimSpace(spec.Filename)
	if repo == "" || rev == "" || file == "" {
		return fmt.Errorf("%w: repo_id, revision, and filename are required", ErrHFInvalidSpec)
	}
	for _, seg := range strings.Split(repo, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%w: invalid repo_id %q", ErrHFInvalidSpec, spec.RepoID)
		}
	}
	if strings.Contains(rev, "/") || strings.Contains(rev, "\\") || rev == "." || rev == ".." {
		return fmt.Errorf("%w: invalid revision %q", ErrHFInvalidSpec, spec.Revision)
	}
	if strings.Contains(file, "\\") {
		return fmt.Errorf("%w: invalid filename %q", ErrHFInvalidSpec, spec.Filename)
	}
	for _, seg := range strings.Split(file, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%w: invalid filename %q", ErrHFInvalidSpec, spec.Filename)
		}
	}
	return nil
}

func hfEscapeRepoPath(raw string) string {
	parts := strings.Split(strings.Trim(strings.TrimSpace(raw), "/"), "/")
	escaped := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			continue
		}
		escaped = append(escaped, url.PathEscape(p))
	}
	return strings.Join(escaped, "/")
}

func hfSameOrigin(a, b string) bool {
	ua, errA := url.Parse(strings.TrimSpace(a))
	ub, errB := url.Parse(strings.TrimSpace(b))
	if errA != nil || errB != nil || ua.Scheme == "" || ub.Scheme == "" {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) &&
		strings.EqualFold(hfCanonicalHostPort(ua), hfCanonicalHostPort(ub))
}

func hfCanonicalHostPort(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	if port == "" {
		return host
	}
	return host + ":" + port
}

func hfEmitProgress(fn func(DownloadProgress), p DownloadProgress) {
	if fn != nil {
		fn(p)
	}
}

func hfRenameWithRetry(src, dst string) error {
	var err error
	for attempt := 0; attempt < 20; attempt++ {
		if err = os.Rename(src, dst); err == nil {
			return nil
		}
		time.Sleep(time.Duration(5+attempt*5) * time.Millisecond)
	}
	return err
}
