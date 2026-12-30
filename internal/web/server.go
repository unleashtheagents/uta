// Package web implements the standalone local-first Web Control Plane HTTP
// server for uta: embedded SPA assets, REST APIs, SSE & AG-UI streams, live
// Director steering, DAG session forking, worktree & PR inspection, HITL
// approvals/callbacks, co-hosted Streamable HTTP MCP, and A2A JSON-RPC.
package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/ghpr"
	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/improve"
	"github.com/unleashtheagents/uta/internal/mcp"
	"github.com/unleashtheagents/uta/internal/otel"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/redact"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/version"
	"github.com/unleashtheagents/uta/internal/web/assets"
)

const (
	// MaxRequestBodyBytes caps JSON mutation payloads at 1 MiB.
	MaxRequestBodyBytes = 1 << 20
	// CSPHeader enforces strict same-origin asset loading for the embedded SPA.
	CSPHeader = "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self'; frame-src 'self'; frame-ancestors 'none'"
	// TokenCookieName is the cookie accepted alongside Bearer auth so browser
	// EventSource/SSE connections can authenticate without tokens in query strings.
	TokenCookieName = "uta_web_token"
	// AssetCacheControl sets cache lifetime for embedded static SPA assets.
	AssetCacheControl = "public, max-age=300"
	// HITLWebhookSecretEnv names the environment variable for HMAC HITL callbacks.
	HITLWebhookSecretEnv = "UTA_HITL_WEBHOOK_SECRET"

	providerCacheTTL = 30 * time.Second
)

// ProviderInfo describes a detected provider returned by GET /api/providers.
type ProviderInfo struct {
	Name         string   `json:"name"`
	Available    bool     `json:"available"`
	Version      string   `json:"version"`
	BinaryPath   string   `json:"binary_path"`
	Capabilities []string `json:"capabilities"`
	Notes        string   `json:"notes"`
	Error        string   `json:"error,omitempty"`
}

// RunConfigOptions carries runtime handles supplied to Deps.ConfigureRun when
// launching a supervisor run or live session fork from the web control plane.
type RunConfigOptions struct {
	Bus           *trajectory.Bus
	Recorder      *trajectory.Recorder
	Cancel        context.CancelFunc
	Workdir       string
	Mode          *profile.MissionProfile
	HITL          hitl.Approver
	ErrOut        io.Writer
	PrivacyShield string
}

// ForkRunOptions carries counterfactual fork state (StatePatches, PauseBefore
// node breakpoints, attached BreakpointGate, and configured RunRequest) into
// Deps.StartForkedRun for Wave 2 engine integration.
type ForkRunOptions struct {
	ParentSessionID string
	ThroughSpecID   string
	RunRequest      engine.RunRequest
	StatePatches    engine.StatePatches
	PatchRecords    []engine.StatePatchRecord
	PauseBefore     []string
	BreakpointGate  *engine.BreakpointGate
	Bus             *trajectory.Bus
	Recorder        *trajectory.Recorder
	Supervisor      *engine.Supervisor
	Mode            *profile.MissionProfile
	Cancel          context.CancelFunc
}

// DashData carries pre-collected dashboard sections and rendered mode panes
// for GET /api/dash, avoiding duplicate SQLite queries when a host (such as
// internal/cli) builds mode panes from the same snapshot.
type DashData struct {
	Stats          map[string]*store.ModeStat
	Alerts         []store.SentinelAlertRow
	CostBuckets24h []store.CostBucket
	Ideas          []*improve.Idea
	Retros         []improve.RetrospectiveFile
	Panes          map[string]any
}

// Deps holds all external dependencies required by the standalone Web Control
// Plane. It intentionally never imports internal/cli; CLI hosts wire app-level
// hooks through these fields and closures.
type Deps struct {
	// Context controls server-scoped background work (SSE streams, async runs).
	// Defaults to context.Background() when nil.
	Context context.Context

	Store          *store.Store
	Blobs          *store.Blobs
	Registry       *provider.Registry
	Usage          engine.UsageHook
	FallbackRouter *provider.FallbackRouter
	StateDir       string
	ProjectRoot string
	GlobalHome  string
	ProjectName string
	Version     string
	Workdir     string
	SubtaskEnv  []string
	ErrOut      io.Writer

	// Token protects /api/*, /.well-known/agent-card.json, and co-hosted /mcp
	// (UTA_WEB_TOKEN).
	Token string
	// MCPToken is the fallback Bearer token for co-hosted /mcp when Token is
	// empty; when also empty, the server reads UTA_MCP_TOKEN from the environment.
	MCPToken string
	// HITLSecret is the HMAC secret for POST /api/hitl/callback. When empty,
	// the handler reads os.Getenv(HITLWebhookSecretEnv) per request.
	HITLSecret string

	// Optional overrides (primarily for concurrency cap tests or custom gh runners).
	GHRunner    ghpr.Runner
	ActiveRuns  *ActiveRunRegistry
	Hub         *NotifyHub
	LedgerCache *LedgerCache

	// Optional Sprint S6/S7 cockpit controller hooks (wired by Wave 2 in serve_web.go).
	PairManager       *PairManager
	DevServer         DevServerController
	Daemon            DaemonController
	Privacy           PrivacyController
	OnWorktreeCleanup func(ctx context.Context, wtID, workdir string)

	// Host-provided callbacks.
	MCPServer        func() *mcp.Server
	DashBuilder      func(mode, tagKey string) (any, error)
	ProvidersBuilder func(ctx context.Context) ([]ProviderInfo, error)
	NebiusStatus     func() any
	ACPConfig        func(client string) (string, bool)
	ConfigureRun     func(ctx context.Context, req *engine.RunRequest, opts RunConfigOptions) (func(), error)
	StartForkedRun   func(ctx context.Context, opts ForkRunOptions) (engine.RunResult, error)
	PickRaceWinner   func(ctx context.Context, raceID, candidateID string, cleanupLosers bool) (any, error)
	ResumeSuspended  func(ctx context.Context, run store.SuspendedRun) error
	DefaultWorker    func(avail []string) string
	ResolveProvider  func(name string) (provider.AgentProvider, bool)
}

type providerCache struct {
	mu       sync.Mutex
	cachedAt time.Time
	cached   []ProviderInfo
}

// Server owns the wired HTTP routes, SSE notification hub, LRU ledger
// verification cache, active run registry, A2A task registry, and lazy MCP
// server singleton for the Web Control Plane.
type Server struct {
	deps        Deps
	ctx         context.Context
	hub         *NotifyHub
	activeRuns   *ActiveRunRegistry
	ledgerCache  *LedgerCache
	pendingPlans *pendingPlanRegistry
	breakpoints  *breakpointRegistry
	hitlNonces   *hitl.NonceCache
	a2aTasks    *a2aTaskRegistry
	provCache   providerCache

	mcpSrvOnce sync.Once
	mcpSrv     *mcp.Server

	mcpOnce    sync.Once
	mcpHandler http.Handler

	resumeMu sync.Mutex
	resuming map[string]struct{}
	resumeWG sync.WaitGroup

	queueMu sync.Mutex
	auditMu sync.Mutex

	handler http.Handler
}

// NewServer constructs a fully wired Web Control Plane server instance.
func NewServer(deps Deps) *Server {
	ctx := deps.Context
	if ctx == nil {
		ctx = context.Background()
	}
	hub := deps.Hub
	if hub == nil {
		hub = NewNotifyHub()
	}
	activeRuns := deps.ActiveRuns
	if activeRuns == nil {
		activeRuns = NewActiveRunRegistry()
	}
	ledgerCache := deps.LedgerCache
	if ledgerCache == nil {
		ledgerCache = NewLedgerCache()
	}

	s := &Server{
		deps:         deps,
		ctx:          ctx,
		hub:          hub,
		activeRuns:   activeRuns,
		ledgerCache:  ledgerCache,
		pendingPlans: newPendingPlanRegistry(),
		breakpoints:  newBreakpointRegistry(),
		hitlNonces:   hitl.NewNonceCache(hitl.DefaultMaxNonces),
		a2aTasks:     newA2ATaskRegistry(defaultMaxA2ATasks),
		resuming:     make(map[string]struct{}),
	}
	if deps.Store != nil {
		s.SetA2ATaskStore(NewSQLiteA2ATaskStore(deps.Store))
	}

	mux := http.NewServeMux()
	s.registerGovernanceRoutes(mux)
	s.registerSessionRoutes(mux)
	s.registerSSERoutes(mux)
	s.registerRunRoutes(mux)
	s.registerPlanStudioRoutes(mux)
	s.registerWorktreeRoutes(mux)
	s.registerPreviewRoutes(mux)
	s.registerBoardRoutes(mux)
	s.registerTerminalRoutes(mux)
	s.registerPWARoutes(mux)
	s.registerRaceRoutes(mux)
	s.registerPRRoutes(mux)
	s.registerProtocolRoutes(mux)
	s.registerSearchRoutes(mux)
	s.registerPrivacyRoutes(mux)

	rootHandler := s.newRootHandler(mux)
	s.handler = WrapMiddlewareWithPairing(s.deps.Token, s.deps.PairManager, rootHandler)
	return s
}

// NewHandler constructs a Server and returns its middleware-wrapped http.Handler.
func NewHandler(deps Deps) http.Handler {
	return NewServer(deps).Handler()
}

// Handler returns the middleware-wrapped http.Handler for this server.
func (s *Server) Handler() http.Handler { return s.handler }

// Hub returns the server's SSE notification hub.
func (s *Server) Hub() *NotifyHub { return s.hub }

// LedgerCache returns the server's LRU ledger verification cache.
func (s *Server) LedgerCache() *LedgerCache { return s.ledgerCache }

// ActiveRuns returns the server's active run registry.
func (s *Server) ActiveRuns() *ActiveRunRegistry { return s.activeRuns }

// PairManager returns the server's optional mobile PWA pairing manager.
func (s *Server) PairManager() *PairManager { return s.deps.PairManager }

// WaitForResumes waits until all asynchronously launched suspended-run resumes
// complete or ctx expires.
func (s *Server) WaitForResumes(ctx context.Context) error {
	if s == nil {
		return nil
	}
	done := make(chan struct{})
	go func() {
		s.resumeWG.Wait()
		close(done)
	}()
	if ctx == nil {
		<-done
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// MCPServer returns the lazily initialized singleton MCP server.
func (s *Server) MCPServer() *mcp.Server {
	s.mcpSrvOnce.Do(func() {
		if s.deps.MCPServer != nil {
			s.mcpSrv = s.deps.MCPServer()
		}
		if s.mcpSrv == nil {
			s.mcpSrv = mcp.NewServer("uta", s.version())
		}
	})
	return s.mcpSrv
}

func (s *Server) mcpHTTPHandler() http.Handler {
	s.mcpOnce.Do(func() {
		mcpToken := strings.TrimSpace(s.deps.Token)
		if mcpToken == "" {
			mcpToken = strings.TrimSpace(s.deps.MCPToken)
		}
		if mcpToken == "" {
			mcpToken = strings.TrimSpace(os.Getenv("UTA_MCP_TOKEN"))
		}
		s.mcpHandler = s.MCPServer().HTTPHandler(mcp.HTTPServerOptions{
			Token: mcpToken,
			Path:  "/mcp",
		})
	})
	return s.mcpHandler
}

func (s *Server) workdir() string {
	if strings.TrimSpace(s.deps.Workdir) != "" {
		return s.deps.Workdir
	}
	if strings.TrimSpace(s.deps.ProjectRoot) != "" {
		return s.deps.ProjectRoot
	}
	wd, _ := os.Getwd()
	return wd
}

func (s *Server) version() string {
	if strings.TrimSpace(s.deps.Version) != "" {
		return s.deps.Version
	}
	if version.Version != "" {
		return version.Version
	}
	return "dev"
}

func (s *Server) errOut() io.Writer {
	if s.deps.ErrOut != nil {
		return s.deps.ErrOut
	}
	return io.Discard
}

func (s *Server) defaultWorker(avail []string) string {
	if s.deps.DefaultWorker != nil {
		return s.deps.DefaultWorker(avail)
	}
	for _, n := range avail {
		if n == "nebius" {
			return n
		}
	}
	if len(avail) > 0 {
		return avail[0]
	}
	return ""
}

func (s *Server) resolveProvider(name string) (provider.AgentProvider, bool) {
	if s.deps.ResolveProvider != nil {
		return s.deps.ResolveProvider(name)
	}
	if s.deps.Registry != nil {
		return s.deps.Registry.Get(name)
	}
	return nil, false
}

func (s *Server) configureRun(ctx context.Context, req *engine.RunRequest, opts RunConfigOptions) (func(), error) {
	if s.deps.ConfigureRun != nil {
		cleanup, err := s.deps.ConfigureRun(ctx, req, opts)
		if err != nil {
			return nil, err
		}
		if cleanup == nil {
			cleanup = func() {}
		}
		return cleanup, nil
	}
	if opts.Mode != nil {
		engine.ApplyProfile(req, opts.Mode)
	}
	var otelExp *otel.StreamExporter
	if opts.Bus != nil {
		var oerr error
		otelExp, oerr = otel.StartStreamExporterFromEnv(opts.Bus)
		if oerr != nil {
			fmt.Fprintln(s.errOut(), "warn: otel stream exporter:", oerr)
		}
	}
	return func() {
		if otelExp != nil {
			flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = otelExp.Close(flushCtx)
			cancel()
		}
	}, nil
}

func (s *Server) newRootHandler(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp" || r.URL.Path == "/.well-known/oauth-protected-resource" {
			s.mcpHTTPHandler().ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/.well-known/agent-card.json" {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
				return
			}
			s.handleA2ACard(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/preview/") {
			s.handlePreviewProxy(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			h, pattern := mux.Handler(r)
			if pattern == "" {
				uw := &unmatchedAPIWriter{ResponseWriter: w}
				h.ServeHTTP(uw, r)
				switch uw.status {
				case http.StatusMethodNotAllowed:
					writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
				default:
					writeJSONError(w, http.StatusNotFound, "not found")
				}
				return
			}
			mux.ServeHTTP(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		serveEmbeddedAsset(w, r)
	})
}

// ---------------------------------------------------------------------------
// Security headers, Host validation, CSRF, Bearer auth

// SetSecurityHeaders writes strict CSP, nosniff, and no-referrer headers.
func SetSecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Security-Policy", CSPHeader)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
}

func isSafeID(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || s == "." || s == ".." {
		return false
	}
	return !strings.ContainsAny(s, "/\\\x00") && !strings.Contains(s, "..")
}

// IsLocalhostHost validates the HTTP Host header against loopback addresses
// to defend against DNS-rebinding attacks (matching internal/mcp/http.go).
func IsLocalhostHost(hostHeader string) bool {
	raw := strings.TrimSpace(hostHeader)
	if raw == "" {
		return false
	}
	host := raw
	if h, _, err := net.SplitHostPort(raw); err == nil {
		host = h
	} else if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		host = raw[1 : len(raw)-1]
	}
	host = strings.ToLower(strings.TrimSpace(host))
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

func splitHostPortDefault(hostport, defaultPort string) (string, string) {
	raw := strings.TrimSpace(hostport)
	if raw == "" {
		return "", ""
	}
	if h, p, err := net.SplitHostPort(raw); err == nil {
		return strings.ToLower(strings.TrimSpace(h)), strings.TrimSpace(p)
	}
	h := raw
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	return strings.ToLower(strings.TrimSpace(h)), defaultPort
}

// IsSameOriginLocalRequest enforces Sec-Fetch-Site and exact host+port Origin
// matching on loopback to defend mutating endpoints against cross-origin and
// cross-port localhost CSRF.
func IsSameOriginLocalRequest(r *http.Request) bool {
	if sec := r.Header.Get("Sec-Fetch-Site"); sec != "" && sec != "same-origin" && sec != "none" {
		return false
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return false
		}
		originHost := strings.ToLower(strings.TrimSpace(u.Hostname()))
		if originHost != "127.0.0.1" && originHost != "localhost" && originHost != "::1" {
			return false
		}
		originPort := strings.TrimSpace(u.Port())
		if originPort == "" {
			if u.Scheme == "https" {
				originPort = "443"
			} else {
				originPort = "80"
			}
		}
		reqDefaultPort := "80"
		if r.TLS != nil {
			reqDefaultPort = "443"
		}
		reqHost, reqPort := splitHostPortDefault(r.Host, reqDefaultPort)
		if reqHost == "" || originHost != reqHost || originPort != reqPort {
			return false
		}
	}
	return true
}

func extractRequestToken(r *http.Request) string {
	if r == nil {
		return ""
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) >= 7 && strings.EqualFold(auth[:7], "Bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	if c, err := r.Cookie(TokenCookieName); err == nil && c.Value != "" {
		return c.Value
	}
	return ""
}

// CheckBearerToken enforces optional UTA_WEB_TOKEN authentication using
// constant-time comparison. Accepts either "Authorization: Bearer <token>" or
// the "uta_web_token" cookie (so browser EventSource/SSE connections can
// authenticate cleanly without placing tokens in URL query strings).
func CheckBearerToken(r *http.Request, expected string) bool {
	if expected == "" {
		return true
	}
	got := extractRequestToken(r)
	if got == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
}

// CheckAuthToken validates a request against the configured UTA_WEB_TOKEN
// and/or an active paired mobile token managed by PairManager.
func CheckAuthToken(r *http.Request, expected string, pm *PairManager) bool {
	requireAuth := expected != "" || (pm != nil && pm.RequireAuth())
	if !requireAuth {
		return true
	}
	got := extractRequestToken(r)
	if got == "" {
		return false
	}
	if expected != "" && subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1 {
		return true
	}
	if pm != nil && pm.ValidateToken(got) {
		return true
	}
	return false
}

func isAllowedHost(hostHeader string, pm *PairManager) bool {
	if IsLocalhostHost(hostHeader) {
		return true
	}
	return pm != nil && pm.IsAllowedHost(hostHeader)
}

func (s *Server) isSameOriginRequest(r *http.Request) bool {
	if IsSameOriginLocalRequest(r) {
		return true
	}
	pm := s.deps.PairManager
	if pm == nil || !pm.Enabled() {
		return false
	}
	if sec := r.Header.Get("Sec-Fetch-Site"); sec != "" && sec != "same-origin" && sec != "none" {
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	originHost := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if !pm.IsAllowedHost(originHost) {
		return false
	}
	originPort := strings.TrimSpace(u.Port())
	if originPort == "" {
		if u.Scheme == "https" {
			originPort = "443"
		} else {
			originPort = "80"
		}
	}
	reqDefaultPort := "80"
	if r.TLS != nil {
		reqDefaultPort = "443"
	}
	reqHost, reqPort := splitHostPortDefault(r.Host, reqDefaultPort)
	return reqHost != "" && originHost == reqHost && originPort == reqPort
}

// WrapMiddleware applies security headers, Host localhost verification,
// and optional UTA_WEB_TOKEN auth on /api/*, /preview/*, and
// /.well-known/agent-card.json endpoints. The static shell on / stays
// accessible so the UI can prompt for a token when /api/* returns 401.
// Co-hosted /mcp enforces Bearer auth (with RFC 9728 WWW-Authenticate) via
// mcp.Server.HTTPHandler.
func WrapMiddleware(token string, next http.Handler) http.Handler {
	return WrapMiddlewareWithPairing(token, nil, next)
}

// WrapMiddlewareWithPairing applies the same security guards as WrapMiddleware
// while also accepting active paired tokens from pm and allowing public
// POST /api/pair/exchange only when pm is enabled.
func WrapMiddlewareWithPairing(token string, pm *PairManager, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		SetSecurityHeaders(w)
		if strings.HasPrefix(r.URL.Path, "/preview/") {
			w.Header().Set("Content-Security-Policy", PreviewCSPHeader)
		}
		if !isAllowedHost(r.Host, pm) {
			writeJSONError(w, http.StatusForbidden, "forbidden host")
			return
		}
		isPublicPairExchange := r.URL.Path == "/api/pair/exchange" && r.Method == http.MethodPost && pm != nil && pm.Enabled()
		needsAuth := (strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/api/hitl/callback" && !isPublicPairExchange) ||
			r.URL.Path == "/.well-known/agent-card.json" ||
			strings.HasPrefix(r.URL.Path, "/preview/")
		if needsAuth && !CheckAuthToken(r, token, pm) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ---------------------------------------------------------------------------
// Bounded JSON decoding & redacted JSON responses

func decodeBoundedJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, MaxRequestBodyBytes)
	dec := json.NewDecoder(r.Body)
	return dec.Decode(dst)
}

func writeDecodeJSONError(w http.ResponseWriter, err error) {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "request body too large (max 1 MiB)")
		return
	}
	writeJSONError(w, http.StatusBadRequest, err.Error())
}

func writeJSONRedacted(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, redactedJSONDump(v))
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	clean, _ := redact.RedactAll(msg, config.RedactPIIEnabled(false, nil))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": clean})
}

func redactedJSONDump(v any) string {
	clean, _ := redact.RedactAll(jsonDump(v), config.RedactPIIEnabled(false, nil))
	return clean
}

func jsonDump(v any) string {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Sprintf(`{"_marshal_error":%q}`, err.Error())
	}
	return string(b)
}

// ---------------------------------------------------------------------------
// Embedded static asset server (gzip + ETag + 304)

type cachedWebAsset struct {
	raw          []byte
	gzipped      []byte
	contentType  string
	etag         string
	weakETag     string
	compressible bool
}

var embeddedAssetCache sync.Map // rel path -> *cachedWebAsset

func isCompressibleAssetExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".html", ".htm", ".js", ".mjs", ".css", ".svg", ".json", ".webmanifest", ".txt", ".xml":
		return true
	default:
		return false
	}
}

func assetContentType(rel string, data []byte) string {
	switch strings.ToLower(path.Ext(rel)) {
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".js", ".mjs":
		return "application/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".json":
		return "application/json; charset=utf-8"
	case ".webmanifest":
		return "application/manifest+json; charset=utf-8"
	case ".woff2":
		return "font/woff2"
	}
	if ct := mime.TypeByExtension(path.Ext(rel)); ct != "" {
		return ct
	}
	return http.DetectContentType(data)
}

func loadCachedEmbeddedAsset(rel string) (*cachedWebAsset, bool, error) {
	if v, ok := embeddedAssetCache.Load(rel); ok {
		return v.(*cachedWebAsset), true, nil
	}
	info, err := fs.Stat(assets.Assets, rel)
	if err != nil || info.IsDir() {
		return nil, false, nil
	}
	data, err := fs.ReadFile(assets.Assets, rel)
	if err != nil {
		return nil, false, err
	}
	sum := sha256.Sum256(data)
	tagHex := fmt.Sprintf("%x", sum[:16])
	asset := &cachedWebAsset{
		raw:          data,
		contentType:  assetContentType(rel, data),
		etag:         `"` + tagHex + `"`,
		weakETag:     `W/"` + tagHex + `"`,
		compressible: isCompressibleAssetExt(path.Ext(rel)),
	}
	if asset.compressible {
		var gzBuf bytes.Buffer
		gzw, gerr := gzip.NewWriterLevel(&gzBuf, gzip.DefaultCompression)
		if gerr == nil {
			if _, werr := gzw.Write(data); werr == nil {
				if cerr := gzw.Close(); cerr == nil {
					asset.gzipped = gzBuf.Bytes()
				}
			}
		}
	}
	actual, _ := embeddedAssetCache.LoadOrStore(rel, asset)
	return actual.(*cachedWebAsset), true, nil
}

func clientAcceptsGzip(r *http.Request) bool {
	for _, hdr := range r.Header.Values("Accept-Encoding") {
		for _, part := range strings.Split(hdr, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			enc, params, hasParams := strings.Cut(part, ";")
			if strings.TrimSpace(strings.ToLower(enc)) != "gzip" {
				continue
			}
			if hasParams {
				rejected := false
				for _, param := range strings.Split(params, ";") {
					k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
					if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
						if q, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && q <= 0 {
							rejected = true
						}
					}
				}
				if rejected {
					return false
				}
			}
			return true
		}
	}
	return false
}

func ifNoneMatchMatches(headerVal, etag string) bool {
	headerVal = strings.TrimSpace(headerVal)
	if headerVal == "" || etag == "" {
		return false
	}
	if headerVal == "*" {
		return true
	}
	norm := func(s string) string {
		s = strings.TrimSpace(s)
		s = strings.TrimPrefix(s, "W/")
		s = strings.TrimPrefix(s, "w/")
		return s
	}
	want := norm(etag)
	for _, cand := range strings.Split(headerVal, ",") {
		if norm(cand) == want {
			return true
		}
	}
	return false
}

func serveEmbeddedAsset(w http.ResponseWriter, r *http.Request) {
	cleanPath := path.Clean("/" + r.URL.Path)
	rel := "index.html"
	if cleanPath != "/" && cleanPath != "/index.html" {
		rel = strings.TrimPrefix(cleanPath, "/")
		if rel == "" || strings.Contains(rel, "..") {
			http.NotFound(w, r)
			return
		}
	}

	asset, found, err := loadCachedEmbeddedAsset(rel)
	if err != nil {
		http.Error(w, "dashboard assets unavailable", http.StatusInternalServerError)
		return
	}
	if !found {
		http.NotFound(w, r)
		return
	}

	useGzip := asset.compressible && len(asset.gzipped) > 0 && clientAcceptsGzip(r)
	etag := asset.etag
	if useGzip {
		etag = asset.weakETag
	}

	h := w.Header()
	h.Set("Content-Type", asset.contentType)
	if rel == "sw.js" {
		h.Set("Service-Worker-Allowed", "/")
		h.Set("Cache-Control", "no-cache")
	} else {
		h.Set("Cache-Control", AssetCacheControl)
	}
	h.Set("ETag", etag)
	if asset.compressible {
		h.Add("Vary", "Accept-Encoding")
	}

	if ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	body := asset.raw
	if useGzip {
		h.Set("Content-Encoding", "gzip")
		body = asset.gzipped
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(body)
}

type unmatchedAPIWriter struct {
	http.ResponseWriter
	status int
}

func (u *unmatchedAPIWriter) WriteHeader(code int) {
	u.status = code
}

func (u *unmatchedAPIWriter) Write(p []byte) (int, error) {
	return len(p), nil
}

// ---------------------------------------------------------------------------
// Small internal helpers

func shortID(id string) string {
	if len(id) >= 8 {
		return id[:8]
	}
	return id
}

func firstNonEmptyStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func containsString(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func availableProviders(names []string, detections map[string]provider.Detection) []string {
	out := []string{}
	for _, n := range names {
		if detections[n].Available {
			out = append(out, n)
		}
	}
	return out
}
