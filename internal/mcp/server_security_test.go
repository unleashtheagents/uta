package mcp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestServeHTTP_SecurityChecks(t *testing.T) {
	srv := NewServer("uta", "test")
	srv.SetAuthToken("mcp-secret-token")

	// 1. Bad Host header (DNS rebinding) -> 403
	req := httptest.NewRequest(http.MethodPost, "http://evil.example:8080/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Host = "evil.example:8080"
	req.Header.Set("Authorization", "Bearer mcp-secret-token")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("bad Host status = %d, want 403", rec.Code)
	}

	// 2. Cross-port localhost Origin -> 403
	req2 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req2.Host = "127.0.0.1:8080"
	req2.Header.Set("Origin", "http://localhost:3000")
	req2.Header.Set("Authorization", "Bearer mcp-secret-token")
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusForbidden {
		t.Fatalf("cross-port Origin status = %d, want 403", rec2.Code)
	}

	// 3. Missing Bearer token -> 401
	req3 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req3.Host = "127.0.0.1:8080"
	req3.Header.Set("Content-Type", "application/json")
	rec3 := httptest.NewRecorder()
	srv.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusUnauthorized {
		t.Fatalf("missing auth status = %d, want 401", rec3.Code)
	}

	// 4. text/plain Content-Type -> 415
	req4 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req4.Host = "127.0.0.1:8080"
	req4.Header.Set("Authorization", "Bearer mcp-secret-token")
	req4.Header.Set("Content-Type", "text/plain")
	rec4 := httptest.NewRecorder()
	srv.ServeHTTP(rec4, req4)
	if rec4.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain Content-Type status = %d, want 415", rec4.Code)
	}

	// 5. Empty JSON batch [] -> 400 Invalid Request (-32600)
	req5 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/mcp", strings.NewReader(`[]`))
	req5.Host = "127.0.0.1:8080"
	req5.Header.Set("Authorization", "Bearer mcp-secret-token")
	req5.Header.Set("Content-Type", "application/json")
	rec5 := httptest.NewRecorder()
	srv.ServeHTTP(rec5, req5)
	if rec5.Code != http.StatusBadRequest || !strings.Contains(rec5.Body.String(), "-32600") {
		t.Fatalf("empty batch status=%d body=%s, want 400/-32600", rec5.Code, rec5.Body.String())
	}

	// 6. Valid authenticated request -> 200
	req6 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req6.Host = "127.0.0.1:8080"
	req6.Header.Set("Authorization", "Bearer mcp-secret-token")
	req6.Header.Set("Content-Type", "application/json")
	rec6 := httptest.NewRecorder()
	srv.ServeHTTP(rec6, req6)
	if rec6.Code != http.StatusOK {
		t.Fatalf("valid auth request status = %d body=%s, want 200", rec6.Code, rec6.Body.String())
	}
}
