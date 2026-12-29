package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/unleashtheagents/uta/internal/sandbox"
)

const (
	maxHookOutputBytes = 256 * 1024
	maxHTTPBodyBytes   = 1 << 20
	maxHTTPRedirects   = 5
)

// secretEnvDropPatterns mirrors sandbox/default.yaml so command hooks never
// receive API keys, tokens, or credentials even when the OS sandbox is off.
var secretEnvDropPatterns = []string{
	"*_KEY",
	"*_API_KEY*",
	"*_ACCESS_KEY*",
	"*PRIVATE_KEY*",
	"*SECRET*",
	"*_TOKEN",
	"*_TOKENS",
	"*_TOKEN_*",
	"*PASSWORD*",
	"*PASSWD*",
	"*_PWD",
	"*CREDENTIAL*",
	"SSH_AUTH_SOCK",
	"SSH_AGENT_PID",
	"GPG_AGENT_INFO",
	"DOCKER_HOST",
	"KUBECONFIG",
	"DATABASE_URL",
	"POSTGRES_URL",
	"REDIS_URL",
	"MONGODB_URI",
	"*_DSN",
	"*_AUTH",
	"AUTHORIZATION",
	"BEARER*",
	"UTA_WEB_TOKEN",
	"UTA_MCP_TOKEN",
	"UTA_HITL_WEBHOOK_SECRET",
}

// ScrubEnv returns a copy of env with secret/credential environment variables
// removed (case-insensitive glob match).
func ScrubEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, ok := strings.Cut(kv, "=")
		if !ok || name == "" {
			continue
		}
		if isSecretEnvVar(name) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func isSecretEnvVar(name string) bool {
	upper := strings.ToUpper(name)
	for _, pat := range secretEnvDropPatterns {
		if matched, _ := path.Match(pat, upper); matched {
			return true
		}
	}
	return false
}

// Cloud metadata and non-routable IP ranges that are ALWAYS refused for HTTP
// hooks regardless of allowlist configuration.
var (
	prefixLinkLocalV4   = netip.MustParsePrefix("169.254.0.0/16")
	prefixLinkLocalV6   = netip.MustParsePrefix("fe80::/10")
	prefixAWSIMDSV6     = netip.MustParsePrefix("fd00:ec2::254/128")
	prefixAlibabaIMDS   = netip.MustParsePrefix("100.100.100.200/32")
	prefixOracleIMDS    = netip.MustParsePrefix("192.0.0.192/32")
	prefixThisNetwork   = netip.MustParsePrefix("0.0.0.0/8")
	prefixCGNAT         = netip.MustParsePrefix("100.64.0.0/10")
	prefixReservedV4    = netip.MustParsePrefix("240.0.0.0/4")
	prefixNAT64WellKnwn = netip.MustParsePrefix("64:ff9b::/96")
	prefixNAT64Local    = netip.MustParsePrefix("64:ff9b:1::/48")
)

var blockedMetadataHosts = map[string]bool{
	"metadata.google.internal":  true,
	"metadata.goog":             true,
	"metadata":                  true,
	"instance-data":             true,
	"instance-data.ec2.internal": true,
	"metadata.azure.internal":   true,
	"metadata.aws.internal":     true,
}

// IsAlwaysBlockedSSRFIP reports whether addr is a cloud metadata, link-local,
// unspecified, multicast, broadcast, CGNAT, NAT64, or reserved IP address that
// must NEVER be contacted by an HTTP hook.
func IsAlwaysBlockedSSRFIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if addr.IsUnspecified() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() {
		return true
	}
	if addr.Is4() {
		return prefixLinkLocalV4.Contains(addr) ||
			prefixAlibabaIMDS.Contains(addr) ||
			prefixOracleIMDS.Contains(addr) ||
			prefixThisNetwork.Contains(addr) ||
			prefixCGNAT.Contains(addr) ||
			prefixReservedV4.Contains(addr)
	}
	return prefixLinkLocalV6.Contains(addr) ||
		prefixAWSIMDSV6.Contains(addr) ||
		prefixNAT64WellKnwn.Contains(addr) ||
		prefixNAT64Local.Contains(addr)
}

// IsBlockedHookIP reports whether addr is disallowed for an HTTP hook.
// Loopback (127.0.0.0/8, ::1) is allowed; cloud metadata/link-local/reserved
// addresses are ALWAYS blocked; RFC1918/ULA private ranges are blocked unless
// allowPrivate is true (explicitly allowlisted by the operator).
func IsBlockedHookIP(addr netip.Addr, allowPrivate bool) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if IsAlwaysBlockedSSRFIP(addr) {
		return true
	}
	if addr.IsLoopback() {
		return false
	}
	if addr.IsPrivate() && !allowPrivate {
		return true
	}
	return false
}

// ValidateHookURL validates an HTTP hook destination URL against scheme,
// cloud-metadata/SSRF, and optional host-allowlist rules.
func ValidateHookURL(rawURL string, allowedHosts []string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("invalid URL %q: %w", rawURL, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: unsupported URL scheme %q (only http/https allowed)", ErrSSRFBlocked, u.Scheme)
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return fmt.Errorf("%w: empty URL host", ErrSSRFBlocked)
	}
	if blockedMetadataHosts[host] || strings.HasSuffix(host, ".metadata.google.internal") {
		return fmt.Errorf("%w: cloud metadata host %q is forbidden", ErrSSRFBlocked, host)
	}

	explicitlyAllowed := hostMatchesAllowlist(host, u.Port(), scheme, allowedHosts)
	isLoopbackHost := host == "localhost"

	if ip, ipErr := netip.ParseAddr(host); ipErr == nil {
		ip = ip.Unmap()
		if IsAlwaysBlockedSSRFIP(ip) {
			return fmt.Errorf("%w: IP %s is in a blocked link-local/metadata/reserved range", ErrSSRFBlocked, ip)
		}
		if ip.IsLoopback() {
			isLoopbackHost = true
		} else if ip.IsPrivate() && !explicitlyAllowed {
			return fmt.Errorf("%w: private IP %s requires explicit allow_http_hosts entry", ErrSSRFBlocked, ip)
		}
	}

	if len(allowedHosts) > 0 && !isLoopbackHost && !explicitlyAllowed {
		return fmt.Errorf("%w: %s", ErrHostNotAllowed, u.Host)
	}
	return nil
}

func hostMatchesAllowlist(host, port, scheme string, allowedHosts []string) bool {
	if len(allowedHosts) == 0 {
		return false
	}
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	for _, entry := range allowedHosts {
		entry = strings.TrimSpace(strings.ToLower(entry))
		if entry == "" {
			continue
		}
		entryHost := entry
		entryPort := ""
		if strings.Contains(entry, "://") {
			if pu, err := url.Parse(entry); err == nil {
				entryHost = strings.ToLower(pu.Hostname())
				entryPort = pu.Port()
			}
		} else if h, p, err := net.SplitHostPort(entry); err == nil {
			entryHost = strings.ToLower(strings.Trim(h, "[]"))
			entryPort = p
		}
		entryHost = strings.TrimSuffix(strings.Trim(entryHost, "[]"), ".")
		if entryPort != "" && entryPort != "*" && entryPort != port {
			continue
		}
		if strings.HasPrefix(entryHost, "*.") {
			suffix := strings.TrimPrefix(entryHost, "*")
			if strings.HasSuffix(host, suffix) && len(host) > len(suffix) {
				return true
			}
		} else if host == entryHost {
			return true
		}
	}
	return false
}

// boundedBuffer retains up to max bytes and silently discards overflow.
type boundedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.max <= 0 {
		return len(p), nil
	}
	rem := b.max - b.buf.Len()
	if rem > 0 {
		if len(p) <= rem {
			b.buf.Write(p)
		} else {
			b.buf.Write(p[:rem])
		}
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string { return b.buf.String() }

// execCommandHook executes a trusted type:"command" hook via sandbox.Current()
// (when configured) with a scrubbed environment and structured JSON payload on stdin.
func execCommandHook(ctx context.Context, hook HookSpec, payload HookPayload, workdir string, extraEnv []string) HookOutcome {
	start := time.Now()
	timeout := hook.EffectiveTimeout()
	hctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if workdir == "" {
		workdir = payload.Workdir
	}

	hookEnv := make([]string, 0, len(extraEnv)+5)
	for _, kv := range extraEnv {
		if k, _, ok := strings.Cut(kv, "="); ok && !isSecretEnvVar(k) {
			hookEnv = append(hookEnv, kv)
		}
	}
	hookEnv = append(hookEnv,
		"UTA_HOOK_EVENT="+string(payload.Event),
		"UTA_HOOK_TOOL="+payload.Tool,
		"UTA_HOOK_SESSION="+payload.SessionID,
		"UTA_HOOK_WORKDIR="+workdir,
	)

	var (
		cmd      *exec.Cmd
		confined *sandbox.Command
	)
	if sb := sandbox.Current(); sb != nil {
		sc, err := sb.Shell(hctx, workdir, hookEnv, hook.Command)
		if err != nil {
			return finalizeErrorOutcome(hook, start, fmt.Errorf("sandbox prepare command hook: %w", err), false)
		}
		defer sc.Release()
		confined = sc
		cmd = sc.Cmd
	} else {
		shell := "/bin/sh"
		if runtime.GOOS == "windows" {
			shell = "sh"
		}
		cmd = exec.CommandContext(hctx, shell, "-c", hook.Command)
		cmd.Dir = workdir
	}

	// Guarantee scrubbed environment even when sandbox is nil or ModeOff.
	if cmd.Env == nil {
		cmd.Env = append(ScrubEnv(os.Environ()), hookEnv...)
	} else {
		cmd.Env = ScrubEnv(cmd.Env)
	}
	if confined == nil || confined.Confined == "" {
		prepareProcessGroup(cmd)
	}

	stdinBytes, err := json.Marshal(payload)
	if err != nil {
		return finalizeErrorOutcome(hook, start, fmt.Errorf("marshal hook payload: %w", err), false)
	}
	cmd.Stdin = bytes.NewReader(append(stdinBytes, '\n'))

	stdout := &boundedBuffer{max: maxHookOutputBytes}
	stderr := &boundedBuffer{max: maxHookOutputBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	runErr := cmd.Run()
	elapsed := time.Since(start).Milliseconds()

	outStr := strings.TrimSpace(stdout.String())
	errStr := strings.TrimSpace(stderr.String())

	outcome := HookOutcome{
		Hook:       hook,
		Status:     "executed",
		Decision:   DecisionAllow,
		Stdout:     outStr,
		Stderr:     errStr,
		DurationMS: elapsed,
	}

	if runErr != nil {
		if errors.Is(hctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			outcome.Status = "timeout"
			outcome.TimedOut = true
			outcome.ExitCode = -1
			outcome.Error = fmt.Sprintf("hook timed out after %s", timeout)
			if hook.FailClosed {
				outcome.Decision = DecisionDeny
				outcome.Reason = outcome.Error
			}
			return outcome
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			outcome.Status = "error"
			outcome.ExitCode = -1
			outcome.Error = ctx.Err().Error()
			return outcome
		}
		var ee *exec.ExitError
		if errors.As(runErr, &ee) {
			outcome.ExitCode = ee.ExitCode()
		} else {
			outcome.Status = "error"
			outcome.ExitCode = -1
			outcome.Error = runErr.Error()
			if hook.FailClosed {
				outcome.Decision = DecisionDeny
				outcome.Reason = outcome.Error
			}
			return outcome
		}
	}

	// Parse structured JSON response from stdout if present.
	parsedResp, hasJSON := parseHookResponseJSON(outStr)

	switch outcome.ExitCode {
	case 0:
		if hasJSON {
			outcome.Decision = parsedResp.Decision
			outcome.Reason = parsedResp.Reason
			outcome.Overwrite = parsedResp.Overwrite
			outcome.OverwriteResult = parsedResp.OverwriteResult
			outcome.HasOverwriteResult = parsedResp.HasOverwriteResult
		} else {
			outcome.Decision = DecisionAllow
		}
	case 2:
		outcome.Decision = DecisionDeny
		if hasJSON {
			outcome.Reason = parsedResp.Reason
			outcome.Overwrite = parsedResp.Overwrite
			outcome.OverwriteResult = parsedResp.OverwriteResult
			outcome.HasOverwriteResult = parsedResp.HasOverwriteResult
		}
		if outcome.Reason == "" {
			if errStr != "" {
				outcome.Reason = errStr
			} else if outStr != "" {
				outcome.Reason = outStr
			} else {
				outcome.Reason = "blocked by hook (exit code 2)"
			}
		}
	default:
		outcome.Status = "error"
		if errStr != "" {
			outcome.Error = fmt.Sprintf("hook exited %d: %s", outcome.ExitCode, errStr)
		} else {
			outcome.Error = fmt.Sprintf("hook exited %d", outcome.ExitCode)
		}
		if hook.FailClosed {
			outcome.Decision = DecisionDeny
			outcome.Reason = outcome.Error
		}
	}
	return outcome
}

// execHTTPHook executes a trusted type:"http" hook by POSTing HookPayload JSON
// with bounded timeout and strict SSRF/metadata protection (at both URL
// validation time, redirect time, and dial Control time).
func execHTTPHook(ctx context.Context, hook HookSpec, payload HookPayload, allowedHosts []string) HookOutcome {
	start := time.Now()
	if err := ValidateHookURL(hook.URL, allowedHosts); err != nil {
		return finalizeErrorOutcome(hook, start, err, false)
	}

	timeout := hook.EffectiveTimeout()
	hctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return finalizeErrorOutcome(hook, start, fmt.Errorf("marshal hook payload: %w", err), false)
	}

	req, err := http.NewRequestWithContext(hctx, http.MethodPost, hook.URL, bytes.NewReader(bodyBytes))
	if err != nil {
		return finalizeErrorOutcome(hook, start, fmt.Errorf("build HTTP hook request: %w", err), false)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "uta-hooks/1.0")
	for k, v := range hook.Headers {
		if strings.EqualFold(k, "host") || strings.EqualFold(k, "content-length") {
			continue
		}
		req.Header.Set(k, v)
	}

	u, _ := url.Parse(hook.URL)
	var allowPrivateForRequest atomic.Bool
	if u != nil {
		allowPrivateForRequest.Store(hostMatchesAllowlist(
			strings.TrimSuffix(strings.ToLower(u.Hostname()), "."), u.Port(), strings.ToLower(u.Scheme), allowedHosts,
		))
	}

	dialer := &net.Dialer{
		Timeout: timeout,
		Control: func(_, address string, _ syscall.RawConn) error {
			return checkDialIP(address, allowPrivateForRequest.Load())
		},
	}
	transport := &http.Transport{
		Proxy:                 nil, // never route around SSRF check via ambient proxy env
		DialContext:           dialer.DialContext,
		ResponseHeaderTimeout: timeout,
		DisableKeepAlives:     true,
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) >= maxHTTPRedirects {
				return errors.New("hooks: too many HTTP redirects")
			}
			if err := ValidateHookURL(r.URL.String(), allowedHosts); err != nil {
				return err
			}
			allowPrivateForRequest.Store(hostMatchesAllowlist(
				strings.TrimSuffix(strings.ToLower(r.URL.Hostname()), "."), r.URL.Port(), strings.ToLower(r.URL.Scheme), allowedHosts,
			))
			return nil
		},
	}

	resp, err := client.Do(req)
	elapsed := time.Since(start).Milliseconds()
	if err != nil {
		timedOut := errors.Is(hctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
		return finalizeErrorOutcome(hook, start, err, timedOut)
	}
	defer resp.Body.Close()

	respBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, maxHTTPBodyBytes))
	respStr := strings.TrimSpace(string(respBytes))

	outcome := HookOutcome{
		Hook:       hook,
		Status:     "executed",
		Decision:   DecisionAllow,
		HTTPStatus: resp.StatusCode,
		Stdout:     respStr,
		DurationMS: elapsed,
	}
	if readErr != nil {
		outcome.Status = "error"
		outcome.Error = fmt.Sprintf("read HTTP hook response: %v", readErr)
		if hook.FailClosed {
			outcome.Decision = DecisionDeny
			outcome.Reason = outcome.Error
		}
		return outcome
	}

	parsedResp, hasJSON := parseHookResponseJSON(respStr)
	if hasJSON {
		outcome.Decision = parsedResp.Decision
		outcome.Reason = parsedResp.Reason
		outcome.Overwrite = parsedResp.Overwrite
		outcome.OverwriteResult = parsedResp.OverwriteResult
		outcome.HasOverwriteResult = parsedResp.HasOverwriteResult
		if resp.StatusCode >= 400 && outcome.Decision == DecisionAllow {
			outcome.Status = "error"
			outcome.Error = fmt.Sprintf("HTTP hook returned status %d", resp.StatusCode)
			if hook.FailClosed {
				outcome.Decision = DecisionDeny
				outcome.Reason = outcome.Error
			}
		}
		return outcome
	}

	if resp.StatusCode >= 400 {
		outcome.Status = "error"
		outcome.Error = fmt.Sprintf("HTTP hook returned status %d: %s", resp.StatusCode, respStr)
		if hook.FailClosed {
			outcome.Decision = DecisionDeny
			outcome.Reason = outcome.Error
		}
	}
	return outcome
}

func checkDialIP(address string, allowPrivate bool) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("%w: invalid address %q", ErrSSRFBlocked, address)
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("%w: invalid IP %q", ErrSSRFBlocked, host)
	}
	if IsBlockedHookIP(ip, allowPrivate) {
		return fmt.Errorf("%w: destination IP %s is blocked", ErrSSRFBlocked, ip)
	}
	return nil
}

func finalizeErrorOutcome(hook HookSpec, start time.Time, err error, timedOut bool) HookOutcome {
	status := "error"
	if timedOut {
		status = "timeout"
	}
	o := HookOutcome{
		Hook:       hook,
		Status:     status,
		Decision:   DecisionAllow,
		DurationMS: time.Since(start).Milliseconds(),
		TimedOut:   timedOut,
		Error:      err.Error(),
	}
	if hook.FailClosed {
		o.Decision = DecisionDeny
		o.Reason = err.Error()
	}
	return o
}

// parseHookResponseJSON parses a JSON object from hook stdout/HTTP body.
// If the whole string is a JSON object it parses directly; otherwise it checks
// the last non-empty line in case a command printed diagnostic lines first.
func parseHookResponseJSON(raw string) (HookResponse, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return HookResponse{}, false
	}
	if strings.HasPrefix(trimmed, "{") {
		var r HookResponse
		if err := json.Unmarshal([]byte(trimmed), &r); err == nil {
			return r, true
		}
	}
	lines := strings.Split(trimmed, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if strings.HasPrefix(line, "{") && strings.HasSuffix(line, "}") {
			var r HookResponse
			if err := json.Unmarshal([]byte(line), &r); err == nil {
				return r, true
			}
		}
	}
	return HookResponse{}, false
}
