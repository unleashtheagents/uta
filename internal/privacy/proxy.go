package privacy

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ErrPrivacyCLIUnsupported is returned (wrapped) when the Privacy Shield is
// requested for an external CLI provider running in OAuth/subscription mode or
// using a proprietary transport that bypasses HTTP base-URL proxying.
var ErrPrivacyCLIUnsupported = errors.New("privacy shield requires API-key mode or a built-in API provider")

// ProxyStreamBuffer incrementally restores vaulted placeholders across
// arbitrary SSE chunk boundaries, holding back only a bounded trailing prefix
// when a placeholder may be split across chunks.
type ProxyStreamBuffer interface {
	Push(delta string) string
	Flush() string
}

// ProxyMasker is the self-contained masking/restoration interface used by
// VendorProxy so proxy.go compiles and tests independently of concrete vault
// implementations.
type ProxyMasker interface {
	Mask(ctx context.Context, text string) (string, error)
	Restore(text string) string
	RestoreJSON(raw string) (string, error)
	NewStreamBuffer() ProxyStreamBuffer
}

// VendorKind identifies the upstream LLM wire protocol handled by VendorProxy.
type VendorKind string

const (
	VendorAnthropic VendorKind = "anthropic"
	VendorOpenAI    VendorKind = "openai"
	VendorGemini    VendorKind = "gemini"
)

// VendorProxySpec describes how an eligible external CLI routes HTTP traffic
// through the loopback privacy reverse proxy.
type VendorProxySpec struct {
	Vendor      VendorKind
	EnvVar      string
	UpstreamURL string
}

// ProxyStats captures thread-safe counters of proxy masking and restoration
// activity during a session.
type ProxyStats struct {
	RequestsTotal        int64
	RequestsMasked       int64
	ResponsesRestored    int64
	StreamChunksRestored int64
	ToolArgsRestored     int64
	MaskErrors           int64
}

// VendorProxyOption configures optional behavior of StartVendorProxy.
type VendorProxyOption func(*proxyOptions)

type proxyOptions struct {
	httpClient   *http.Client
	maxBodyBytes int64
}

const (
	proxyDefaultMaxBodyBytes  int64 = 64 << 20 // 64 MiB
	proxyDefaultMaxSSELineLen int   = 16 << 20 // 16 MiB
	proxyNonceBytes                 = 16

	proxyDefaultAnthropicUpstream = "https://api.anthropic.com"
	proxyDefaultOpenAIUpstream    = "https://api.openai.com/v1"
	proxyDefaultGeminiUpstream    = "https://generativelanguage.googleapis.com"

	proxyUnsupportedHint = "switch to API-key mode or a built-in API provider (`anthropic`, `openai`, `openrouter`, `nebius`, `ollama`); external OAuth CLIs bypass HTTP base-URL proxying and would leak local files"
)

// WithProxyHTTPClient overrides the HTTP client used by VendorProxy to forward
// requests to UpstreamURL.
func WithProxyHTTPClient(client *http.Client) VendorProxyOption {
	return func(o *proxyOptions) {
		o.httpClient = client
	}
}

// WithProxyMaxBodyBytes sets the maximum request/response body size in bytes
// buffered by VendorProxy for JSON masking and restoration.
func WithProxyMaxBodyBytes(limit int64) VendorProxyOption {
	return func(o *proxyOptions) {
		if limit > 0 {
			o.maxBodyBytes = limit
		}
	}
}

// CheckCLIProxyEligibility checks whether an external CLI provider can be
// safely routed through the loopback HTTP privacy proxy under the provided
// environment (`KEY=VALUE` entries).
//
// It fails closed with an error wrapping ErrPrivacyCLIUnsupported whenever the
// CLI would use OAuth/subscription auth (missing API key) or uses a proprietary
// transport (`agy` or any unknown CLI) that bypasses HTTP base-URL proxying.
func CheckCLIProxyEligibility(providerName string, env []string) (VendorProxySpec, error) {
	name := strings.ToLower(strings.TrimSpace(providerName))
	envMap := proxyParseEnv(env)

	switch name {
	case "claude":
		if proxyEnvValue(envMap, "ANTHROPIC_API_KEY") == "" {
			return VendorProxySpec{}, fmt.Errorf(
				"claude CLI is missing ANTHROPIC_API_KEY (OAuth/subscription mode cannot be proxied): %w; %s",
				ErrPrivacyCLIUnsupported, proxyUnsupportedHint,
			)
		}
		upstream := proxyEnvValue(envMap, "ANTHROPIC_BASE_URL")
		if upstream == "" {
			upstream = proxyDefaultAnthropicUpstream
		}
		upstream, err := proxyValidateUpstreamURL(upstream)
		if err != nil {
			return VendorProxySpec{}, fmt.Errorf("claude ANTHROPIC_BASE_URL: %w", err)
		}
		return VendorProxySpec{
			Vendor:      VendorAnthropic,
			EnvVar:      "ANTHROPIC_BASE_URL",
			UpstreamURL: upstream,
		}, nil

	case "codex":
		if proxyEnvValue(envMap, "OPENAI_API_KEY") == "" && proxyEnvValue(envMap, "CODEX_API_KEY") == "" {
			return VendorProxySpec{}, fmt.Errorf(
				"codex CLI is missing OPENAI_API_KEY/CODEX_API_KEY (ChatGPT OAuth mode cannot be proxied): %w; %s",
				ErrPrivacyCLIUnsupported, proxyUnsupportedHint,
			)
		}
		upstream := proxyEnvValue(envMap, "OPENAI_BASE_URL")
		if upstream == "" {
			upstream = proxyDefaultOpenAIUpstream
		}
		upstream, err := proxyValidateUpstreamURL(upstream)
		if err != nil {
			return VendorProxySpec{}, fmt.Errorf("codex OPENAI_BASE_URL: %w", err)
		}
		return VendorProxySpec{
			Vendor:      VendorOpenAI,
			EnvVar:      "OPENAI_BASE_URL",
			UpstreamURL: upstream,
		}, nil

	case "gemini":
		if proxyEnvValue(envMap, "GEMINI_API_KEY") == "" && proxyEnvValue(envMap, "GOOGLE_API_KEY") == "" {
			return VendorProxySpec{}, fmt.Errorf(
				"gemini CLI is missing GEMINI_API_KEY/GOOGLE_API_KEY (Google OAuth/Cloud Code Assist mode cannot be proxied): %w; %s",
				ErrPrivacyCLIUnsupported, proxyUnsupportedHint,
			)
		}
		upstream := proxyEnvValue(envMap, "GOOGLE_GEMINI_BASE_URL")
		if upstream == "" {
			upstream = proxyDefaultGeminiUpstream
		}
		upstream, err := proxyValidateUpstreamURL(upstream)
		if err != nil {
			return VendorProxySpec{}, fmt.Errorf("gemini GOOGLE_GEMINI_BASE_URL: %w", err)
		}
		return VendorProxySpec{
			Vendor:      VendorGemini,
			EnvVar:      "GOOGLE_GEMINI_BASE_URL",
			UpstreamURL: upstream,
		}, nil

	case "agy":
		return VendorProxySpec{}, fmt.Errorf(
			"agy CLI uses a proprietary transport that cannot be intercepted by HTTP base-URL proxying: %w; %s",
			ErrPrivacyCLIUnsupported, proxyUnsupportedHint,
		)

	default:
		label := name
		if label == "" {
			label = "<empty>"
		}
		return VendorProxySpec{}, fmt.Errorf(
			"external CLI provider %q is not supported by the privacy reverse proxy: %w; %s",
			label, ErrPrivacyCLIUnsupported, proxyUnsupportedHint,
		)
	}
}

// VendorProxy is a loopback-only, nonce-prefixed, fixed-upstream HTTP reverse
// proxy that masks outbound vendor requests and restores inbound JSON/SSE
// responses (including JSON-escaped tool arguments) in-flight.
type VendorProxy struct {
	spec         VendorProxySpec
	upstreamURL  *url.URL
	masker       ProxyMasker
	nonce        string
	baseURL      string
	maxBodyBytes int64

	client    *http.Client
	ownTransp *http.Transport
	server    *http.Server
	listener  net.Listener
	done      chan struct{}

	closeOnce sync.Once
	closeErr  error

	requestsTotal        atomic.Int64
	requestsMasked       atomic.Int64
	responsesRestored    atomic.Int64
	streamChunksRestored atomic.Int64
	toolArgsRestored     atomic.Int64
	maskErrors           atomic.Int64
}

// StartVendorProxy binds a loopback-only HTTP server on 127.0.0.1:0 with a
// random 16-byte hex URL path prefix (`/<nonce>/...`) and forwards requests
// exclusively to spec.UpstreamURL.
func StartVendorProxy(spec VendorProxySpec, masker ProxyMasker, opts ...VendorProxyOption) (*VendorProxy, error) {
	if masker == nil {
		return nil, errors.New("privacy proxy: nil masker")
	}
	if !proxyIsValidVendor(spec.Vendor) {
		return nil, fmt.Errorf("privacy proxy: unsupported vendor %q", spec.Vendor)
	}
	cleanUpstream, err := proxyValidateUpstreamURL(spec.UpstreamURL)
	if err != nil {
		return nil, fmt.Errorf("privacy proxy: invalid upstream URL: %w", err)
	}
	parsedUpstream, err := url.Parse(cleanUpstream)
	if err != nil {
		return nil, fmt.Errorf("privacy proxy: parse upstream URL: %w", err)
	}
	if strings.TrimSpace(spec.EnvVar) == "" {
		spec.EnvVar = proxyDefaultEnvVar(spec.Vendor)
	}
	spec.UpstreamURL = cleanUpstream

	cfg := proxyOptions{
		maxBodyBytes: proxyDefaultMaxBodyBytes,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	nonceBytes := make([]byte, proxyNonceBytes)
	if _, err := rand.Read(nonceBytes); err != nil {
		return nil, fmt.Errorf("privacy proxy: generate nonce: %w", err)
	}
	nonce := hex.EncodeToString(nonceBytes)

	var client *http.Client
	var ownTransp *http.Transport
	if cfg.httpClient != nil {
		c := *cfg.httpClient
		if c.Transport == nil {
			ownTransp = proxyNewTransport()
			c.Transport = ownTransp
		} else if tr, ok := c.Transport.(*http.Transport); ok {
			cloned := tr.Clone()
			cloned.DisableCompression = true
			ownTransp = cloned
			c.Transport = cloned
		}
		if c.CheckRedirect == nil {
			c.CheckRedirect = proxyNoRedirect
		}
		client = &c
	} else {
		ownTransp = proxyNewTransport()
		client = &http.Client{
			Transport:     ownTransp,
			CheckRedirect: proxyNoRedirect,
		}
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		if ownTransp != nil {
			ownTransp.CloseIdleConnections()
		}
		return nil, fmt.Errorf("privacy proxy: listen 127.0.0.1:0: %w", err)
	}

	p := &VendorProxy{
		spec:         spec,
		upstreamURL:  parsedUpstream,
		masker:       masker,
		nonce:        nonce,
		baseURL:      fmt.Sprintf("http://%s/%s", ln.Addr().String(), nonce),
		maxBodyBytes: cfg.maxBodyBytes,
		client:       client,
		ownTransp:    ownTransp,
		listener:     ln,
		done:         make(chan struct{}),
	}

	p.server = &http.Server{
		Handler:           http.HandlerFunc(p.proxyHandleHTTP),
		ReadHeaderTimeout: 30 * time.Second,
	}

	go func() {
		defer close(p.done)
		_ = p.server.Serve(ln)
	}()

	return p, nil
}

// BaseURL returns the nonce-authenticated loopback base URL (no trailing slash),
// e.g. "http://127.0.0.1:54321/<32-hex-nonce>".
func (p *VendorProxy) BaseURL() string {
	return p.baseURL
}

// EnvVar returns the vendor base-URL environment variable name (e.g. "ANTHROPIC_BASE_URL").
func (p *VendorProxy) EnvVar() string {
	return p.spec.EnvVar
}

// EnvOverride returns the ready-to-inject "KEY=VALUE" env assignment
// (e.g. "ANTHROPIC_BASE_URL=http://127.0.0.1:<port>/<nonce>").
func (p *VendorProxy) EnvOverride() string {
	return p.spec.EnvVar + "=" + p.baseURL
}

// Spec returns the resolved VendorProxySpec for this proxy instance.
func (p *VendorProxy) Spec() VendorProxySpec {
	return p.spec
}

// Stats returns a thread-safe snapshot of proxy masking/restoration counters.
func (p *VendorProxy) Stats() ProxyStats {
	return ProxyStats{
		RequestsTotal:        p.requestsTotal.Load(),
		RequestsMasked:       p.requestsMasked.Load(),
		ResponsesRestored:    p.responsesRestored.Load(),
		StreamChunksRestored: p.streamChunksRestored.Load(),
		ToolArgsRestored:     p.toolArgsRestored.Load(),
		MaskErrors:           p.maskErrors.Load(),
	}
}

// Close gracefully shuts down the loopback HTTP server and releases upstream
// idle connections. It is safe to call multiple times.
func (p *VendorProxy) Close(ctx context.Context) error {
	p.closeOnce.Do(func() {
		if ctx == nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
		}
		err := p.server.Shutdown(ctx)
		if err != nil {
			_ = p.server.Close()
		}
		<-p.done
		if p.ownTransp != nil {
			p.ownTransp.CloseIdleConnections()
		}
		p.closeErr = err
	})
	return p.closeErr
}

func (p *VendorProxy) proxyHandleHTTP(w http.ResponseWriter, r *http.Request) {
	// Never operate as an open/forward HTTP proxy.
	if r.Method == http.MethodConnect || r.URL.Host != "" || !strings.HasPrefix(r.URL.Path, "/") {
		http.NotFound(w, r)
		return
	}

	// Authenticate the per-session random URL path prefix using constant-time comparison.
	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	seg, rest, hasSlash := strings.Cut(trimmed, "/")
	if subtle.ConstantTimeCompare([]byte(seg), []byte(p.nonce)) != 1 {
		http.NotFound(w, r)
		return
	}

	suffix := ""
	if hasSlash {
		suffix = "/" + rest
	}
	if proxyHasDotDotSegment(suffix) || proxyHasDotDotSegment(r.URL.RawPath) {
		http.Error(w, "invalid request path", http.StatusBadRequest)
		return
	}

	p.requestsTotal.Add(1)

	targetURL := *p.upstreamURL
	targetURL.Path = proxyJoinURLPath(p.upstreamURL.Path, suffix)
	targetURL.RawPath = ""
	switch {
	case p.upstreamURL.RawQuery != "" && r.URL.RawQuery != "":
		targetURL.RawQuery = p.upstreamURL.RawQuery + "&" + r.URL.RawQuery
	case r.URL.RawQuery != "":
		targetURL.RawQuery = r.URL.RawQuery
	default:
		targetURL.RawQuery = p.upstreamURL.RawQuery
	}

	shouldTransform := p.proxyShouldTransformRequest(r.Method, targetURL.Path)

	var upstreamBody io.Reader
	var contentLen int64 = -1
	if r.Body != nil {
		defer r.Body.Close()
		rawBody, err := proxyReadLimited(r.Body, p.maxBodyBytes)
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, proxyErrBodyTooLarge) {
				status = http.StatusRequestEntityTooLarge
			}
			proxyWriteJSONError(w, status, "privacy_proxy_body_error", err.Error())
			return
		}
		if shouldTransform && len(bytes.TrimSpace(rawBody)) > 0 {
			maskedBody, err := p.proxyMaskRequestBody(r.Context(), targetURL.Path, rawBody)
			if err != nil {
				p.maskErrors.Add(1)
				status := http.StatusServiceUnavailable
				errType := "privacy_shield_mask_error"
				if errors.Is(err, proxyErrInvalidRequestJSON) {
					status = http.StatusBadRequest
					errType = "invalid_request_error"
				}
				proxyWriteJSONError(w, status, errType, err.Error())
				return
			}
			p.requestsMasked.Add(1)
			upstreamBody = bytes.NewReader(maskedBody)
			contentLen = int64(len(maskedBody))
		} else if len(rawBody) > 0 {
			upstreamBody = bytes.NewReader(rawBody)
			contentLen = int64(len(rawBody))
		}
	}

	upReq, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL.String(), upstreamBody)
	if err != nil {
		proxyWriteJSONError(w, http.StatusBadGateway, "privacy_proxy_upstream_error", "failed to construct upstream request")
		return
	}
	upReq.Host = targetURL.Host
	proxyCopyForwardHeaders(upReq.Header, r.Header)
	// Always strip Accept-Encoding so upstream returns plain JSON/SSE we can inspect cleanly.
	upReq.Header.Del("Accept-Encoding")
	upReq.Header.Del("Content-Length")
	if contentLen >= 0 {
		upReq.ContentLength = contentLen
		upReq.Header.Set("Content-Length", strconv.FormatInt(contentLen, 10))
	} else {
		upReq.ContentLength = 0
	}

	resp, err := p.client.Do(upReq)
	if err != nil {
		if errors.Is(r.Context().Err(), context.Canceled) {
			return
		}
		proxyWriteJSONError(w, http.StatusBadGateway, "privacy_proxy_upstream_error", "upstream request failed")
		return
	}
	defer resp.Body.Close()

	respBody := resp.Body
	decompressed := false
	if strings.EqualFold(strings.TrimSpace(resp.Header.Get("Content-Encoding")), "gzip") {
		gz, gzErr := gzip.NewReader(resp.Body)
		if gzErr != nil {
			proxyWriteJSONError(w, http.StatusBadGateway, "privacy_proxy_decode_error", "failed to decompress upstream gzip response")
			return
		}
		defer gz.Close()
		respBody = gz
		decompressed = true
	}

	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	isSSE := strings.Contains(contentType, "text/event-stream")
	isJSON := strings.Contains(contentType, "application/json") || strings.Contains(contentType, "+json")

	if shouldTransform && isSSE {
		proxyCopyResponseHeaders(w.Header(), resp.Header, true)
		w.Header().Del("Content-Length")
		w.Header().Del("Content-Encoding")
		if w.Header().Get("Cache-Control") == "" {
			w.Header().Set("Cache-Control", "no-cache")
		}
		w.WriteHeader(resp.StatusCode)
		p.proxyStreamSSEResponse(w, respBody)
		p.responsesRestored.Add(1)
		return
	}

	if shouldTransform && isJSON {
		rawResp, err := proxyReadLimited(respBody, p.maxBodyBytes)
		if err != nil {
			proxyWriteJSONError(w, http.StatusBadGateway, "privacy_proxy_response_error", err.Error())
			return
		}
		restoredResp := p.proxyRestoreJSONResponse(rawResp)
		p.responsesRestored.Add(1)
		proxyCopyResponseHeaders(w.Header(), resp.Header, decompressed)
		w.Header().Del("Content-Encoding")
		w.Header().Set("Content-Length", strconv.Itoa(len(restoredResp)))
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(restoredResp)
		return
	}

	// Pass through non-inference / non-JSON / non-SSE responses cleanly.
	proxyCopyResponseHeaders(w.Header(), resp.Header, decompressed)
	if decompressed {
		w.Header().Del("Content-Length")
		w.Header().Del("Content-Encoding")
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, respBody)
}

func (p *VendorProxy) proxyShouldTransformRequest(method, effectivePath string) bool {
	if method != http.MethodPost {
		return false
	}
	cleanPath := strings.TrimRight(effectivePath, "/")
	switch p.spec.Vendor {
	case VendorAnthropic:
		return strings.HasSuffix(cleanPath, "/messages") || strings.HasSuffix(cleanPath, "/messages/count_tokens")
	case VendorOpenAI:
		return strings.HasSuffix(cleanPath, "/chat/completions") || strings.HasSuffix(cleanPath, "/responses")
	case VendorGemini:
		return strings.HasSuffix(cleanPath, ":generateContent") || strings.HasSuffix(cleanPath, ":streamGenerateContent")
	default:
		return false
	}
}

// --- Request Masking ---

var (
	proxyErrBodyTooLarge       = errors.New("request or response body exceeds proxy size limit")
	proxyErrInvalidRequestJSON = errors.New("invalid JSON request payload")
)

func (p *VendorProxy) proxyMaskRequestBody(ctx context.Context, _ string, raw []byte) ([]byte, error) {
	root, err := proxyUnmarshalObject(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", proxyErrInvalidRequestJSON, err)
	}

	switch p.spec.Vendor {
	case VendorAnthropic:
		if err := p.proxyMaskAnthropicRequest(ctx, root); err != nil {
			return nil, err
		}
	case VendorOpenAI:
		if err := p.proxyMaskOpenAIRequest(ctx, root); err != nil {
			return nil, err
		}
	case VendorGemini:
		if err := p.proxyMaskGeminiRequest(ctx, root); err != nil {
			return nil, err
		}
	}

	return proxyMarshalJSON(root)
}

func (p *VendorProxy) proxyMaskAnthropicRequest(ctx context.Context, root map[string]any) error {
	if sys, ok := root["system"]; ok {
		masked, err := p.proxyMaskAnthropicContent(ctx, sys)
		if err != nil {
			return err
		}
		root["system"] = masked
	}
	if msgs, ok := root["messages"].([]any); ok {
		for _, item := range msgs {
			msg, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if content, exists := msg["content"]; exists {
				masked, err := p.proxyMaskAnthropicContent(ctx, content)
				if err != nil {
					return err
				}
				msg["content"] = masked
			}
		}
	}
	return nil
}

func (p *VendorProxy) proxyMaskAnthropicContent(ctx context.Context, val any) (any, error) {
	switch c := val.(type) {
	case string:
		return p.proxyMaskString(ctx, c)
	case []any:
		for _, elem := range c {
			block, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			blockType, _ := block["type"].(string)
			switch blockType {
			case "text", "":
				if txt, ok := block["text"].(string); ok {
					masked, err := p.proxyMaskString(ctx, txt)
					if err != nil {
						return nil, err
					}
					block["text"] = masked
				}
			case "tool_result":
				// Preserve tool_use_id, is_error, type, cache_control; mask content only.
				if inner, exists := block["content"]; exists {
					masked, err := p.proxyMaskAnthropicContent(ctx, inner)
					if err != nil {
						return nil, err
					}
					block["content"] = masked
				}
			case "tool_use":
				// Preserve id, name, type; mask string leaves inside input so multi-turn
				// tool invocations do not leak restored PII back upstream.
				if inp, exists := block["input"]; exists && inp != nil {
					masked, err := p.proxyMaskJSONValue(ctx, inp)
					if err != nil {
						return nil, err
					}
					block["input"] = masked
				}
			case "thinking":
				// Skip signed thinking blocks so Anthropic's signature check does not fail.
				if sig, _ := block["signature"].(string); sig == "" {
					if th, ok := block["thinking"].(string); ok {
						masked, err := p.proxyMaskString(ctx, th)
						if err != nil {
							return nil, err
						}
						block["thinking"] = masked
					}
				}
			case "document":
				if title, ok := block["title"].(string); ok {
					masked, err := p.proxyMaskString(ctx, title)
					if err != nil {
						return nil, err
					}
					block["title"] = masked
				}
				if docCtx, ok := block["context"].(string); ok {
					masked, err := p.proxyMaskString(ctx, docCtx)
					if err != nil {
						return nil, err
					}
					block["context"] = masked
				}
				if src, ok := block["source"].(map[string]any); ok {
					if srcType, _ := src["type"].(string); srcType == "text" {
						if data, ok := src["data"].(string); ok {
							masked, err := p.proxyMaskString(ctx, data)
							if err != nil {
								return nil, err
							}
							src["data"] = masked
						}
					}
				}
			}
		}
		return c, nil
	default:
		return val, nil
	}
}

func (p *VendorProxy) proxyMaskOpenAIRequest(ctx context.Context, root map[string]any) error {
	// Chat Completions API: messages[]
	if msgs, ok := root["messages"].([]any); ok {
		for _, item := range msgs {
			msg, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if content, exists := msg["content"]; exists {
				masked, err := p.proxyMaskOpenAIContent(ctx, content)
				if err != nil {
					return err
				}
				msg["content"] = masked
			}
			if tcs, ok := msg["tool_calls"].([]any); ok {
				for _, tcElem := range tcs {
					tc, ok := tcElem.(map[string]any)
					if !ok {
						continue
					}
					if fn, ok := tc["function"].(map[string]any); ok {
						if args, ok := fn["arguments"].(string); ok && args != "" {
							masked, err := p.proxyMaskJSONString(ctx, args)
							if err != nil {
								return err
							}
							fn["arguments"] = masked
						}
					}
				}
			}
			if fn, ok := msg["function_call"].(map[string]any); ok {
				if args, ok := fn["arguments"].(string); ok && args != "" {
					masked, err := p.proxyMaskJSONString(ctx, args)
					if err != nil {
						return err
					}
					fn["arguments"] = masked
				}
			}
		}
	}

	// Responses API: instructions & input
	if instr, ok := root["instructions"].(string); ok {
		masked, err := p.proxyMaskString(ctx, instr)
		if err != nil {
			return err
		}
		root["instructions"] = masked
	}
	if inp, exists := root["input"]; exists {
		masked, err := p.proxyMaskOpenAIResponsesInput(ctx, inp)
		if err != nil {
			return err
		}
		root["input"] = masked
	}
	return nil
}

func (p *VendorProxy) proxyMaskOpenAIContent(ctx context.Context, val any) (any, error) {
	switch c := val.(type) {
	case string:
		return p.proxyMaskString(ctx, c)
	case []any:
		for _, elem := range c {
			part, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			if txt, ok := part["text"].(string); ok {
				masked, err := p.proxyMaskString(ctx, txt)
				if err != nil {
					return nil, err
				}
				part["text"] = masked
			}
		}
		return c, nil
	default:
		return val, nil
	}
}

func (p *VendorProxy) proxyMaskOpenAIResponsesInput(ctx context.Context, val any) (any, error) {
	switch inp := val.(type) {
	case string:
		return p.proxyMaskString(ctx, inp)
	case []any:
		for _, elem := range inp {
			item, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			if content, exists := item["content"]; exists {
				masked, err := p.proxyMaskOpenAIContent(ctx, content)
				if err != nil {
					return nil, err
				}
				item["content"] = masked
			}
			if args, ok := item["arguments"].(string); ok && args != "" {
				masked, err := p.proxyMaskJSONString(ctx, args)
				if err != nil {
					return nil, err
				}
				item["arguments"] = masked
			}
			if outVal, exists := item["output"]; exists {
				switch o := outVal.(type) {
				case string:
					masked, err := p.proxyMaskString(ctx, o)
					if err != nil {
						return nil, err
					}
					item["output"] = masked
				case []any:
					masked, err := p.proxyMaskOpenAIContent(ctx, o)
					if err != nil {
						return nil, err
					}
					item["output"] = masked
				}
			}
		}
		return inp, nil
	default:
		return val, nil
	}
}

func (p *VendorProxy) proxyMaskGeminiRequest(ctx context.Context, root map[string]any) error {
	for _, sysKey := range []string{"systemInstruction", "system_instruction"} {
		if sysObj, ok := root[sysKey].(map[string]any); ok {
			if err := p.proxyMaskGeminiParts(ctx, sysObj); err != nil {
				return err
			}
		}
	}
	if contents, ok := root["contents"].([]any); ok {
		for _, elem := range contents {
			contentObj, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			if err := p.proxyMaskGeminiParts(ctx, contentObj); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *VendorProxy) proxyMaskGeminiParts(ctx context.Context, container map[string]any) error {
	parts, ok := container["parts"].([]any)
	if !ok {
		return nil
	}
	for _, elem := range parts {
		part, ok := elem.(map[string]any)
		if !ok {
			continue
		}
		if txt, ok := part["text"].(string); ok {
			masked, err := p.proxyMaskString(ctx, txt)
			if err != nil {
				return err
			}
			part["text"] = masked
		}
		for _, frKey := range []string{"functionResponse", "function_response"} {
			if fr, ok := part[frKey].(map[string]any); ok {
				if respVal, exists := fr["response"]; exists && respVal != nil {
					masked, err := p.proxyMaskJSONValue(ctx, respVal)
					if err != nil {
						return err
					}
					fr["response"] = masked
				}
			}
		}
		for _, fcKey := range []string{"functionCall", "function_call"} {
			if fc, ok := part[fcKey].(map[string]any); ok {
				if argsVal, exists := fc["args"]; exists && argsVal != nil {
					masked, err := p.proxyMaskJSONValue(ctx, argsVal)
					if err != nil {
						return err
					}
					fc["args"] = masked
				}
			}
		}
	}
	return nil
}

func (p *VendorProxy) proxyMaskString(ctx context.Context, s string) (string, error) {
	if s == "" {
		return "", nil
	}
	return p.masker.Mask(ctx, s)
}

func (p *VendorProxy) proxyMaskJSONValue(ctx context.Context, v any) (any, error) {
	switch val := v.(type) {
	case string:
		return p.proxyMaskString(ctx, val)
	case []any:
		for i, elem := range val {
			masked, err := p.proxyMaskJSONValue(ctx, elem)
			if err != nil {
				return nil, err
			}
			val[i] = masked
		}
		return val, nil
	case map[string]any:
		for k, elem := range val {
			masked, err := p.proxyMaskJSONValue(ctx, elem)
			if err != nil {
				return nil, err
			}
			val[k] = masked
		}
		return val, nil
	default:
		return v, nil
	}
}

func (p *VendorProxy) proxyMaskJSONString(ctx context.Context, raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return raw, nil
	}
	parsed, err := proxyUnmarshalAny([]byte(raw))
	if err != nil {
		// Not valid JSON (e.g. plain string); mask directly.
		return p.proxyMaskString(ctx, raw)
	}
	masked, err := p.proxyMaskJSONValue(ctx, parsed)
	if err != nil {
		return "", err
	}
	out, err := proxyMarshalJSON(masked)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// --- Non-Streaming JSON Response Restoration ---

func (p *VendorProxy) proxyRestoreJSONResponse(raw []byte) []byte {
	parsed, err := proxyUnmarshalAny(raw)
	if err != nil {
		return raw
	}

	switch p.spec.Vendor {
	case VendorAnthropic:
		if root, ok := parsed.(map[string]any); ok {
			p.proxyRestoreAnthropicResponseObj(root)
		}
	case VendorOpenAI:
		if root, ok := parsed.(map[string]any); ok {
			p.proxyRestoreOpenAIResponseObj(root)
		}
	case VendorGemini:
		switch v := parsed.(type) {
		case map[string]any:
			p.proxyRestoreGeminiResponseObj(v, nil)
		case []any:
			// Gemini :streamGenerateContent without ?alt=sse returns a JSON array of chunks.
			bufs := make(map[int]ProxyStreamBuffer)
			for _, elem := range v {
				if obj, ok := elem.(map[string]any); ok {
					p.proxyRestoreGeminiResponseObj(obj, bufs)
				}
			}
			// Flush any trailing held-back bytes into the final array element if present.
			if len(v) > 0 {
				if lastObj, ok := v[len(v)-1].(map[string]any); ok {
					p.proxyFlushGeminiBuffersIntoObj(lastObj, bufs)
				}
			}
		}
	}

	out, err := proxyMarshalJSON(parsed)
	if err != nil {
		return raw
	}
	return out
}

func (p *VendorProxy) proxyRestoreAnthropicResponseObj(root map[string]any) {
	content, ok := root["content"].([]any)
	if !ok {
		return
	}
	for _, elem := range content {
		block, ok := elem.(map[string]any)
		if !ok {
			continue
		}
		blockType, _ := block["type"].(string)
		switch blockType {
		case "text", "":
			if txt, ok := block["text"].(string); ok {
				block["text"] = p.masker.Restore(txt)
			}
		case "tool_use":
			if inp, exists := block["input"]; exists && inp != nil {
				block["input"] = p.proxyRestoreToolJSONObject(inp)
				p.toolArgsRestored.Add(1)
			}
		}
	}
}

func (p *VendorProxy) proxyRestoreOpenAIResponseObj(root map[string]any) {
	// Chat Completions: choices[].message.{content, tool_calls, function_call}
	if choices, ok := root["choices"].([]any); ok {
		for _, elem := range choices {
			choice, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			msg, ok := choice["message"].(map[string]any)
			if !ok {
				continue
			}
			p.proxyRestoreOpenAIContentField(msg, "content")
			if tcs, ok := msg["tool_calls"].([]any); ok {
				for _, tcElem := range tcs {
					tc, ok := tcElem.(map[string]any)
					if !ok {
						continue
					}
					if fn, ok := tc["function"].(map[string]any); ok {
						if args, ok := fn["arguments"].(string); ok && args != "" {
							fn["arguments"] = p.proxyRestoreToolJSONString(args)
							p.toolArgsRestored.Add(1)
						}
					}
				}
			}
			if fn, ok := msg["function_call"].(map[string]any); ok {
				if args, ok := fn["arguments"].(string); ok && args != "" {
					fn["arguments"] = p.proxyRestoreToolJSONString(args)
					p.toolArgsRestored.Add(1)
				}
			}
		}
	}

	// Responses API: output_text and output[]
	if outText, ok := root["output_text"].(string); ok {
		root["output_text"] = p.masker.Restore(outText)
	}
	if output, ok := root["output"].([]any); ok {
		for _, elem := range output {
			item, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			p.proxyRestoreOpenAIResponsesItem(item, true)
		}
	}
}

func (p *VendorProxy) proxyRestoreOpenAIContentField(obj map[string]any, key string) {
	val, exists := obj[key]
	if !exists {
		return
	}
	switch c := val.(type) {
	case string:
		obj[key] = p.masker.Restore(c)
	case []any:
		for _, elem := range c {
			part, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			if txt, ok := part["text"].(string); ok {
				part["text"] = p.masker.Restore(txt)
			}
		}
	}
}

func (p *VendorProxy) proxyRestoreOpenAIResponsesItem(item map[string]any, countToolArgs bool) {
	p.proxyRestoreOpenAIContentField(item, "content")
	if args, ok := item["arguments"].(string); ok && args != "" {
		item["arguments"] = p.proxyRestoreToolJSONString(args)
		if countToolArgs {
			p.toolArgsRestored.Add(1)
		}
	}
}

func (p *VendorProxy) proxyRestoreGeminiResponseObj(root map[string]any, streamBufs map[int]ProxyStreamBuffer) {
	cands, ok := root["candidates"].([]any)
	if !ok {
		return
	}
	for i, elem := range cands {
		cand, ok := elem.(map[string]any)
		if !ok {
			continue
		}
		candIdx := proxyIntField(cand, "index", i)
		if content, ok := cand["content"].(map[string]any); ok {
			if parts, ok := content["parts"].([]any); ok {
				var rebuiltParts []any
				for _, pElem := range parts {
					part, ok := pElem.(map[string]any)
					if !ok {
						rebuiltParts = append(rebuiltParts, pElem)
						continue
					}
					if txt, ok := part["text"].(string); ok {
						if streamBufs != nil {
							buf := p.proxyGetOrCreateBuf(streamBufs, candIdx)
							out := buf.Push(txt)
							if out != "" {
								p.streamChunksRestored.Add(1)
							}
							part["text"] = out
						} else {
							part["text"] = p.masker.Restore(txt)
						}
					}
					for _, fcKey := range []string{"functionCall", "function_call"} {
						if fc, ok := part[fcKey].(map[string]any); ok {
							// Flush any pending text before emitting a functionCall part.
							if streamBufs != nil {
								if buf, has := streamBufs[candIdx]; has {
									if rem := buf.Flush(); rem != "" {
										rebuiltParts = append(rebuiltParts, map[string]any{"text": rem})
										p.streamChunksRestored.Add(1)
									}
								}
							}
							if args, exists := fc["args"]; exists && args != nil {
								fc["args"] = p.proxyRestoreToolJSONObject(args)
								p.toolArgsRestored.Add(1)
							}
						}
					}
					rebuiltParts = append(rebuiltParts, part)
				}
				content["parts"] = rebuiltParts
			}
		}

		if streamBufs != nil {
			if fr, ok := cand["finishReason"].(string); ok && fr != "" {
				if buf, has := streamBufs[candIdx]; has {
					rem := buf.Flush()
					delete(streamBufs, candIdx)
					if rem != "" {
						proxyAppendGeminiCandidateText(cand, rem)
						p.streamChunksRestored.Add(1)
					}
				}
			}
		}
	}
}

func (p *VendorProxy) proxyFlushGeminiBuffersIntoObj(root map[string]any, streamBufs map[int]ProxyStreamBuffer) {
	if len(streamBufs) == 0 {
		return
	}
	idxs := proxySortedKeys(streamBufs)
	cands, _ := root["candidates"].([]any)
	for _, idx := range idxs {
		rem := streamBufs[idx].Flush()
		delete(streamBufs, idx)
		if rem == "" {
			continue
		}
		p.streamChunksRestored.Add(1)
		attached := false
		for _, elem := range cands {
			cand, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			if proxyIntField(cand, "index", 0) == idx {
				proxyAppendGeminiCandidateText(cand, rem)
				attached = true
				break
			}
		}
		if !attached {
			cands = append(cands, map[string]any{
				"index": idx,
				"content": map[string]any{
					"role":  "model",
					"parts": []any{map[string]any{"text": rem}},
				},
			})
		}
	}
	root["candidates"] = cands
}

func (p *VendorProxy) proxyRestoreToolJSONString(raw string) string {
	restored, err := p.masker.RestoreJSON(raw)
	if err != nil {
		return p.masker.Restore(raw)
	}
	return restored
}

func (p *VendorProxy) proxyRestoreToolJSONObject(obj any) any {
	rawBytes, err := proxyMarshalJSON(obj)
	if err != nil {
		return p.proxyRestoreValueFallback(obj)
	}
	restoredJSON, err := p.masker.RestoreJSON(string(rawBytes))
	if err != nil {
		return p.proxyRestoreValueFallback(obj)
	}
	parsed, err := proxyUnmarshalAny([]byte(restoredJSON))
	if err != nil {
		return p.proxyRestoreValueFallback(obj)
	}
	return parsed
}

func (p *VendorProxy) proxyRestoreValueFallback(v any) any {
	switch val := v.(type) {
	case string:
		return p.masker.Restore(val)
	case []any:
		for i, elem := range val {
			val[i] = p.proxyRestoreValueFallback(elem)
		}
		return val
	case map[string]any:
		for k, elem := range val {
			val[k] = p.proxyRestoreValueFallback(elem)
		}
		return val
	default:
		return v
	}
}

// --- Streaming SSE Response Restoration ---

type proxySSEEvent struct {
	event    string
	id       string
	retry    string
	comments []string
	data     string
	hasData  bool
}

func (p *VendorProxy) proxyStreamSSEResponse(w http.ResponseWriter, body io.Reader) {
	switch p.spec.Vendor {
	case VendorAnthropic:
		p.proxyStreamAnthropicSSE(w, body)
	case VendorOpenAI:
		p.proxyStreamOpenAISSE(w, body)
	case VendorGemini:
		p.proxyStreamGeminiSSE(w, body)
	default:
		_, _ = io.Copy(w, body)
	}
}

func (p *VendorProxy) proxyStreamAnthropicSSE(w http.ResponseWriter, body io.Reader) {
	textBufs := make(map[int]ProxyStreamBuffer)
	toolBufs := make(map[int]*strings.Builder)

	emitTextDelta := func(index int, text string) {
		if text == "" {
			return
		}
		payload, err := proxyMarshalJSON(map[string]any{
			"type":  "content_block_delta",
			"index": index,
			"delta": map[string]any{
				"type": "text_delta",
				"text": text,
			},
		})
		if err != nil {
			return
		}
		p.streamChunksRestored.Add(1)
		proxyWriteSSEEvent(w, proxySSEEvent{
			event:   "content_block_delta",
			data:    string(payload),
			hasData: true,
		})
	}

	emitToolDelta := func(index int, rawJSON string) {
		if rawJSON == "" {
			return
		}
		restored := p.proxyRestoreToolJSONString(rawJSON)
		p.toolArgsRestored.Add(1)
		payload, err := proxyMarshalJSON(map[string]any{
			"type":  "content_block_delta",
			"index": index,
			"delta": map[string]any{
				"type":         "input_json_delta",
				"partial_json": restored,
			},
		})
		if err != nil {
			return
		}
		proxyWriteSSEEvent(w, proxySSEEvent{
			event:   "content_block_delta",
			data:    string(payload),
			hasData: true,
		})
	}

	flushBlock := func(index int) {
		if buf, ok := textBufs[index]; ok {
			rem := buf.Flush()
			delete(textBufs, index)
			emitTextDelta(index, rem)
		}
		if tb, ok := toolBufs[index]; ok {
			raw := tb.String()
			delete(toolBufs, index)
			emitToolDelta(index, raw)
		}
	}

	flushAll := func() {
		for _, idx := range proxySortedKeys(textBufs) {
			flushBlock(idx)
		}
		for _, idx := range proxySortedKeys(toolBufs) {
			flushBlock(idx)
		}
	}

	_ = proxyReadSSE(body, func(ev proxySSEEvent) error {
		if !ev.hasData {
			proxyWriteSSEEvent(w, ev)
			return nil
		}
		obj, err := proxyUnmarshalObject([]byte(ev.data))
		if err != nil {
			proxyWriteSSEEvent(w, ev)
			return nil
		}

		evType, _ := obj["type"].(string)
		switch evType {
		case "content_block_start":
			idx := proxyIntField(obj, "index", 0)
			if cb, ok := obj["content_block"].(map[string]any); ok {
				cbType, _ := cb["type"].(string)
				switch cbType {
				case "text":
					if txt, ok := cb["text"].(string); ok && txt != "" {
						buf := p.proxyGetOrCreateBuf(textBufs, idx)
						out := buf.Push(txt)
						if out != "" {
							p.streamChunksRestored.Add(1)
						}
						cb["text"] = out
					}
				case "tool_use":
					toolBufs[idx] = &strings.Builder{}
					if inp, ok := cb["input"].(map[string]any); ok && len(inp) > 0 {
						cb["input"] = p.proxyRestoreToolJSONObject(inp)
						p.toolArgsRestored.Add(1)
					}
				}
			}
			proxyWriteRewrittenSSE(w, ev, obj)

		case "content_block_delta":
			idx := proxyIntField(obj, "index", 0)
			delta, ok := obj["delta"].(map[string]any)
			if !ok {
				proxyWriteSSEEvent(w, ev)
				return nil
			}
			deltaType, _ := delta["type"].(string)
			switch deltaType {
			case "text_delta":
				txt, _ := delta["text"].(string)
				buf := p.proxyGetOrCreateBuf(textBufs, idx)
				out := buf.Push(txt)
				if out == "" {
					// Entire delta is held back pending completion of a split placeholder.
					return nil
				}
				delta["text"] = out
				p.streamChunksRestored.Add(1)
				proxyWriteRewrittenSSE(w, ev, obj)

			case "input_json_delta":
				partial, _ := delta["partial_json"].(string)
				tb, exists := toolBufs[idx]
				if !exists {
					tb = &strings.Builder{}
					toolBufs[idx] = tb
				}
				tb.WriteString(partial)
				// Hold partial tool JSON until content_block_stop so we restore valid JSON atomically.
				return nil

			default:
				proxyWriteSSEEvent(w, ev)
			}

		case "content_block_stop":
			idx := proxyIntField(obj, "index", 0)
			flushBlock(idx)
			proxyWriteSSEEvent(w, ev)

		case "message_stop":
			flushAll()
			proxyWriteSSEEvent(w, ev)

		default:
			proxyWriteSSEEvent(w, ev)
		}
		return nil
	})

	// Safety flush in case upstream closed without content_block_stop / message_stop.
	flushAll()
}

type proxyOpenAIToolAccum struct {
	index int
	id    string
	typ   string
	name  string
	args  strings.Builder
}

type proxyOpenAIChoiceState struct {
	textBuf   ProxyStreamBuffer
	toolCalls map[int]*proxyOpenAIToolAccum
}

type proxyOpenAIRespKey struct {
	outputIndex  int
	contentIndex int
}

func (p *VendorProxy) proxyStreamOpenAISSE(w http.ResponseWriter, body io.Reader) {
	// Chat Completions state (keyed by choice index).
	choicesState := make(map[int]*proxyOpenAIChoiceState)
	var lastMeta map[string]any

	getChoiceState := func(choiceIdx int) *proxyOpenAIChoiceState {
		st, ok := choicesState[choiceIdx]
		if !ok {
			st = &proxyOpenAIChoiceState{
				toolCalls: make(map[int]*proxyOpenAIToolAccum),
			}
			choicesState[choiceIdx] = st
		}
		return st
	}

	makeChatChunk := func(choiceIdx int, delta map[string]any) map[string]any {
		chunk := make(map[string]any, 6)
		for _, k := range []string{"id", "object", "created", "model", "system_fingerprint"} {
			if lastMeta != nil {
				if v, ok := lastMeta[k]; ok {
					chunk[k] = v
				}
			}
		}
		if _, ok := chunk["object"]; !ok {
			chunk["object"] = "chat.completion.chunk"
		}
		chunk["choices"] = []any{
			map[string]any{
				"index":         choiceIdx,
				"delta":         delta,
				"finish_reason": nil,
			},
		}
		return chunk
	}

	flushChatChoice := func(choiceIdx int) {
		st, ok := choicesState[choiceIdx]
		if !ok {
			return
		}
		if st.textBuf != nil {
			rem := st.textBuf.Flush()
			st.textBuf = nil
			if rem != "" {
				p.streamChunksRestored.Add(1)
				chunk := makeChatChunk(choiceIdx, map[string]any{"content": rem})
				proxyWriteRewrittenSSE(w, proxySSEEvent{hasData: true}, chunk)
			}
		}
		if len(st.toolCalls) > 0 {
			tcIdxs := proxySortedKeys(st.toolCalls)
			tcs := make([]any, 0, len(tcIdxs))
			for _, tcIdx := range tcIdxs {
				acc := st.toolCalls[tcIdx]
				rawArgs := acc.args.String()
				restored := rawArgs
				if rawArgs != "" {
					restored = p.proxyRestoreToolJSONString(rawArgs)
					p.toolArgsRestored.Add(1)
				}
				fnObj := map[string]any{
					"arguments": restored,
				}
				if acc.name != "" {
					fnObj["name"] = acc.name
				}
				tcObj := map[string]any{
					"index":    acc.index,
					"function": fnObj,
				}
				if acc.id != "" {
					tcObj["id"] = acc.id
				}
				if acc.typ != "" {
					tcObj["type"] = acc.typ
				}
				tcs = append(tcs, tcObj)
			}
			st.toolCalls = make(map[int]*proxyOpenAIToolAccum)
			chunk := makeChatChunk(choiceIdx, map[string]any{"tool_calls": tcs})
			proxyWriteRewrittenSSE(w, proxySSEEvent{hasData: true}, chunk)
		}
	}

	flushAllChat := func() {
		for _, idx := range proxySortedKeys(choicesState) {
			flushChatChoice(idx)
		}
	}

	// Responses API SSE state.
	respTextBufs := make(map[proxyOpenAIRespKey]ProxyStreamBuffer)
	respToolBufs := make(map[string]*strings.Builder)
	respToolRestored := make(map[string]bool)

	flushRespText := func(key proxyOpenAIRespKey, itemID string) {
		buf, ok := respTextBufs[key]
		if !ok {
			return
		}
		rem := buf.Flush()
		delete(respTextBufs, key)
		if rem == "" {
			return
		}
		p.streamChunksRestored.Add(1)
		obj := map[string]any{
			"type":          "response.output_text.delta",
			"output_index":  key.outputIndex,
			"content_index": key.contentIndex,
			"delta":         rem,
		}
		if itemID != "" {
			obj["item_id"] = itemID
		}
		proxyWriteRewrittenSSE(w, proxySSEEvent{event: "response.output_text.delta", hasData: true}, obj)
	}

	flushAllResp := func() {
		keys := make([]proxyOpenAIRespKey, 0, len(respTextBufs))
		for k := range respTextBufs {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].outputIndex != keys[j].outputIndex {
				return keys[i].outputIndex < keys[j].outputIndex
			}
			return keys[i].contentIndex < keys[j].contentIndex
		})
		for _, k := range keys {
			flushRespText(k, "")
		}
		for _, itemID := range proxySortedStringKeys(respToolBufs) {
			raw := respToolBufs[itemID].String()
			delete(respToolBufs, itemID)
			if raw == "" {
				continue
			}
			restored := p.proxyRestoreToolJSONString(raw)
			p.toolArgsRestored.Add(1)
			respToolRestored[itemID] = true
			obj := map[string]any{
				"type":    "response.function_call_arguments.delta",
				"item_id": itemID,
				"delta":   restored,
			}
			proxyWriteRewrittenSSE(w, proxySSEEvent{event: "response.function_call_arguments.delta", hasData: true}, obj)
		}
	}

	_ = proxyReadSSE(body, func(ev proxySSEEvent) error {
		if !ev.hasData {
			proxyWriteSSEEvent(w, ev)
			return nil
		}
		if strings.TrimSpace(ev.data) == "[DONE]" {
			flushAllChat()
			flushAllResp()
			proxyWriteSSEEvent(w, ev)
			return nil
		}

		obj, err := proxyUnmarshalObject([]byte(ev.data))
		if err != nil {
			proxyWriteSSEEvent(w, ev)
			return nil
		}

		// Handle Responses API SSE events (identified by top-level "type" starting with "response.").
		if evType, _ := obj["type"].(string); strings.HasPrefix(evType, "response.") {
			switch evType {
			case "response.output_text.delta":
				key := proxyOpenAIRespKey{
					outputIndex:  proxyIntField(obj, "output_index", 0),
					contentIndex: proxyIntField(obj, "content_index", 0),
				}
				buf, ok := respTextBufs[key]
				if !ok {
					buf = p.masker.NewStreamBuffer()
					respTextBufs[key] = buf
				}
				delta, _ := obj["delta"].(string)
				out := buf.Push(delta)
				if out == "" {
					return nil
				}
				obj["delta"] = out
				p.streamChunksRestored.Add(1)
				proxyWriteRewrittenSSE(w, ev, obj)

			case "response.output_text.done":
				key := proxyOpenAIRespKey{
					outputIndex:  proxyIntField(obj, "output_index", 0),
					contentIndex: proxyIntField(obj, "content_index", 0),
				}
				itemID, _ := obj["item_id"].(string)
				flushRespText(key, itemID)
				if txt, ok := obj["text"].(string); ok {
					obj["text"] = p.masker.Restore(txt)
				}
				proxyWriteRewrittenSSE(w, ev, obj)

			case "response.function_call_arguments.delta":
				itemID := proxyOpenAIRespToolKey(obj)
				tb, ok := respToolBufs[itemID]
				if !ok {
					tb = &strings.Builder{}
					respToolBufs[itemID] = tb
				}
				if d, ok := obj["delta"].(string); ok {
					tb.WriteString(d)
				}
				// Hold partial JSON until .done so valid JSON is restored atomically.
				return nil

			case "response.function_call_arguments.done":
				itemID := proxyOpenAIRespToolKey(obj)
				rawArgs, _ := obj["arguments"].(string)
				if tb, ok := respToolBufs[itemID]; ok {
					if rawArgs == "" {
						rawArgs = tb.String()
					}
					delete(respToolBufs, itemID)
				}
				if rawArgs != "" {
					restored := p.proxyRestoreToolJSONString(rawArgs)
					p.toolArgsRestored.Add(1)
					respToolRestored[itemID] = true
					deltaObj := map[string]any{
						"type":         "response.function_call_arguments.delta",
						"output_index": proxyIntField(obj, "output_index", 0),
						"delta":        restored,
					}
					if idStr, ok := obj["item_id"].(string); ok && idStr != "" {
						deltaObj["item_id"] = idStr
					}
					proxyWriteRewrittenSSE(w, proxySSEEvent{event: "response.function_call_arguments.delta", hasData: true}, deltaObj)
					obj["arguments"] = restored
				}
				proxyWriteRewrittenSSE(w, ev, obj)

			case "response.output_item.done":
				if item, ok := obj["item"].(map[string]any); ok {
					idStr, _ := item["id"].(string)
					if idStr == "" {
						idStr = strconv.Itoa(proxyIntField(obj, "output_index", 0))
					}
					alreadyCounted := respToolRestored[idStr]
					p.proxyRestoreOpenAIResponsesItem(item, !alreadyCounted)
					if _, hasArgs := item["arguments"].(string); hasArgs {
						respToolRestored[idStr] = true
					}
				}
				proxyWriteRewrittenSSE(w, ev, obj)

			case "response.completed":
				flushAllResp()
				if respObj, ok := obj["response"].(map[string]any); ok {
					if outText, ok := respObj["output_text"].(string); ok {
						respObj["output_text"] = p.masker.Restore(outText)
					}
					if output, ok := respObj["output"].([]any); ok {
						for i, elem := range output {
							item, ok := elem.(map[string]any)
							if !ok {
								continue
							}
							idStr, _ := item["id"].(string)
							if idStr == "" {
								idStr = strconv.Itoa(i)
							}
							p.proxyRestoreOpenAIResponsesItem(item, !respToolRestored[idStr])
							if _, hasArgs := item["arguments"].(string); hasArgs {
								respToolRestored[idStr] = true
							}
						}
					}
				}
				proxyWriteRewrittenSSE(w, ev, obj)

			default:
				proxyWriteSSEEvent(w, ev)
			}
			return nil
		}

		// Handle Chat Completions SSE chunks.
		lastMeta = obj
		choices, ok := obj["choices"].([]any)
		if !ok || len(choices) == 0 {
			proxyWriteSSEEvent(w, ev)
			return nil
		}

		suppressChunk := true
		if _, hasUsage := obj["usage"]; hasUsage && obj["usage"] != nil {
			suppressChunk = false
		}

		var finishChoices []int

		for i, elem := range choices {
			choice, ok := elem.(map[string]any)
			if !ok {
				suppressChunk = false
				continue
			}
			choiceIdx := proxyIntField(choice, "index", i)
			st := getChoiceState(choiceIdx)

			hasFinish := choice["finish_reason"] != nil && choice["finish_reason"] != ""
			if hasFinish {
				finishChoices = append(finishChoices, choiceIdx)
				suppressChunk = false
			}

			delta, hasDelta := choice["delta"].(map[string]any)
			if !hasDelta {
				continue
			}

			// Accumulate & strip partial tool_calls so raw placeholders never leak mid-JSON.
			if rawTCs, hasTC := delta["tool_calls"].([]any); hasTC {
				for j, tcElem := range rawTCs {
					tc, ok := tcElem.(map[string]any)
					if !ok {
						continue
					}
					tcIdx := proxyIntField(tc, "index", j)
					acc, exists := st.toolCalls[tcIdx]
					if !exists {
						acc = &proxyOpenAIToolAccum{index: tcIdx}
						st.toolCalls[tcIdx] = acc
					}
					if id, ok := tc["id"].(string); ok && id != "" {
						acc.id = id
					}
					if typ, ok := tc["type"].(string); ok && typ != "" {
						acc.typ = typ
					}
					if fn, ok := tc["function"].(map[string]any); ok {
						if name, ok := fn["name"].(string); ok && name != "" {
							acc.name = name
						}
						if args, ok := fn["arguments"].(string); ok {
							acc.args.WriteString(args)
						}
					}
				}
				delete(delta, "tool_calls")
			}

			// Restore streaming text delta via holdback buffer.
			if content, hasContent := delta["content"].(string); hasContent && content != "" {
				if st.textBuf == nil {
					st.textBuf = p.masker.NewStreamBuffer()
				}
				out := st.textBuf.Push(content)
				if hasFinish {
					rem := st.textBuf.Flush()
					st.textBuf = nil
					out += rem
				}
				if out != "" {
					delta["content"] = out
					p.streamChunksRestored.Add(1)
					suppressChunk = false
				} else {
					delete(delta, "content")
				}
			}

			// If this choice finishes and has both content and buffered tool calls,
			// flush content first so chronological order (text -> tool_calls -> finish) holds.
			if hasFinish && len(st.toolCalls) > 0 {
				if content, ok := delta["content"].(string); ok && content != "" {
					textChunk := makeChatChunk(choiceIdx, map[string]any{"content": content})
					proxyWriteRewrittenSSE(w, proxySSEEvent{hasData: true}, textChunk)
					delete(delta, "content")
				}
			}

			// Preserve chunks carrying role or any other meaningful non-empty delta fields.
			for k, v := range delta {
				if k == "content" && (v == nil || v == "") {
					continue
				}
				if v != nil {
					suppressChunk = false
					break
				}
			}
		}

		// Flush buffered text and restored tool calls right BEFORE any finish_reason chunk.
		for _, cIdx := range finishChoices {
			flushChatChoice(cIdx)
		}

		if !suppressChunk {
			proxyWriteRewrittenSSE(w, ev, obj)
		}
		return nil
	})

	// Safety flush in case stream ended without [DONE] or finish_reason.
	flushAllChat()
	flushAllResp()
}

func (p *VendorProxy) proxyStreamGeminiSSE(w http.ResponseWriter, body io.Reader) {
	candBufs := make(map[int]ProxyStreamBuffer)

	_ = proxyReadSSE(body, func(ev proxySSEEvent) error {
		if !ev.hasData {
			proxyWriteSSEEvent(w, ev)
			return nil
		}
		obj, err := proxyUnmarshalObject([]byte(ev.data))
		if err != nil {
			proxyWriteSSEEvent(w, ev)
			return nil
		}
		p.proxyRestoreGeminiResponseObj(obj, candBufs)
		proxyWriteRewrittenSSE(w, ev, obj)
		return nil
	})

	// Flush any remaining held-back candidate text at stream EOF.
	for _, idx := range proxySortedKeys(candBufs) {
		rem := candBufs[idx].Flush()
		delete(candBufs, idx)
		if rem == "" {
			continue
		}
		p.streamChunksRestored.Add(1)
		obj := map[string]any{
			"candidates": []any{
				map[string]any{
					"index": idx,
					"content": map[string]any{
						"role":  "model",
						"parts": []any{map[string]any{"text": rem}},
					},
				},
			},
		}
		proxyWriteRewrittenSSE(w, proxySSEEvent{hasData: true}, obj)
	}
}

// --- Internal Helpers (all prefixed with proxy) ---

func (p *VendorProxy) proxyGetOrCreateBuf(m map[int]ProxyStreamBuffer, idx int) ProxyStreamBuffer {
	buf, ok := m[idx]
	if !ok {
		buf = p.masker.NewStreamBuffer()
		m[idx] = buf
	}
	return buf
}

func proxyOpenAIRespToolKey(obj map[string]any) string {
	if id, ok := obj["item_id"].(string); ok && id != "" {
		return id
	}
	return strconv.Itoa(proxyIntField(obj, "output_index", 0))
}

func proxyAppendGeminiCandidateText(cand map[string]any, text string) {
	content, ok := cand["content"].(map[string]any)
	if !ok {
		cand["content"] = map[string]any{
			"role":  "model",
			"parts": []any{map[string]any{"text": text}},
		}
		return
	}
	parts, _ := content["parts"].([]any)
	if len(parts) > 0 {
		if lastPart, ok := parts[len(parts)-1].(map[string]any); ok {
			if existing, ok := lastPart["text"].(string); ok {
				lastPart["text"] = existing + text
				return
			}
		}
	}
	parts = append(parts, map[string]any{"text": text})
	content["parts"] = parts
}

func proxyReadSSE(r io.Reader, handle func(proxySSEEvent) error) error {
	br := bufio.NewReaderSize(r, 32*1024)
	var ev proxySSEEvent
	var dataLines []string
	hasFields := false

	dispatch := func() error {
		if !hasFields {
			return nil
		}
		if ev.hasData {
			ev.data = strings.Join(dataLines, "\n")
		}
		err := handle(ev)
		ev = proxySSEEvent{}
		dataLines = dataLines[:0]
		hasFields = false
		return err
	}

	for {
		lineBytes, err := proxyReadLineBounded(br, proxyDefaultMaxSSELineLen)
		if len(lineBytes) > 0 {
			line := strings.TrimSuffix(string(lineBytes), "\n")
			line = strings.TrimSuffix(line, "\r")
			if line == "" {
				if dErr := dispatch(); dErr != nil {
					return dErr
				}
			} else if strings.HasPrefix(line, ":") {
				ev.comments = append(ev.comments, line)
				hasFields = true
			} else {
				field, val, hasColon := strings.Cut(line, ":")
				if hasColon && strings.HasPrefix(val, " ") {
					val = val[1:]
				}
				switch field {
				case "event":
					ev.event = val
					hasFields = true
				case "data":
					dataLines = append(dataLines, val)
					ev.hasData = true
					hasFields = true
				case "id":
					ev.id = val
					hasFields = true
				case "retry":
					ev.retry = val
					hasFields = true
				}
			}
		}
		if err != nil {
			if dErr := dispatch(); dErr != nil {
				return dErr
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

func proxyReadLineBounded(br *bufio.Reader, maxLen int) ([]byte, error) {
	var buf []byte
	for {
		frag, err := br.ReadSlice('\n')
		buf = append(buf, frag...)
		if len(buf) > maxLen {
			return nil, proxyErrBodyTooLarge
		}
		if err == nil {
			return buf, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return buf, err
	}
}

func proxyWriteRewrittenSSE(w http.ResponseWriter, orig proxySSEEvent, obj map[string]any) {
	payload, err := proxyMarshalJSON(obj)
	if err != nil {
		proxyWriteSSEEvent(w, orig)
		return
	}
	orig.data = string(payload)
	orig.hasData = true
	proxyWriteSSEEvent(w, orig)
}

func proxyWriteSSEEvent(w http.ResponseWriter, ev proxySSEEvent) {
	var sb strings.Builder
	for _, c := range ev.comments {
		sb.WriteString(c)
		sb.WriteByte('\n')
	}
	if ev.event != "" {
		sb.WriteString("event: ")
		sb.WriteString(ev.event)
		sb.WriteByte('\n')
	}
	if ev.id != "" {
		sb.WriteString("id: ")
		sb.WriteString(ev.id)
		sb.WriteByte('\n')
	}
	if ev.retry != "" {
		sb.WriteString("retry: ")
		sb.WriteString(ev.retry)
		sb.WriteByte('\n')
	}
	if ev.hasData {
		for _, line := range strings.Split(ev.data, "\n") {
			sb.WriteString("data: ")
			sb.WriteString(line)
			sb.WriteByte('\n')
		}
	}
	sb.WriteByte('\n')
	_, _ = io.WriteString(w, sb.String())
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func proxyParseEnv(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, entry := range env {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		out[k] = v
	}
	return out
}

func proxyEnvValue(envMap map[string]string, key string) string {
	return strings.TrimSpace(envMap[key])
}

func proxyIsValidVendor(v VendorKind) bool {
	switch v {
	case VendorAnthropic, VendorOpenAI, VendorGemini:
		return true
	default:
		return false
	}
}

func proxyDefaultEnvVar(v VendorKind) string {
	switch v {
	case VendorAnthropic:
		return "ANTHROPIC_BASE_URL"
	case VendorOpenAI:
		return "OPENAI_BASE_URL"
	case VendorGemini:
		return "GOOGLE_GEMINI_BASE_URL"
	default:
		return ""
	}
}

func proxyValidateUpstreamURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("empty upstream URL")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("unsupported URL scheme %q (want http or https)", u.Scheme)
	}
	if u.Host == "" {
		return "", errors.New("missing upstream host")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return u.String(), nil
}

func proxyNewTransport() *http.Transport {
	var tr *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		tr = dt.Clone()
	} else {
		tr = &http.Transport{}
	}
	// Prevent Go's Transport from silently injecting Accept-Encoding: gzip on the wire.
	tr.DisableCompression = true
	tr.ResponseHeaderTimeout = 0
	return tr
}

func proxyNoRedirect(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

func proxyHasDotDotSegment(p string) bool {
	if p == "" {
		return false
	}
	lower := strings.ToLower(p)
	if strings.Contains(lower, "%2e%2e") {
		return true
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func proxyJoinURLPath(basePath, suffix string) string {
	base := strings.TrimRight(basePath, "/")
	if suffix == "" || suffix == "/" {
		if base == "" {
			return "/"
		}
		return base + suffix
	}
	if !strings.HasPrefix(suffix, "/") {
		suffix = "/" + suffix
	}
	return base + suffix
}

func proxyReadLimited(r io.Reader, limit int64) ([]byte, error) {
	if limit <= 0 {
		limit = proxyDefaultMaxBodyBytes
	}
	lr := io.LimitReader(r, limit+1)
	b, err := io.ReadAll(lr)
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, proxyErrBodyTooLarge
	}
	return b, nil
}

var proxyHopByHopHeaders = map[string]struct{}{
	"Connection":          {},
	"Keep-Alive":          {},
	"Proxy-Authenticate":  {},
	"Proxy-Authorization": {},
	"Te":                  {},
	"Trailer":             {},
	"Transfer-Encoding":   {},
	"Upgrade":             {},
}

func proxyCopyForwardHeaders(dst, src http.Header) {
	connTokens := proxyConnectionHeaderTokens(src)
	for k, vals := range src {
		canon := http.CanonicalHeaderKey(k)
		if _, skip := proxyHopByHopHeaders[canon]; skip {
			continue
		}
		if _, skip := connTokens[canon]; skip {
			continue
		}
		if canon == "Accept-Encoding" || canon == "Host" {
			continue
		}
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

func proxyCopyResponseHeaders(dst, src http.Header, stripEncoding bool) {
	connTokens := proxyConnectionHeaderTokens(src)
	for k, vals := range src {
		canon := http.CanonicalHeaderKey(k)
		if _, skip := proxyHopByHopHeaders[canon]; skip {
			continue
		}
		if _, skip := connTokens[canon]; skip {
			continue
		}
		if stripEncoding && canon == "Content-Encoding" {
			continue
		}
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

func proxyConnectionHeaderTokens(h http.Header) map[string]struct{} {
	out := make(map[string]struct{})
	for _, v := range h.Values("Connection") {
		for _, tok := range strings.Split(v, ",") {
			tok = strings.TrimSpace(tok)
			if tok != "" {
				out[http.CanonicalHeaderKey(tok)] = struct{}{}
			}
		}
	}
	return out
}

func proxyUnmarshalAny(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func proxyUnmarshalObject(raw []byte) (map[string]any, error) {
	v, err := proxyUnmarshalAny(raw)
	if err != nil {
		return nil, err
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("expected JSON object")
	}
	return obj, nil
}

func proxyMarshalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func proxyIntField(obj map[string]any, key string, fallback int) int {
	val, exists := obj[key]
	if !exists || val == nil {
		return fallback
	}
	switch n := val.(type) {
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i)
		}
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	}
	return fallback
}

func proxySortedKeys[V any](m map[int]V) []int {
	keys := make([]int, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	return keys
}

func proxySortedStringKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func proxyWriteJSONError(w http.ResponseWriter, status int, errType, msg string) {
	payload, err := proxyMarshalJSON(map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    errType,
			"message": msg,
		},
	})
	if err != nil {
		http.Error(w, msg, status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
	w.WriteHeader(status)
	_, _ = w.Write(payload)
}
