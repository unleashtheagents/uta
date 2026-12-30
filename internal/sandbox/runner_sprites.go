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
	// SpritesDefaultAPIURL is the default Fly.io Sprites REST API base URL.
	SpritesDefaultAPIURL = "https://api.sprites.dev"
	// SpritesTokenEnv is the environment variable supplying the Fly.io Sprites bearer token.
	SpritesTokenEnv = "FLY_SPRITES_TOKEN"
	// SpritesAPIURLEnv overrides the Fly.io Sprites REST API base URL.
	SpritesAPIURLEnv = "SPRITES_API_URL"
)

// SpritesConfig configures SpritesRunner.
type SpritesConfig struct {
	// Token is the Fly.io Sprites API token (defaults to FLY_SPRITES_TOKEN).
	Token string
	// APIURL overrides the Sprites API base URL (defaults to SPRITES_API_URL or
	// https://api.sprites.dev). Subject to strict SSRF/cloud-metadata checks.
	APIURL string
	// SpriteName pins an existing or named sprite. When empty, an ephemeral
	// sprite ("uta-<hex>") is provisioned lazily on first Exec and deleted on
	// Close.
	SpriteName string
	// AllowEnv lists env var names or globs allowed past secret scrubbing.
	AllowEnv []string
	// HTTPClient optionally overrides the HTTP client (e.g. httptest.Server.Client()).
	// Endpoint URL validation still runs on every request.
	HTTPClient *http.Client
	// DeleteOnClose controls whether Close deletes the sprite. Defaults to true
	// for auto-created ephemeral sprites and false for pre-supplied SpriteName.
	DeleteOnClose *bool
}

// SpritesRunner executes commands in Fly.io Sprites remote microVMs via the
// Sprites REST API, with CoW checkpoints (Snapshot/Restore/Fork) and HTTPS
// tunnels.
type SpritesRunner struct {
	cfg SpritesConfig

	mu          sync.Mutex
	spriteName  string
	autoCreated bool
}

// NewSpritesRunner constructs a SpritesRunner from an optional config.
func NewSpritesRunner(cfgs ...SpritesConfig) *SpritesRunner {
	var cfg SpritesConfig
	if len(cfgs) > 0 {
		cfg = cfgs[0]
	}
	return &SpritesRunner{
		cfg:        cfg,
		spriteName: strings.TrimSpace(cfg.SpriteName),
	}
}

func (r *SpritesRunner) Name() string { return "sprites" }

func (r *SpritesRunner) Capabilities() RunnerCaps {
	return RunnerCaps{
		HardwareVM:       true,
		Snapshots:        true,
		Forking:          true,
		Tunnels:          true,
		Remote:           true,
		DockerInSandbox:  false,
		WindowsSupported: true,
	}
}

func (r *SpritesRunner) token() string {
	if t := strings.TrimSpace(r.cfg.Token); t != "" {
		return t
	}
	return strings.TrimSpace(os.Getenv(SpritesTokenEnv))
}

func (r *SpritesRunner) rawAPIURL() string {
	if u := strings.TrimSpace(r.cfg.APIURL); u != "" {
		return u
	}
	if u := strings.TrimSpace(os.Getenv(SpritesAPIURLEnv)); u != "" {
		return u
	}
	return SpritesDefaultAPIURL
}

func (r *SpritesRunner) validatedBaseURL() (string, error) {
	u, err := ValidateRunnerEndpointURL(r.rawAPIURL())
	if err != nil {
		return "", err
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func (r *SpritesRunner) httpClient(timeout time.Duration) *http.Client {
	if r.cfg.HTTPClient != nil {
		return r.cfg.HTTPClient
	}
	return newRunnerHTTPClient(timeout)
}

func (r *SpritesRunner) Available(_ context.Context) (bool, string) {
	if r.token() == "" {
		return false, fmt.Sprintf("%s not set; create a token at https://sprites.dev and export %s", SpritesTokenEnv, SpritesTokenEnv)
	}
	baseURL, err := r.validatedBaseURL()
	if err != nil {
		return false, err.Error()
	}
	return true, fmt.Sprintf("Fly.io Sprites (%s)", baseURL)
}

func (r *SpritesRunner) doJSON(ctx context.Context, method, endpointPath string, reqBody any, respOut any, timeout time.Duration) (int, error) {
	tok := r.token()
	if tok == "" {
		return 0, fmt.Errorf("%w: %s is not set", ErrRunnerUnavailable, SpritesTokenEnv)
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
			return 0, fmt.Errorf("sprites: marshal request: %w", err)
		}
		bodyReader = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
	if err != nil {
		return 0, fmt.Errorf("sprites: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "uta-runner-sprites/1.0")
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
		return 0, fmt.Errorf("sprites %s %s: %w", method, endpointPath, err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxRunnerHTTPBodyBytes))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("sprites %s %s: read body: %w", method, endpointPath, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(respBytes))
		if len(msg) > 512 {
			msg = msg[:512] + "..."
		}
		return resp.StatusCode, fmt.Errorf("sprites %s %s: HTTP %d: %s", method, endpointPath, resp.StatusCode, msg)
	}
	if respOut != nil && len(bytes.TrimSpace(respBytes)) > 0 {
		if err := json.Unmarshal(respBytes, respOut); err != nil {
			return resp.StatusCode, fmt.Errorf("sprites %s %s: decode response: %w", method, endpointPath, err)
		}
	}
	return resp.StatusCode, nil
}

func (r *SpritesRunner) ensureSprite(ctx context.Context) (string, error) {
	r.mu.Lock()
	name := r.spriteName
	r.mu.Unlock()
	if name != "" {
		if err := validatePathSegment("sprite name", name); err != nil {
			return "", err
		}
		return name, nil
	}

	candidate := "uta-" + randomHex(6)
	var created struct {
		Name string `json:"name"`
		ID   string `json:"id"`
	}
	if _, err := r.doJSON(ctx, http.MethodPost, "/v1/sprites", map[string]any{
		"name": candidate,
	}, &created, 30*time.Second); err != nil {
		return "", err
	}
	resolved := strings.TrimSpace(created.Name)
	if resolved == "" {
		resolved = strings.TrimSpace(created.ID)
	}
	if resolved == "" {
		resolved = candidate
	}
	if err := validatePathSegment("sprite name", resolved); err != nil {
		return "", err
	}

	r.mu.Lock()
	r.spriteName = resolved
	r.autoCreated = true
	r.mu.Unlock()
	return resolved, nil
}

// SpriteName returns the currently bound or provisioned sprite name.
func (r *SpritesRunner) SpriteName() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.spriteName
}

func (r *SpritesRunner) Exec(ctx context.Context, req ExecRequest) (*ExecResult, error) {
	if len(req.Command) == 0 {
		return nil, errors.New("sprites: empty command")
	}

	execCtx := ctx
	var cancel context.CancelFunc
	timeout := defaultRunnerHTTPTimeout
	if req.Timeout > 0 {
		timeout = req.Timeout
		execCtx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}

	sprite, err := r.ensureSprite(execCtx)
	if err != nil {
		return nil, err
	}

	payload := map[string]any{
		"cmd": req.Command,
	}
	if strings.TrimSpace(req.Workdir) != "" {
		payload["workdir"] = req.Workdir
	}
	if scrubbed := ScrubRunnerEnv(req.Env, r.cfg.AllowEnv); len(scrubbed) > 0 {
		payload["env"] = envSliceToMap(scrubbed)
	}
	if len(req.Stdin) > 0 {
		payload["stdin"] = string(req.Stdin)
	}
	if req.Timeout > 0 {
		payload["timeout_ms"] = req.Timeout.Milliseconds()
	}

	start := time.Now()
	var resp struct {
		Stdout   string `json:"stdout"`
		Stderr   string `json:"stderr"`
		ExitCode int    `json:"exit_code"`
	}
	if _, err := r.doJSON(execCtx, http.MethodPost, "/v1/sprites/"+url.PathEscape(sprite)+"/exec", payload, &resp, timeout); err != nil {
		return nil, err
	}
	return &ExecResult{
		Stdout:   []byte(resp.Stdout),
		Stderr:   []byte(resp.Stderr),
		ExitCode: resp.ExitCode,
		Duration: time.Since(start),
	}, nil
}

// Snapshot creates a copy-on-write checkpoint of the active Fly.io Sprite.
func (r *SpritesRunner) Snapshot(ctx context.Context, req SnapshotRequest) (*Snapshot, error) {
	sprite, err := r.ensureSprite(ctx)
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
		ID        string `json:"id"`
		Name      string `json:"name"`
		CreatedAt string `json:"created_at"`
	}
	if _, err := r.doJSON(ctx, http.MethodPost, "/v1/sprites/"+url.PathEscape(sprite)+"/checkpoints", body, &resp, 30*time.Second); err != nil {
		return nil, err
	}
	if strings.TrimSpace(resp.ID) == "" {
		return nil, errors.New("sprites: snapshot response missing checkpoint id")
	}
	name := resp.Name
	if name == "" {
		name = req.Name
	}
	createdAt := resp.CreatedAt
	if createdAt == "" {
		createdAt = time.Now().UTC().Format(time.RFC3339)
	}
	return &Snapshot{
		ID:        resp.ID,
		Name:      name,
		Runner:    r.Name(),
		CreatedAt: createdAt,
	}, nil
}

// Restore restores the active Fly.io Sprite to the specified checkpoint ID.
func (r *SpritesRunner) Restore(ctx context.Context, snapshotID string) error {
	if err := validatePathSegment("snapshot id", snapshotID); err != nil {
		return err
	}
	sprite, err := r.ensureSprite(ctx)
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("/v1/sprites/%s/checkpoints/%s/restore", url.PathEscape(sprite), url.PathEscape(snapshotID))
	_, err = r.doJSON(ctx, http.MethodPost, endpoint, map[string]any{}, nil, 30*time.Second)
	return err
}

// Fork branches a new Fly.io Sprite from the specified checkpoint ID.
func (r *SpritesRunner) Fork(ctx context.Context, snapshotID, targetName string) (string, error) {
	if err := validatePathSegment("snapshot id", snapshotID); err != nil {
		return "", err
	}
	targetName = strings.TrimSpace(targetName)
	if targetName == "" {
		targetName = "uta-fork-" + randomHex(4)
	}
	if err := validatePathSegment("target sprite name", targetName); err != nil {
		return "", err
	}
	sprite, err := r.ensureSprite(ctx)
	if err != nil {
		return "", err
	}
	endpoint := fmt.Sprintf("/v1/sprites/%s/checkpoints/%s/fork", url.PathEscape(sprite), url.PathEscape(snapshotID))
	var resp struct {
		Name string `json:"name"`
		ID   string `json:"id"`
	}
	if _, err := r.doJSON(ctx, http.MethodPost, endpoint, map[string]any{"name": targetName}, &resp, 30*time.Second); err != nil {
		return "", err
	}
	if strings.TrimSpace(resp.Name) != "" {
		return resp.Name, nil
	}
	if strings.TrimSpace(resp.ID) != "" {
		return resp.ID, nil
	}
	return targetName, nil
}

// Tunnel exposes a port on the active Sprite via its HTTPS URL
// (`https://<sprite>.sprites.app`). Closing the returned io.Closer tears down
// the tunnel exposure.
func (r *SpritesRunner) Tunnel(ctx context.Context, port int) (string, io.Closer, error) {
	if port < 1 || port > 65535 {
		return "", nil, fmt.Errorf("sprites: invalid tunnel port %d (must be 1..65535)", port)
	}
	sprite, err := r.ensureSprite(ctx)
	if err != nil {
		return "", nil, err
	}
	var resp struct {
		URL string `json:"url"`
	}
	endpoint := "/v1/sprites/" + url.PathEscape(sprite) + "/url"
	if _, err := r.doJSON(ctx, http.MethodPut, endpoint, map[string]any{
		"port": port,
	}, &resp, 20*time.Second); err != nil {
		return "", nil, err
	}
	publicURL := strings.TrimSpace(resp.URL)
	if publicURL == "" {
		publicURL = fmt.Sprintf("https://%s.sprites.app", sprite)
	}
	closer := &spritesTunnelCloser{
		runner: r,
		sprite: sprite,
	}
	return publicURL, closer, nil
}

type spritesTunnelCloser struct {
	once   sync.Once
	runner *SpritesRunner
	sprite string
	err    error
}

func (c *spritesTunnelCloser) Close() error {
	c.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		endpoint := "/v1/sprites/" + url.PathEscape(c.sprite) + "/url"
		status, err := c.runner.doJSON(ctx, http.MethodDelete, endpoint, nil, nil, 10*time.Second)
		if err != nil && status != http.StatusNotFound {
			c.err = err
		}
	})
	return c.err
}

// Close destroys an ephemeral auto-created sprite (or any bound sprite when
// DeleteOnClose is true).
func (r *SpritesRunner) Close() error {
	r.mu.Lock()
	sprite := r.spriteName
	shouldDelete := r.autoCreated
	if r.cfg.DeleteOnClose != nil {
		shouldDelete = *r.cfg.DeleteOnClose
	}
	if shouldDelete {
		r.spriteName = ""
		r.autoCreated = false
	}
	r.mu.Unlock()

	if !shouldDelete || sprite == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	status, err := r.doJSON(ctx, http.MethodDelete, "/v1/sprites/"+url.PathEscape(sprite), nil, nil, 15*time.Second)
	if err != nil && status != http.StatusNotFound {
		return err
	}
	return nil
}
