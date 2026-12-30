package web

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultPairCodeTTL is the default lifetime of a single-use QR pairing code.
	DefaultPairCodeTTL = 5 * time.Minute
	// DefaultPairedTokenTTL is the default lifetime of an exchanged paired session token.
	DefaultPairedTokenTTL = 24 * time.Hour
	// MaxActivePairedTokens caps simultaneous active mobile/remote paired tokens.
	MaxActivePairedTokens = 32

	maxPendingPairInvites   = 64
	pairExchangeRateWindow  = time.Minute
	pairExchangeRateMax     = 10
	maxTrackedRateLimitIPs  = 1024
)

var (
	// ErrPairingDisabled is returned when pairing is not enabled on the server.
	ErrPairingDisabled = errors.New("pairing is disabled")
	// ErrInvalidPairCode is returned when a pairing code is missing, unknown, or already consumed.
	ErrInvalidPairCode = errors.New("invalid or already used pairing code")
	// ErrPairCodeExpired is returned when a pairing code has passed its TTL.
	ErrPairCodeExpired = errors.New("pairing code expired")
	// ErrMaxPairedTokens is returned when MaxActivePairedTokens are already active.
	ErrMaxPairedTokens = errors.New("maximum active paired tokens reached")
	// ErrQRPayloadEmpty is returned by EncodeQRMatrix for an empty payload.
	ErrQRPayloadEmpty = errors.New("QR payload is empty")
	// ErrQRPayloadTooLong is returned by EncodeQRMatrix when payload exceeds QR Version 6 capacity.
	ErrQRPayloadTooLong = errors.New("QR payload exceeds version 6 capacity (max 134 bytes)")
)

// PairInvite describes a short-lived single-use pairing code and scannable terminal QR.
type PairInvite struct {
	Code      string    `json:"code"`
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expires_at"`
	QR        string    `json:"qr,omitempty"`
}

// PairedTokenInfo is a redacted view of an active paired session token.
type PairedTokenInfo struct {
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

type pairInviteEntry struct {
	code      string
	createdAt time.Time
	expiresAt time.Time
}

type pairTokenEntry struct {
	id        string
	token     string
	createdAt time.Time
	expiresAt time.Time
}

// PairManager manages short-lived single-use QR pairing codes and bounded
// active paired bearer tokens accepted alongside UTA_WEB_TOKEN.
type PairManager struct {
	mu           sync.Mutex
	enabled      bool
	requireAuth  bool
	tokenTTL     time.Duration
	maxTokens    int
	now          func() time.Time
	invites      map[string]pairInviteEntry
	tokens       map[string]pairTokenEntry
	allowedHosts map[string]struct{}

	rateMu    sync.Mutex
	rateLimit int
	rateWin   time.Duration
	attempts  map[string][]time.Time
}

// NewPairManager creates an enabled PairManager with secure defaults (5m invite
// TTL, 24h paired token TTL, max 32 active paired tokens).
func NewPairManager() *PairManager {
	return &PairManager{
		enabled:      true,
		tokenTTL:     DefaultPairedTokenTTL,
		maxTokens:    MaxActivePairedTokens,
		now:          time.Now,
		invites:      make(map[string]pairInviteEntry),
		tokens:       make(map[string]pairTokenEntry),
		allowedHosts: make(map[string]struct{}),
		rateLimit:    pairExchangeRateMax,
		rateWin:      pairExchangeRateWindow,
		attempts:     make(map[string][]time.Time),
	}
}

// Enabled reports whether pairing is active on this PairManager.
func (m *PairManager) Enabled() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.enabled
}

// SetRequireAuth configures whether the server should enforce authentication
// even when UTA_WEB_TOKEN is empty (e.g. `uta serve --web --pair`).
func (m *PairManager) SetRequireAuth(require bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.requireAuth = require
	m.mu.Unlock()
}

// RequireAuth reports whether pairing requires bearer/paired-token auth.
func (m *PairManager) RequireAuth() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.requireAuth
}

// SetTokenTTL configures the lifetime of exchanged paired tokens.
func (m *PairManager) SetTokenTTL(ttl time.Duration) {
	if m == nil || ttl <= 0 {
		return
	}
	m.mu.Lock()
	m.tokenTTL = ttl
	m.mu.Unlock()
}

// CreatePairCode generates a single-use cryptographically random pairing code,
// registers the baseURL host (if valid) for mobile LAN/Tailscale pairing, and
// builds a scannable terminal QR code for the invite URL.
func (m *PairManager) CreatePairCode(baseURL string, ttl time.Duration) PairInvite {
	if m == nil {
		return PairInvite{}
	}
	if ttl <= 0 {
		ttl = DefaultPairCodeTTL
	}
	code := randomURLToken(16) // 128 bits entropy -> 22 base64url chars
	now := m.now().UTC()
	exp := now.Add(ttl)

	pairURL := buildPairURL(baseURL, code)
	hostKey := extractHostKey(baseURL)

	m.mu.Lock()
	m.pruneLocked(now)
	if len(m.invites) >= maxPendingPairInvites {
		m.evictOldestInviteLocked()
	}
	m.invites[code] = pairInviteEntry{
		code:      code,
		createdAt: now,
		expiresAt: exp,
	}
	if hostKey != "" {
		m.allowedHosts[hostKey] = struct{}{}
	}
	m.mu.Unlock()

	return PairInvite{
		Code:      code,
		URL:       pairURL,
		ExpiresAt: exp,
		QR:        RenderTerminalQR(pairURL),
	}
}

// Exchange validates and atomically consumes a single-use pairing code using
// constant-time comparison across pending codes, returning a new paired bearer
// token and its expiration timestamp.
func (m *PairManager) Exchange(code string) (string, time.Time, error) {
	if m == nil {
		return "", time.Time{}, ErrPairingDisabled
	}
	code = strings.TrimSpace(code)
	if code == "" {
		return "", time.Time{}, ErrInvalidPairCode
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if !m.enabled {
		return "", time.Time{}, ErrPairingDisabled
	}

	now := m.now().UTC()
	m.pruneTokensLocked(now)

	// Scan all pending invites without early exit to avoid timing side-channels.
	var matchedKey string
	var matchedEntry pairInviteEntry
	found := false
	codeBytes := []byte(code)
	for k, ent := range m.invites {
		if subtle.ConstantTimeCompare([]byte(ent.code), codeBytes) == 1 {
			matchedKey = k
			matchedEntry = ent
			found = true
		}
	}
	if !found {
		m.pruneInvitesLocked(now)
		return "", time.Time{}, ErrInvalidPairCode
	}

	// Single-use: remove regardless of expiration.
	delete(m.invites, matchedKey)
	m.pruneInvitesLocked(now)

	if !now.Before(matchedEntry.expiresAt) {
		return "", time.Time{}, ErrPairCodeExpired
	}

	maxTok := m.maxTokens
	if maxTok <= 0 {
		maxTok = MaxActivePairedTokens
	}
	if len(m.tokens) >= maxTok {
		return "", time.Time{}, ErrMaxPairedTokens
	}

	tok := "uta_pair_" + randomURLToken(32)
	tokTTL := m.tokenTTL
	if tokTTL <= 0 {
		tokTTL = DefaultPairedTokenTTL
	}
	exp := now.Add(tokTTL)
	sum := sha256.Sum256([]byte(tok))
	tokID := "pair-" + hex.EncodeToString(sum[:6])

	m.tokens[tokID] = pairTokenEntry{
		id:        tokID,
		token:     tok,
		createdAt: now,
		expiresAt: exp,
	}
	return tok, exp, nil
}

// ValidateToken verifies token against all active non-expired paired tokens
// using constant-time comparison.
func (m *PairManager) ValidateToken(token string) bool {
	if m == nil || token == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.enabled {
		return false
	}
	now := m.now().UTC()
	m.pruneTokensLocked(now)

	gotBytes := []byte(token)
	matched := 0
	for _, ent := range m.tokens {
		if subtle.ConstantTimeCompare([]byte(ent.token), gotBytes) == 1 {
			matched = 1
		}
	}
	return matched == 1
}

// Revoke removes a paired token by raw token value or redacted token ID.
func (m *PairManager) Revoke(tokenOrID string) bool {
	if m == nil || tokenOrID == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.tokens[tokenOrID]; ok {
		delete(m.tokens, tokenOrID)
		return true
	}
	var matchID string
	for id, ent := range m.tokens {
		if subtle.ConstantTimeCompare([]byte(ent.token), []byte(tokenOrID)) == 1 {
			matchID = id
		}
	}
	if matchID != "" {
		delete(m.tokens, matchID)
		return true
	}
	return false
}

// Status returns a snapshot of pairing state without exposing secret values.
func (m *PairManager) Status() (active []PairedTokenInfo, pendingCount int, maxTokens int) {
	if m == nil {
		return []PairedTokenInfo{}, 0, MaxActivePairedTokens
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now().UTC()
	m.pruneLocked(now)

	out := make([]PairedTokenInfo, 0, len(m.tokens))
	for _, ent := range m.tokens {
		out = append(out, PairedTokenInfo{
			ID:        ent.id,
			CreatedAt: ent.createdAt,
			ExpiresAt: ent.expiresAt,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	maxTok := m.maxTokens
	if maxTok <= 0 {
		maxTok = MaxActivePairedTokens
	}
	return out, len(m.invites), maxTok
}

// IsAllowedHost reports whether hostHeader matches a host explicitly registered
// via CreatePairCode(baseURL, ...).
func (m *PairManager) IsAllowedHost(hostHeader string) bool {
	if m == nil {
		return false
	}
	key := normalizeHostOnly(hostHeader)
	if key == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.enabled {
		return false
	}
	_, ok := m.allowedHosts[key]
	return ok
}

func (m *PairManager) allowExchangeAttempt(clientIP string) bool {
	if m == nil {
		return false
	}
	now := m.now().UTC()
	m.rateMu.Lock()
	defer m.rateMu.Unlock()

	win := m.rateWin
	if win <= 0 {
		win = pairExchangeRateWindow
	}
	limit := m.rateLimit
	if limit <= 0 {
		limit = pairExchangeRateMax
	}
	cutoff := now.Add(-win)

	if len(m.attempts) >= maxTrackedRateLimitIPs {
		for ip, ts := range m.attempts {
			kept := ts[:0]
			for _, t := range ts {
				if t.After(cutoff) {
					kept = append(kept, t)
				}
			}
			if len(kept) == 0 {
				delete(m.attempts, ip)
			} else {
				m.attempts[ip] = kept
			}
		}
		if len(m.attempts) >= maxTrackedRateLimitIPs {
			return false
		}
	}

	hist := m.attempts[clientIP]
	kept := hist[:0]
	for _, t := range hist {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= limit {
		m.attempts[clientIP] = kept
		return false
	}
	kept = append(kept, now)
	m.attempts[clientIP] = kept
	return true
}

func (m *PairManager) pruneLocked(now time.Time) {
	m.pruneInvitesLocked(now)
	m.pruneTokensLocked(now)
}

func (m *PairManager) pruneInvitesLocked(now time.Time) {
	for k, ent := range m.invites {
		if !now.Before(ent.expiresAt) {
			delete(m.invites, k)
		}
	}
}

func (m *PairManager) pruneTokensLocked(now time.Time) {
	for k, ent := range m.tokens {
		if !now.Before(ent.expiresAt) {
			delete(m.tokens, k)
		}
	}
}

func (m *PairManager) evictOldestInviteLocked() {
	var oldestKey string
	var oldestAt time.Time
	for k, ent := range m.invites {
		if oldestKey == "" || ent.createdAt.Before(oldestAt) {
			oldestKey = k
			oldestAt = ent.createdAt
		}
	}
	if oldestKey != "" {
		delete(m.invites, oldestKey)
	}
}

func randomURLToken(nBytes int) string {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		// crypto/rand failure should never happen on supported platforms; fallback
		// to sha256 of timestamp to avoid panicking while staying non-empty.
		sum := sha256.Sum256([]byte(time.Now().UTC().Format(time.RFC3339Nano)))
		return base64.RawURLEncoding.EncodeToString(sum[:nBytes])
	}
	return base64.RawURLEncoding.EncodeToString(buf)
}

func buildPairURL(baseURL, code string) string {
	base := strings.TrimSpace(baseURL)
	if base == "" {
		base = "http://127.0.0.1:8080"
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return strings.TrimRight(base, "/") + "/?pair=" + url.QueryEscape(code)
	}
	if u.Path == "" {
		u.Path = "/"
	}
	q := u.Query()
	q.Set("pair", code)
	u.RawQuery = q.Encode()
	return u.String()
}

func extractHostKey(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return ""
	}
	return normalizeHostOnly(u.Host)
}

func normalizeHostOnly(hostHeader string) string {
	raw := strings.TrimSpace(hostHeader)
	if raw == "" {
		return ""
	}
	host := raw
	if h, _, err := net.SplitHostPort(raw); err == nil {
		host = h
	} else if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		host = raw[1 : len(raw)-1]
	}
	return strings.ToLower(strings.TrimSpace(host))
}

func clientIPFromRequest(r *http.Request) string {
	if r == nil {
		return "unknown"
	}
	if host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr)); err == nil && host != "" {
		return host
	}
	if ra := strings.TrimSpace(r.RemoteAddr); ra != "" {
		return ra
	}
	return "unknown"
}

// ---------------------------------------------------------------------------
// HTTP Routes: POST /api/pair/exchange & GET /api/pair/status

func (s *Server) registerPWARoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/pair/exchange", s.handlePairExchange)
	mux.HandleFunc("GET /api/pair/status", s.handlePairStatus)
}

func (s *Server) handlePairExchange(w http.ResponseWriter, r *http.Request) {
	pm := s.deps.PairManager
	if pm == nil || !pm.Enabled() {
		writeJSONError(w, http.StatusForbidden, "pairing is disabled")
		return
	}
	if !s.isSameOriginRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	if !pm.allowExchangeAttempt(clientIPFromRequest(r)) {
		w.Header().Set("Retry-After", "60")
		writeJSONError(w, http.StatusTooManyRequests, "too many pairing attempts; try again shortly")
		return
	}

	var req struct {
		Code string `json:"code"`
	}
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		writeDecodeJSONError(w, err)
		return
	}
	code := strings.TrimSpace(req.Code)
	if code == "" {
		writeJSONError(w, http.StatusBadRequest, "code is required")
		return
	}

	tok, exp, err := pm.Exchange(code)
	if err != nil {
		switch {
		case errors.Is(err, ErrMaxPairedTokens):
			writeJSONError(w, http.StatusTooManyRequests, err.Error())
		case errors.Is(err, ErrPairingDisabled):
			writeJSONError(w, http.StatusForbidden, err.Error())
		default:
			writeJSONError(w, http.StatusUnauthorized, err.Error())
		}
		return
	}

	maxAge := int(time.Until(exp).Seconds())
	if maxAge < 1 {
		maxAge = 1
	}
	http.SetCookie(w, &http.Cookie{
		Name:     TokenCookieName,
		Value:    tok,
		Path:     "/",
		Expires:  exp,
		MaxAge:   maxAge,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   r.TLS != nil,
	})

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(jsonDump(map[string]any{
		"ok":         true,
		"token":      tok,
		"expires_at": exp,
	})))
}

func (s *Server) handlePairStatus(w http.ResponseWriter, _ *http.Request) {
	pm := s.deps.PairManager
	if pm == nil || !pm.Enabled() {
		writeJSONRedacted(w, http.StatusOK, map[string]any{
			"enabled":         false,
			"active_tokens":   0,
			"max_tokens":      MaxActivePairedTokens,
			"pending_invites": 0,
			"tokens":          []PairedTokenInfo{},
		})
		return
	}
	tokens, pendingCount, maxTokens := pm.Status()
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"enabled":         true,
		"active_tokens":   len(tokens),
		"max_tokens":      maxTokens,
		"pending_invites": pendingCount,
		"tokens":          tokens,
	})
}

// ---------------------------------------------------------------------------
// Zero-dependency Pure-Go QR Code Encoder (ISO/IEC 18004 Versions 1–6, Byte Mode)

type qrVersionSpec struct {
	version    int
	ecLevel    byte // 0b00 = M, 0b01 = L (format indicator bits)
	dataBytes  int
	ecPerBlock int
	numBlocks  int
	maxPayload int
}

// Standard ISO/IEC 18004 Version 1–6 specifications.
// Uses Error Correction Level M (15%) up to 106 bytes, with V6 Level L (7%)
// extending capacity up to 134 bytes for longer pairing URLs.
var qrVersionSpecs = []qrVersionSpec{
	{version: 1, ecLevel: 0b00, dataBytes: 16, ecPerBlock: 10, numBlocks: 1, maxPayload: 14},
	{version: 2, ecLevel: 0b00, dataBytes: 28, ecPerBlock: 16, numBlocks: 1, maxPayload: 26},
	{version: 3, ecLevel: 0b00, dataBytes: 44, ecPerBlock: 26, numBlocks: 1, maxPayload: 42},
	{version: 4, ecLevel: 0b00, dataBytes: 64, ecPerBlock: 18, numBlocks: 2, maxPayload: 62},
	{version: 5, ecLevel: 0b00, dataBytes: 86, ecPerBlock: 24, numBlocks: 2, maxPayload: 84},
	{version: 6, ecLevel: 0b00, dataBytes: 108, ecPerBlock: 16, numBlocks: 4, maxPayload: 106},
	{version: 6, ecLevel: 0b01, dataBytes: 136, ecPerBlock: 18, numBlocks: 2, maxPayload: 134},
}

// RenderTerminalQR encodes payload into an ISO/IEC 18004 Version 1–6 Byte-mode
// QR code with Reed-Solomon ECC and renders it for terminal display using
// Unicode half-blocks ('█', '▀', '▄', ' ') with a 2-module quiet zone.
// Returns an empty string if payload is empty or exceeds Version 6 capacity.
func RenderTerminalQR(payload string) string {
	mat, err := EncodeQRMatrix(payload)
	if err != nil || len(mat) == 0 {
		return ""
	}
	return renderQRHalfBlocks(mat, 2)
}

// EncodeQRMatrix encodes payload into a square QR boolean matrix (true = dark
// module, false = light module) using standard QR Version 1–6 Byte mode with
// Reed-Solomon error correction and optimal mask selection.
func EncodeQRMatrix(payload string) ([][]bool, error) {
	raw := []byte(payload)
	if len(raw) == 0 {
		return nil, ErrQRPayloadEmpty
	}
	var spec *qrVersionSpec
	for i := range qrVersionSpecs {
		if len(raw) <= qrVersionSpecs[i].maxPayload {
			spec = &qrVersionSpecs[i]
			break
		}
	}
	if spec == nil {
		return nil, ErrQRPayloadTooLong
	}

	codewords := qrBuildCodewords(raw, *spec)
	base, isFunc := qrBuildBaseMatrix(spec.version)
	qrPlaceDataBits(base, isFunc, codewords)

	// Evaluate all 8 standard masks and pick the lowest penalty matrix.
	bestMask := 0
	bestPenalty := -1
	var bestMatrix [][]bool
	for mask := 0; mask < 8; mask++ {
		cand := qrCloneMatrix(base)
		qrApplyMask(cand, isFunc, mask)
		qrDrawFormatBits(cand, spec.ecLevel, mask)
		pen := qrPenaltyScore(cand)
		if bestPenalty < 0 || pen < bestPenalty {
			bestPenalty = pen
			bestMask = mask
			bestMatrix = cand
		}
	}
	_ = bestMask
	return bestMatrix, nil
}

func qrBuildCodewords(raw []byte, spec qrVersionSpec) []byte {
	// Byte mode header: 4-bit mode (0100) + 8-bit count + payload bytes + up to 4 zero terminator bits.
	totalBits := spec.dataBytes * 8
	bits := make([]bool, 0, totalBits)
	appendBits := func(val uint, width int) {
		for i := width - 1; i >= 0; i-- {
			bits = append(bits, ((val>>uint(i))&1) != 0)
		}
	}

	appendBits(0b0100, 4)
	appendBits(uint(len(raw)), 8)
	for _, b := range raw {
		appendBits(uint(b), 8)
	}
	for i := 0; i < 4 && len(bits) < totalBits; i++ {
		bits = append(bits, false)
	}
	for len(bits)%8 != 0 {
		bits = append(bits, false)
	}

	data := make([]byte, 0, spec.dataBytes)
	for i := 0; i < len(bits); i += 8 {
		var b byte
		for j := 0; j < 8; j++ {
			b <<= 1
			if bits[i+j] {
				b |= 1
			}
		}
		data = append(data, b)
	}
	padBytes := [2]byte{0xEC, 0x11}
	for idx := 0; len(data) < spec.dataBytes; idx++ {
		data = append(data, padBytes[idx&1])
	}

	// Split into equal blocks, compute Reed-Solomon ECC per block, then interleave.
	blockDataLen := spec.dataBytes / spec.numBlocks
	dataBlocks := make([][]byte, spec.numBlocks)
	ecBlocks := make([][]byte, spec.numBlocks)
	for b := 0; b < spec.numBlocks; b++ {
		blk := data[b*blockDataLen : (b+1)*blockDataLen]
		dataBlocks[b] = blk
		ecBlocks[b] = qrRSRemainder(blk, spec.ecPerBlock)
	}

	out := make([]byte, 0, spec.dataBytes+spec.numBlocks*spec.ecPerBlock)
	for i := 0; i < blockDataLen; i++ {
		for b := 0; b < spec.numBlocks; b++ {
			out = append(out, dataBlocks[b][i])
		}
	}
	for i := 0; i < spec.ecPerBlock; i++ {
		for b := 0; b < spec.numBlocks; b++ {
			out = append(out, ecBlocks[b][i])
		}
	}
	return out
}

// GF(2^8) multiplication modulo primitive polynomial x^8 + x^4 + x^3 + x^2 + 1 (0x11D).
func qrGFMul(a, b byte) byte {
	var p byte
	for i := 0; i < 8; i++ {
		if b&1 != 0 {
			p ^= a
		}
		hi := a & 0x80
		a <<= 1
		if hi != 0 {
			a ^= 0x1D
		}
		b >>= 1
	}
	return p
}

func qrRSGeneratorPoly(degree int) []byte {
	poly := []byte{1}
	var root byte = 1
	for i := 0; i < degree; i++ {
		next := make([]byte, len(poly)+1)
		for j, coef := range poly {
			next[j] ^= coef
			next[j+1] ^= qrGFMul(coef, root)
		}
		poly = next
		root = qrGFMul(root, 2)
	}
	return poly
}

func qrRSRemainder(data []byte, ecLen int) []byte {
	gen := qrRSGeneratorPoly(ecLen)
	rem := make([]byte, ecLen)
	for _, b := range data {
		factor := b ^ rem[0]
		copy(rem, rem[1:])
		rem[ecLen-1] = 0
		for j := 0; j < ecLen; j++ {
			rem[j] ^= qrGFMul(gen[j+1], factor)
		}
	}
	return rem
}

func qrBuildBaseMatrix(version int) (mat [][]bool, isFunc [][]bool) {
	n := 17 + 4*version
	mat = make([][]bool, n)
	isFunc = make([][]bool, n)
	for i := 0; i < n; i++ {
		mat[i] = make([]bool, n)
		isFunc[i] = make([]bool, n)
	}

	setFunc := func(r, c int, dark bool) {
		if r < 0 || r >= n || c < 0 || c >= n {
			return
		}
		mat[r][c] = dark
		isFunc[r][c] = true
	}

	// 3 Finder patterns (7x7) + 1-module light separators.
	drawFinder := func(top, left int) {
		for dr := -1; dr <= 7; dr++ {
			for dc := -1; dc <= 7; dc++ {
				dark := dr >= 0 && dr <= 6 && dc >= 0 && dc <= 6 &&
					(dr == 0 || dr == 6 || dc == 0 || dc == 6 || (dr >= 2 && dr <= 4 && dc >= 2 && dc <= 4))
				setFunc(top+dr, left+dc, dark)
			}
		}
	}
	drawFinder(0, 0)
	drawFinder(0, n-7)
	drawFinder(n-7, 0)

	// Alignment pattern (5x5) for Versions 2..6 centered at (n-7, n-7).
	if version >= 2 {
		center := n - 7
		for dr := -2; dr <= 2; dr++ {
			for dc := -2; dc <= 2; dc++ {
				dark := dr == -2 || dr == 2 || dc == -2 || dc == 2 || (dr == 0 && dc == 0)
				setFunc(center+dr, center+dc, dark)
			}
		}
	}

	// Timing patterns on row 6 and col 6.
	for i := 8; i < n-8; i++ {
		dark := (i % 2) == 0
		setFunc(6, i, dark)
		setFunc(i, 6, dark)
	}

	// Reserve format info cells (drawn after mask selection).
	for i := 0; i <= 8; i++ {
		if i != 6 {
			setFunc(8, i, false)
			setFunc(i, 8, false)
		}
	}
	for i := n - 8; i < n; i++ {
		setFunc(8, i, false)
	}
	for i := n - 7; i < n; i++ {
		setFunc(i, 8, false)
	}

	// Always-dark module at (4*version + 9, 8) = (n-8, 8).
	setFunc(n-8, 8, true)

	return mat, isFunc
}

func qrPlaceDataBits(mat, isFunc [][]bool, codewords []byte) {
	n := len(mat)
	totalBits := len(codewords) * 8
	bitIdx := 0
	upward := true

	for right := n - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5 // skip vertical timing column
		}
		for step := 0; step < n; step++ {
			r := step
			if upward {
				r = n - 1 - step
			}
			for colOff := 0; colOff < 2; colOff++ {
				c := right - colOff
				if isFunc[r][c] {
					continue
				}
				var dark bool
				if bitIdx < totalBits {
					dark = ((codewords[bitIdx/8] >> uint(7-(bitIdx%8))) & 1) != 0
				}
				mat[r][c] = dark
				bitIdx++
			}
		}
		upward = !upward
	}
}

func qrMaskBit(mask, r, c int) bool {
	switch mask {
	case 0:
		return (r+c)%2 == 0
	case 1:
		return r%2 == 0
	case 2:
		return c%3 == 0
	case 3:
		return (r+c)%3 == 0
	case 4:
		return (r/2+c/3)%2 == 0
	case 5:
		return (r*c)%2+(r*c)%3 == 0
	case 6:
		return ((r*c)%2+(r*c)%3)%2 == 0
	case 7:
		return ((r+c)%2+(r*c)%3)%2 == 0
	default:
		return false
	}
}

func qrApplyMask(mat, isFunc [][]bool, mask int) {
	n := len(mat)
	for r := 0; r < n; r++ {
		for c := 0; c < n; c++ {
			if !isFunc[r][c] && qrMaskBit(mask, r, c) {
				mat[r][c] = !mat[r][c]
			}
		}
	}
}

func qrFormatBits(ecLevel byte, mask int) uint16 {
	data := (uint16(ecLevel&0x3) << 3) | uint16(mask&0x7)
	rem := data << 10
	for i := 14; i >= 10; i-- {
		if (rem>>uint(i))&1 != 0 {
			rem ^= 0x537 << uint(i-10)
		}
	}
	return ((data << 10) | rem) ^ 0x5412
}

func qrDrawFormatBits(mat [][]bool, ecLevel byte, mask int) {
	n := len(mat)
	bits := qrFormatBits(ecLevel, mask)
	bitAt := func(pos uint) bool {
		return ((bits >> pos) & 1) != 0
	}

	// Copy 1 around top-left finder (MSB = bit 14 at (8,0) .. LSB = bit 0 at (0,8)).
	tlCoords := [15][2]int{
		{8, 0}, {8, 1}, {8, 2}, {8, 3}, {8, 4}, {8, 5}, {8, 7}, {8, 8},
		{7, 8}, {5, 8}, {4, 8}, {3, 8}, {2, 8}, {1, 8}, {0, 8},
	}
	for i, coord := range tlCoords {
		mat[coord[0]][coord[1]] = bitAt(uint(14 - i))
	}

	// Copy 2 split between bottom-left (bits 14..8) and top-right (bits 7..0).
	for i := 0; i < 7; i++ {
		mat[n-1-i][8] = bitAt(uint(14 - i))
	}
	for i := 0; i < 8; i++ {
		mat[8][n-8+i] = bitAt(uint(7 - i))
	}
}

func qrCloneMatrix(src [][]bool) [][]bool {
	out := make([][]bool, len(src))
	for i := range src {
		out[i] = make([]bool, len(src[i]))
		copy(out[i], src[i])
	}
	return out
}

func qrPenaltyScore(mat [][]bool) int {
	n := len(mat)
	score := 0

	// Rule 1: 5+ consecutive same-color modules in rows and columns.
	for r := 0; r < n; r++ {
		runColor := mat[r][0]
		runLen := 1
		for c := 1; c < n; c++ {
			if mat[r][c] == runColor {
				runLen++
			} else {
				if runLen >= 5 {
					score += 3 + (runLen - 5)
				}
				runColor = mat[r][c]
				runLen = 1
			}
		}
		if runLen >= 5 {
			score += 3 + (runLen - 5)
		}
	}
	for c := 0; c < n; c++ {
		runColor := mat[0][c]
		runLen := 1
		for r := 1; r < n; r++ {
			if mat[r][c] == runColor {
				runLen++
			} else {
				if runLen >= 5 {
					score += 3 + (runLen - 5)
				}
				runColor = mat[r][c]
				runLen = 1
			}
		}
		if runLen >= 5 {
			score += 3 + (runLen - 5)
		}
	}

	// Rule 2: 2x2 blocks of identical color.
	for r := 0; r < n-1; r++ {
		for c := 0; c < n-1; c++ {
			col := mat[r][c]
			if mat[r][c+1] == col && mat[r+1][c] == col && mat[r+1][c+1] == col {
				score += 3
			}
		}
	}

	// Rule 3: Finder-like 1:1:3:1:1 patterns with 4 light modules on either side.
	patA := [11]bool{true, false, true, true, true, false, true, false, false, false, false}
	patB := [11]bool{false, false, false, false, true, false, true, true, true, false, true}
	for r := 0; r < n; r++ {
		for c := 0; c <= n-11; c++ {
			mA, mB := true, true
			for k := 0; k < 11; k++ {
				if mat[r][c+k] != patA[k] {
					mA = false
				}
				if mat[r][c+k] != patB[k] {
					mB = false
				}
			}
			if mA || mB {
				score += 40
			}
		}
	}
	for c := 0; c < n; c++ {
		for r := 0; r <= n-11; r++ {
			mA, mB := true, true
			for k := 0; k < 11; k++ {
				if mat[r+k][c] != patA[k] {
					mA = false
				}
				if mat[r+k][c] != patB[k] {
					mB = false
				}
			}
			if mA || mB {
				score += 40
			}
		}
	}

	// Rule 4: Balance of dark modules relative to 50%.
	dark := 0
	for r := 0; r < n; r++ {
		for c := 0; c < n; c++ {
			if mat[r][c] {
				dark++
			}
		}
	}
	total := n * n
	diff := dark*20 - total*10
	if diff < 0 {
		diff = -diff
	}
	k := (diff + total - 1) / total
	if k > 0 {
		score += (k - 1) * 10
	}
	return score
}

func renderQRHalfBlocks(mat [][]bool, quiet int) string {
	n := len(mat)
	total := n + 2*quiet
	at := func(r, c int) bool {
		mr, mc := r-quiet, c-quiet
		if mr < 0 || mr >= n || mc < 0 || mc >= n {
			return false
		}
		return mat[mr][mc]
	}

	var b strings.Builder
	for r := 0; r < total; r += 2 {
		if r > 0 {
			b.WriteByte('\n')
		}
		for c := 0; c < total; c++ {
			top := at(r, c)
			bot := false
			if r+1 < total {
				bot = at(r+1, c)
			}
			switch {
			case top && bot:
				b.WriteRune('█')
			case top && !bot:
				b.WriteRune('▀')
			case !top && bot:
				b.WriteRune('▄')
			default:
				b.WriteByte(' ')
			}
		}
	}
	return b.String()
}
