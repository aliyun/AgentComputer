package api

import (
	"net/http"

	"agentcomputer/internal/audit"
	"agentcomputer/internal/auth"
	"agentcomputer/internal/executor"
	"agentcomputer/internal/fsops"
	"agentcomputer/internal/inflight"
	"agentcomputer/internal/secrets"
	"agentcomputer/internal/version"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
)

// inflightMiddleware counts a request as work for as long as it runs. The REST
// endpoints reach the same executors as the MCP tools without passing through
// any MCP middleware, so this is a second, mandatory instrumentation point for
// the in-flight gate.
func inflightMiddleware(busy *inflight.Gate) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			done := busy.Begin()
			defer done()

			next.ServeHTTP(w, r)
		})
	}
}

func NewRouter(
	shellExec *executor.ShellExecutor,
	codeExec *executor.CodeExecutor,
	langDetector *executor.LanguageDetector,
	fsOps *fsops.Ops,
	token string,
	mode string,
	busy *inflight.Gate,
	recorder *audit.Recorder,
	services ...*secrets.Service,
) chi.Router {
	var service *secrets.Service
	if len(services) > 0 {
		service = services[0]
	}
	ready := service != nil && service.IsReady()
	// Built and checked once: every input is fixed at startup, so the snapshot
	// is immutable and the handler needs no lock.
	capabilities := encodeCapabilities(buildCapabilities(capabilityInputs{
		mode:          mode,
		serverVersion: version.Version,
		shellEnabled:  shellExec != nil,
		codeEnabled:   codeExec != nil,
		files:         fsOps,
		secretsReady:  ready,
		shellSecrets:  ready && shellExec != nil && shellExec.HasSecretsResolver(),
		codeSecrets:   ready && codeExec != nil && codeExec.HasSecretsResolver(),
	}))
	return newRouter(shellExec, codeExec, langDetector, fsOps, token, mode, busy, recorder, capabilities, service)
}

// newRouter takes the encoded capabilities snapshot separately, so a test can
// exercise the 503 a snapshot failing its own check produces.
func newRouter(
	shellExec *executor.ShellExecutor,
	codeExec *executor.CodeExecutor,
	langDetector *executor.LanguageDetector,
	fsOps *fsops.Ops,
	token string,
	mode string,
	busy *inflight.Gate,
	recorder *audit.Recorder,
	capabilities []byte,
	services ...*secrets.Service,
) chi.Router {
	var service *secrets.Service
	if len(services) > 0 {
		service = services[0]
	}
	if codeExec != nil {
		langDetector = codeExec.LanguageDetector()
	}
	return mountRouter(token, busy, recorder, service, v1Routes{
		health:       makeHealthHandler(mode),
		shell:        makeShellHandler(shellExec),
		code:         makeCodeHandler(codeExec),
		languages:    makeLanguagesHandler(langDetector, mode),
		capabilities: makeCapabilitiesHandler(capabilities),
		files:        func(r chi.Router) { mountFileRoutes(r, fsOps) },
	})
}

type v1Routes struct {
	health, shell, code, languages, capabilities http.HandlerFunc
	files                                        func(chi.Router)
}

func mountRouter(token string, busy *inflight.Gate, recorder *audit.Recorder, service *secrets.Service, routes v1Routes) chi.Router {
	r := chi.NewRouter()
	r.Use(SecretsNoStore)
	r.Use(chimw.Recoverer)
	// Outside the authenticated group so routing and method rejections also
	// finish an event. Recoverer must remain outside this panic-aware boundary.
	r.Use(audit.HTTP(recorder, "rest", restAuditPolicy))

	// Deliberately outside the group below: external monitors poll health every
	// few seconds, and counting that as work would mean the quiet period a
	// restart waits for could never be reached.
	r.Get("/health", routes.health)

	r.Group(func(r chi.Router) {
		r.Use(auth.BearerTokenMiddleware(token))
		r.Use(inflightMiddleware(busy))
		r.Post("/exec/shell", routes.shell)
		r.Post("/exec/code", routes.code)
		r.Get("/languages", routes.languages)
		routes.files(r)
		MountSecretsRoutes(r, service)
	})

	// Its own group so no-store also covers authentication failures.
	r.Group(func(r chi.Router) {
		r.Use(noStore)
		r.Use(auth.BearerTokenMiddleware(token))
		r.Use(inflightMiddleware(busy))
		r.Get("/capabilities", routes.capabilities)
	})

	return r
}
