package hitl

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const testWebhookSecret = "super-secret-signing-key-32bytes"

func TestSignAndVerifyAction_RoundTrip(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	nonce, err := NewNonce()
	if err != nil {
		t.Fatalf("NewNonce: %v", err)
	}
	want := SignedAction{
		SessionID: "sess-1234",
		ActionID:  "act-5678",
		Decision:  "approve",
		Option:    "ship",
		ExpiresAt: now.Add(5 * time.Minute).Unix(),
		Nonce:     nonce,
	}

	tok, err := SignAction(testWebhookSecret, want)
	if err != nil {
		t.Fatalf("SignAction: %v", err)
	}
	got, err := VerifySignedAction(testWebhookSecret, tok, now)
	if err != nil {
		t.Fatalf("VerifySignedAction: %v", err)
	}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestSignAndVerifyAction_RejectsBadSecrets(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	act := SignedAction{
		SessionID: "s1",
		ActionID:  "a1",
		Decision:  "deny",
		Reason:    "nope",
		ExpiresAt: now.Add(time.Minute).Unix(),
		Nonce:     "nonce-1",
	}

	if _, err := SignAction("", act); !errors.Is(err, ErrEmptySecret) {
		t.Errorf("empty secret err = %v, want ErrEmptySecret", err)
	}
	if _, err := SignAction("too-short", act); !errors.Is(err, ErrWeakSecret) {
		t.Errorf("weak secret err = %v, want ErrWeakSecret", err)
	}
	if _, err := VerifySignedAction("", "a.b", now); !errors.Is(err, ErrEmptySecret) {
		t.Errorf("verify empty secret err = %v, want ErrEmptySecret", err)
	}
	if _, err := VerifySignedAction("short", "a.b", now); !errors.Is(err, ErrWeakSecret) {
		t.Errorf("verify weak secret err = %v, want ErrWeakSecret", err)
	}
}

func TestVerifySignedAction_RejectsTamperedExpiredWrongSecret(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	act := SignedAction{
		SessionID: "s1",
		ActionID:  "a1",
		Decision:  "approve",
		ExpiresAt: now.Add(60 * time.Second).Unix(),
		Nonce:     "nonce-abc",
	}
	tok, err := SignAction(testWebhookSecret, act)
	if err != nil {
		t.Fatalf("SignAction: %v", err)
	}

	// Empty token.
	if _, err := VerifySignedAction(testWebhookSecret, "", now); !errors.Is(err, ErrEmptyToken) {
		t.Errorf("empty token err = %v, want ErrEmptyToken", err)
	}
	// Malformed token.
	if _, err := VerifySignedAction(testWebhookSecret, "not-a-valid-token", now); !errors.Is(err, ErrMalformedToken) {
		t.Errorf("malformed token err = %v, want ErrMalformedToken", err)
	}
	// Wrong secret.
	if _, err := VerifySignedAction("another-secret-that-is-long-enough", tok, now); !errors.Is(err, ErrInvalidSignature) {
		t.Errorf("wrong secret err = %v, want ErrInvalidSignature", err)
	}
	// Tampered payload byte.
	parts := strings.Split(tok, ".")
	tamperedPayload := parts[0]
	if tamperedPayload[0] == 'A' {
		tamperedPayload = "B" + tamperedPayload[1:]
	} else {
		tamperedPayload = "A" + tamperedPayload[1:]
	}
	if _, err := VerifySignedAction(testWebhookSecret, tamperedPayload+"."+parts[1], now); !errors.Is(err, ErrInvalidSignature) {
		t.Errorf("tampered payload err = %v, want ErrInvalidSignature", err)
	}
	// Tampered signature byte.
	tamperedSig := parts[1]
	if tamperedSig[0] == 'A' {
		tamperedSig = "B" + tamperedSig[1:]
	} else {
		tamperedSig = "A" + tamperedSig[1:]
	}
	if _, err := VerifySignedAction(testWebhookSecret, parts[0]+"."+tamperedSig, now); !errors.Is(err, ErrInvalidSignature) {
		t.Errorf("tampered sig err = %v, want ErrInvalidSignature", err)
	}
	// Expired token (at exact expiry boundary and past expiry).
	atExpiry := time.Unix(act.ExpiresAt, 0).UTC()
	if _, err := VerifySignedAction(testWebhookSecret, tok, atExpiry); !errors.Is(err, ErrExpiredToken) {
		t.Errorf("at-expiry err = %v, want ErrExpiredToken", err)
	}
	afterExpiry := time.Unix(act.ExpiresAt+10, 0).UTC()
	if _, err := VerifySignedAction(testWebhookSecret, tok, afterExpiry); !errors.Is(err, ErrExpiredToken) {
		t.Errorf("after-expiry err = %v, want ErrExpiredToken", err)
	}
}

func TestSignAction_ValidationErrors(t *testing.T) {
	now := time.Now().UTC().Add(time.Minute).Unix()
	cases := []struct {
		name   string
		action SignedAction
	}{
		{"missing session", SignedAction{ActionID: "a", Decision: "approve", ExpiresAt: now, Nonce: "n"}},
		{"missing action", SignedAction{SessionID: "s", Decision: "approve", ExpiresAt: now, Nonce: "n"}},
		{"bad decision", SignedAction{SessionID: "s", ActionID: "a", Decision: "maybe", ExpiresAt: now, Nonce: "n"}},
		{"zero expiry", SignedAction{SessionID: "s", ActionID: "a", Decision: "approve", ExpiresAt: 0, Nonce: "n"}},
		{"missing nonce", SignedAction{SessionID: "s", ActionID: "a", Decision: "approve", ExpiresAt: now}},
		{"reason on approve", SignedAction{SessionID: "s", ActionID: "a", Decision: "approve", Reason: "why", ExpiresAt: now, Nonce: "n"}},
		{"option on deny", SignedAction{SessionID: "s", ActionID: "a", Decision: "deny", Option: "ship", ExpiresAt: now, Nonce: "n"}},
	}
	for _, tc := range cases {
		if _, err := SignAction(testWebhookSecret, tc.action); err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
		}
	}
}

func TestNonceCache_ReplayBoundAndExpiry(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	cache := NewNonceCache(2)

	// Empty or already-expired nonces are rejected.
	if cache.Use("", now.Add(time.Minute), now) {
		t.Fatal("expected empty nonce to be rejected")
	}
	if cache.Use("expired", now, now) {
		t.Fatal("expected already-expired nonce to be rejected")
	}

	// First use succeeds; replay is rejected.
	if !cache.Use("n1", now.Add(30*time.Second), now) {
		t.Fatal("expected first use of n1 to succeed")
	}
	if cache.Use("n1", now.Add(30*time.Second), now) {
		t.Fatal("expected replay of n1 to be rejected")
	}

	// Fill cache to capacity, then verify fail-closed behavior.
	if !cache.Use("n2", now.Add(60*time.Second), now) {
		t.Fatal("expected n2 to fit in cache")
	}
	if cache.Use("n3", now.Add(60*time.Second), now) {
		t.Fatal("expected n3 to be rejected when cache is full of unexpired nonces")
	}

	// After n1 expires, n1 is pruned and n3 succeeds.
	later := now.Add(31 * time.Second)
	if !cache.Use("n3", later.Add(60*time.Second), later) {
		t.Fatal("expected n3 to succeed after n1 expired")
	}
}

func TestNonceCache_ConcurrentSingleWinner(t *testing.T) {
	var cache NonceCache // zero-value usable
	now := time.Now().UTC()
	exp := now.Add(time.Minute)

	const goroutines = 32
	var wg sync.WaitGroup
	wins := make(chan bool, goroutines)
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			wins <- cache.Use("shared-nonce", exp, now)
		}()
	}
	wg.Wait()
	close(wins)

	won := 0
	for ok := range wins {
		if ok {
			won++
		}
	}
	if won != 1 {
		t.Fatalf("expected exactly 1 winner for concurrent nonce use, got %d", won)
	}
}

func TestValidateWebhookURL(t *testing.T) {
	allowed := []string{
		"https://hooks.slack.com/services/T00/B00/XXX",
		"https://discord.com/api/webhooks/123/abc",
		"https://ntfy.sh/my-uta-topic",
		"http://127.0.0.1:8080/hook",
		"http://localhost:9000/callback",
		"http://[::1]:8080/hook",
		"http://127.0.0.42/hook",
	}
	for _, raw := range allowed {
		if err := ValidateWebhookURL(raw); err != nil {
			t.Errorf("ValidateWebhookURL(%q) unexpected error: %v", raw, err)
		}
	}

	rejected := []string{
		"",
		"http://example.com/hook",
		"http://hooks.slack.com/services/T00/B00/XXX",
		"ftp://example.com/file",
		"file:///etc/passwd",
		"https://",
		"not a url",
		"://missing-scheme",
	}
	for _, raw := range rejected {
		if err := ValidateWebhookURL(raw); err == nil {
			t.Errorf("ValidateWebhookURL(%q) expected error, got nil", raw)
		}
	}
}

func TestFormatNotification_AllFormatsAndRedaction(t *testing.T) {
	const fakeGH = "ghp_123456789012345678901234567890123456"
	const fakeAPIKey = "sk-ant-123456789012345678901234567890"
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)

	p := &Pending{
		ActionID:    "act-9999aaaa",
		SessionID:   "sess-1111bbbb",
		Action:      "tool_call",
		Severity:    "high",
		Prompt:      "Push deploy using token " + fakeGH + "?",
		Detail:      json.RawMessage(`{"cmd":"deploy","api_key":"` + fakeAPIKey + `"}`),
		RequestedAt: "2026-12-23T10:00:00Z",
		Deadline:    "2026-12-23T11:00:00Z",
	}
	opts := NotifyOptions{
		Secret:       testWebhookSecret,
		CallbackBase: "https://uta.example.com/api/hitl/callback",
		CallbackTTL:  10 * time.Minute,
		Now:          now,
	}

	for _, format := range []string{FormatWebhook, FormatSlack, FormatDiscord, FormatNtfy} {
		t.Run(format, func(t *testing.T) {
			ct, body, headers, err := FormatNotification(format, p, opts)
			if err != nil {
				t.Fatalf("FormatNotification(%s): %v", format, err)
			}
			bodyStr := string(body)
			if strings.Contains(bodyStr, fakeGH) || strings.Contains(bodyStr, fakeAPIKey) {
				t.Fatalf("secret leaked in %s body: %s", format, bodyStr)
			}
			if !strings.Contains(bodyStr, "[REDACTED:") {
				t.Fatalf("expected redaction marker in %s body: %s", format, bodyStr)
			}

			switch format {
			case FormatWebhook:
				if ct != "application/json" {
					t.Errorf("contentType = %q", ct)
				}
				sig := headers[SignatureHeader]
				if err := VerifyPayloadSignature(testWebhookSecret, body, sig); err != nil {
					t.Errorf("invalid webhook signature %q: %v", sig, err)
				}
				var env webhookEnvelope
				if err := json.Unmarshal(body, &env); err != nil {
					t.Fatalf("unmarshal webhook JSON: %v", err)
				}
				if env.Event != "hitl.pending" || env.Callbacks == nil || env.Callbacks.ApproveURL == "" || env.Callbacks.DenyURL == "" {
					t.Errorf("unexpected webhook envelope: %+v", env)
				}
				assertValidCallbackURL(t, env.Callbacks.ApproveURL, "approve", p, now)
				assertValidCallbackURL(t, env.Callbacks.DenyURL, "deny", p, now)

			case FormatSlack:
				if ct != "application/json" {
					t.Errorf("contentType = %q", ct)
				}
				var slack struct {
					Text   string           `json:"text"`
					Blocks []map[string]any `json:"blocks"`
				}
				if err := json.Unmarshal(body, &slack); err != nil {
					t.Fatalf("unmarshal slack JSON: %v", err)
				}
				if slack.Text == "" || len(slack.Blocks) < 4 {
					t.Errorf("incomplete slack Block Kit payload: %s", bodyStr)
				}

			case FormatDiscord:
				if ct != "application/json" {
					t.Errorf("contentType = %q", ct)
				}
				var discord struct {
					Content string           `json:"content"`
					Embeds  []map[string]any `json:"embeds"`
				}
				if err := json.Unmarshal(body, &discord); err != nil {
					t.Fatalf("unmarshal discord JSON: %v", err)
				}
				if len(discord.Embeds) != 1 || discord.Embeds[0]["title"] == "" {
					t.Errorf("incomplete discord embed payload: %s", bodyStr)
				}

			case FormatNtfy:
				if !strings.HasPrefix(ct, "text/plain") {
					t.Errorf("contentType = %q", ct)
				}
				if headers["Title"] == "" || headers["Priority"] != "high" || headers["Tags"] == "" || headers["Actions"] == "" {
					t.Errorf("unexpected ntfy headers: %+v", headers)
				}
				if strings.ContainsAny(headers["Title"]+headers["Actions"], "\r\n") {
					t.Errorf("ntfy headers must not contain CRLF: %+v", headers)
				}
			}
		})
	}
}

func TestFormatNotification_ChoiceOptionsCallbacksAndErrors(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	p := &Pending{
		ActionID:  "act-choice",
		SessionID: "sess-choice",
		Action:    "gate_choose",
		Severity:  "critical",
		Prompt:    "Ship or hold?",
		Options:   []string{"ship", "hold"},
	}

	// CallbackBase without secret must fail.
	if _, _, _, err := FormatNotification(FormatWebhook, p, NotifyOptions{
		CallbackBase: "https://uta.example.com/callback",
	}); err == nil {
		t.Fatal("expected error when CallbackBase is set without Secret")
	}

	// Insecure CallbackBase must fail.
	if _, _, _, err := FormatNotification(FormatWebhook, p, NotifyOptions{
		Secret:       testWebhookSecret,
		CallbackBase: "http://example.com/callback",
	}); err == nil {
		t.Fatal("expected error when CallbackBase uses insecure http://")
	}

	// Unknown format must fail.
	if _, _, _, err := FormatNotification("sms", p, NotifyOptions{}); err == nil {
		t.Fatal("expected error for unknown format")
	}

	// Valid choice options produce signed option callback URLs.
	_, body, _, err := FormatNotification(FormatWebhook, p, NotifyOptions{
		Secret:       testWebhookSecret,
		CallbackBase: "https://uta.example.com/callback",
		Now:          now,
	})
	if err != nil {
		t.Fatalf("FormatNotification choice: %v", err)
	}
	var env webhookEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if env.Callbacks == nil || len(env.Callbacks.Options) != 2 {
		t.Fatalf("expected 2 option callbacks, got %+v", env.Callbacks)
	}
	act := assertValidCallbackURL(t, env.Callbacks.Options["hold"], "approve", p, now)
	if act.Option != "hold" {
		t.Errorf("option = %q, want hold", act.Option)
	}
}

func assertValidCallbackURL(t *testing.T, rawURL, wantDecision string, p *Pending, now time.Time) SignedAction {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse callback URL %q: %v", rawURL, err)
	}
	tok := u.Query().Get("token")
	act, err := VerifySignedAction(testWebhookSecret, tok, now)
	if err != nil {
		t.Fatalf("verify callback token from %q: %v", rawURL, err)
	}
	if act.SessionID != p.SessionID || act.ActionID != p.ActionID || act.Decision != wantDecision {
		t.Fatalf("unexpected callback action: %+v", act)
	}
	return act
}

func TestSendWebhook_SuccessAndHMACHeader(t *testing.T) {
	var (
		gotBody []byte
		gotSig  string
		gotCT   string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCT = r.Header.Get("Content-Type")
		gotSig = r.Header.Get(SignatureHeader)
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	p := &Pending{
		ActionID:  "act-send",
		SessionID: "sess-send",
		Action:    "tool_call",
		Severity:  "medium",
		Prompt:    "Approve deploy?",
	}
	err := SendWebhook(context.Background(), WebhookConfig{
		URL:    srv.URL,
		Format: FormatWebhook,
		Secret: testWebhookSecret,
	}, p)
	if err != nil {
		t.Fatalf("SendWebhook: %v", err)
	}
	if gotCT != "application/json" {
		t.Errorf("Content-Type = %q", gotCT)
	}
	if err := VerifyPayloadSignature(testWebhookSecret, gotBody, gotSig); err != nil {
		t.Errorf("VerifyPayloadSignature failed: %v", err)
	}
}

func TestSendWebhook_Non2xxReturnsClearError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("upstream down"))
	}))
	defer srv.Close()

	p := &Pending{ActionID: "a1", SessionID: "s1", Action: "tool_call"}
	err := SendWebhook(context.Background(), WebhookConfig{
		URL:    srv.URL,
		Format: FormatWebhook,
	}, p)
	if err == nil {
		t.Fatal("expected error on HTTP 502")
	}
	if !strings.Contains(err.Error(), "502") || !strings.Contains(err.Error(), "upstream down") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestSendWebhook_BlocksInsecureRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://example.com/downgrade", http.StatusFound)
	}))
	defer srv.Close()

	p := &Pending{ActionID: "a1", SessionID: "s1", Action: "tool_call"}
	err := SendWebhook(context.Background(), WebhookConfig{
		URL:    srv.URL,
		Format: FormatWebhook,
	}, p)
	if err == nil {
		t.Fatal("expected error when redirecting to insecure http://example.com")
	}
	if !strings.Contains(err.Error(), "insecure http://") {
		t.Errorf("unexpected redirect error: %v", err)
	}
}

func TestCallbackTTL_ConfigAndEnvValidation(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	p := &Pending{
		ActionID:  "act-ttl",
		SessionID: "sess-ttl",
		Action:    "tool_call",
		Severity:  "high",
		Prompt:    "Approve long wait?",
	}

	// 1. Default when unset is DefaultCallbackTTL (15m).
	t.Setenv(CallbackTTLEnv, "")
	ttl, err := ResolveCallbackTTL(0)
	if err != nil || ttl != DefaultCallbackTTL {
		t.Fatalf("default TTL = (%s, %v), want (%s, nil)", ttl, err, DefaultCallbackTTL)
	}

	// 2. Env var supports both Go duration ("24h") and day suffix ("7d").
	t.Setenv(CallbackTTLEnv, "7d")
	ttl, err = ResolveCallbackTTL(0)
	if err != nil || ttl != 7*24*time.Hour {
		t.Fatalf("env 7d TTL = (%s, %v), want 168h", ttl, err)
	}
	_, body, _, err := FormatNotification(FormatWebhook, p, NotifyOptions{
		Secret:       testWebhookSecret,
		CallbackBase: "https://uta.example.com/api/hitl/callback",
		Now:          now,
	})
	if err != nil {
		t.Fatalf("FormatNotification with 7d env: %v", err)
	}
	var env webhookEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	wantExp := now.Add(7 * 24 * time.Hour).Unix()
	if env.Callbacks == nil || env.Callbacks.ExpiresAt != wantExp {
		t.Fatalf("ExpiresAt = %v, want %d", env.Callbacks, wantExp)
	}

	// 3. Explicit WebhookConfig.CallbackTTL overrides UTA_HITL_CALLBACK_TTL.
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	if err := SendWebhook(context.Background(), WebhookConfig{
		URL:          srv.URL,
		Format:       FormatWebhook,
		Secret:       testWebhookSecret,
		CallbackBase: "https://uta.example.com/api/hitl/callback",
		CallbackTTL:  48 * time.Hour,
		Now:          now,
	}, p); err != nil {
		t.Fatalf("SendWebhook 48h: %v", err)
	}
	var sent webhookEnvelope
	if err := json.Unmarshal(gotBody, &sent); err != nil {
		t.Fatalf("unmarshal sent: %v", err)
	}
	if sent.Callbacks == nil || sent.Callbacks.ExpiresAt != now.Add(48*time.Hour).Unix() {
		t.Fatalf("sent ExpiresAt = %+v, want %d", sent.Callbacks, now.Add(48*time.Hour).Unix())
	}

	// 4. Reject invalid explicit values and invalid env values.
	if _, err := ResolveCallbackTTL(-time.Minute); err == nil {
		t.Error("expected error for negative CallbackTTL")
	}
	if _, err := ResolveCallbackTTL(8 * 24 * time.Hour); err == nil {
		t.Error("expected error for CallbackTTL > 7d")
	}
	if err := SendWebhook(context.Background(), WebhookConfig{
		URL:          srv.URL,
		Format:       FormatWebhook,
		Secret:       testWebhookSecret,
		CallbackBase: "https://uta.example.com/api/hitl/callback",
		CallbackTTL:  8 * 24 * time.Hour,
		Now:          now,
	}, p); err == nil {
		t.Error("expected SendWebhook to reject CallbackTTL > 7d")
	}

	for _, bad := range []string{"not-a-duration", "0s", "-5m", "8d", "169h"} {
		t.Setenv(CallbackTTLEnv, bad)
		if _, err := ResolveCallbackTTL(0); err == nil {
			t.Errorf("expected error for %s=%q", CallbackTTLEnv, bad)
		}
	}
}
