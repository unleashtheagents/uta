package sandbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os/exec"
	"path"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Sentinel errors returned by Runner implementations and RunnerRegistry.
var (
	ErrRunnerUnsupported = errors.New("sandbox runner: operation unsupported")
	ErrRunnerNotFound    = errors.New("sandbox runner: not found")
	ErrRunnerUnavailable = errors.New("sandbox runner: unavailable")
	ErrRunnerSSRFBlocked = errors.New("sandbox runner: URL blocked by SSRF policy")
)

// RunnerCaps describes what isolation, lifecycle, and platform features a
// sandbox Runner backend supports.
type RunnerCaps struct {
	HardwareVM       bool `json:"hardware_vm"`
	Snapshots        bool `json:"snapshots"`
	Forking          bool `json:"forking"`
	Tunnels          bool `json:"tunnels"`
	Remote           bool `json:"remote"`
	DockerInSandbox  bool `json:"docker_in_sandbox"`
	WindowsSupported bool `json:"windows_supported"`
}

// ExecRequest describes a single command execution inside a Runner.
type ExecRequest struct {
	Command  []string      `json:"command"`
	Workdir  string        `json:"workdir,omitempty"`
	Env      []string      `json:"env,omitempty"`
	Stdin    []byte        `json:"stdin,omitempty"`
	Timeout  time.Duration `json:"timeout,omitempty"`
	Provider string        `json:"provider,omitempty"`
}

// ExecResult captures the outcome of a Runner.Exec call.
type ExecResult struct {
	Stdout   []byte        `json:"stdout,omitempty"`
	Stderr   []byte        `json:"stderr,omitempty"`
	ExitCode int           `json:"exit_code"`
	Duration time.Duration `json:"duration"`
}

// SnapshotRequest names and describes a point-in-time sandbox snapshot.
type SnapshotRequest struct {
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
}

// Snapshot describes a persisted sandbox snapshot or checkpoint.
type Snapshot struct {
	ID        string `json:"id"`
	Name      string `json:"name,omitempty"`
	Runner    string `json:"runner"`
	CreatedAt string `json:"created_at"`
}

// Runner is the pluggable execution backend interface unifying local OS
// sandboxes, local hardware microVMs (Docker sbx), cloud microVMs (Fly.io
// Sprites, E2B Firecracker), and remote SSH workstations.
type Runner interface {
	Name() string
	Available(ctx context.Context) (bool, string)
	Capabilities() RunnerCaps
	Exec(ctx context.Context, req ExecRequest) (*ExecResult, error)
	Snapshot(ctx context.Context, req SnapshotRequest) (*Snapshot, error)
	Restore(ctx context.Context, snapshotID string) error
	Fork(ctx context.Context, snapshotID, targetName string) (string, error)
	Tunnel(ctx context.Context, port int) (string, io.Closer, error)
	Close() error
}

// RunnerInfo is a point-in-time availability and capability report for one
// registered runner, used by `uta teleport runners` and `uta run --runner`.
type RunnerInfo struct {
	Name         string     `json:"name"`
	Available    bool       `json:"available"`
	Reason       string     `json:"reason,omitempty"`
	Capabilities RunnerCaps `json:"capabilities"`
}

// CommandExec executes a host CLI binary (such as `sbx` or `ssh`) and can be
// injected in tests for deterministic runner verification without requiring
// external binaries or network access.
type CommandExec func(ctx context.Context, name string, args []string, stdin []byte, workdir string, env []string) (*ExecResult, error)

// RunnerRegistry holds named sandbox Runner backends and resolves them by name.
type RunnerRegistry struct {
	mu      sync.RWMutex
	runners map[string]Runner
	order   []string
}

// NewRunnerRegistry returns an empty RunnerRegistry.
func NewRunnerRegistry() *RunnerRegistry {
	return &RunnerRegistry{
		runners: make(map[string]Runner),
	}
}

// DefaultRunnerRegistry returns a RunnerRegistry pre-populated with all five
// built-in runners: "local", "docker-sbx", "sprites", "e2b", and "ssh".
func DefaultRunnerRegistry() *RunnerRegistry {
	reg := NewRunnerRegistry()
	_ = reg.Register(NewLocalRunner())
	_ = reg.Register(NewDockerSBXRunner())
	_ = reg.Register(NewSpritesRunner())
	_ = reg.Register(NewE2BRunner())
	_ = reg.Register(NewSSHRunner())
	return reg
}

// Register adds or replaces a runner in the registry under its normalized name.
func (r *RunnerRegistry) Register(runner Runner) error {
	if runner == nil {
		return errors.New("sandbox runner registry: nil runner")
	}
	name := strings.ToLower(strings.TrimSpace(runner.Name()))
	if name == "" {
		return errors.New("sandbox runner registry: empty runner name")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.runners[name]; !exists {
		r.order = append(r.order, name)
	}
	r.runners[name] = runner
	return nil
}

// Get resolves a runner by name (case-insensitive). An empty name resolves to
// "local" when registered.
func (r *RunnerRegistry) Get(name string) (Runner, error) {
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" {
		key = "local"
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if runner, ok := r.runners[key]; ok {
		return runner, nil
	}
	return nil, fmt.Errorf("%w: %q (available runners: %s)", ErrRunnerNotFound, name, strings.Join(r.order, ", "))
}

// Names returns all registered runner names in registration order.
func (r *RunnerRegistry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, len(r.order))
	copy(out, r.order)
	return out
}

// List returns all registered runners in registration order.
func (r *RunnerRegistry) List() []Runner {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Runner, 0, len(r.order))
	for _, name := range r.order {
		out = append(out, r.runners[name])
	}
	return out
}

// DetectAll probes every registered runner and returns availability and
// capabilities in registration order.
func (r *RunnerRegistry) DetectAll(ctx context.Context) []RunnerInfo {
	runners := r.List()
	infos := make([]RunnerInfo, 0, len(runners))
	for _, runner := range runners {
		ok, reason := runner.Available(ctx)
		infos = append(infos, RunnerInfo{
			Name:         runner.Name(),
			Available:    ok,
			Reason:       reason,
			Capabilities: runner.Capabilities(),
		})
	}
	return infos
}

// Close closes every registered runner and joins any returned errors.
func (r *RunnerRegistry) Close() error {
	runners := r.List()
	var errs []error
	for _, runner := range runners {
		if err := runner.Close(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", runner.Name(), err))
		}
	}
	return errors.Join(errs...)
}

// --- Shared Environment Scrubbing ---

var (
	defaultDropOnce     sync.Once
	defaultDropPatterns []string
)

func runnerDropPatterns() []string {
	defaultDropOnce.Do(func() {
		rules := DefaultRules()
		patterns := make([]string, 0, len(rules.EnvDrop)+4)
		for _, p := range rules.EnvDrop {
			patterns = append(patterns, strings.ToUpper(strings.TrimSpace(p)))
		}
		// Ensure cloud runner credentials are always scrubbed by default even
		// if default.yaml evolves.
		for _, extra := range []string{"FLY_SPRITES_TOKEN", "E2B_API_KEY", "UTA_SSH_KEY"} {
			patterns = append(patterns, extra)
		}
		defaultDropPatterns = patterns
	})
	return defaultDropPatterns
}

func envMatchesAny(patterns []string, name string) bool {
	upper := strings.ToUpper(name)
	for _, pat := range patterns {
		pat = strings.ToUpper(strings.TrimSpace(pat))
		if pat == "" {
			continue
		}
		if ok, _ := path.Match(pat, upper); ok {
			return true
		}
	}
	return false
}

// ScrubRunnerEnv filters env (KEY=value entries) by removing secret/credential
// variables defined in default sandbox rules unless explicitly matched by
// allow. Later entries for the same key override earlier ones.
func ScrubRunnerEnv(env []string, allow []string) []string {
	if len(env) == 0 {
		return nil
	}
	drop := runnerDropPatterns()
	idx := make(map[string]int, len(env))
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, value, ok := strings.Cut(kv, "=")
		if !ok || strings.TrimSpace(name) == "" {
			continue
		}
		if envMatchesAny(drop, name) && !envMatchesAny(allow, name) {
			continue
		}
		if i, exists := idx[name]; exists {
			out[i] = name + "=" + value
		} else {
			idx[name] = len(out)
			out = append(out, name+"="+value)
		}
	}
	return out
}

// --- Shared Subprocess Executor ---

func defaultCommandExec(ctx context.Context, name string, args []string, stdin []byte, workdir string, env []string) (*ExecResult, error) {
	start := time.Now()
	cmd := exec.CommandContext(ctx, name, args...)
	if workdir != "" {
		cmd.Dir = workdir
	}
	if env != nil {
		cmd.Env = env
	}
	if len(stdin) > 0 {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	dur := time.Since(start)
	res := &ExecResult{
		Stdout:   stdout.Bytes(),
		Stderr:   stderr.Bytes(),
		Duration: dur,
	}
	if err == nil {
		return res, nil
	}
	if ctx.Err() != nil {
		res.ExitCode = -1
		return res, ctx.Err()
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		res.ExitCode = ee.ExitCode()
		return res, nil
	}
	return nil, err
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// --- Shared SSRF & Cloud Metadata Protection for Cloud Runners ---

var (
	runnerPrefixLinkLocalV4   = netip.MustParsePrefix("169.254.0.0/16")
	runnerPrefixLinkLocalV6   = netip.MustParsePrefix("fe80::/10")
	runnerPrefixAWSIMDSV6     = netip.MustParsePrefix("fd00:ec2::254/128")
	runnerPrefixAlibabaIMDS   = netip.MustParsePrefix("100.100.100.200/32")
	runnerPrefixOracleIMDS    = netip.MustParsePrefix("192.0.0.192/32")
	runnerPrefixThisNetwork   = netip.MustParsePrefix("0.0.0.0/8")
	runnerPrefixCGNAT         = netip.MustParsePrefix("100.64.0.0/10")
	runnerPrefixReservedV4    = netip.MustParsePrefix("240.0.0.0/4")
	runnerPrefixNAT64WellKnwn = netip.MustParsePrefix("64:ff9b::/96")
	runnerPrefixNAT64Local    = netip.MustParsePrefix("64:ff9b:1::/48")
)

var runnerBlockedMetadataHosts = map[string]bool{
	"metadata.google.internal":   true,
	"metadata.goog":              true,
	"metadata":                   true,
	"instance-data":              true,
	"instance-data.ec2.internal": true,
	"metadata.azure.internal":    true,
	"metadata.aws.internal":      true,
}

func isBlockedRunnerIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() {
		return false
	}
	if addr.IsUnspecified() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() {
		return true
	}
	if addr.Is4() {
		return runnerPrefixLinkLocalV4.Contains(addr) ||
			runnerPrefixAlibabaIMDS.Contains(addr) ||
			runnerPrefixOracleIMDS.Contains(addr) ||
			runnerPrefixThisNetwork.Contains(addr) ||
			runnerPrefixCGNAT.Contains(addr) ||
			runnerPrefixReservedV4.Contains(addr)
	}
	return runnerPrefixLinkLocalV6.Contains(addr) ||
		runnerPrefixAWSIMDSV6.Contains(addr) ||
		runnerPrefixNAT64WellKnwn.Contains(addr) ||
		runnerPrefixNAT64Local.Contains(addr)
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap().IsLoopback()
	}
	return false
}

// ValidateRunnerEndpointURL enforces SSRF and cloud-metadata protections on a
// cloud runner API base URL. It permits HTTPS endpoints and HTTP loopback
// endpoints (such as httptest.NewServer on 127.0.0.1 / ::1 / localhost), while
// rejecting cloud metadata hosts/IPs, link-local, unspecified, multicast, CGNAT,
// NAT64, reserved ranges, non-HTTP(S) schemes, and non-loopback plaintext HTTP.
func ValidateRunnerEndpointURL(rawURL string) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: empty endpoint URL", ErrRunnerSSRFBlocked)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: malformed URL %q: %v", ErrRunnerSSRFBlocked, rawURL, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("%w: unsupported scheme %q (only https or loopback http allowed)", ErrRunnerSSRFBlocked, u.Scheme)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: embedded URL credentials are not allowed", ErrRunnerSSRFBlocked)
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return nil, fmt.Errorf("%w: empty host", ErrRunnerSSRFBlocked)
	}
	if runnerBlockedMetadataHosts[host] || strings.HasSuffix(host, ".metadata.google.internal") {
		return nil, fmt.Errorf("%w: cloud metadata host %q is forbidden", ErrRunnerSSRFBlocked, host)
	}
	// Strip IPv6 zone identifier if present before parsing.
	ipCandidate := host
	if i := strings.IndexByte(ipCandidate, '%'); i >= 0 {
		ipCandidate = ipCandidate[:i]
	}
	if addr, err := netip.ParseAddr(ipCandidate); err == nil {
		addr = addr.Unmap()
		if isBlockedRunnerIP(addr) {
			return nil, fmt.Errorf("%w: IP %s is in a blocked metadata/link-local/reserved range", ErrRunnerSSRFBlocked, addr)
		}
	}
	if scheme == "http" && !isLoopbackHost(ipCandidate) {
		return nil, fmt.Errorf("%w: plaintext http is only permitted for loopback hosts; use https for %q", ErrRunnerSSRFBlocked, host)
	}
	return u, nil
}

func checkRunnerDialIP(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	if i := strings.IndexByte(host, '%'); i >= 0 {
		host = host[:i]
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("%w: invalid dial IP %q", ErrRunnerSSRFBlocked, host)
	}
	if isBlockedRunnerIP(addr) {
		return fmt.Errorf("%w: resolved IP %s is blocked by SSRF policy", ErrRunnerSSRFBlocked, addr.Unmap())
	}
	return nil
}

const (
	defaultRunnerHTTPTimeout = 60 * time.Second
	maxRunnerHTTPBodyBytes   = 8 * 1024 * 1024
	maxRunnerHTTPRedirects   = 3
)

func newRunnerHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = defaultRunnerHTTPTimeout
	}
	dialer := &net.Dialer{
		Timeout: 15 * time.Second,
		Control: checkRunnerDialIP,
	}
	transport := &http.Transport{
		Proxy:                 nil, // never bypass SSRF check via ambient proxy env
		DialContext:           dialer.DialContext,
		ResponseHeaderTimeout: timeout,
		TLSHandshakeTimeout:   15 * time.Second,
		DisableKeepAlives:     true,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRunnerHTTPRedirects {
				return fmt.Errorf("%w: too many redirects", ErrRunnerSSRFBlocked)
			}
			if _, err := ValidateRunnerEndpointURL(req.URL.String()); err != nil {
				return err
			}
			if len(via) > 0 && !strings.EqualFold(via[0].URL.Host, req.URL.Host) {
				return fmt.Errorf("%w: cross-host redirect from %q to %q refused", ErrRunnerSSRFBlocked, via[0].URL.Host, req.URL.Host)
			}
			return nil
		},
	}
}

func envSliceToMap(env []string) map[string]string {
	if len(env) == 0 {
		return nil
	}
	m := make(map[string]string, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
			m[k] = v
		}
	}
	return m
}

func validatePathSegment(kind, val string) error {
	if strings.TrimSpace(val) == "" {
		return fmt.Errorf("sandbox runner: empty %s", kind)
	}
	if strings.ContainsAny(val, "/\\\x00\r\n") || val == "." || val == ".." || strings.Contains(val, "..") {
		return fmt.Errorf("sandbox runner: invalid %s %q", kind, val)
	}
	return nil
}
