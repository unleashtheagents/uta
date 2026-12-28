package hitl

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/unleashtheagents/uta/internal/redact"
)

const (
	// MinWebhookSecretBytes is the minimum allowed length for HMAC signing
	// secrets used by SignAction, VerifySignedAction, and webhook signing.
	MinWebhookSecretBytes = 16

	// SignatureHeader carries the HMAC-SHA256 hex digest of webhook bodies
	// formatted as "sha256=<hex>".
	SignatureHeader = "X-UTA-Signature-256"

	// Supported notification formats.
	FormatWebhook = "webhook"
	FormatSlack   = "slack"
	FormatDiscord = "discord"
	FormatNtfy    = "ntfy"

	// DefaultCallbackTTL is the default lifetime of signed callback tokens
	// embedded in outgoing notifications.
	DefaultCallbackTTL = 15 * time.Minute

	// MaxCallbackTTL bounds configured callback token lifetimes (up to 7 days
	// for long-running async HITL waits).
	MaxCallbackTTL = 7 * 24 * time.Hour

	// CallbackTTLEnv configures the default callback token lifetime when
	// WebhookConfig.CallbackTTL / NotifyOptions.CallbackTTL is zero.
	// Accepts Go duration syntax (e.g. "24h", "168h") as well as day suffix ("7d").
	CallbackTTLEnv = "UTA_HITL_CALLBACK_TTL"

	// DefaultWebhookTimeout bounds outbound webhook HTTP requests.
	DefaultWebhookTimeout = 10 * time.Second

	// DefaultMaxNonces is the default capacity of a NonceCache.
	DefaultMaxNonces = 10000

	maxDetailSnippetBytes = 1200
	maxDiscordFieldBytes  = 980
	maxSlackHeaderRunes   = 140
	maxSlackButtonRunes   = 70
	maxSlackActionButtons = 25
	maxRedirects          = 5
	maxErrBodyBytes       = 2048
	nonceRandomBytes      = 16
)

var (
	// ErrEmptySecret is returned when a signing secret is blank.
	ErrEmptySecret = errors.New("hitl webhook: signing secret is required")
	// ErrWeakSecret is returned when a signing secret is shorter than MinWebhookSecretBytes.
	ErrWeakSecret = fmt.Errorf("hitl webhook: signing secret must be at least %d bytes", MinWebhookSecretBytes)
	// ErrEmptyToken is returned when a signed action token is blank.
	ErrEmptyToken = errors.New("hitl webhook: signed action token is required")
	// ErrMalformedToken is returned when a token cannot be parsed as payload.signature.
	ErrMalformedToken = errors.New("hitl webhook: malformed signed action token")
	// ErrInvalidSignature is returned when HMAC verification fails.
	ErrInvalidSignature = errors.New("hitl webhook: invalid signature")
	// ErrExpiredToken is returned when a signed action token is at or past ExpiresAt.
	ErrExpiredToken = errors.New("hitl webhook: signed action token expired")
)

// SignedAction is the payload carried by a signed remote approval/denial token.
type SignedAction struct {
	SessionID string `json:"session_id"`
	ActionID  string `json:"action_id"`
	Decision  string `json:"decision"` // "approve" | "deny"
	Option    string `json:"option,omitempty"`
	Reason    string `json:"reason,omitempty"`
	ExpiresAt int64  `json:"expires_at"` // Unix timestamp (seconds)
	Nonce     string `json:"nonce"`
}

// NewNonce returns a cryptographically random base64url nonce suitable for SignedAction.
func NewNonce() (string, error) {
	buf := make([]byte, nonceRandomBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate nonce: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func validateSecret(secret string) error {
	if secret == "" {
		return ErrEmptySecret
	}
	if len(secret) < MinWebhookSecretBytes {
		return ErrWeakSecret
	}
	return nil
}

func validateSignedAction(a SignedAction) error {
	if strings.TrimSpace(a.SessionID) == "" {
		return errors.New("hitl webhook: session_id is required")
	}
	if strings.TrimSpace(a.ActionID) == "" {
		return errors.New("hitl webhook: action_id is required")
	}
	if a.Decision != "approve" && a.Decision != "deny" {
		return fmt.Errorf("hitl webhook: invalid decision %q (want \"approve\" or \"deny\")", a.Decision)
	}
	if a.ExpiresAt <= 0 {
		return errors.New("hitl webhook: expires_at must be a positive unix timestamp")
	}
	if strings.TrimSpace(a.Nonce) == "" {
		return errors.New("hitl webhook: nonce is required")
	}
	if a.Decision == "approve" && strings.TrimSpace(a.Reason) != "" {
		return errors.New("hitl webhook: reason is only valid for deny decisions")
	}
	if a.Decision == "deny" && strings.TrimSpace(a.Option) != "" {
		return errors.New("hitl webhook: option is only valid for approve decisions")
	}
	return nil
}

func computeHMAC(secret string, data []byte) []byte {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(data)
	return mac.Sum(nil)
}

// SignPayload returns the X-UTA-Signature-256 header value ("sha256=<hex>")
// for a raw webhook body.
func SignPayload(secret string, body []byte) (string, error) {
	if err := validateSecret(secret); err != nil {
		return "", err
	}
	return "sha256=" + hex.EncodeToString(computeHMAC(secret, body)), nil
}

// VerifyPayloadSignature verifies an X-UTA-Signature-256 header value against
// body using constant-time HMAC-SHA256 comparison.
func VerifyPayloadSignature(secret string, body []byte, headerValue string) error {
	if err := validateSecret(secret); err != nil {
		return err
	}
	if !strings.HasPrefix(headerValue, "sha256=") {
		return ErrInvalidSignature
	}
	got, err := hex.DecodeString(strings.TrimPrefix(headerValue, "sha256="))
	if err != nil {
		return ErrInvalidSignature
	}
	want := computeHMAC(secret, body)
	if !hmac.Equal(got, want) {
		return ErrInvalidSignature
	}
	return nil
}

// SignAction encodes action as JSON and signs it with HMAC-SHA256, returning
// "<base64url(payload)>.<base64url(mac)>".
func SignAction(secret string, action SignedAction) (string, error) {
	if err := validateSecret(secret); err != nil {
		return "", err
	}
	if err := validateSignedAction(action); err != nil {
		return "", err
	}
	payloadJSON, err := json.Marshal(action)
	if err != nil {
		return "", fmt.Errorf("marshal signed action: %w", err)
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(payloadJSON)
	sigB64 := base64.RawURLEncoding.EncodeToString(computeHMAC(secret, []byte(payloadB64)))
	return payloadB64 + "." + sigB64, nil
}

// VerifySignedAction verifies token's HMAC-SHA256 signature using constant-time
// comparison, validates its fields, and rejects tokens whose ExpiresAt is <= now.Unix().
func VerifySignedAction(secret string, token string, now time.Time) (SignedAction, error) {
	if err := validateSecret(secret); err != nil {
		return SignedAction{}, err
	}
	if strings.TrimSpace(token) == "" {
		return SignedAction{}, ErrEmptyToken
	}
	parts := strings.Split(token, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return SignedAction{}, ErrMalformedToken
	}
	gotSig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return SignedAction{}, ErrMalformedToken
	}
	wantSig := computeHMAC(secret, []byte(parts[0]))
	if !hmac.Equal(gotSig, wantSig) {
		return SignedAction{}, ErrInvalidSignature
	}
	payloadJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return SignedAction{}, ErrMalformedToken
	}
	var action SignedAction
	dec := json.NewDecoder(bytes.NewReader(payloadJSON))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&action); err != nil {
		return SignedAction{}, fmt.Errorf("%w: %v", ErrMalformedToken, err)
	}
	if err := validateSignedAction(action); err != nil {
		return SignedAction{}, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if now.Unix() >= action.ExpiresAt {
		return SignedAction{}, ErrExpiredToken
	}
	return action, nil
}

// NonceCache is a thread-safe bounded replay-protection cache that records
// consumed nonces until their expiry. When full of active (unexpired) nonces,
// Use fails closed by returning false until expired entries clear out.
// The zero value is ready for use with DefaultMaxNonces capacity.
type NonceCache struct {
	mu      sync.Mutex
	entries map[string]time.Time
	maxSize int
}

// NewNonceCache constructs a NonceCache bounded to maxSize active entries.
// Values <= 0 fall back to DefaultMaxNonces.
func NewNonceCache(maxSize int) *NonceCache {
	if maxSize <= 0 {
		maxSize = DefaultMaxNonces
	}
	return &NonceCache{
		entries: make(map[string]time.Time),
		maxSize: maxSize,
	}
}

// Use marks nonce as consumed until expiresAt. It returns true only if nonce
// is non-empty, unexpired relative to now, not previously seen, and the cache
// has capacity for it.
func (c *NonceCache) Use(nonce string, expiresAt time.Time, now time.Time) bool {
	if nonce == "" {
		return false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if !expiresAt.After(now) {
		return false
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]time.Time)
	}
	limit := c.maxSize
	if limit <= 0 {
		limit = DefaultMaxNonces
	}

	for k, exp := range c.entries {
		if !exp.After(now) {
			delete(c.entries, k)
		}
	}
	if _, seen := c.entries[nonce]; seen {
		return false
	}
	if len(c.entries) >= limit {
		return false
	}
	c.entries[nonce] = expiresAt
	return true
}

// Len returns the number of entries currently stored (including not-yet-pruned expired ones).
func (c *NonceCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// ValidateWebhookURL allows https:// URLs with a non-empty host, and permits
// http:// solely for loopback hosts (localhost, 127.0.0.0/8, ::1).
func ValidateWebhookURL(rawURL string) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return errors.New("hitl webhook: URL is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("hitl webhook: invalid URL: %w", err)
	}
	host := u.Hostname()
	if u.Host == "" || host == "" {
		return errors.New("hitl webhook: URL must include a host")
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		if isLoopbackHost(host) {
			return nil
		}
		return fmt.Errorf("hitl webhook: insecure http:// URL %q is only allowed for loopback hosts (127.0.0.1, localhost, ::1)", rawURL)
	default:
		return fmt.Errorf("hitl webhook: unsupported URL scheme %q (want https, or http for loopback)", u.Scheme)
	}
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// NotifyOptions configures FormatNotification.
type NotifyOptions struct {
	// Secret enables HMAC-SHA256 payload signing (X-UTA-Signature-256 on the
	// generic "webhook" format) and signed callback URLs when CallbackBase is set.
	Secret string
	// CallbackBase, when combined with Secret, embeds signed approve/deny links.
	// Must pass ValidateWebhookURL.
	CallbackBase string
	// CallbackTTL sets lifetime of signed callback tokens (default 15m).
	CallbackTTL time.Duration
	// Now overrides the clock for deterministic signing in tests.
	Now time.Time
}

// WebhookCallbacks carries signed remote approval/denial URLs generated for a Pending request.
type WebhookCallbacks struct {
	ApproveURL string            `json:"approve_url,omitempty"`
	DenyURL    string            `json:"deny_url,omitempty"`
	Options    map[string]string `json:"options,omitempty"`
	ExpiresAt  int64             `json:"expires_at"`
}

type webhookEnvelope struct {
	Event       string            `json:"event"`
	SessionID   string            `json:"session_id"`
	ActionID    string            `json:"action_id"`
	SubtaskID   string            `json:"subtask_id,omitempty"`
	Action      string            `json:"action"`
	Severity    string            `json:"severity,omitempty"`
	Prompt      string            `json:"prompt,omitempty"`
	Detail      json.RawMessage   `json:"detail,omitempty"`
	RequestedAt string            `json:"requested_at,omitempty"`
	Deadline    string            `json:"deadline,omitempty"`
	Options     []string          `json:"options,omitempty"`
	Callbacks   *WebhookCallbacks `json:"callbacks,omitempty"`
}

// ResolveCallbackTTL resolves and validates the signed callback token TTL.
// Precedence: explicit configured duration > UTA_HITL_CALLBACK_TTL env var >
// DefaultCallbackTTL (15m). Rejects non-positive values and durations > 7d.
func ResolveCallbackTTL(configured time.Duration) (time.Duration, error) {
	if configured < 0 {
		return 0, fmt.Errorf("hitl webhook: callback TTL %s must be positive", configured)
	}
	if configured > 0 {
		if configured > MaxCallbackTTL {
			return 0, fmt.Errorf("hitl webhook: callback TTL %s exceeds maximum %s", configured, MaxCallbackTTL)
		}
		return configured, nil
	}
	if raw := strings.TrimSpace(os.Getenv(CallbackTTLEnv)); raw != "" {
		d, err := parseCallbackTTL(raw)
		if err != nil {
			return 0, fmt.Errorf("hitl webhook: invalid %s %q: %w", CallbackTTLEnv, raw, err)
		}
		if d <= 0 {
			return 0, fmt.Errorf("hitl webhook: %s %q must be positive", CallbackTTLEnv, raw)
		}
		if d > MaxCallbackTTL {
			return 0, fmt.Errorf("hitl webhook: %s %q exceeds maximum %s", CallbackTTLEnv, raw, MaxCallbackTTL)
		}
		return d, nil
	}
	return DefaultCallbackTTL, nil
}

func parseCallbackTTL(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if len(s) > 1 && (s[len(s)-1] == 'd' || s[len(s)-1] == 'D') {
		days, err := strconv.ParseFloat(s[:len(s)-1], 64)
		if err == nil {
			return time.Duration(days * float64(24*time.Hour)), nil
		}
	}
	return time.ParseDuration(s)
}

// FormatNotification formats a redacted notification payload for the given target
// format ("webhook", "slack", "discord", or "ntfy").
func FormatNotification(format string, p *Pending, opts NotifyOptions) (contentType string, body []byte, headers map[string]string, err error) {
	if p == nil {
		return "", nil, nil, errors.New("hitl webhook: pending request is nil")
	}
	if opts.CallbackTTL < 0 || opts.CallbackTTL > MaxCallbackTTL {
		if _, ttlErr := ResolveCallbackTTL(opts.CallbackTTL); ttlErr != nil {
			return "", nil, nil, ttlErr
		}
	}
	if opts.Secret != "" {
		if err := validateSecret(opts.Secret); err != nil {
			return "", nil, nil, err
		}
	}
	if strings.TrimSpace(opts.CallbackBase) != "" {
		if opts.Secret == "" {
			return "", nil, nil, errors.New("hitl webhook: callback base URL requires a signing secret")
		}
		if err := ValidateWebhookURL(opts.CallbackBase); err != nil {
			return "", nil, nil, fmt.Errorf("callback base: %w", err)
		}
	}

	safe := redactPending(p)
	var cb *WebhookCallbacks
	if strings.TrimSpace(opts.CallbackBase) != "" {
		cb, err = buildSignedCallbacks(safe, opts)
		if err != nil {
			return "", nil, nil, err
		}
	}

	headers = map[string]string{}
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", FormatWebhook:
		body, err = formatGenericWebhook(safe, cb)
		if err != nil {
			return "", nil, nil, err
		}
		contentType = "application/json"
		headers["Content-Type"] = contentType
		if opts.Secret != "" {
			sig, serr := SignPayload(opts.Secret, body)
			if serr != nil {
				return "", nil, nil, serr
			}
			headers[SignatureHeader] = sig
		}
		return contentType, body, headers, nil

	case FormatSlack:
		body, err = formatSlack(safe, cb)
		if err != nil {
			return "", nil, nil, err
		}
		contentType = "application/json"
		headers["Content-Type"] = contentType
		return contentType, body, headers, nil

	case FormatDiscord:
		body, err = formatDiscord(safe, cb)
		if err != nil {
			return "", nil, nil, err
		}
		contentType = "application/json"
		headers["Content-Type"] = contentType
		return contentType, body, headers, nil

	case FormatNtfy:
		var text string
		text, headers = formatNtfy(safe, cb)
		contentType = "text/plain; charset=utf-8"
		headers["Content-Type"] = contentType
		return contentType, []byte(text), headers, nil

	default:
		return "", nil, nil, fmt.Errorf("hitl webhook: unsupported format %q (want webhook, slack, discord, or ntfy)", format)
	}
}

func redactPending(p *Pending) *Pending {
	cp := *p
	cp.Action, _ = redact.String(p.Action)
	cp.Severity, _ = redact.String(p.Severity)
	cp.Prompt, _ = redact.String(p.Prompt)
	cp.SubtaskID, _ = redact.String(p.SubtaskID)
	if len(p.Options) > 0 {
		cp.Options = make([]string, len(p.Options))
		for i, o := range p.Options {
			cp.Options[i], _ = redact.String(o)
		}
	}
	if len(p.Detail) > 0 {
		scrubbed, _ := redact.Bytes(p.Detail)
		if json.Valid(scrubbed) {
			cp.Detail = json.RawMessage(scrubbed)
		} else {
			q, _ := json.Marshal(string(scrubbed))
			cp.Detail = json.RawMessage(q)
		}
	}
	return &cp
}

func buildSignedCallbacks(p *Pending, opts NotifyOptions) (*WebhookCallbacks, error) {
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ttl, err := ResolveCallbackTTL(opts.CallbackTTL)
	if err != nil {
		return nil, err
	}
	expiresAt := now.Add(ttl).Unix()
	base, err := url.Parse(strings.TrimSpace(opts.CallbackBase))
	if err != nil {
		return nil, fmt.Errorf("parse callback base: %w", err)
	}
	makeURL := func(action SignedAction) (string, error) {
		tok, terr := SignAction(opts.Secret, action)
		if terr != nil {
			return "", terr
		}
		u := *base
		q := u.Query()
		q.Set("token", tok)
		u.RawQuery = q.Encode()
		return u.String(), nil
	}

	cb := &WebhookCallbacks{ExpiresAt: expiresAt}

	denyNonce, err := NewNonce()
	if err != nil {
		return nil, err
	}
	denyURL, err := makeURL(SignedAction{
		SessionID: p.SessionID,
		ActionID:  p.ActionID,
		Decision:  "deny",
		ExpiresAt: expiresAt,
		Nonce:     denyNonce,
	})
	if err != nil {
		return nil, err
	}
	cb.DenyURL = denyURL

	if len(p.Options) > 0 {
		cb.Options = make(map[string]string, len(p.Options))
		for _, opt := range p.Options {
			n, nerr := NewNonce()
			if nerr != nil {
				return nil, nerr
			}
			u, uerr := makeURL(SignedAction{
				SessionID: p.SessionID,
				ActionID:  p.ActionID,
				Decision:  "approve",
				Option:    opt,
				ExpiresAt: expiresAt,
				Nonce:     n,
			})
			if uerr != nil {
				return nil, uerr
			}
			cb.Options[opt] = u
		}
	} else {
		n, nerr := NewNonce()
		if nerr != nil {
			return nil, nerr
		}
		approveURL, uerr := makeURL(SignedAction{
			SessionID: p.SessionID,
			ActionID:  p.ActionID,
			Decision:  "approve",
			ExpiresAt: expiresAt,
			Nonce:     n,
		})
		if uerr != nil {
			return nil, uerr
		}
		cb.ApproveURL = approveURL
	}
	return cb, nil
}

func formatGenericWebhook(p *Pending, cb *WebhookCallbacks) ([]byte, error) {
	env := webhookEnvelope{
		Event:       "hitl.pending",
		SessionID:   p.SessionID,
		ActionID:    p.ActionID,
		SubtaskID:   p.SubtaskID,
		Action:      p.Action,
		Severity:    p.Severity,
		Prompt:      p.Prompt,
		Detail:      p.Detail,
		RequestedAt: p.RequestedAt,
		Deadline:    p.Deadline,
		Options:     p.Options,
		Callbacks:   cb,
	}
	return json.Marshal(env)
}

func formatSlack(p *Pending, cb *WebhookCallbacks) ([]byte, error) {
	sev := strings.ToUpper(dashIfEmpty(p.Severity))
	summary := fmt.Sprintf("[%s] HITL approval required: %s (session %s, action %s)",
		sev, truncateRunes(singleLine(dashIfEmpty(p.Prompt)), 120), shortID(p.SessionID), shortID(p.ActionID))

	header := truncateRunes(fmt.Sprintf("HITL Approval Required [%s]", sev), maxSlackHeaderRunes)
	fields := []map[string]any{
		{"type": "mrkdwn", "text": fmt.Sprintf("*Severity:*\n%s", sev)},
		{"type": "mrkdwn", "text": fmt.Sprintf("*Action:*\n`%s`", dashIfEmpty(p.Action))},
		{"type": "mrkdwn", "text": fmt.Sprintf("*Session:*\n`%s`", p.SessionID)},
		{"type": "mrkdwn", "text": fmt.Sprintf("*Action ID:*\n`%s`", p.ActionID)},
	}
	if p.Deadline != "" {
		fields = append(fields, map[string]any{"type": "mrkdwn", "text": fmt.Sprintf("*Deadline:*\n%s", p.Deadline)})
	}

	blocks := []map[string]any{
		{
			"type": "header",
			"text": map[string]any{"type": "plain_text", "text": header, "emoji": false},
		},
		{
			"type":   "section",
			"fields": fields,
		},
	}
	if p.Prompt != "" {
		blocks = append(blocks, map[string]any{
			"type": "section",
			"text": map[string]any{"type": "mrkdwn", "text": "*Prompt:*\n" + truncateRunes(p.Prompt, 2800)},
		})
	}
	if snippet := detailSnippet(p.Detail, maxDetailSnippetBytes); snippet != "" {
		safe := strings.ReplaceAll(snippet, "```", "` ` `")
		blocks = append(blocks, map[string]any{
			"type": "section",
			"text": map[string]any{"type": "mrkdwn", "text": "*Detail:*\n```" + safe + "```"},
		})
	}
	if cb != nil {
		var elements []map[string]any
		if len(p.Options) > 0 {
			for _, opt := range p.Options {
				if len(elements) >= maxSlackActionButtons-1 {
					break
				}
				u, ok := cb.Options[opt]
				if !ok {
					continue
				}
				elements = append(elements, map[string]any{
					"type":  "button",
					"style": "primary",
					"text":  map[string]any{"type": "plain_text", "text": truncateRunes(opt, maxSlackButtonRunes), "emoji": false},
					"url":   u,
				})
			}
		} else if cb.ApproveURL != "" {
			elements = append(elements, map[string]any{
				"type":  "button",
				"style": "primary",
				"text":  map[string]any{"type": "plain_text", "text": "Approve", "emoji": false},
				"url":   cb.ApproveURL,
			})
		}
		if cb.DenyURL != "" {
			elements = append(elements, map[string]any{
				"type":  "button",
				"style": "danger",
				"text":  map[string]any{"type": "plain_text", "text": "Deny", "emoji": false},
				"url":   cb.DenyURL,
			})
		}
		if len(elements) > 0 {
			blocks = append(blocks, map[string]any{
				"type":     "actions",
				"elements": elements,
			})
		}
	}

	payload := map[string]any{
		"text":   summary,
		"blocks": blocks,
	}
	return json.Marshal(payload)
}

func formatDiscord(p *Pending, cb *WebhookCallbacks) ([]byte, error) {
	sev := strings.ToUpper(dashIfEmpty(p.Severity))
	desc := p.Prompt
	if cb != nil {
		var links []string
		if len(p.Options) > 0 {
			for _, opt := range p.Options {
				if u, ok := cb.Options[opt]; ok {
					links = append(links, fmt.Sprintf("[%s](%s)", opt, u))
				}
			}
		} else if cb.ApproveURL != "" {
			links = append(links, fmt.Sprintf("[Approve](%s)", cb.ApproveURL))
		}
		if cb.DenyURL != "" {
			links = append(links, fmt.Sprintf("[Deny](%s)", cb.DenyURL))
		}
		if len(links) > 0 {
			if desc != "" {
				desc += "\n\n"
			}
			desc += strings.Join(links, " | ")
		}
	}

	fields := []map[string]any{
		{"name": "Session", "value": fmt.Sprintf("`%s`", p.SessionID), "inline": true},
		{"name": "Action ID", "value": fmt.Sprintf("`%s`", p.ActionID), "inline": true},
		{"name": "Action", "value": dashIfEmpty(p.Action), "inline": true},
		{"name": "Severity", "value": sev, "inline": true},
	}
	if p.Deadline != "" {
		fields = append(fields, map[string]any{"name": "Deadline", "value": p.Deadline, "inline": true})
	}
	if len(p.Options) > 0 {
		fields = append(fields, map[string]any{"name": "Options", "value": strings.Join(p.Options, ", "), "inline": false})
	}
	if snippet := detailSnippet(p.Detail, maxDiscordFieldBytes); snippet != "" {
		safe := strings.ReplaceAll(snippet, "```", "` ` `")
		fields = append(fields, map[string]any{
			"name":   "Detail",
			"value":  "```json\n" + safe + "\n```",
			"inline": false,
		})
	}

	embed := map[string]any{
		"title":       fmt.Sprintf("HITL Approval Required [%s]", sev),
		"description": truncateRunes(desc, 4000),
		"color":       discordColorForSeverity(p.Severity),
		"fields":      fields,
		"footer":      map[string]any{"text": "uta hitl"},
	}
	if p.RequestedAt != "" {
		if _, err := time.Parse(time.RFC3339, p.RequestedAt); err == nil {
			embed["timestamp"] = p.RequestedAt
		}
	}

	payload := map[string]any{
		"content": fmt.Sprintf("[%s] HITL approval required for session `%s` action `%s`", sev, shortID(p.SessionID), shortID(p.ActionID)),
		"embeds":  []map[string]any{embed},
	}
	return json.Marshal(payload)
}

func formatNtfy(p *Pending, cb *WebhookCallbacks) (string, map[string]string) {
	sev := strings.ToUpper(dashIfEmpty(p.Severity))
	title := sanitizeHeaderValue(fmt.Sprintf("[%s] uta HITL: %s", sev, dashIfEmpty(p.Action)))
	priority, tags := ntfyPriorityAndTags(p.Severity)
	headers := map[string]string{
		"Title":    title,
		"Priority": priority,
		"Tags":     tags,
	}

	var b strings.Builder
	if p.Prompt != "" {
		b.WriteString(p.Prompt)
		b.WriteString("\n\n")
	}
	fmt.Fprintf(&b, "Session: %s\n", p.SessionID)
	fmt.Fprintf(&b, "Action ID: %s\n", p.ActionID)
	fmt.Fprintf(&b, "Action: %s\n", dashIfEmpty(p.Action))
	fmt.Fprintf(&b, "Severity: %s\n", sev)
	if p.Deadline != "" {
		fmt.Fprintf(&b, "Deadline: %s\n", p.Deadline)
	}
	if len(p.Options) > 0 {
		fmt.Fprintf(&b, "Options: %s\n", strings.Join(p.Options, ", "))
	}
	if snippet := detailSnippet(p.Detail, maxDetailSnippetBytes); snippet != "" {
		b.WriteString("\nDetail:\n")
		b.WriteString(snippet)
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "\nApprove locally: uta hitl approve %s --action %s", p.SessionID, p.ActionID)

	if cb != nil {
		var actions []string
		if len(p.Options) > 0 {
			for _, opt := range p.Options {
				if u, ok := cb.Options[opt]; ok {
					fmt.Fprintf(&b, "\n%s: %s", opt, u)
					actions = append(actions, fmt.Sprintf("view, %s, %s, clear=true", sanitizeNtfyLabel(opt), u))
				}
			}
		} else if cb.ApproveURL != "" {
			fmt.Fprintf(&b, "\nApprove: %s", cb.ApproveURL)
			actions = append(actions, fmt.Sprintf("view, Approve, %s, clear=true", cb.ApproveURL))
		}
		if cb.DenyURL != "" {
			fmt.Fprintf(&b, "\nDeny: %s", cb.DenyURL)
			actions = append(actions, fmt.Sprintf("view, Deny, %s, clear=true", cb.DenyURL))
		}
		if len(actions) > 0 {
			headers["Actions"] = sanitizeHeaderValue(strings.Join(actions, "; "))
		}
	}

	return b.String(), headers
}

// WebhookConfig configures SendWebhook.
type WebhookConfig struct {
	URL          string
	Format       string // webhook | slack | discord | ntfy
	Secret       string
	CallbackBase string
	CallbackTTL  time.Duration
	Timeout      time.Duration
	Client       *http.Client
	Now          time.Time
}

// SendWebhook validates cfg.URL, formats a redacted notification payload, and
// POSTs it with a bounded timeout. Returns a clear error on non-2xx responses.
func SendWebhook(ctx context.Context, cfg WebhookConfig, p *Pending) error {
	if err := ValidateWebhookURL(cfg.URL); err != nil {
		return err
	}
	contentType, body, headers, err := FormatNotification(cfg.Format, p, NotifyOptions{
		Secret:       cfg.Secret,
		CallbackBase: cfg.CallbackBase,
		CallbackTTL:  cfg.CallbackTTL,
		Now:          cfg.Now,
	})
	if err != nil {
		return err
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultWebhookTimeout
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, cfg.URL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("hitl webhook: build request: %w", err)
	}
	req.Header.Set("Content-Type", contentType)
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	client := cfg.Client
	if client == nil {
		client = &http.Client{
			Timeout: timeout,
			CheckRedirect: func(next *http.Request, via []*http.Request) error {
				if len(via) >= maxRedirects {
					return fmt.Errorf("hitl webhook: stopped after %d redirects", maxRedirects)
				}
				return ValidateWebhookURL(next.URL.String())
			},
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("hitl webhook: POST %s: %w", cfg.URL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippetBytes, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrBodyBytes))
		snippet, _ := redact.String(strings.TrimSpace(string(snippetBytes)))
		if snippet != "" {
			return fmt.Errorf("hitl webhook: server returned HTTP %d: %s", resp.StatusCode, snippet)
		}
		return fmt.Errorf("hitl webhook: server returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func detailSnippet(raw json.RawMessage, maxBytes int) string {
	if len(raw) == 0 {
		return ""
	}
	var pretty bytes.Buffer
	var s string
	if json.Indent(&pretty, raw, "", "  ") == nil {
		s = pretty.String()
	} else {
		s = string(raw)
	}
	s = strings.TrimSpace(s)
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return strings.TrimSpace(s[:cut]) + "\n... (truncated)"
}

func discordColorForSeverity(sev string) int {
	switch strings.ToLower(strings.TrimSpace(sev)) {
	case "critical":
		return 0xDC2626
	case "high":
		return 0xEA580C
	case "medium":
		return 0xD97706
	case "low":
		return 0x2563EB
	default:
		return 0x7C5CFF
	}
}

func ntfyPriorityAndTags(sev string) (priority, tags string) {
	switch strings.ToLower(strings.TrimSpace(sev)) {
	case "critical":
		return "urgent", "rotating_light,lock"
	case "high":
		return "high", "warning,lock"
	case "medium":
		return "default", "bell,lock"
	case "low", "info":
		return "low", "information_source,lock"
	default:
		return "default", "lock"
	}
}

func sanitizeHeaderValue(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

func sanitizeNtfyLabel(s string) string {
	s = sanitizeHeaderValue(s)
	s = strings.ReplaceAll(s, ",", " ")
	s = strings.ReplaceAll(s, ";", " ")
	return truncateRunes(s, 32)
}

func singleLine(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.TrimSpace(s)
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max == 1 {
		return "…"
	}
	return string(r[:max-1]) + "…"
}

func shortID(id string) string {
	if len(id) <= 8 {
		return id
	}
	return id[:8]
}
