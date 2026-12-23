package auth

import (
	"context"
	"crypto/subtle"
	"net/http"
	"strings"

	"agentcomputer/internal/audit"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func VerifyBearerToken(provided, expected string) bool {
	token := provided
	if len(provided) >= 7 && strings.EqualFold(provided[:7], "Bearer ") {
		token = strings.TrimSpace(provided[7:])
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(expected)) == 1
}

func MakeToolMiddleware(token string) func(server.ToolHandlerFunc) server.ToolHandlerFunc {
	return func(next server.ToolHandlerFunc) server.ToolHandlerFunc {
		return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			auth := req.Header.Get("Authorization")
			if auth == "" {
				audit.Auth(ctx, "bearer", "failed")
				return mcp.NewToolResultError("authentication required: missing Authorization header"), nil
			}

			if !VerifyBearerToken(auth, token) {
				audit.Auth(ctx, "bearer", "failed")
				return mcp.NewToolResultError("authentication failed: invalid token"), nil
			}

			audit.Auth(ctx, "bearer", "passed")
			return next(ctx, req)
		}
	}
}

func BearerTokenMiddleware(expected string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auth := r.Header.Get("Authorization")
			if !VerifyBearerToken(auth, expected) {
				audit.Auth(r.Context(), "bearer", "failed")
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			audit.Auth(r.Context(), "bearer", "passed")
			next.ServeHTTP(w, r)
		})
	}
}
