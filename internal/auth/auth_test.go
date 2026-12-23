package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
)

func TestVerifyBearerToken(t *testing.T) {
	cases := []struct {
		name     string
		provided string
		expected string
		want     bool
	}{
		{"exact match no prefix", "secret", "secret", true},
		{"bearer prefix", "Bearer secret", "secret", true},
		{"bearer prefix lowercase", "bearer secret", "secret", true},
		{"bearer prefix mixed case", "BeArEr secret", "secret", true},
		{"wrong token", "wrong", "secret", false},
		{"empty provided", "", "secret", false},
		{"bearer with spaces", "Bearer   secret", "secret", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := VerifyBearerToken(tc.provided, tc.expected); got != tc.want {
				t.Errorf("VerifyBearerToken(%q,%q)=%v want %v", tc.provided, tc.expected, got, tc.want)
			}
		})
	}
}

func TestBearerTokenMiddleware(t *testing.T) {
	nextCalled := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextCalled = true
		w.WriteHeader(http.StatusOK)
	})
	handler := BearerTokenMiddleware("secret")(next)

	// valid token
	nextCalled = false
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if !nextCalled || rec.Code != http.StatusOK {
		t.Errorf("expected next called and 200, got called=%v code=%d", nextCalled, rec.Code)
	}

	// missing token
	nextCalled = false
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if nextCalled || rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401, got called=%v code=%d", nextCalled, rec.Code)
	}

	// wrong token
	nextCalled = false
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if nextCalled || rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 for wrong token, got called=%v code=%d", nextCalled, rec.Code)
	}
}

func TestMakeToolMiddleware(t *testing.T) {
	called := false
	next := func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		called = true
		return mcp.NewToolResultText("ok"), nil
	}
	mw := MakeToolMiddleware("secret")(next)

	// missing Authorization header
	called = false
	req := mcp.CallToolRequest{}
	res, err := mw(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if called || res == nil || !res.IsError {
		t.Error("expected auth error result for missing header")
	}

	// wrong token
	called = false
	req = mcp.CallToolRequest{}
	req.Header = http.Header{}
	req.Header.Set("Authorization", "Bearer wrong")
	res, _ = mw(context.Background(), req)
	if called || res == nil || !res.IsError {
		t.Error("expected auth error for wrong token")
	}

	// correct token
	called = false
	req = mcp.CallToolRequest{}
	req.Header = http.Header{}
	req.Header.Set("Authorization", "Bearer secret")
	res, _ = mw(context.Background(), req)
	if !called || res == nil || res.IsError {
		t.Error("expected next to be called with correct token")
	}
}
