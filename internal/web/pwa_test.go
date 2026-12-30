package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPWA_ManifestServiceWorkerAndIndexMeta(t *testing.T) {
	deps, _ := newTestDeps(t)
	deps.Token = "pwa-secret-token"
	handler := NewHandler(deps)

	// 1. /manifest.webmanifest is public (static shell), valid JSON, application/manifest+json.
	manReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/manifest.webmanifest", nil)
	manReq.Host = "127.0.0.1:8080"
	manRec := httptest.NewRecorder()
	handler.ServeHTTP(manRec, manReq)
	if manRec.Code != http.StatusOK {
		t.Fatalf("GET /manifest.webmanifest = %d, want 200", manRec.Code)
	}
	if ct := manRec.Header().Get("Content-Type"); !strings.Contains(ct, "application/manifest+json") {
		t.Errorf("manifest Content-Type = %q, want application/manifest+json", ct)
	}
	var manifest map[string]any
	if err := json.Unmarshal(manRec.Body.Bytes(), &manifest); err != nil {
		t.Fatalf("manifest JSON invalid: %v", err)
	}
	if manifest["short_name"] != "uta" || manifest["display"] != "standalone" {
		t.Errorf("unexpected manifest payload: %+v", manifest)
	}

	// 2. /sw.js is public, application/javascript, Service-Worker-Allowed: /, offline + push scaffold.
	swReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/sw.js", nil)
	swReq.Host = "127.0.0.1:8080"
	swRec := httptest.NewRecorder()
	handler.ServeHTTP(swRec, swReq)
	if swRec.Code != http.StatusOK {
		t.Fatalf("GET /sw.js = %d, want 200", swRec.Code)
	}
	if ct := swRec.Header().Get("Content-Type"); !strings.Contains(ct, "application/javascript") {
		t.Errorf("sw.js Content-Type = %q, want application/javascript", ct)
	}
	if swa := swRec.Header().Get("Service-Worker-Allowed"); swa != "/" {
		t.Errorf("sw.js Service-Worker-Allowed = %q, want /", swa)
	}
	swBody := swRec.Body.String()
	if !strings.Contains(swBody, "caches.open") || !strings.Contains(swBody, "addEventListener('push'") {
		t.Errorf("sw.js missing expected offline cache or push event scaffold")
	}

	// 3. index.html includes manifest link, mobile meta tags, board nav, and strict CSP with frame-src 'self'.
	idxReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/", nil)
	idxReq.Host = "127.0.0.1:8080"
	idxRec := httptest.NewRecorder()
	handler.ServeHTTP(idxRec, idxReq)
	if idxRec.Code != http.StatusOK {
		t.Fatalf("GET / = %d, want 200", idxRec.Code)
	}
	csp := idxRec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "frame-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Errorf("unexpected CSP header: %q", csp)
	}
	html := idxRec.Body.String()
	for _, want := range []string{
		`<link rel="manifest" href="/manifest.webmanifest">`,
		`name="theme-color"`,
		`viewport-fit=cover`,
		`href="#/board"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("index.html missing %q", want)
		}
	}
}

func TestQR_MatrixFinderPatternsRSAndTerminalRender(t *testing.T) {
	// Verify Reed-Solomon syndrome identity P(alpha^i) == 0 for every root in GF(2^8).
	data := []byte{0x40, 0xD2, 0x75, 0x47, 0x76, 0x17, 0x32, 0x06, 0x27, 0x26, 0x96, 0xC6, 0xC6, 0x96, 0x70, 0xEC}
	ecLen := 10
	rem := qrRSRemainder(data, ecLen)
	if len(rem) != ecLen {
		t.Fatalf("RS remainder len = %d, want %d", len(rem), ecLen)
	}
	codeword := append(append([]byte(nil), data...), rem...)
	var root byte = 1
	for i := 0; i < ecLen; i++ {
		var eval byte
		for _, c := range codeword {
			eval = qrGFMul(eval, root) ^ c
		}
		if eval != 0 {
			t.Fatalf("RS syndrome non-zero at root alpha^%d (0x%02x): got 0x%02x", i, root, eval)
		}
		root = qrGFMul(root, 2)
	}

	// Verify ISO/IEC 18004 format bits known test vectors.
	if got := qrFormatBits(0b00, 0); got != 0x5412 {
		t.Errorf("qrFormatBits(M, 0) = 0x%04x, want 0x5412", got)
	}
	if got := qrFormatBits(0b01, 0); got != 0x77c4 {
		t.Errorf("qrFormatBits(L, 0) = 0x%04x, want 0x77c4", got)
	}

	// Verify QR Versions 1..6 + V6-L payload sizes and structural invariants.
	cases := []struct {
		name     string
		payload  string
		wantSize int
	}{
		{"v1_short", "https://uta.ai", 21},
		{"v2_medium", "http://127.0.0.1:8080/ok", 25},
		{"v3_url", "http://127.0.0.1:8080/?pair=abcdefghij", 29},
		{"v4_pair", "http://192.168.1.42:8080/?pair=ABCDEFGHIJKLMNOPQRSTUV", 33},
		{"v5_long", "https://workstation.tail12345.ts.net:8443/?pair=" + strings.Repeat("a", 24), 37},
		{"v6_m", "https://example.local:8443/?pair=" + strings.Repeat("x", 65), 41},
		{"v6_l_max", strings.Repeat("z", 130), 41},
	}

	assertFinder := func(t *testing.T, mat [][]bool, top, left int) {
		t.Helper()
		for dr := 0; dr < 7; dr++ {
			for dc := 0; dc < 7; dc++ {
				want := dr == 0 || dr == 6 || dc == 0 || dc == 6 || (dr >= 2 && dr <= 4 && dc >= 2 && dc <= 4)
				if mat[top+dr][left+dc] != want {
					t.Fatalf("finder (%d,%d) offset (%d,%d) = %v, want %v", top, left, dr, dc, mat[top+dr][left+dc], want)
				}
			}
		}
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mat, err := EncodeQRMatrix(tc.payload)
			if err != nil {
				t.Fatalf("EncodeQRMatrix(%q): %v", tc.payload, err)
			}
			n := len(mat)
			if n != tc.wantSize {
				t.Fatalf("matrix size = %d, want %d", n, tc.wantSize)
			}
			for r := range mat {
				if len(mat[r]) != n {
					t.Fatalf("row %d len = %d, want %d", r, len(mat[r]), n)
				}
			}

			// All 3 finder patterns intact.
			assertFinder(t, mat, 0, 0)
			assertFinder(t, mat, 0, n-7)
			assertFinder(t, mat, n-7, 0)

			// 1-module white separators around top-left finder.
			for i := 0; i < 8; i++ {
				if mat[7][i] || mat[i][7] {
					t.Fatalf("top-left separator violated at i=%d", i)
				}
			}

			// Timing patterns on row 6 and col 6.
			for i := 8; i < n-8; i++ {
				want := (i % 2) == 0
				if mat[6][i] != want || mat[i][6] != want {
					t.Fatalf("timing pattern mismatch at i=%d", i)
				}
			}

			// Always-dark module at (n-8, 8).
			if !mat[n-8][8] {
				t.Fatalf("dark module at (%d, 8) must be true", n-8)
			}

			// Alignment pattern for V2..V6 centered at (n-7, n-7).
			if n >= 25 {
				c := n - 7
				if !mat[c][c] || mat[c-1][c-1] || !mat[c-2][c-2] {
					t.Fatalf("alignment pattern malformed at center (%d,%d)", c, c)
				}
			}

			// Terminal half-block render checks.
			rendered := RenderTerminalQR(tc.payload)
			if rendered == "" {
				t.Fatalf("RenderTerminalQR returned empty string")
			}
			lines := strings.Split(rendered, "\n")
			if len(lines) == 0 {
				t.Fatalf("RenderTerminalQR produced 0 lines")
			}
			firstWidth := len([]rune(lines[0]))
			if firstWidth != n+4 {
				t.Errorf("line rune width = %d, want %d (matrix %d + 4 quiet)", firstWidth, n+4, n)
			}
			hasFull, hasTop, hasBot, hasSpace := false, false, false, false
			for i, ln := range lines {
				runes := []rune(ln)
				if len(runes) != firstWidth {
					t.Errorf("line %d rune width = %d, want %d", i, len(runes), firstWidth)
				}
				for _, r := range runes {
					switch r {
					case '█':
						hasFull = true
					case '▀':
						hasTop = true
					case '▄':
						hasBot = true
					case ' ':
						hasSpace = true
					default:
						t.Fatalf("unexpected rune %q in terminal QR output", r)
					}
				}
			}
			if !hasFull || !hasTop || !hasBot || !hasSpace {
				t.Errorf("expected all 4 half-block glyphs in rendered QR (full=%v top=%v bot=%v space=%v)", hasFull, hasTop, hasBot, hasSpace)
			}
		})
	}

	// Empty and oversized payload checks.
	if _, err := EncodeQRMatrix(""); err != ErrQRPayloadEmpty {
		t.Errorf("empty payload err = %v, want ErrQRPayloadEmpty", err)
	}
	if _, err := EncodeQRMatrix(strings.Repeat("a", 200)); err != ErrQRPayloadTooLong {
		t.Errorf("oversized payload err = %v, want ErrQRPayloadTooLong", err)
	}
	if got := RenderTerminalQR(""); got != "" {
		t.Errorf("RenderTerminalQR empty = %q, want empty", got)
	}
}

func TestPairManager_SingleUseExpiryCapAndAuthMiddleware(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	pm := NewPairManager()
	pm.now = func() time.Time { return now }

	// 1. Invite creation & single-use exchange.
	inv := pm.CreatePairCode("http://192.168.1.42:8080", 0) // defaults to 5m
	if inv.Code == "" || !strings.Contains(inv.URL, "pair="+inv.Code) || inv.QR == "" {
		t.Fatalf("unexpected invite: %+v", inv)
	}
	if !inv.ExpiresAt.Equal(now.Add(DefaultPairCodeTTL)) {
		t.Fatalf("invite expiry = %v, want %v", inv.ExpiresAt, now.Add(DefaultPairCodeTTL))
	}

	tok, exp, err := pm.Exchange(inv.Code)
	if err != nil || tok == "" || !exp.After(now) {
		t.Fatalf("first Exchange failed: tok=%q exp=%v err=%v", tok, exp, err)
	}
	if !pm.ValidateToken(tok) {
		t.Fatalf("exchanged token should validate")
	}

	// Second use of the same code must fail.
	if _, _, err := pm.Exchange(inv.Code); err != ErrInvalidPairCode {
		t.Fatalf("replay Exchange err = %v, want ErrInvalidPairCode", err)
	}

	// 2. Expired code rejected.
	expInv := pm.CreatePairCode("http://127.0.0.1:8080", 2*time.Minute)
	now = now.Add(3 * time.Minute)
	if _, _, err := pm.Exchange(expInv.Code); err != ErrPairCodeExpired {
		t.Fatalf("expired Exchange err = %v, want ErrPairCodeExpired", err)
	}

	// 3. Max 32 active paired tokens cap.
	for i := 1; i < MaxActivePairedTokens; i++ {
		iv := pm.CreatePairCode("http://127.0.0.1:8080", 5*time.Minute)
		if _, _, err := pm.Exchange(iv.Code); err != nil {
			t.Fatalf("exchange #%d failed: %v", i+1, err)
		}
	}
	overflowInv := pm.CreatePairCode("http://127.0.0.1:8080", 5*time.Minute)
	if _, _, err := pm.Exchange(overflowInv.Code); err != ErrMaxPairedTokens {
		t.Fatalf("33rd paired token err = %v, want ErrMaxPairedTokens", err)
	}

	// Revoking one frees a slot.
	if !pm.Revoke(tok) {
		t.Fatalf("expected Revoke to remove token")
	}
	if pm.ValidateToken(tok) {
		t.Fatalf("revoked token must not validate")
	}
	retryInv := pm.CreatePairCode("http://127.0.0.1:8080", 5*time.Minute)
	if _, _, err := pm.Exchange(retryInv.Code); err != nil {
		t.Fatalf("exchange after revoke failed: %v", err)
	}
}

func TestPairHTTP_PublicExchangeAuthStatusAndRateLimit(t *testing.T) {
	// 1. When pairing is disabled (PairManager == nil), POST /api/pair/exchange is NOT public.
	depsOff, _ := newTestDeps(t)
	depsOff.Token = "primary-secret"
	hOff := NewHandler(depsOff)
	recOff := doWebReq(t, hOff, http.MethodPost, "/api/pair/exchange", `{"code":"anything"}`, "")
	if recOff.Code != http.StatusUnauthorized {
		t.Fatalf("disabled pairing without auth = %d, want 401", recOff.Code)
	}
	// Even with auth, disabled pairing returns 403.
	reqOffAuth := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/pair/exchange", strings.NewReader(`{"code":"anything"}`))
	reqOffAuth.Host = "127.0.0.1:8080"
	reqOffAuth.Header.Set("Authorization", "Bearer primary-secret")
	recOffAuth := httptest.NewRecorder()
	hOff.ServeHTTP(recOffAuth, reqOffAuth)
	if recOffAuth.Code != http.StatusForbidden {
		t.Fatalf("disabled pairing with auth = %d, want 403", recOffAuth.Code)
	}

	// 2. Enabled PairManager with UTA_WEB_TOKEN set.
	pm := NewPairManager()
	pm.rateLimit = 3 // tight limit for rate-limit test
	deps, _ := newTestDeps(t)
	deps.Token = "primary-web-token"
	deps.PairManager = pm
	handler := NewHandler(deps)

	inv := pm.CreatePairCode("http://192.168.1.50:8080", 5*time.Minute)

	// Unregistered evil host still blocked with 403.
	evilReq := httptest.NewRequest(http.MethodPost, "http://evil.example.com/api/pair/exchange", strings.NewReader(`{"code":"`+inv.Code+`"}`))
	evilReq.Host = "evil.example.com"
	evilRec := httptest.NewRecorder()
	handler.ServeHTTP(evilRec, evilReq)
	if evilRec.Code != http.StatusForbidden {
		t.Fatalf("evil host = %d, want 403", evilRec.Code)
	}

	// Public POST /api/pair/exchange from registered LAN host succeeds without prior token!
	exReq := httptest.NewRequest(http.MethodPost, "http://192.168.1.50:8080/api/pair/exchange", strings.NewReader(`{"code":"`+inv.Code+`"}`))
	exReq.Host = "192.168.1.50:8080"
	exReq.RemoteAddr = "192.168.1.99:55123"
	exReq.Header.Set("Origin", "http://192.168.1.50:8080")
	exReq.Header.Set("Content-Type", "application/json")
	exRec := httptest.NewRecorder()
	handler.ServeHTTP(exRec, exReq)
	if exRec.Code != http.StatusOK {
		t.Fatalf("POST /api/pair/exchange = %d: %s", exRec.Code, exRec.Body.String())
	}
	if cc := exRec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("POST /api/pair/exchange Cache-Control = %q, want no-store", cc)
	}
	var exResp struct {
		OK        bool      `json:"ok"`
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(exRec.Body.Bytes(), &exResp); err != nil || !exResp.OK || !strings.HasPrefix(exResp.Token, "uta_pair_") {
		t.Fatalf("unexpected exchange response: %s", exRec.Body.String())
	}

	// Exchanged paired token is accepted by authMiddleware alongside UTA_WEB_TOKEN!
	pairedReq := httptest.NewRequest(http.MethodGet, "http://192.168.1.50:8080/api/sessions", nil)
	pairedReq.Host = "192.168.1.50:8080"
	pairedReq.Header.Set("Authorization", "Bearer "+exResp.Token)
	pairedRec := httptest.NewRecorder()
	handler.ServeHTTP(pairedRec, pairedReq)
	if pairedRec.Code != http.StatusOK {
		t.Fatalf("GET /api/sessions with paired token = %d, want 200", pairedRec.Code)
	}

	// Primary UTA_WEB_TOKEN also still accepted.
	primReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/pair/status", nil)
	primReq.Host = "127.0.0.1:8080"
	primReq.Header.Set("Authorization", "Bearer primary-web-token")
	primRec := httptest.NewRecorder()
	handler.ServeHTTP(primRec, primReq)
	if primRec.Code != http.StatusOK {
		t.Fatalf("GET /api/pair/status = %d: %s", primRec.Code, primRec.Body.String())
	}
	if strings.Contains(primRec.Body.String(), exResp.Token) {
		t.Fatalf("GET /api/pair/status leaked raw paired token!")
	}
	var stResp struct {
		Enabled      bool `json:"enabled"`
		ActiveTokens int  `json:"active_tokens"`
		MaxTokens    int  `json:"max_tokens"`
	}
	if err := json.Unmarshal(primRec.Body.Bytes(), &stResp); err != nil || !stResp.Enabled || stResp.ActiveTokens != 1 || stResp.MaxTokens != MaxActivePairedTokens {
		t.Fatalf("unexpected /api/pair/status: %s", primRec.Body.String())
	}

	// Cookie set by /api/pair/exchange also authenticates cleanly.
	cookies := exRec.Result().Cookies()
	var tokCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == TokenCookieName {
			tokCookie = c
		}
	}
	if tokCookie == nil || !tokCookie.HttpOnly || tokCookie.Value != exResp.Token {
		t.Fatalf("expected HttpOnly %s cookie from exchange, got %+v", TokenCookieName, cookies)
	}
	cookieAuthReq := httptest.NewRequest(http.MethodGet, "http://192.168.1.50:8080/api/sessions", nil)
	cookieAuthReq.Host = "192.168.1.50:8080"
	cookieAuthReq.AddCookie(tokCookie)
	cookieAuthRec := httptest.NewRecorder()
	handler.ServeHTTP(cookieAuthRec, cookieAuthReq)
	if cookieAuthRec.Code != http.StatusOK {
		t.Fatalf("GET /api/sessions with paired cookie = %d, want 200", cookieAuthRec.Code)
	}

	// Replay + rate limit enforcement on same IP (already used 1 of 3 attempts).
	for i := 0; i < 2; i++ {
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/pair/exchange", strings.NewReader(`{"code":"`+inv.Code+`"}`))
		r.Host = "127.0.0.1:8080"
		r.RemoteAddr = "192.168.1.99:55124"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("replay attempt %d = %d, want 401", i, rec.Code)
		}
	}
	// 4th attempt from same IP hits rate limit -> 429.
	rlReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/pair/exchange", strings.NewReader(`{"code":"anything"}`))
	rlReq.Host = "127.0.0.1:8080"
	rlReq.RemoteAddr = "192.168.1.99:55125"
	rlRec := httptest.NewRecorder()
	handler.ServeHTTP(rlRec, rlReq)
	if rlRec.Code != http.StatusTooManyRequests {
		t.Fatalf("rate-limited exchange = %d, want 429", rlRec.Code)
	}
}
