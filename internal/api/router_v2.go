package api

import (
	"encoding/json"
	"net/http"
	"strings"

	"agentcomputer/internal/audit"
	"agentcomputer/internal/auth"
	"agentcomputer/internal/execution"
	"agentcomputer/internal/inflight"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
)

// NewExecutionRouter is mounted separately under /api/v2. The dispatcher,
// not the legacy runtime registry, owns v2 defaults, admission and cleanup.
// ParseHTTP only parses the wire request; Execute resolves defaults and admits
// it under the dispatcher's single policy lock.
func NewExecutionRouter(dispatcher *execution.Dispatcher, token string, busy *inflight.Gate, recorder *audit.Recorder) chi.Router {
	r := chi.NewRouter()
	r.Use(chimw.Recoverer)
	r.Use(noStore)
	r.Use(audit.HTTP(recorder, "rest", executionAuditPolicy))
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			header := r.Header.Get("Authorization")
			if len(header) < 7 || !strings.EqualFold(header[:7], "Bearer ") || !auth.VerifyBearerToken(header, token) {
				audit.Auth(r.Context(), "bearer", "failed")
				execution.WriteError(w, &execution.APIError{APIVersion: 2, Message: "authentication required", Code: "unauthenticated", HTTPStatus: 401})
				return
			}
			audit.Auth(r.Context(), "bearer", "passed")
			next.ServeHTTP(w, r)
		})
	})
	r.Use(inflightMiddleware(busy))
	r.Get("/exec/capabilities", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(dispatcher.Capabilities())
		audit.Outcome(r.Context(), audit.Success, "")
	})
	for _, kind := range []string{"shell", "code"} {
		kind := kind
		r.Post("/exec/"+kind, func(w http.ResponseWriter, r *http.Request) {
			request, e := execution.ParseHTTP(r, kind)
			if e != nil {
				audit.Outcome(r.Context(), audit.Denied, e.Code)
				execution.WriteError(w, e)
				return
			}
			result, e := dispatcher.Execute(r.Context(), request)
			if e != nil {
				audit.Outcome(r.Context(), audit.Denied, e.Code)
				execution.WriteError(w, e)
				return
			}
			audit.Update(r.Context(), func(event *audit.Event) {
				event.ExecutionMode = result.Backend
				event.ExitCode = result.ExitCode
				event.Outcome = audit.Failure
				if result.OK() {
					event.Outcome = audit.Success
				}
				if result.ErrorCode != nil {
					event.ErrorType = *result.ErrorCode
				}
				event.Details["execution_id"] = result.ExecutionID
				event.Details["kind"] = result.Kind
				event.Details["network_mode"] = result.EffectiveSpec.Network.Mode
				event.Details["status"] = result.Status
				event.Details["cleanup_complete"] = result.CleanupComplete
			})
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(result)
		})
	}
	return r
}
func executionAuditPolicy(r *http.Request) audit.HTTPPolicy {
	path := r.URL.RawPath
	if path == "" {
		path = r.URL.Path
	}
	path = strings.TrimPrefix(path, "/api/v2")
	switch path {
	case "/exec/capabilities":
		if r.Method == http.MethodGet {
			return audit.HTTPPolicy{Action: "execution_capabilities", Route: "/api/v2/exec/capabilities"}
		}
	case "/exec/shell", "/exec/code":
		if r.Method == http.MethodPost {
			return audit.HTTPPolicy{Action: "managed_execution", Route: "/api/v2" + path}
		}
	}
	return audit.HTTPPolicy{Action: "http.request_rejected", Route: "/api/v2/*"}
}
