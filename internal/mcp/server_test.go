package mcpserver

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHTTPSecurityMiddleware(t *testing.T) {
	okHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	h := httpSecurityMiddleware("secret-token", okHandler)

	// Missing token -> 401
	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", rec.Code)
	}

	// Disallowed Origin -> 403
	req = httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Authorization", "Bearer secret-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-localhost origin, got %d", rec.Code)
	}

	// Valid Bearer token + localhost Origin -> 200
	req = httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.Header.Set("Origin", "http://127.0.0.1:3000")
	req.Header.Set("Authorization", "Bearer secret-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid request, got %d", rec.Code)
	}
}

func TestIsLoopbackAddr(t *testing.T) {
	if !isLoopbackAddr("127.0.0.1:8999") || !isLoopbackAddr("localhost:8999") || !isLoopbackAddr("[::1]:8999") {
		t.Errorf("expected loopback addresses to pass")
	}
	if isLoopbackAddr("0.0.0.0:8999") || isLoopbackAddr("192.168.1.5:8999") {
		t.Errorf("expected non-loopback addresses to fail")
	}
}
