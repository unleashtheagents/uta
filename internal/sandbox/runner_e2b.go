package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	// E2BDefaultAPIURL is the default E2B Firecracker REST API base URL.
	E2BDefaultAPIURL = "https://api.e2b.dev"
	// E2BAPIKeyEnv is the environment variable supplying the E2B API key.
	E2BAPIKeyEnv = "E2B_API_KEY"
	// E2BAPIURLEnv overrides the E2B REST API base URL.
	E2BAPIURLEnv = "E2B_API_URL"
	// E2BDefaultTemplate is the default E2B Firecracker sandbox template.
	E2BDefaultTemplate = "base"
	// E2BDefaultDomain is the default public tunnel hostname suffix for E2B sandboxes.
	E2BDefaultDomain = "e2b.app"
)

// E2BConfig configures E2BRunner.
type E2BConfig struct {
	// APIKey is the E2B API key (defaults to E2B_API_KEY).
	APIKey string
	// APIURL overrides the E2B API base URL (defaults to E2B_API_URL or
	// https://api.e2b.dev). Subject to strict SSRF/cloud-metadata checks.
	APIURL string
	// Template is the Firecracker sandbox template ID (default "base").
	Template string
	// SandboxID binds to an existing E2B sandbox. When empty, a new Firecracker
	// sandbox is provisioned lazily on first Exec and torn down on Close.
	SandboxID string
	// Domain overrides the public tunnel domain (default "e2b.app").
	Domain string
	// TimeoutSeconds sets the sandbox lifetime timeout passed on creation/resume (default 300).
	TimeoutSeconds int
	// AllowEnv lists env var names or globs allowed past secret scrubbing.
	AllowEnv []string
	// HTTPClient optionally overrides the HTTP client (e.g. httptest.Server.Client()).
	// Endpoint URL validation still runs on every request.
	HTTPClient *http.Client
	// DeleteOnClose controls whether Close deletes the sandbox. Defaults to true
	// for auto-created sandboxes and false for pre-supplied SandboxID.
	DeleteOnClose *bool
}

// E2BRunner executes commands in E2B Firecracker microVMs via the E2B REST API,
// supporting pause/resume snapshots, HTTPS port tunnels, and lifecycle cleanup.
type E2BRunner struct {
	cfg E2BConfig

	mu          sync.Mutex
	sandboxID   string
	domain      string
	autoCreated bool
}

// NewE2BRunner constructs an E2BRunner from an optional config.
func NewE2BRunner(cfgs ...E2BConfig) *E2BRunner {
	var cfg E2BConfig
	if len(cfgs) > 0 {
		cfg = cfgs[0]
	}
	return &E2BRunner{
		cfg:       cfg,
		sandboxID: strings.TrimSpace(cfg.SandboxID),
		domain:    strings.TrimSpace(cfg.Domain),
	}
}

func (r *E2BRunner) Name() string { return "e2b" }

func (r *E2BRunner) Capabilities() RunnerCaps {
	return RunnerCaps{
		HardwareVM:       true,
		Snapshots:        true,
		Forking:          false,
		Tunnels:          true,
		Remote:           true,
		DockerInSandbox:  false,
		WindowsSupported: true,
	}
}

func (r *E2BRunner) apiKey() string {
	if k := strings.TrimSpace(r.cfg.APIKey); k != "" {
		return k
	}
	return strings.TrimSpace(os.Getenv(E2BAPIKeyEnv))
}

func (r *E2BRunner) rawAPIURL() string {
	if u := strings.TrimSpace(r.cfg.APIURL); u != "" {
		return u
	}
	if u := strings.TrimSpace(os.Getenv(E2BAPIURLEnv)); u != "" {
		return u
	}
	return E2BDefaultAPIURL
}

func (r *E2BRunner) validatedBaseURL() (string, error) {
	u, err := ValidateRunnerEndpointURL(r.rawAPIURL())
	if err != nil {
		return "", err
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func (r *E2BRunner) template() string {
	if t := strings.TrimSpace(r.cfg.Template); t != "" {
		return t
	}
	return E2BDefaultTemplate
}

func (r *E2BRunner) timeoutSeconds() int {
	if r.cfg.TimeoutSeconds > 0 {
		return r.cfg.TimeoutSeconds
	}
	return 300
}

func (r *E2BRunner) httpClient(timeout time.Duration) *http.Client {
	if r.cfg.HTTPClient != nil {
		return r.cfg.HTTPClient
	}
	return newRunnerHTTPClient(timeout)
}

func (r *E2BRunner) Available(_ context.Context) (bool, string) {
	if r.apiKey() == "" {
		return false, fmt.Sprintf("%s not set; create an API key at https://e2b.dev and export %s", E2BAPIKeyEnv, E2BAPIKeyEnv)
	}
	baseURL, err := r.validatedBaseURL()
	if err != nil {
		return false, err.Error()
	}
	return true, fmt.Sprintf("E2B Firecracker (%s)", baseURL)
}

func (r *E2BRunner) doJSON(ctx context.Context, method, endpointPath string, reqBody any, respOut any, timeout time.Duration) (int, error) {
	key := r.apiKey()
	if key == "" {
		return 0, fmt.Errorf("%w: %s is not set", ErrRunnerUnavailable, E2BAPIKeyEnv)
	}
	baseURL, err := r.validatedBaseURL()
	if err != nil {
		return 0, err
	}
	fullURL := baseURL + endpointPath
	if _, err := ValidateRunnerEndpointURL(fullURL); err != nil {
		return 0, err
	}

	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return 0, fmt.Errorf("e2b: marshal request: %w", err)
		}
		bodyReader = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
	if err != nil {
		return 0, fmt.Errorf("e2b: build request: %w", err)
	}
	req.Header.Set("X-API-Key", key)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "uta-runner-e2b/1.0")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	client := r.httpClient(timeout)
	if r.cfg.HTTPClient == nil {
		if tr, ok := client.Transport.(*http.Transport); ok {
			defer tr.CloseIdleConnections()
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("e2b %s %s: %w", method, endpointPath, err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxRunnerHTTPBodyBytes))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("e2b %s %s: read body: %w", method, endpointPath, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(respBytes))
		if len(msg) > 512 {
			msg = msg[:512] + "..."
		}
		return resp.StatusCode, fmt.Errorf("e2b %s %s: HTTP %d: %s", method, endpointPath, resp.StatusCode, msg)
	}
	if respOut != nil && len(bytes.TrimSpace(respBytes)) > 0 {
		if err := json.Unmarshal(respBytes, respOut); err != nil {
			return resp.StatusCode, fmt.Errorf("e2b %s %s: decode response: %w", method, endpointPath, err)
		}
	}
	return resp.StatusCode, nil
}

func (r *E2BRunner) ensureSandbox(ctx context.Context) (string, string, error) {
	r.mu.Lock()
	id := r.sandboxID
	domain := r.domain
	r.mu.Unlock()
	if id != "" {
		if err := validatePathSegment("sandbox id", id); err != nil {
			return "", "", err
		}
		if domain == "" {
			domain = E2BDefaultDomain
		}
		return id, domain, nil
	}

	var resp struct {
		SandboxID    string `json:"sandboxID"`
		SandboxIDAlt string `json:"sandbox_id"`
		ID           string `json:"id"`
		Domain       string `json:"domain"`
	}
	if _, err := r.doJSON(ctx, http.MethodPost, "/sandboxes", map[string]any{
		"templateID": r.template(),
		"timeout":    r.timeoutSeconds(),
	}, &resp, 30*time.Second); err != nil {
		return "", "", err
	}
	resolved := strings.TrimSpace(resp.SandboxID)
	if resolved == "" {
		resolved = strings.TrimSpace(resp.SandboxIDAlt)
	}
	if resolved == "" {
		resolved = strings.TrimSpace(resp.ID)
	}
	if err := validatePathSegment("sandbox id", resolved); err != nil {
		return "", "", errors.New("e2b: create sandbox response missing sandboxID")
	}
	resolvedDomain := strings.TrimSpace(resp.Domain)
	if resolvedDomain == "" {
		resolvedDomain = domain
	}
	if resolvedDomain == "" {
		resolvedDomain = E2BDefaultDomain
	}

	r.mu.Lock()
	r.sandboxID = resolved
	r.domain = resolvedDomain
	r.autoCreated = true
	r.mu.Unlock()
	return resolved, resolvedDomain, nil
}

// SandboxID returns the active Firecracker sandbox ID, if any.
func (r *E2BRunner) SandboxID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sandboxID
}

func (r *E2BRunner) Exec(ctx context.Context, req ExecRequest) (*ExecResult, error) {
	if len(req.Command) == 0 {
		return nil, errors.New("e2b: empty command")
	}

	execCtx := ctx
	var cancel context.CancelFunc
	timeout := defaultRunnerHTTPTimeout
	if req.Timeout > 0 {
		timeout = req.Timeout
		execCtx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}

	sandboxID, _, err := r.ensureSandbox(execCtx)
	if err != nil {
		return nil, err
	}

	payload := map[string]any{
		"cmd": req.Command,
	}
	if strings.TrimSpace(req.Workdir) != "" {
		payload["cwd"] = req.Workdir
	}
	if scrubbed := ScrubRunnerEnv(req.Env, r.cfg.AllowEnv); len(scrubbed) > 0 {
		payload["envs"] = envSliceToMap(scrubbed)
	}
	if len(req.Stdin) > 0 {
		payload["stdin"] = string(req.Stdin)
	}
	if req.Timeout > 0 {
		payload["timeout_ms"] = req.Timeout.Milliseconds()
	}

	start := time.Now()
	var resp struct {
		Stdout      string `json:"stdout"`
		Stderr      string `json:"stderr"`
		ExitCode    int    `json:"exit_code"`
		ExitCodeAlt *int   `json:"exitCode"`
	}
	endpoint := "/sandboxes/" + url.PathEscape(sandboxID) + "/commands"
	if _, err := r.doJSON(execCtx, http.MethodPost, endpoint, payload, &resp, timeout); err != nil {
		return nil, err
	}
	code := resp.ExitCode
	if code == 0 && resp.ExitCodeAlt != nil {
		code = *resp.ExitCodeAlt
	}
	return &ExecResult{
		Stdout:   []byte(resp.Stdout),
		Stderr:   []byte(resp.Stderr),
		ExitCode: code,
		Duration: time.Since(start),
	}, nil
}

// Snapshot pauses/snapshots the active E2B Firecracker sandbox so it can be
// resumed later via Restore.
func (r *E2BRunner) Snapshot(ctx context.Context, req SnapshotRequest) (*Snapshot, error) {
	sandboxID, _, err := r.ensureSandbox(ctx)
	if err != nil {
		return nil, err
	}
	body := map[string]any{}
	if strings.TrimSpace(req.Name) != "" {
		body["name"] = req.Name
	}
	if strings.TrimSpace(req.Description) != "" {
		body["description"] = req.Description
	}
	var resp struct {
		SnapshotID string `json:"snapshot_id"`
		ID         string `json:"id"`
		SandboxID  string `json:"sandboxID"`
		CreatedAt  string `json:"created_at"`
	}
	endpoint := "/sandboxes/" + url.PathEscape(sandboxID) + "/pause"
	if _, err := r.doJSON(ctx, http.MethodPost, endpoint, body, &resp, 30*time.Second); err != nil {
		return nil, err
	}
	snapID := strings.TrimSpace(resp.SnapshotID)
	if snapID == "" {
		snapID = strings.TrimSpace(resp.ID)
	}
	if snapID == "" {
		snapID = strings.TrimSpace(resp.SandboxID)
	}
	if snapID == "" {
		snapID = sandboxID
	}
	createdAt := resp.CreatedAt
	if createdAt == "" {
		createdAt = time.Now().UTC().Format(time.RFC3339)
	}
	return &Snapshot{
		ID:        snapID,
		Name:      req.Name,
		Runner:    r.Name(),
		CreatedAt: createdAt,
	}, nil
}

// Restore resumes a paused/snapshotted E2B Firecracker sandbox.
func (r *E2BRunner) Restore(ctx context.Context, snapshotID string) error {
	if err := validatePathSegment("snapshot id", snapshotID); err != nil {
		return err
	}
	var resp struct {
		SandboxID    string `json:"sandboxID"`
		SandboxIDAlt string `json:"sandbox_id"`
		ID           string `json:"id"`
		Domain       string `json:"domain"`
	}
	endpoint := "/sandboxes/" + url.PathEscape(snapshotID) + "/resume"
	if _, err := r.doJSON(ctx, http.MethodPost, endpoint, map[string]any{
		"timeout": r.timeoutSeconds(),
	}, &resp, 30*time.Second); err != nil {
		return err
	}
	resolved := strings.TrimSpace(resp.SandboxID)
	if resolved == "" {
		resolved = strings.TrimSpace(resp.SandboxIDAlt)
	}
	if resolved == "" {
		resolved = strings.TrimSpace(resp.ID)
	}
	if resolved == "" {
		resolved = snapshotID
	}
	r.mu.Lock()
	r.sandboxID = resolved
	if strings.TrimSpace(resp.Domain) != "" {
		r.domain = strings.TrimSpace(resp.Domain)
	}
	r.mu.Unlock()
	return nil
}

func (r *E2BRunner) Fork(_ context.Context, _, _ string) (string, error) {
	return "", fmt.Errorf("%w: e2b runner does not support live snapshot forking", ErrRunnerUnsupported)
}

// Tunnel exposes a port on the active E2B sandbox over HTTPS
// (`https://<port>-<sandboxID>.<domain>`).
func (r *E2BRunner) Tunnel(ctx context.Context, port int) (string, io.Closer, error) {
	if port < 1 || port > 65535 {
		return "", nil, fmt.Errorf("e2b: invalid tunnel port %d (must be 1..65535)", port)
	}
	sandboxID, domain, err := r.ensureSandbox(ctx)
	if err != nil {
		return "", nil, err
	}
	var resp struct {
		URL string `json:"url"`
	}
	endpoint := "/sandboxes/" + url.PathEscape(sandboxID) + "/tunnels"
	status, err := r.doJSON(ctx, http.MethodPost, endpoint, map[string]any{"port": port}, &resp, 20*time.Second)
	if err != nil && status != http.StatusNotFound && status != http.StatusMethodNotAllowed {
		return "", nil, err
	}
	publicURL := strings.TrimSpace(resp.URL)
	if publicURL == "" {
		publicURL = fmt.Sprintf("https://%d-%s.%s", port, sandboxID, domain)
	}
	closer := &e2bTunnelCloser{
		runner:    r,
		sandboxID: sandboxID,
		port:      port,
	}
	return publicURL, closer, nil
}

type e2bTunnelCloser struct {
	once      sync.Once
	runner    *E2BRunner
	sandboxID string
	port      int
	err       error
}

func (c *e2bTunnelCloser) Close() error {
	c.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		endpoint := fmt.Sprintf("/sandboxes/%s/tunnels/%d", url.PathEscape(c.sandboxID), c.port)
		status, err := c.runner.doJSON(ctx, http.MethodDelete, endpoint, nil, nil, 10*time.Second)
		if err != nil && status != http.StatusNotFound && status != http.StatusMethodNotAllowed {
			c.err = err
		}
	})
	return c.err
}

// Close terminates the active E2B Firecracker sandbox if it was created by this
// runner (or DeleteOnClose is true).
func (r *E2BRunner) Close() error {
	r.mu.Lock()
	sandboxID := r.sandboxID
	shouldDelete := r.autoCreated
	if r.cfg.DeleteOnClose != nil {
		shouldDelete = *r.cfg.DeleteOnClose
	}
	if shouldDelete {
		r.sandboxID = ""
		r.autoCreated = false
	}
	r.mu.Unlock()

	if !shouldDelete || sandboxID == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	status, err := r.doJSON(ctx, http.MethodDelete, "/sandboxes/"+url.PathEscape(sandboxID), nil, nil, 15*time.Second)
	if err != nil && status != http.StatusNotFound {
		return err
	}
	return nil
}
