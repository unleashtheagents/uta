package cli

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWebSecurityMiddleware_HostAuthAndOrigin(t *testing.T) {
	const tok = "secret-test-token"
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	h := webSecurityMiddleware(inner, tok)

	// 1. DNS rebinding Host header is rejected with 403 on GET & POST.
	req := httptest.NewRequest(http.MethodGet, "http://evil.example:8080/api/sessions", nil)
	req.Host = "evil.example:8080"
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("DNS rebinding host status = %d, want 403", rec.Code)
	}

	// 2. Unauthenticated /api/* returns 401.
	req2 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/sessions", nil)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /api/sessions status = %d, want 401", rec2.Code)
	}

	// 3. Valid Bearer token succeeds and sets security headers.
	req3 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/sessions", nil)
	req3.Header.Set("Authorization", "Bearer "+tok)
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("authenticated /api/sessions status = %d, want 200", rec3.Code)
	}
	if rec3.Header().Get("X-Frame-Options") != "DENY" || rec3.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("missing security headers: %v", rec3.Header())
	}

	// 4. Cross-port Origin rejected by isSameOriginLocalRequest.
	crossPort := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/run", strings.NewReader(`{}`))
	crossPort.Host = "127.0.0.1:8080"
	crossPort.Header.Set("Origin", "http://localhost:3000")
	crossPort.Header.Set("Content-Type", "application/json")
	if isSameOriginLocalRequest(crossPort) {
		t.Fatal("cross-port Origin localhost:3000 must be rejected for host 127.0.0.1:8080")
	}

	// 5. Non-JSON Content-Type rejected for POST (blocks text/plain no-cors CSRF).
	plainPost := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/run", strings.NewReader(`{}`))
	plainPost.Host = "127.0.0.1:8080"
	plainPost.Header.Set("Content-Type", "text/plain")
	if isSameOriginLocalRequest(plainPost) {
		t.Fatal("text/plain POST must be rejected")
	}

	// 6. Generated HTML has zero inline onclick handlers for dynamic HITL/fork/inspect rows.
	htmlDoc := dashWebHTML("proj")
	for _, forbidden := range []string{`onclick="resolveHITL(`, `onclick="forkFromNode(`, `onclick="inspectSession(`} {
		if strings.Contains(htmlDoc, forbidden) {
			t.Errorf("dashWebHTML still contains unsafe inline handler %s", forbidden)
		}
	}
}
