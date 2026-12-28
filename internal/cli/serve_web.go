package cli

import (
	"bytes"
	"compress/gzip"
	"container/list"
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
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/unleashtheagents/uta/internal/cli/web"
	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/ghpr"
	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/improve"
	"github.com/unleashtheagents/uta/internal/ledger"
	"github.com/unleashtheagents/uta/internal/mcp"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/redact"
	"github.com/unleashtheagents/uta/internal/skills"
	"github.com/unleashtheagents/uta/internal/state"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/version"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

const (
	maxWebRequestBodyBytes          = 1 << 20 // 1 MiB cap for JSON mutation payloads
	webCSPHeader                    = "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'"
	webTokenCookieName              = "uta_web_token"
	defaultMaxWebSSEClients         = 64
	defaultMaxWebLedgerCacheEntries = 512
	webSSEFallbackPollInterval      = 2 * time.Second
	webAssetCacheControl            = "public, max-age=300"
)

func setWebSecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Security-Policy", webCSPHeader)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
}

func isSafeHITLID(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || s == "." || s == ".." {
		return false
	}
	return !strings.ContainsAny(s, "/\\\x00") && !strings.Contains(s, "..")
}

// isLocalhostHost validates the HTTP Host header against loopback addresses
// to defend against DNS-rebinding attacks (matching internal/mcp/http.go).
func isLocalhostHost(hostHeader string) bool {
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

func isSameOriginLocalRequest(r *http.Request) bool {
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

// checkWebBearerToken enforces optional UTA_WEB_TOKEN authentication using
// constant-time comparison. Accepts either "Authorization: Bearer <token>" or
// the "uta_web_token" cookie (so browser EventSource/SSE connections can
// authenticate cleanly without placing tokens in URL query strings).
func checkWebBearerToken(r *http.Request, expected string) bool {
	if expected == "" {
		return true
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) >= 7 && strings.EqualFold(auth[:7], "Bearer ") {
		got := strings.TrimSpace(auth[7:])
		return subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
	}
	if c, err := r.Cookie(webTokenCookieName); err == nil && c.Value != "" {
		return subtle.ConstantTimeCompare([]byte(c.Value), []byte(expected)) == 1
	}
	return false
}

// wrapWebMiddleware applies security headers, Host localhost verification,
// and optional UTA_WEB_TOKEN auth on /api/* and /.well-known/agent-card.json
// endpoints. The static shell on / stays accessible so the UI can prompt for
// a token when /api/* returns 401. Co-hosted /mcp enforces Bearer auth (with
// RFC 9728 WWW-Authenticate) via mcp.Server.HTTPHandler.
func wrapWebMiddleware(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setWebSecurityHeaders(w)
		if !isLocalhostHost(r.Host) {
			writeJSONError(w, http.StatusForbidden, "forbidden host")
			return
		}
		needsAuth := (strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/api/hitl/callback") ||
			r.URL.Path == "/.well-known/agent-card.json"
		if needsAuth && !checkWebBearerToken(r, token) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func decodeBoundedJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxWebRequestBodyBytes)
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
	clean, _ := redact.String(msg)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": clean})
}

type webSteerNotification struct {
	SessionID      string
	Note           string
	PauseAfterWave bool
	Ts             time.Time
}

type webNotifyHub struct {
	mu         sync.Mutex
	maxClients int
	subs       map[chan struct{}]struct{}
	steerSubs  map[chan webSteerNotification]struct{}
}

func newWebNotifyHub() *webNotifyHub {
	return newWebNotifyHubWithLimit(defaultMaxWebSSEClients)
}

func newWebNotifyHubWithLimit(maxClients int) *webNotifyHub {
	if maxClients <= 0 {
		maxClients = defaultMaxWebSSEClients
	}
	return &webNotifyHub{
		maxClients: maxClients,
		subs:       map[chan struct{}]struct{}{},
		steerSubs:  map[chan webSteerNotification]struct{}{},
	}
}

func (h *webNotifyHub) trySubscribe() (chan struct{}, bool) {
	if h == nil {
		return make(chan struct{}, 1), true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.maxClients > 0 && len(h.subs) >= h.maxClients {
		return nil, false
	}
	ch := make(chan struct{}, 1)
	h.subs[ch] = struct{}{}
	return ch, true
}

func (h *webNotifyHub) subscribe() chan struct{} {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch
}

func (h *webNotifyHub) unsubscribe(ch chan struct{}) {
	h.mu.Lock()
	delete(h.subs, ch)
	h.mu.Unlock()
}

func (h *webNotifyHub) subscribeSteer() chan webSteerNotification {
	ch := make(chan webSteerNotification, 32)
	h.mu.Lock()
	h.steerSubs[ch] = struct{}{}
	h.mu.Unlock()
	return ch
}

func (h *webNotifyHub) unsubscribeSteer(ch chan webSteerNotification) {
	h.mu.Lock()
	delete(h.steerSubs, ch)
	h.mu.Unlock()
}

func (h *webNotifyHub) notify() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (h *webNotifyHub) broadcastSteer(sessionID, note string, pauseAfterWave bool) {
	if h == nil {
		return
	}
	ev := webSteerNotification{
		SessionID:      sessionID,
		Note:           note,
		PauseAfterWave: pauseAfterWave,
		Ts:             time.Now().UTC(),
	}
	h.mu.Lock()
	for ch := range h.steerSubs {
		select {
		case ch <- ev:
		default:
		}
	}
	for ch := range h.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	h.mu.Unlock()
}

type webLedgerCacheEntry struct {
	sessionID  string
	eventCount int
	lastID     int64
	report     ledger.Report
}

// webLedgerCache caches ledger verification reports keyed by
// (session_id, event_count, last_id) with an LRU cap so SSE polls do not
// re-hash unchanged sessions or grow memory unboundedly. Direct operator
// endpoints (/api/sessions, /api/ledger/verify) verify fresh and call
// invalidate so in-place payload edits are caught immediately.
type webLedgerCache struct {
	mu         sync.Mutex
	maxEntries int
	entries    map[string]*list.Element
	lru        *list.List
	hits       atomic.Int64
	misses     atomic.Int64
}

func newWebLedgerCache() *webLedgerCache {
	return newWebLedgerCacheWithLimit(defaultMaxWebLedgerCacheEntries)
}

func newWebLedgerCacheWithLimit(maxEntries int) *webLedgerCache {
	if maxEntries <= 0 {
		maxEntries = defaultMaxWebLedgerCacheEntries
	}
	return &webLedgerCache{
		maxEntries: maxEntries,
		entries:    map[string]*list.Element{},
		lru:        list.New(),
	}
}

func (c *webLedgerCache) invalidate(sessionID string) {
	if c == nil || sessionID == "" {
		return
	}
	c.mu.Lock()
	if el, ok := c.entries[sessionID]; ok {
		c.lru.Remove(el)
		delete(c.entries, sessionID)
	}
	c.mu.Unlock()
}

func (c *webLedgerCache) size() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	n := len(c.entries)
	c.mu.Unlock()
	return n
}

func (c *webLedgerCache) verify(st *store.Store, sessionID string) (ledger.Report, error) {
	if c == nil {
		return verifyStoredSession(st, sessionID, "")
	}
	var evCount int
	var lastID int64
	if err := st.DB.QueryRow(
		`SELECT COUNT(*), COALESCE(MAX(id), 0) FROM trajectory_events WHERE session_id = ?`,
		sessionID,
	).Scan(&evCount, &lastID); err != nil {
		return verifyStoredSession(st, sessionID, "")
	}

	c.mu.Lock()
	if el, ok := c.entries[sessionID]; ok {
		ent := el.Value.(webLedgerCacheEntry)
		if ent.eventCount == evCount && ent.lastID == lastID {
			c.lru.MoveToFront(el)
			rep := ent.report
			c.mu.Unlock()
			c.hits.Add(1)
			return rep, nil
		}
	}
	c.mu.Unlock()

	c.misses.Add(1)
	rep, err := verifyStoredSession(st, sessionID, "")
	if err != nil {
		return rep, err
	}
	entry := webLedgerCacheEntry{
		sessionID:  sessionID,
		eventCount: evCount,
		lastID:     lastID,
		report:     rep,
	}
	c.mu.Lock()
	if el, ok := c.entries[sessionID]; ok {
		el.Value = entry
		c.lru.MoveToFront(el)
	} else {
		el := c.lru.PushFront(entry)
		c.entries[sessionID] = el
		for c.maxEntries > 0 && len(c.entries) > c.maxEntries {
			oldest := c.lru.Back()
			if oldest == nil {
				break
			}
			c.lru.Remove(oldest)
			delete(c.entries, oldest.Value.(webLedgerCacheEntry).sessionID)
		}
	}
	c.mu.Unlock()
	return rep, nil
}

type webSessionRow struct {
	ID             string     `json:"id"`
	Goal           string     `json:"goal"`
	Worker         string     `json:"worker"`
	Planner        string     `json:"planner,omitempty"`
	Status         string     `json:"status"`
	CreatedAt      time.Time  `json:"created_at"`
	CompletedAt    *time.Time `json:"completed_at,omitempty"`
	ModeName       string     `json:"mode_name,omitempty"`
	Principal      string     `json:"principal,omitempty"`
	Surface        string     `json:"surface,omitempty"`
	LedgerStatus   string     `json:"ledger_status"`
	LedgerHead     string     `json:"ledger_head,omitempty"`
	LedgerEvents   int        `json:"ledger_events"`
	LedgerProblems int        `json:"ledger_problems,omitempty"`
}

// buildWebSessionRows builds session rows with fresh ledger verification so
// direct API callers immediately observe any in-place payload tampering.
func buildWebSessionRows(st *store.Store, limit int) ([]webSessionRow, error) {
	return buildWebSessionRowsCached(st, limit, nil)
}

func buildWebSessionRowsCached(st *store.Store, limit int, cache *webLedgerCache) ([]webSessionRow, error) {
	sessions, err := st.ListSessions(limit, 0, "")
	if err != nil {
		return nil, err
	}
	rows := make([]webSessionRow, 0, len(sessions))
	for _, s := range sessions {
		row := webSessionRow{
			ID:           s.ID,
			Goal:         s.Goal,
			Worker:       s.Worker,
			Planner:      s.Planner,
			Status:       s.Status,
			CreatedAt:    s.CreatedAt,
			CompletedAt:  s.CompletedAt,
			ModeName:     s.ModeName,
			LedgerStatus: string(ledger.StatusUnchained),
		}
		if led, lerr := st.LedgerSession(s.ID); lerr == nil {
			row.Principal = led.PrincipalID
			row.Surface = led.Surface
			row.LedgerHead = led.Head
		}
		var (
			rep  ledger.Report
			verr error
		)
		if cache != nil {
			rep, verr = cache.verify(st, s.ID)
		} else {
			rep, verr = verifyStoredSession(st, s.ID, "")
		}
		if verr == nil {
			row.LedgerStatus = string(rep.Status)
			row.LedgerHead = rep.Head
			row.LedgerEvents = rep.Events
			row.LedgerProblems = len(rep.Problems)
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func countTotalSessions(st *store.Store) int {
	if st == nil || st.DB == nil {
		return 0
	}
	var total int
	if err := st.DB.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&total); err != nil {
		return 0
	}
	return total
}

type waterfallEvent struct {
	ID        int64           `json:"id"`
	Seq       int64           `json:"seq"`
	SubtaskID string          `json:"subtask_id,omitempty"`
	Kind      string          `json:"kind"`
	Ts        time.Time       `json:"ts"`
	OffsetMS  int64           `json:"offset_ms"`
	Payload   json.RawMessage `json:"payload"`
}

type waterfallSpan struct {
	ID         string           `json:"id"`
	SpecID     string           `json:"spec_id,omitempty"`
	Ord        int              `json:"ord"`
	Title      string           `json:"title"`
	Worker     string           `json:"worker"`
	Status     string           `json:"status"`
	OffsetMS   int64            `json:"offset_ms"`
	DurationMS int64            `json:"duration_ms"`
	OffsetPct  float64          `json:"offset_pct"`
	WidthPct   float64          `json:"width_pct"`
	TokensIn   int64            `json:"tokens_in,omitempty"`
	TokensOut  int64            `json:"tokens_out,omitempty"`
	USDCents   int64            `json:"usd_cents,omitempty"`
	Error      string           `json:"error,omitempty"`
	ResultText string           `json:"result_text,omitempty"`
	Events     []waterfallEvent `json:"events"`
}

func buildSessionWaterfall(st *store.Store, sessionID string) (map[string]any, error) {
	sess, err := st.GetSession(sessionID)
	if err != nil {
		return nil, err
	}
	subs, err := st.SubtaskListBySession(sessionID, 0, 0)
	if err != nil {
		return nil, err
	}
	events, err := st.ListEvents(sessionID, 0, 0)
	if err != nil {
		return nil, err
	}

	start := sess.CreatedAt
	if len(events) > 0 && events[0].Ts.Before(start) {
		start = events[0].Ts
	}
	end := start
	if sess.CompletedAt != nil && sess.CompletedAt.After(end) {
		end = *sess.CompletedAt
	}
	for _, sub := range subs {
		if sub.StartedAt != nil && sub.StartedAt.Before(start) {
			start = *sub.StartedAt
		}
		if sub.CompletedAt != nil && sub.CompletedAt.After(end) {
			end = *sub.CompletedAt
		}
	}
	for _, ev := range events {
		if ev.Ts.After(end) {
			end = ev.Ts
		}
	}
	totalMS := end.Sub(start).Milliseconds()
	if totalMS <= 0 {
		totalMS = 1
	}

	subEvents := map[string][]waterfallEvent{}
	sessionEvents := []waterfallEvent{}
	allEvents := make([]waterfallEvent, 0, len(events))
	for _, ev := range events {
		off := ev.Ts.Sub(start).Milliseconds()
		if off < 0 {
			off = 0
		}
		we := waterfallEvent{
			ID:        ev.ID,
			Seq:       ev.Seq,
			SubtaskID: ev.SubtaskID,
			Kind:      ev.Kind,
			Ts:        ev.Ts,
			OffsetMS:  off,
			Payload:   ev.Payload,
		}
		allEvents = append(allEvents, we)
		if ev.SubtaskID != "" {
			subEvents[ev.SubtaskID] = append(subEvents[ev.SubtaskID], we)
		} else {
			sessionEvents = append(sessionEvents, we)
		}
	}

	spans := make([]waterfallSpan, 0, len(subs))
	for _, sub := range subs {
		spanStart := start
		if sub.StartedAt != nil {
			spanStart = *sub.StartedAt
		} else if evs := subEvents[sub.ID]; len(evs) > 0 {
			spanStart = evs[0].Ts
		}
		spanEnd := spanStart
		if sub.CompletedAt != nil {
			spanEnd = *sub.CompletedAt
		} else if evs := subEvents[sub.ID]; len(evs) > 0 {
			spanEnd = evs[len(evs)-1].Ts
		} else if sub.Status == "running" {
			spanEnd = end
		}
		offMS := spanStart.Sub(start).Milliseconds()
		if offMS < 0 {
			offMS = 0
		}
		durMS := spanEnd.Sub(spanStart).Milliseconds()
		if durMS < 0 {
			durMS = 0
		}
		offPct := float64(offMS) * 100.0 / float64(totalMS)
		if offPct > 98 {
			offPct = 98
		}
		widthPct := float64(durMS) * 100.0 / float64(totalMS)
		if widthPct < 2 {
			widthPct = 2
		}
		if offPct+widthPct > 100 {
			widthPct = 100 - offPct
		}

		var usage struct {
			TokensIn  int64 `json:"tokens_in"`
			TokensOut int64 `json:"tokens_out"`
			USDCents  int64 `json:"usd_cents"`
		}
		if sub.MetaJSON != "" {
			_ = json.Unmarshal([]byte(sub.MetaJSON), &usage)
		}
		evs := subEvents[sub.ID]
		if evs == nil {
			evs = []waterfallEvent{}
		}
		spans = append(spans, waterfallSpan{
			ID:         sub.ID,
			SpecID:     sub.SpecID,
			Ord:        sub.Ord,
			Title:      sub.Title,
			Worker:     sub.Worker,
			Status:     sub.Status,
			OffsetMS:   offMS,
			DurationMS: durMS,
			OffsetPct:  offPct,
			WidthPct:   widthPct,
			TokensIn:   usage.TokensIn,
			TokensOut:  usage.TokensOut,
			USDCents:   usage.USDCents,
			Error:      sub.Error,
			ResultText: sub.ResultText,
			Events:     evs,
		})
	}

	var principalID, principalSource, surface string
	if led, lerr := st.LedgerSession(sessionID); lerr == nil {
		principalID = led.PrincipalID
		principalSource = led.PrincipalSource
		surface = led.Surface
	}
	rep, _ := verifyStoredSession(st, sessionID, "")

	return map[string]any{
		"session": map[string]any{
			"id":               sess.ID,
			"goal":             sess.Goal,
			"worker":           sess.Worker,
			"planner":          sess.Planner,
			"status":           sess.Status,
			"mode_name":        sess.ModeName,
			"created_at":       sess.CreatedAt,
			"completed_at":     sess.CompletedAt,
			"duration_ms":      totalMS,
			"principal":        principalID,
			"principal_source": principalSource,
			"surface":          surface,
		},
		"ledger":         rep,
		"spans":          spans,
		"session_events": sessionEvents,
		"events":         allEvents,
	}, nil
}

func queryEventsAfter(st *store.Store, afterID int64, sessionID string, limit int) ([]store.EventRow, int64, error) {
	if limit <= 0 {
		limit = 100
	}
	q := `SELECT id, session_id, COALESCE(subtask_id, ''), seq, ts, kind, payload_json
	        FROM trajectory_events
	       WHERE id > ?`
	args := []any{afterID}
	if sessionID != "" {
		q += ` AND session_id = ?`
		args = append(args, sessionID)
	}
	q += ` ORDER BY id ASC LIMIT ?`
	args = append(args, limit)

	rows, err := st.DB.Query(q, args...)
	if err != nil {
		return nil, afterID, err
	}
	defer rows.Close()

	var out []store.EventRow
	maxID := afterID
	for rows.Next() {
		var ev store.EventRow
		var tsNs int64
		var payload string
		if err := rows.Scan(&ev.ID, &ev.SessionID, &ev.SubtaskID, &ev.Seq, &tsNs, &ev.Kind, &payload); err != nil {
			return nil, maxID, err
		}
		ev.Ts = time.Unix(0, tsNs)
		ev.Payload = json.RawMessage(payload)
		if ev.ID > maxID {
			maxID = ev.ID
		}
		out = append(out, ev)
	}
	return out, maxID, rows.Err()
}

func matchHITLOption(answer string, options []string) (string, bool) {
	answer = strings.TrimSpace(answer)
	if answer == "" {
		return "", false
	}
	for _, opt := range options {
		if opt == answer {
			return opt, true
		}
	}
	for i, opt := range options {
		if answer == strconv.Itoa(i+1) {
			return opt, true
		}
	}
	return "", false
}

func listPendingNonNil(stateDir string) ([]*hitl.Pending, error) {
	if strings.TrimSpace(stateDir) == "" {
		return []*hitl.Pending{}, nil
	}
	pending, err := hitl.ListPending(stateDir)
	if err != nil {
		return nil, err
	}
	if pending == nil {
		return []*hitl.Pending{}, nil
	}
	return pending, nil
}

func hitlPendingDigest(pending []*hitl.Pending) string {
	if len(pending) == 0 {
		return ""
	}
	keys := make([]string, 0, len(pending))
	for _, p := range pending {
		if p == nil {
			continue
		}
		keys = append(keys, fmt.Sprintf("%s:%s:%s:%s", p.SessionID, p.ActionID, p.RequestedAt, strings.Join(p.Options, ",")))
	}
	sort.Strings(keys)
	return strings.Join(keys, ";")
}

type cachedWebAsset struct {
	raw          []byte
	gzipped      []byte
	contentType  string
	etag         string
	weakETag     string
	compressible bool
}

var embeddedWebAssetCache sync.Map // rel path -> *cachedWebAsset

func isCompressibleWebAssetExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".html", ".htm", ".js", ".mjs", ".css", ".svg", ".json", ".txt", ".xml":
		return true
	default:
		return false
	}
}

func webAssetContentType(rel string, data []byte) string {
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
	case ".woff2":
		return "font/woff2"
	}
	if ct := mime.TypeByExtension(path.Ext(rel)); ct != "" {
		return ct
	}
	return http.DetectContentType(data)
}

func loadCachedEmbeddedWebAsset(rel string) (*cachedWebAsset, bool, error) {
	if v, ok := embeddedWebAssetCache.Load(rel); ok {
		return v.(*cachedWebAsset), true, nil
	}
	info, err := fs.Stat(web.Assets, rel)
	if err != nil || info.IsDir() {
		return nil, false, nil
	}
	data, err := fs.ReadFile(web.Assets, rel)
	if err != nil {
		return nil, false, err
	}
	sum := sha256.Sum256(data)
	tagHex := fmt.Sprintf("%x", sum[:16])
	asset := &cachedWebAsset{
		raw:          data,
		contentType:  webAssetContentType(rel, data),
		etag:         `"` + tagHex + `"`,
		weakETag:     `W/"` + tagHex + `"`,
		compressible: isCompressibleWebAssetExt(path.Ext(rel)),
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
	actual, _ := embeddedWebAssetCache.LoadOrStore(rel, asset)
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

func serveEmbeddedWebAsset(w http.ResponseWriter, r *http.Request) {
	cleanPath := path.Clean("/" + r.URL.Path)
	rel := "index.html"
	if cleanPath != "/" && cleanPath != "/index.html" {
		rel = strings.TrimPrefix(cleanPath, "/")
		if rel == "" || strings.Contains(rel, "..") {
			http.NotFound(w, r)
			return
		}
	}

	asset, found, err := loadCachedEmbeddedWebAsset(rel)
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
	h.Set("Cache-Control", webAssetCacheControl)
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

type webServerOpts struct {
	ctx   context.Context
	ghRun ghpr.Runner
}

type webProviderCache struct {
	mu       sync.Mutex
	cachedAt time.Time
	cached   []map[string]any
}

const webProviderCacheTTL = 30 * time.Second

type webServer struct {
	app         *App
	errOut      io.Writer
	token       string
	hub         *webNotifyHub
	activeRuns  *webActiveRunRegistry
	ledgerCache *webLedgerCache
	provCache   webProviderCache
	opts        webServerOpts

	mcpSrvOnce sync.Once
	mcpSrv     *mcp.Server

	mcpOnce    sync.Once
	mcpHandler http.Handler
}

func (s *webServer) mcpServer() *mcp.Server {
	s.mcpSrvOnce.Do(func() {
		s.mcpSrv = newConfiguredMCPServer(s.app)
	})
	return s.mcpSrv
}

func (s *webServer) mcpHTTPHandler() http.Handler {
	s.mcpOnce.Do(func() {
		mcpToken := s.token
		if mcpToken == "" {
			mcpToken = strings.TrimSpace(os.Getenv("UTA_MCP_TOKEN"))
		}
		s.mcpHandler = s.mcpServer().HTTPHandler(mcp.HTTPServerOptions{
			Token: mcpToken,
			Path:  "/mcp",
		})
	})
	return s.mcpHandler
}

func newWebServerHandler(ctx context.Context, app *App, errOut io.Writer, token string) (http.Handler, *webNotifyHub, *webLedgerCache) {
	return newWebServerHandlerWithP2(ctx, app, errOut, token, nil, nil)
}

func newWebServerHandlerWithP2(ctx context.Context, app *App, errOut io.Writer, token string, activeRuns *webActiveRunRegistry, ghRun ghpr.Runner) (http.Handler, *webNotifyHub, *webLedgerCache) {
	if activeRuns == nil {
		activeRuns = newWebActiveRunRegistry()
	}
	s := &webServer{
		app:         app,
		errOut:      errOut,
		token:       token,
		hub:         newWebNotifyHub(),
		activeRuns:  activeRuns,
		ledgerCache: newWebLedgerCache(),
		opts: webServerOpts{
			ctx:   ctx,
			ghRun: ghRun,
		},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/dash", s.handleDash)
	mux.HandleFunc("GET /api/providers", s.handleProviders)
	mux.HandleFunc("GET /api/sessions", s.handleSessions)
	mux.HandleFunc("GET /api/sessions/waterfall", s.handleWaterfall)
	mux.HandleFunc("POST /api/sessions/fork", s.handleFork)
	mux.HandleFunc("POST /api/sessions/steer", s.handleSessionSteer)
	mux.HandleFunc("GET /api/events/stream", s.handleEventsStream)
	mux.HandleFunc("GET /api/hitl/pending", s.handleHITLPending)
	mux.HandleFunc("POST /api/hitl/action", s.handleHITLAction)
	mux.HandleFunc("GET /api/replay", s.handleReplay)
	mux.HandleFunc("GET /api/nebius", s.handleNebius)
	mux.HandleFunc("GET /api/skills", s.handleSkills)

	registerWebAPIRoutes(mux, s.app, s.hub, s.ledgerCache, s.mcpServer)
	registerWebP2Routes(s.opts.ctx, mux, s.app, s.hub, s.errOut, s.activeRuns, s.opts.ghRun)
	registerWebP3Routes(mux, s.app, s.hub, s.mcpServer)

	rootHandler := s.newRootHandler(mux)
	return wrapWebMiddleware(token, rootHandler), s.hub, s.ledgerCache
}

func (s *webServer) newRootHandler(mux *http.ServeMux) http.Handler {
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
			handleWebA2ACard(w, r, s.mcpServer)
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
		serveEmbeddedWebAsset(w, r)
	})
}

type webDashThread struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	Mode            string    `json:"mode,omitempty"`
	Active          bool      `json:"active"`
	ActiveSessionID string    `json:"active_session_id,omitempty"`
	LastUsedAt      time.Time `json:"last_used_at,omitempty"`
}

func loadWebDashThreads(stateDir string) (string, []webDashThread) {
	threads := []webDashThread{}
	if strings.TrimSpace(stateDir) == "" {
		return "", threads
	}
	idx, err := state.Load(stateDir)
	if err != nil || idx == nil {
		return "", threads
	}
	for _, t := range idx.Threads {
		if t == nil {
			continue
		}
		threads = append(threads, webDashThread{
			ID:              t.ID,
			Name:            t.Name,
			Mode:            t.Mode,
			Active:          t.ID != "" && t.ID == idx.ActiveThread,
			ActiveSessionID: t.ActiveSessionID,
			LastUsedAt:      t.LastUsedAt,
		})
	}
	return idx.ActiveThread, threads
}

func webGroupIdeasByMode(ideas []*improve.Idea, tagKey string) map[string]map[string]int {
	prefix := normalizeTagPrefix(tagKey)
	groups := map[string]map[string]int{}
	addToGroup := func(group, status string) {
		m, ok := groups[group]
		if !ok {
			m = map[string]int{}
			groups[group] = m
		}
		m[status]++
	}
	for _, idea := range ideas {
		if idea == nil {
			continue
		}
		matched := false
		for _, tag := range idea.Tags {
			lo := strings.ToLower(tag)
			if strings.HasPrefix(lo, prefix) {
				group := strings.TrimSpace(tag[len(prefix):])
				if group == "" {
					group = "(empty)"
				}
				addToGroup(group, idea.Status)
				matched = true
				break
			}
		}
		if !matched {
			addToGroup("(untagged)", idea.Status)
		}
	}
	return groups
}

var webDashReservedKeys = map[string]bool{
	"active_thread":  true,
	"threads":        true,
	"sessions":       true,
	"alerts":         true,
	"cost_24h":       true,
	"ideas":          true,
	"ideas_by_mode":  true,
	"retrospectives": true,
	"panes":          true,
	"summary":        true,
}

func (s *webServer) handleDash(w http.ResponseWriter, r *http.Request) {
	data := collectDashData(s.app, s.errOut, 20, 20)
	modeFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("mode")))
	tagKey := r.URL.Query().Get("tag_key")

	var buf bytes.Buffer
	if err := emitDashJSON(&buf, data, modeFilter, tagKey); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if modeFilter != "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		clean := redactedJSONDump(json.RawMessage(buf.Bytes()))
		_, _ = io.WriteString(w, clean)
		return
	}

	rawPanes := map[string]any{}
	if err := json.Unmarshal(buf.Bytes(), &rawPanes); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	activeThread, threads := loadWebDashThreads(s.app.StateDir)
	statsMap := data.Stats
	if statsMap == nil {
		statsMap = map[string]*store.ModeStat{}
	}
	alerts := data.Alerts
	if alerts == nil {
		alerts = []store.SentinelAlertRow{}
	}
	costBuckets := data.CostBuckets24h
	if costBuckets == nil {
		costBuckets = []store.CostBucket{}
	}
	ideas := data.Ideas
	if ideas == nil {
		ideas = []*improve.Idea{}
	}
	retros := data.Retros
	if retros == nil {
		retros = []improve.RetrospectiveFile{}
	}

	panes := map[string]any{}
	if existing, ok := rawPanes["panes"].(map[string]any); ok {
		panes = existing
	} else {
		for k, v := range rawPanes {
			if !webDashReservedKeys[k] {
				panes[k] = v
			}
		}
	}

	totalSessions := 0
	for _, ms := range statsMap {
		if ms != nil {
			totalSessions += ms.TotalSessions
		}
	}
	ver := version.Version
	if ver == "" {
		ver = "dev"
	}
	projName := s.app.ProjectName
	if projName == "" {
		projName = "Global Scope"
	}

	envelope := map[string]any{
		"active_thread":  activeThread,
		"threads":        threads,
		"sessions":       statsMap,
		"alerts":         alerts,
		"cost_24h":       costBuckets,
		"ideas":          ideas,
		"ideas_by_mode":  webGroupIdeasByMode(ideas, tagKey),
		"retrospectives": retros,
		"panes":          panes,
		"summary": map[string]any{
			"sessions_total": totalSessions,
			"ideas_total":    len(ideas),
			"alerts_24h":     len(alerts),
			"project_name":   projName,
			"version":        ver,
		},
	}
	for name, pane := range panes {
		if !webDashReservedKeys[name] {
			envelope[name] = pane
		}
	}
	writeJSONRedacted(w, http.StatusOK, envelope)
}

func (s *webServer) handleProviders(w http.ResponseWriter, r *http.Request) {
	s.provCache.mu.Lock()
	if s.provCache.cached == nil || time.Since(s.provCache.cachedAt) >= webProviderCacheTTL {
		dets := s.app.Registry.DetectAll(r.Context())
		rows := make([]map[string]any, 0, len(dets))
		for _, name := range s.app.Registry.Names() {
			d := dets[name]
			caps := make([]string, 0, len(d.Capabilities))
			for _, c := range d.Capabilities {
				caps = append(caps, string(c))
			}
			row := map[string]any{
				"name":         name,
				"available":    d.Available,
				"version":      d.Version,
				"binary_path":  d.BinaryPath,
				"capabilities": caps,
				"notes":        d.Notes,
			}
			if d.Err != nil {
				row["error"] = d.Err.Error()
			}
			rows = append(rows, row)
		}
		s.provCache.cached = rows
		s.provCache.cachedAt = time.Now()
	}
	out := s.provCache.cached
	s.provCache.mu.Unlock()
	writeJSONRedacted(w, http.StatusOK, out)
}

func (s *webServer) handleSessions(w http.ResponseWriter, r *http.Request) {
	rows, err := buildWebSessionRows(s.app.Store, 50)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSONRedacted(w, http.StatusOK, rows)
}

func (s *webServer) handleWaterfall(w http.ResponseWriter, r *http.Request) {
	sessionParam := strings.TrimSpace(r.URL.Query().Get("session"))
	if sessionParam == "" {
		writeJSONError(w, http.StatusBadRequest, "missing session query parameter")
		return
	}
	resolvedID, err := s.app.Store.ResolveSessionID(sessionParam)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	wf, err := buildSessionWaterfall(s.app.Store, resolvedID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSONRedacted(w, http.StatusOK, wf)
}

// ---------------------------------------------------------------------------
// Live Director Steer (POST /api/sessions/steer)

func (s *webServer) handleSessionSteer(w http.ResponseWriter, r *http.Request) {
	if !isSameOriginLocalRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	var req struct {
		SessionID      string `json:"session_id"`
		Note           string `json:"note"`
		PauseAfterWave bool   `json:"pause_after_wave"`
	}
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		writeDecodeJSONError(w, err)
		return
	}
	sessionParam := strings.TrimSpace(req.SessionID)
	if !isSafeHITLID(sessionParam) {
		writeJSONError(w, http.StatusBadRequest, "invalid session_id")
		return
	}
	note := strings.TrimSpace(req.Note)
	if note == "" && !req.PauseAfterWave {
		writeJSONError(w, http.StatusBadRequest, "note or pause_after_wave is required")
		return
	}
	resolvedID, err := s.app.Store.ResolveSessionID(sessionParam)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	wb := whiteboard.New(s.app.Store.DB)
	if note != "" {
		if err := engine.PostLiveSteerNote(wb, resolvedID, note); err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if req.PauseAfterWave {
		if err := engine.RequestPauseAfterWave(wb, resolvedID); err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	s.hub.broadcastSteer(resolvedID, note, req.PauseAfterWave)
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"ok":               true,
		"session_id":       resolvedID,
		"note_recorded":    note != "",
		"pause_after_wave": req.PauseAfterWave,
	})
}

// ---------------------------------------------------------------------------
// Counterfactual DAG Session Fork (POST /api/sessions/fork)

type sessionForkMeta struct {
	ResultRef    string       `json:"result_ref"`
	Needs        []string     `json:"needs"`
	FilesTouched []string     `json:"files_touched"`
	Gate         *engine.Gate `json:"gate"`
	Isolation    string       `json:"isolation"`
	TimeoutNS    int64        `json:"timeout_ns"`
}

type sessionForkPlan struct {
	ParentSession     store.Session
	ThroughSpecID     string
	MatchedSubtaskID  string
	EffectiveGoal     string
	GoalChanged       bool
	PriorOutcomes     []engine.SubtaskOutcome
	PreservedItems    []map[string]any
	PreservedIDs      []string
	PreservedSubtasks []store.Subtask
	RerunItems        []map[string]any
	RerunSubtasks     []store.Subtask
	RerunSpecs        []engine.SubtaskSpec
	WasDAG            bool
}

func isCompletedSubtaskStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed", "ok", "done":
		return true
	default:
		return false
	}
}

func planSessionFork(st *store.Store, blobs *store.Blobs, resolvedID, throughSpecID, goalOverride string) (sessionForkPlan, int, error) {
	var out sessionForkPlan
	sess, err := st.GetSession(resolvedID)
	if err != nil {
		return out, http.StatusNotFound, err
	}
	subs, err := st.SubtaskListBySession(resolvedID, 0, 0)
	if err != nil {
		return out, http.StatusInternalServerError, err
	}

	throughSpecID = strings.TrimSpace(throughSpecID)
	out.ParentSession = sess
	out.ThroughSpecID = throughSpecID

	specIDs := make([]string, len(subs))
	metas := make([]sessionForkMeta, len(subs))
	bySpec := make(map[string]int, len(subs))
	for i, sub := range subs {
		sid := firstNonEmptyStr(sub.SpecID, fmt.Sprintf("s%d", sub.Ord+1))
		specIDs[i] = sid
		bySpec[sid] = i
		if strings.TrimSpace(sub.MetaJSON) != "" {
			_ = json.Unmarshal([]byte(sub.MetaJSON), &metas[i])
		}
		if len(metas[i].Needs) > 0 || metas[i].Gate != nil {
			out.WasDAG = true
		}
	}

	// Enrich missing `needs` edges from persisted `plan_proposed` events so
	// sessions whose MetaJSON omitted `needs` still get exact transitive closure.
	if events, evErr := st.ListEvents(resolvedID, 0, 0); evErr == nil {
		for _, ev := range events {
			if ev.Kind != string(trajectory.PlanProposed) {
				continue
			}
			var p struct {
				Subtasks []struct {
					ID    string   `json:"id"`
					Needs []string `json:"needs"`
				} `json:"subtasks"`
			}
			if json.Unmarshal(ev.Payload, &p) == nil {
				for _, ps := range p.Subtasks {
					if idx, ok := bySpec[strings.TrimSpace(ps.ID)]; ok && len(metas[idx].Needs) == 0 && len(ps.Needs) > 0 {
						metas[idx].Needs = append([]string(nil), ps.Needs...)
						out.WasDAG = true
					}
				}
			}
		}
	}

	preservedSet := make(map[string]bool, len(subs))
	if throughSpecID != "" {
		targetIdx, ok := bySpec[throughSpecID]
		if !ok {
			for i, sub := range subs {
				if sub.ID == throughSpecID || (len(throughSpecID) >= 6 && strings.HasPrefix(sub.ID, throughSpecID)) {
					targetIdx = i
					throughSpecID = specIDs[i]
					out.ThroughSpecID = throughSpecID
					ok = true
					break
				}
			}
		}
		if !ok {
			return out, http.StatusNotFound, fmt.Errorf("subtask %q not found in session %s", throughSpecID, resolvedID)
		}
		out.MatchedSubtaskID = subs[targetIdx].ID

		// Collect transitive `needs` ancestors of throughSpecID so out-of-ord
		// upstream dependencies are always included in the preserved closure.
		ancestors := map[string]bool{specIDs[targetIdx]: true}
		queue := []string{specIDs[targetIdx]}
		for len(queue) > 0 {
			curr := queue[0]
			queue = queue[1:]
			if idx, exists := bySpec[curr]; exists {
				for _, dep := range metas[idx].Needs {
					if !ancestors[dep] {
						ancestors[dep] = true
						queue = append(queue, dep)
					}
				}
			}
		}

		targetOrd := subs[targetIdx].Ord
		for i, sub := range subs {
			if !isCompletedSubtaskStatus(sub.Status) {
				continue
			}
			if sub.Ord <= targetOrd || ancestors[specIDs[i]] {
				preservedSet[specIDs[i]] = true
			}
		}
	} else {
		for i, sub := range subs {
			if isCompletedSubtaskStatus(sub.Status) {
				preservedSet[specIDs[i]] = true
			}
		}
	}

	// Ensure dependency closure: any node depending on an unpreserved node
	// cannot be preserved and must re-run.
	for changed := true; changed; {
		changed = false
		for i := range subs {
			sid := specIDs[i]
			if !preservedSet[sid] {
				continue
			}
			for _, dep := range metas[i].Needs {
				if _, known := bySpec[dep]; known && !preservedSet[dep] {
					delete(preservedSet, sid)
					changed = true
					break
				}
			}
		}
	}

	out.PriorOutcomes = make([]engine.SubtaskOutcome, 0, len(preservedSet))
	out.PreservedItems = make([]map[string]any, 0, len(preservedSet))
	out.PreservedIDs = make([]string, 0, len(preservedSet))
	out.PreservedSubtasks = make([]store.Subtask, 0, len(preservedSet))
	out.RerunItems = make([]map[string]any, 0, len(subs)-len(preservedSet))
	out.RerunSubtasks = make([]store.Subtask, 0, len(subs)-len(preservedSet))

	for i, sub := range subs {
		sid := specIDs[i]
		if !preservedSet[sid] {
			out.RerunSubtasks = append(out.RerunSubtasks, sub)
			var activeNeeds, priorNeeds []string
			for _, dep := range metas[i].Needs {
				if preservedSet[dep] {
					priorNeeds = append(priorNeeds, dep)
				} else if _, known := bySpec[dep]; known {
					activeNeeds = append(activeNeeds, dep)
				}
			}
			item := map[string]any{
				"id":         sub.ID,
				"spec_id":    sid,
				"subtask_id": sub.ID,
				"title":      sub.Title,
				"worker":     sub.Worker,
				"status":     sub.Status,
			}
			if len(activeNeeds) > 0 {
				item["needs"] = activeNeeds
			}
			if len(priorNeeds) > 0 {
				item["prior_needs"] = priorNeeds
			}
			out.RerunItems = append(out.RerunItems, item)
			continue
		}
		resText := sub.ResultText
		if metas[i].ResultRef != "" && blobs != nil {
			var buf bytes.Buffer
			if berr := blobs.Get(metas[i].ResultRef, &buf); berr == nil && buf.Len() > 0 {
				resText = buf.String()
			}
		}
		out.PriorOutcomes = append(out.PriorOutcomes, engine.SubtaskOutcome{
			ID:     sid,
			Title:  sub.Title,
			Worker: sub.Worker,
			Result: resText,
		})
		out.PreservedItems = append(out.PreservedItems, map[string]any{
			"id":         sub.ID,
			"spec_id":    sid,
			"subtask_id": sub.ID,
			"title":      sub.Title,
			"worker":     sub.Worker,
			"result":     resText,
		})
		out.PreservedIDs = append(out.PreservedIDs, sid)
		out.PreservedSubtasks = append(out.PreservedSubtasks, sub)
	}

	trimmedGoal := strings.TrimSpace(goalOverride)
	out.EffectiveGoal = firstNonEmptyStr(trimmedGoal, sess.Goal)
	out.GoalChanged = trimmedGoal != "" && trimmedGoal != sess.Goal

	// When keeping the original goal and remaining subtasks exist with stored
	// prompt blobs, re-execute those exact remaining DAG nodes directly.
	if !out.GoalChanged && blobs != nil {
		var rerun []engine.SubtaskSpec
		rerunSet := map[string]bool{}
		allPromptsOK := true
		for i, sub := range subs {
			sid := specIDs[i]
			if preservedSet[sid] {
				continue
			}
			if strings.TrimSpace(sub.PromptRef) == "" {
				allPromptsOK = false
				break
			}
			var pbuf bytes.Buffer
			if perr := blobs.Get(sub.PromptRef, &pbuf); perr != nil || strings.TrimSpace(pbuf.String()) == "" {
				allPromptsOK = false
				break
			}
			spec := engine.SubtaskSpec{
				ID:           sid,
				Title:        sub.Title,
				Prompt:       pbuf.String(),
				Worker:       sub.Worker,
				FilesTouched: metas[i].FilesTouched,
				Gate:         metas[i].Gate,
				Isolation:    metas[i].Isolation,
				Needs:        metas[i].Needs,
			}
			if metas[i].TimeoutNS > 0 {
				spec.Timeout = time.Duration(metas[i].TimeoutNS)
			}
			rerunSet[sid] = true
			rerun = append(rerun, spec)
		}
		if allPromptsOK && len(rerun) > 0 {
			for i := range rerun {
				if len(rerun[i].Needs) == 0 {
					continue
				}
				var activeNeeds, priorNeeds []string
				for _, dep := range rerun[i].Needs {
					switch {
					case rerunSet[dep]:
						activeNeeds = append(activeNeeds, dep)
					case preservedSet[dep]:
						priorNeeds = append(priorNeeds, dep)
					}
				}
				rerun[i].Needs = activeNeeds
				rerun[i].PriorNeeds = priorNeeds
			}
			out.RerunSpecs = rerun
		}
	}

	return out, http.StatusOK, nil
}

func forkApprovePlanHook(preservedIDs []string) func(context.Context, engine.Plan) (engine.Plan, error) {
	preservedSet := make(map[string]bool, len(preservedIDs))
	for _, id := range preservedIDs {
		preservedSet[id] = true
	}
	return func(_ context.Context, p engine.Plan) (engine.Plan, error) {
		rename := map[string]string{}
		for i := range p.Subtasks {
			id := p.Subtasks[i].ID
			if preservedSet[id] {
				newID := "fork-" + id
				rename[id] = newID
				p.Subtasks[i].ID = newID
			}
		}
		planSet := make(map[string]bool, len(p.Subtasks))
		for _, s := range p.Subtasks {
			planSet[s.ID] = true
		}
		for i := range p.Subtasks {
			var activeNeeds, priorNeeds []string
			priorNeeds = append(priorNeeds, p.Subtasks[i].PriorNeeds...)
			for _, dep := range p.Subtasks[i].Needs {
				if mapped, ok := rename[dep]; ok && planSet[mapped] {
					activeNeeds = append(activeNeeds, mapped)
				} else if planSet[dep] {
					activeNeeds = append(activeNeeds, dep)
				} else if preservedSet[dep] {
					priorNeeds = append(priorNeeds, dep)
				}
			}
			if len(activeNeeds) == 0 && len(priorNeeds) == 0 {
				priorNeeds = append(priorNeeds, preservedIDs...)
			}
			p.Subtasks[i].Needs = activeNeeds
			p.Subtasks[i].PriorNeeds = priorNeeds
		}
		return p, nil
	}
}

func (s *webServer) handleFork(w http.ResponseWriter, r *http.Request) {
	if !isSameOriginLocalRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	var req struct {
		SessionID     string `json:"session_id"`
		SubtaskID     string `json:"subtask_id"`
		ThroughSpecID string `json:"through_spec_id"`
		Goal          string `json:"goal"`
		Worker        string `json:"worker"`
		Mode          string `json:"mode"`
		Execute       bool   `json:"execute"`
		DryRun        bool   `json:"dry_run"`
	}
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		writeDecodeJSONError(w, err)
		return
	}
	throughTarget := strings.TrimSpace(req.ThroughSpecID)
	if throughTarget == "" {
		throughTarget = strings.TrimSpace(req.SubtaskID)
	}
	if !isSafeHITLID(req.SessionID) || (throughTarget != "" && !isSafeHITLID(throughTarget)) {
		writeJSONError(w, http.StatusBadRequest, "invalid session_id or subtask_id")
		return
	}
	srcID, err := s.app.Store.ResolveSessionID(strings.TrimSpace(req.SessionID))
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}

	forkPlan, statusCode, ferr := planSessionFork(s.app.Store, s.app.Blobs, srcID, throughTarget, req.Goal)
	if ferr != nil {
		writeJSONError(w, statusCode, ferr.Error())
		return
	}
	srcSess := forkPlan.ParentSession

	if req.DryRun {
		previewWorker := strings.TrimSpace(req.Worker)
		if previewWorker == "" || previewWorker == "auto" {
			previewWorker = firstNonEmptyStr(srcSess.Worker, "auto")
		}
		writeJSONRedacted(w, http.StatusOK, map[string]any{
			"ok":                 true,
			"dry_run":            true,
			"parent_session_id":  srcID,
			"forked_from":        srcID,
			"through_spec_id":    forkPlan.ThroughSpecID,
			"subtask_id":         forkPlan.MatchedSubtaskID,
			"preserved_subtasks": forkPlan.PreservedItems,
			"rerun_subtasks":     forkPlan.RerunItems,
			"recovered_subtasks": len(forkPlan.PriorOutcomes),
			"rerun_goal":         forkPlan.EffectiveGoal,
			"worker":             previewWorker,
			"was_dag":            forkPlan.WasDAG,
		})
		return
	}

	// Resolve explicit mode (400 if unknown) or inherit parent session mode.
	var selectedMode *profile.MissionProfile
	if explicitMode := strings.TrimSpace(req.Mode); explicitMode != "" && explicitMode != "none" {
		profiles, _ := profile.LoadAll(s.app.GlobalHome, s.app.ProjectRoot)
		mp, merr := profile.Find(profiles, explicitMode)
		if merr != nil || mp == nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("unknown mode %q", explicitMode))
			return
		}
		selectedMode = mp
	} else if inheritedMode := strings.TrimSpace(srcSess.ModeName); inheritedMode != "" && inheritedMode != "none" {
		if profiles, _ := profile.LoadAll(s.app.GlobalHome, s.app.ProjectRoot); len(profiles) > 0 {
			if mp, merr := profile.Find(profiles, inheritedMode); merr == nil && mp != nil {
				selectedMode = mp
			}
		}
	}
	effMode := srcSess.ModeName
	if selectedMode != nil {
		effMode = selectedMode.Name
	}

	workdir := webWorkdir(s.app)

	// When execute=true, dispatch via Supervisor.Run with DAG fork preservation,
	// full orchestration preamble (ApplyProfile -> MCP -> HITL -> ToolGate ->
	// Sentinel -> Vibe), synchronous session_id capture, active-run registry
	// registration, and Surface: principal.SurfaceWeb.
	if req.Execute {
		if s.app.Registry == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "no agent providers detected — run 'uta setup' or 'uta demo'")
			return
		}
		dets := s.app.Registry.DetectAll(r.Context())
		avail := availableProviders(s.app.Registry.Names(), dets)
		if len(avail) == 0 {
			writeJSONError(w, http.StatusServiceUnavailable, "no agent providers detected — run 'uta setup' or 'uta demo'")
			return
		}
		execWorker := strings.TrimSpace(req.Worker)
		if execWorker == "" || execWorker == "auto" {
			if srcSess.Worker != "" && containsString(avail, srcSess.Worker) {
				execWorker = srcSess.Worker
			} else {
				execWorker = defaultWorker(avail)
			}
		} else if !containsString(avail, execWorker) {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("provider %q is not available", execWorker))
			return
		}

		if !s.activeRuns.acquireSlot() {
			writeJSONError(w, http.StatusTooManyRequests, "maximum concurrent web runs reached; cancel or wait for an active run to finish")
			return
		}

		bus := trajectory.NewBus()
		rec := trajectory.NewRecorder(s.app.Store)
		var memStore *memory.Store
		var wbStore *whiteboard.Store
		if s.app.Store.DB != nil {
			memStore = memory.NewFromEnv(s.app.Store.DB)
			wbStore = whiteboard.New(s.app.Store.DB)
		}
		usage := s.app.Usage
		if usage == nil && s.app.GlobalHome != "" {
			usage = loadUsageGuard(s.app.GlobalHome, s.errOut)
		}
		sup := engine.New(engine.Deps{
			Store:      s.app.Store,
			Blobs:      s.app.Blobs,
			Recorder:   rec,
			Bus:        bus,
			Registry:   s.app.Registry,
			Memory:     memStore,
			Whiteboard: wbStore,
			Usage:      usage,
		})

		strategy := ""
		if forkPlan.WasDAG || len(forkPlan.PriorOutcomes) > 0 {
			strategy = "dag"
		}
		runCtx, cancelRun := context.WithCancel(s.opts.ctx)
		runReq := engine.RunRequest{
			Goal:               forkPlan.EffectiveGoal,
			WorkerName:         execWorker,
			ModeName:           effMode,
			Surface:            principal.SurfaceWeb,
			Strategy:           strategy,
			PreSetSubtasks:     forkPlan.RerunSpecs,
			PriorOutcomes:      forkPlan.PriorOutcomes,
			ResumedFromSession: srcID,
			Workdir:            workdir,
			Env:                s.app.ProjectSubtaskEnv(),
			HITL:               &hitl.Gate{StateDir: s.app.StateDir, ForceAsync: true, Stderr: io.Discard},
		}
		if len(forkPlan.RerunSpecs) == 0 && len(forkPlan.PreservedIDs) > 0 {
			runReq.ApprovePlan = forkApprovePlanHook(forkPlan.PreservedIDs)
		}

		preamble, perr := applyOrchestrationPreamble(runCtx, orchestrationPreambleConfig{
			App:           s.app,
			Bus:           bus,
			Recorder:      rec,
			Cancel:        cancelRun,
			Workdir:       workdir,
			Mode:          selectedMode,
			ModePreloaded: true,
			HITL:          runReq.HITL,
			ErrOut:        s.errOut,
		}, forRunRequest(&runReq))
		if perr != nil {
			cancelRun()
			bus.Shutdown()
			s.activeRuns.releaseSlot()
			writeJSONError(w, http.StatusInternalServerError, "orchestration setup failed: "+perr.Error())
			return
		}

		subCh := bus.Subscribe(64)
		sessionIDCh := make(chan string, 1)
		earlyErrCh := make(chan error, 1)
		var (
			sidOnce   sync.Once
			stateMu   sync.Mutex
			startedAt = time.Now().UTC()
			forkRunID string
			finished  bool
		)
		sendSID := func(id string) {
			if id == "" {
				return
			}
			sidOnce.Do(func() {
				stateMu.Lock()
				forkRunID = id
				stillRunning := !finished
				stateMu.Unlock()
				if stillRunning {
					s.activeRuns.register(&webActiveRun{
						SessionID: id,
						Goal:      forkPlan.EffectiveGoal,
						Worker:    execWorker,
						Mode:      effMode,
						StartedAt: startedAt,
						cancel:    cancelRun,
					})
				}
				sessionIDCh <- id
			})
		}
		go func() {
			for ev := range subCh {
				if ev.SessionID != "" {
					sendSID(ev.SessionID)
				}
				s.hub.notify()
			}
		}()
		go func() {
			defer func() {
				stateMu.Lock()
				finished = true
				sid := forkRunID
				stateMu.Unlock()
				if sid != "" {
					s.activeRuns.unregister(sid)
				}
				preamble.Close()
				cancelRun()
				bus.Shutdown()
				s.activeRuns.releaseSlot()
				s.hub.notify()
			}()
			res, rerr := sup.Run(runCtx, runReq)
			if res.SessionID != "" {
				sendSID(res.SessionID)
			} else if rerr != nil {
				select {
				case earlyErrCh <- rerr:
				default:
				}
			}
		}()

		var createdID string
		select {
		case createdID = <-sessionIDCh:
		case rerr := <-earlyErrCh:
			writeJSONError(w, http.StatusInternalServerError, "fork dispatch failed: "+rerr.Error())
			return
		case <-time.After(webRunStartTimeout):
			cancelRun()
			writeJSONError(w, http.StatusServiceUnavailable, "timed out waiting for forked run session to start")
			return
		}

		resumeCmd := ""
		if createdID != "" {
			resumeCmd = "uta run --resume-session " + shortID(createdID)
		}
		writeJSONRedacted(w, http.StatusOK, map[string]any{
			"ok":                 true,
			"accepted":           true,
			"session_id":         createdID,
			"parent_session_id":  srcID,
			"forked_from":        srcID,
			"through_spec_id":    forkPlan.ThroughSpecID,
			"subtask_id":         forkPlan.MatchedSubtaskID,
			"preserved_subtasks": forkPlan.PreservedItems,
			"rerun_subtasks":     forkPlan.RerunItems,
			"recovered_subtasks": len(forkPlan.PriorOutcomes),
			"rerun_goal":         forkPlan.EffectiveGoal,
			"worker":             execWorker,
			"status":             "dispatched",
			"resume_cmd":         resumeCmd,
		})
		return
	}

	// Create a deterministic, hash-chained forked session in SQLite ready
	// for inspection or `uta run --resume-session <id>`.
	forkGoal := strings.TrimSpace(req.Goal)
	if forkGoal == "" {
		forkGoal = "Fork of " + shortID(srcID) + ": " + srcSess.Goal
	}
	worker := strings.TrimSpace(req.Worker)
	if worker == "" || worker == "auto" {
		worker = firstNonEmptyStr(srcSess.Worker, "uta")
	}

	forkID := uuid.NewString()
	metaBytes, _ := json.Marshal(map[string]any{
		"forked_from":          srcID,
		"forked_subtask":       forkPlan.MatchedSubtaskID,
		"through_spec_id":      forkPlan.ThroughSpecID,
		"resumed_from_session": srcID,
	})
	if err := s.app.Store.CreateSession(store.Session{
		ID:        forkID,
		Goal:      forkGoal,
		Worker:    worker,
		Planner:   srcSess.Planner,
		Status:    "pending",
		CreatedAt: time.Now(),
		MetaJSON:  string(metaBytes),
		ModeName:  effMode,
		Surface:   principal.SurfaceWeb,
	}); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	rec := trajectory.NewRecorder(s.app.Store)
	goalPayload, _ := json.Marshal(map[string]any{
		"goal":            forkGoal,
		"worker":          worker,
		"forked_from":     srcID,
		"forked_subtask":  forkPlan.MatchedSubtaskID,
		"through_spec_id": forkPlan.ThroughSpecID,
	})
	rec.PersistSync(trajectory.Event{
		SessionID: forkID,
		Seq:       rec.AllocSeq(forkID),
		Ts:        time.Now(),
		Kind:      trajectory.GoalReceived,
		Payload:   goalPayload,
	})

	for i, sub := range forkPlan.PreservedSubtasks {
		newSubID := uuid.NewString()
		now := time.Now()
		resText := sub.ResultText
		if i < len(forkPlan.PriorOutcomes) && forkPlan.PriorOutcomes[i].Result != "" {
			resText = forkPlan.PriorOutcomes[i].Result
		}
		_ = s.app.Store.CreateSubtask(store.Subtask{
			ID:        newSubID,
			SessionID: forkID,
			Ord:       i,
			SpecID:    firstNonEmptyStr(sub.SpecID, fmt.Sprintf("s%d", i+1)),
			Title:     sub.Title,
			PromptRef: sub.PromptRef,
			Worker:    sub.Worker,
			Status:    "completed",
			MetaJSON:  sub.MetaJSON,
		})
		_ = s.app.Store.UpdateSubtask(store.Subtask{
			ID:                newSubID,
			ProviderSessionID: sub.ProviderSessionID,
			Status:            "completed",
			StartedAt:         sub.StartedAt,
			CompletedAt:       &now,
			ResultText:        resText,
			RawOutputRef:      sub.RawOutputRef,
			MetaJSON:          sub.MetaJSON,
		})
	}

	if !forkPlan.GoalChanged && len(forkPlan.RerunSubtasks) > 0 {
		for j, sub := range forkPlan.RerunSubtasks {
			_ = s.app.Store.CreateSubtask(store.Subtask{
				ID:        uuid.NewString(),
				SessionID: forkID,
				Ord:       len(forkPlan.PreservedSubtasks) + j,
				SpecID:    firstNonEmptyStr(sub.SpecID, fmt.Sprintf("fork-%d", len(forkPlan.PreservedSubtasks)+j+1)),
				Title:     sub.Title,
				PromptRef: sub.PromptRef,
				Worker:    firstNonEmptyStr(sub.Worker, worker),
				Status:    "pending",
				MetaJSON:  sub.MetaJSON,
			})
		}
	} else {
		promptRef := ""
		if s.app.Blobs != nil {
			promptRef, _ = s.app.Blobs.Put([]byte(forkGoal), "txt")
		}
		_ = s.app.Store.CreateSubtask(store.Subtask{
			ID:        uuid.NewString(),
			SessionID: forkID,
			Ord:       len(forkPlan.PreservedSubtasks),
			SpecID:    fmt.Sprintf("fork-%d", len(forkPlan.PreservedSubtasks)+1),
			Title:     "forked follow-up",
			PromptRef: promptRef,
			Worker:    worker,
			Status:    "pending",
		})
	}

	s.hub.notify()
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"ok":                 true,
		"session_id":         forkID,
		"parent_session_id":  srcID,
		"forked_from":        srcID,
		"through_spec_id":    forkPlan.ThroughSpecID,
		"subtask_id":         forkPlan.MatchedSubtaskID,
		"preserved_subtasks": forkPlan.PreservedItems,
		"rerun_subtasks":     forkPlan.RerunItems,
		"recovered_subtasks": len(forkPlan.PriorOutcomes),
		"rerun_goal":         forkGoal,
		"worker":             worker,
		"status":             "pending",
		"resume_cmd":         "uta run --resume-session " + shortID(forkID),
	})
}

func (s *webServer) handleEventsStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	var filterSession string
	if rawSess := strings.TrimSpace(r.URL.Query().Get("session")); rawSess != "" {
		resolved, err := s.app.Store.ResolveSessionID(rawSess)
		if err != nil {
			writeJSONError(w, http.StatusNotFound, err.Error())
			return
		}
		filterSession = resolved
	}

	var lastID int64
	if afterStr := strings.TrimSpace(r.URL.Query().Get("after_id")); afterStr != "" {
		if n, err := strconv.ParseInt(afterStr, 10, 64); err == nil && n >= 0 {
			lastID = n
		}
	} else if hdrID := strings.TrimSpace(r.Header.Get("Last-Event-ID")); hdrID != "" {
		if n, err := strconv.ParseInt(hdrID, 10, 64); err == nil && n >= 0 {
			lastID = n
		}
	} else {
		_ = s.app.Store.DB.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM trajectory_events`).Scan(&lastID)
	}

	wakeCh, ok := s.hub.trySubscribe()
	if !ok {
		writeJSONError(w, http.StatusTooManyRequests, "too many concurrent SSE clients")
		return
	}
	defer s.hub.unsubscribe(wakeCh)
	steerCh := s.hub.subscribeSteer()
	defer s.hub.unsubscribeSteer(steerCh)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	rows, _ := buildWebSessionRowsCached(s.app.Store, 20, s.ledgerCache)
	totalSessions := countTotalSessions(s.app.Store)
	pending, _ := listPendingNonNil(s.app.StateDir)
	lastHITLDigest := hitlPendingDigest(pending)

	snapJSON := strings.ReplaceAll(redactedJSONDump(map[string]any{
		"sessions":       rows,
		"sessions_count": len(rows),
		"sessions_total": totalSessions,
	}), "\n", "")
	hitlJSON := strings.ReplaceAll(redactedJSONDump(map[string]any{
		"pending_count": len(pending),
		"pending":       pending,
	}), "\n", "")
	_, _ = fmt.Fprintf(w, ": connected\nevent: snapshot\ndata: %s\n\nevent: hitl_updated\ndata: %s\n\n", snapJSON, hitlJSON)
	flusher.Flush()

	pollTicker := time.NewTicker(webSSEFallbackPollInterval)
	defer pollTicker.Stop()
	keepaliveTicker := time.NewTicker(15 * time.Second)
	defer keepaliveTicker.Stop()

	lastDigest := sessionDigest(rows)
	lastTotal := totalSessions

	flushDelta := func() bool {
		evs, newMax, err := queryEventsAfter(s.app.Store, lastID, filterSession, 100)
		if err == nil && len(evs) > 0 {
			lastID = newMax
			for _, ev := range evs {
				line := strings.ReplaceAll(redactedJSONDump(map[string]any{
					"id":         ev.ID,
					"session_id": ev.SessionID,
					"subtask_id": ev.SubtaskID,
					"seq":        ev.Seq,
					"ts":         ev.Ts,
					"kind":       ev.Kind,
					"payload":    ev.Payload,
				}), "\n", "")
				if _, werr := fmt.Fprintf(w, "id: %d\nevent: trajectory\ndata: %s\n\n", ev.ID, line); werr != nil {
					return false
				}
			}
			flusher.Flush()
		}
		curRows, serr := buildWebSessionRowsCached(s.app.Store, 20, s.ledgerCache)
		curTotal := countTotalSessions(s.app.Store)
		if serr == nil {
			dig := sessionDigest(curRows)
			if dig != lastDigest || curTotal != lastTotal {
				lastDigest = dig
				lastTotal = curTotal
				upd := strings.ReplaceAll(redactedJSONDump(map[string]any{
					"sessions":       curRows,
					"sessions_count": len(curRows),
					"sessions_total": curTotal,
				}), "\n", "")
				if _, werr := fmt.Fprintf(w, "event: sessions_updated\ndata: %s\n\n", upd); werr != nil {
					return false
				}
				flusher.Flush()
			}
		}
		if curPending, perr := listPendingNonNil(s.app.StateDir); perr == nil {
			hdig := hitlPendingDigest(curPending)
			if hdig != lastHITLDigest {
				lastHITLDigest = hdig
				hupd := strings.ReplaceAll(redactedJSONDump(map[string]any{
					"pending_count": len(curPending),
					"pending":       curPending,
				}), "\n", "")
				if _, werr := fmt.Fprintf(w, "event: hitl_updated\ndata: %s\n\n", hupd); werr != nil {
					return false
				}
				flusher.Flush()
			}
		}
		return true
	}

	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.opts.ctx.Done():
			return
		case sev := <-steerCh:
			if filterSession != "" && sev.SessionID != filterSession {
				continue
			}
			line := strings.ReplaceAll(redactedJSONDump(map[string]any{
				"session_id": sev.SessionID,
				"ts":         sev.Ts,
				"kind":       string(trajectory.SubtaskStdout),
				"payload": map[string]any{
					"type":             "operator_steer",
					"note":             sev.Note,
					"pause_after_wave": sev.PauseAfterWave,
				},
			}), "\n", "")
			if _, werr := fmt.Fprintf(w, "event: trajectory\ndata: %s\n\n", line); werr != nil {
				return
			}
			flusher.Flush()
		case <-wakeCh:
			if !flushDelta() {
				return
			}
		case <-pollTicker.C:
			if !flushDelta() {
				return
			}
		case <-keepaliveTicker.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *webServer) handleHITLPending(w http.ResponseWriter, r *http.Request) {
	pending, err := listPendingNonNil(s.app.StateDir)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSONRedacted(w, http.StatusOK, pending)
}

func (s *webServer) handleHITLAction(w http.ResponseWriter, r *http.Request) {
	if !isSameOriginLocalRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	var req struct {
		SessionID string `json:"session_id"`
		ActionID  string `json:"action_id"`
		Deny      bool   `json:"deny"`
		Decision  string `json:"decision"`
		Reason    string `json:"reason"`
		Option    string `json:"option"`
	}
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		writeDecodeJSONError(w, err)
		return
	}
	isDeny := req.Deny
	if dec := strings.ToLower(strings.TrimSpace(req.Decision)); dec != "" {
		switch dec {
		case "deny", "denied", "reject", "rejected":
			isDeny = true
		case "approve", "approved", "accept", "accepted":
			isDeny = false
		default:
			writeJSONError(w, http.StatusBadRequest, "invalid decision (want approve or deny)")
			return
		}
	}
	if !isSafeHITLID(req.SessionID) || !isSafeHITLID(req.ActionID) {
		writeJSONError(w, http.StatusBadRequest, "invalid session_id or action_id")
		return
	}
	pendingList, err := listPendingNonNil(s.app.StateDir)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var matched *hitl.Pending
	for _, p := range pendingList {
		if p != nil && p.SessionID == req.SessionID && p.ActionID == req.ActionID {
			matched = p
			break
		}
	}
	if matched == nil {
		writeJSONError(w, http.StatusNotFound, "pending HITL action not found")
		return
	}

	sessionDir := hitl.SessionDir(s.app.StateDir, req.SessionID)
	chosenOption := ""
	actionLabel := "approved"
	if isDeny {
		actionLabel = "denied"
		reason := strings.TrimSpace(req.Reason)
		if reason == "" {
			reason = "denied via web portal"
		}
		if err := hitl.WriteDenial(sessionDir, req.ActionID, reason); err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
	} else {
		if len(matched.Options) > 0 {
			opt, ok := matchHITLOption(req.Option, matched.Options)
			if !ok {
				writeJSONError(w, http.StatusBadRequest, "option must match one of the pending choices")
				return
			}
			chosenOption = opt
		} else {
			chosenOption = strings.TrimSpace(req.Option)
		}
		if chosenOption != "" {
			if err := hitl.WriteApprovalChoice(sessionDir, req.ActionID, chosenOption); err != nil {
				writeJSONError(w, http.StatusInternalServerError, err.Error())
				return
			}
		} else {
			if err := hitl.WriteApproval(sessionDir, req.ActionID); err != nil {
				writeJSONError(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
	}
	s.hub.notify()
	resp := map[string]any{
		"ok":         true,
		"session_id": req.SessionID,
		"action_id":  req.ActionID,
		"action":     actionLabel,
	}
	if chosenOption != "" {
		resp["option"] = chosenOption
	}
	writeJSONRedacted(w, http.StatusOK, resp)
}

func (s *webServer) handleReplay(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimSpace(r.URL.Query().Get("session"))
	if sessionID == "" {
		writeJSONError(w, http.StatusBadRequest, "missing session query parameter")
		return
	}
	resolvedID, err := s.app.Store.ResolveSessionID(sessionID)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	events, err := s.app.Store.ListEvents(resolvedID, 0, 0)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if events == nil {
		events = []store.EventRow{}
	}
	writeJSONRedacted(w, http.StatusOK, events)
}

func (s *webServer) handleNebius(w http.ResponseWriter, r *http.Request) {
	rep := buildNebiusStatus(s.app.ProjectRoot, s.app.GlobalHome)
	writeJSONRedacted(w, http.StatusOK, rep)
}

func (s *webServer) handleSkills(w http.ResponseWriter, r *http.Request) {
	cat := skills.Discover(s.app.ProjectRoot, s.app.GlobalHome)
	writeJSONRedacted(w, http.StatusOK, cat)
}

func sessionDigest(rows []webSessionRow) string {
	var b strings.Builder
	for _, r := range rows {
		fmt.Fprintf(&b, "%s:%s:%s:%d;", r.ID, r.Status, r.LedgerStatus, r.LedgerEvents)
	}
	return b.String()
}
