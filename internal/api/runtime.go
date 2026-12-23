package api

import (
	"net/http"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/audit"
	"agentcomputer/internal/fsops"
	"agentcomputer/internal/inflight"
	"agentcomputer/internal/runtimeview"
	"agentcomputer/internal/secrets"
	"agentcomputer/internal/version"

	"github.com/go-chi/chi/v5"
)

// NewRouterWithRuntime mounts REST v1 over the same effective runtime as MCP.
// The Secrets service is process-wide; resolver wiring belongs to the candidate
// executors and is reflected in capabilities, not changed by this router.
func NewRouterWithRuntime(runtime *runtimeview.Registry, token string, busy *inflight.Gate, recorder *audit.Recorder, services ...*secrets.Service) chi.Router {
	var service *secrets.Service
	if len(services) > 0 {
		service = services[0]
	}
	return mountRouter(token, busy, recorder, service, v1Routes{
		health: func(w http.ResponseWriter, _ *http.Request) {
			view := runtime.Current()
			writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "mode": view.Mode})
		},
		shell: runtimeExec(runtime, func(view runtimeview.Snapshot) (runtimeview.Scope, http.HandlerFunc) {
			if view.Shell == nil {
				return "", nil
			}
			return view.ShellScope, makeShellHandler(view.Shell)
		}),
		code: runtimeExec(runtime, func(view runtimeview.Snapshot) (runtimeview.Scope, http.HandlerFunc) {
			if view.Code == nil {
				return "", nil
			}
			return view.CodeScope, makeCodeHandler(view.Code)
		}),
		languages: func(w http.ResponseWriter, r *http.Request) {
			view := runtime.Current()
			writeLanguages(w, r, view.LanguageInventory(), view.Mode)
		},
		capabilities: func(w http.ResponseWriter, r *http.Request) {
			view := runtime.Current()
			ready := service != nil && service.IsReady()
			writeCapabilities(w, r, encodeCapabilities(buildCapabilities(capabilityInputs{
				mode: view.Mode, serverVersion: version.Version, files: view.Filesystem,
				shellEnabled: view.Shell != nil, codeEnabled: view.Code != nil, secretsReady: ready,
				shellSecrets: ready && view.Shell != nil && view.Shell.HasSecretsResolver(),
				codeSecrets:  ready && view.Code != nil && view.Code.HasSecretsResolver(),
			})))
		},
		files: func(r chi.Router) {
			registerFileRoutes(r, func(handler func(*fsops.Ops) http.HandlerFunc) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					view, release, err := runtime.Acquire(func(view runtimeview.Snapshot) runtimeview.Scope {
						if view.Filesystem == nil {
							return ""
						}
						return view.FilesystemScope
					})
					if err != nil {
						fileUnavailable(w, r, "filesystem access is being reconfigured")
						return
					}
					defer release()
					if view.Filesystem == nil {
						fileUnavailable(w, r, "filesystem access is disabled")
						return
					}
					handler(view.Filesystem)(w, r)
				}
			})
		},
	})
}

func runtimeExec(runtime *runtimeview.Registry, bind func(runtimeview.Snapshot) (runtimeview.Scope, http.HandlerFunc)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var handler http.HandlerFunc
		_, release, err := runtime.Acquire(func(view runtimeview.Snapshot) runtimeview.Scope {
			var scope runtimeview.Scope
			scope, handler = bind(view)
			return scope
		})
		if err != nil || handler == nil {
			audit.Outcome(r.Context(), audit.Denied, "execution_unavailable")
			writeJSON(w, http.StatusServiceUnavailable, apitypes.ErrorResponse{Error: "execution is unavailable"})
			return
		}
		defer release()
		handler(w, r)
	}
}
