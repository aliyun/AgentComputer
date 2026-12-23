package api

import (
	"encoding/json"
	"log"
	"net/http"
	"time"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/audit"
	"agentcomputer/internal/executor"
	"agentcomputer/internal/fsops"
	"agentcomputer/internal/fstypes"
)

// capabilityInputs are read together from the effective runtime.
type capabilityInputs struct {
	mode                                    string     // cfg.Mode, the value /languages reports
	serverVersion                           string     // version.Version
	shellEnabled                            bool       // shellExec != nil
	codeEnabled                             bool       // codeExec != nil
	files                                   *fsops.Ops // nil when the filesystem is disabled
	secretsReady, shellSecrets, codeSecrets bool
}

// buildCapabilities derives the snapshot from the constants and methods the
// executors and file operations actually use, so it cannot drift from a
// separately maintained copy. If an executor limit ever becomes configurable,
// this must read the effective value from the instance instead.
func buildCapabilities(in capabilityInputs) apitypes.CapabilitiesResponse {
	filesEnabled := in.files != nil
	feature := func(supported, enabled bool) apitypes.FeatureState {
		return apitypes.FeatureState{Supported: supported, Enabled: supported && enabled}
	}

	caps := apitypes.CapabilitiesResponse{
		APIVersion:    apitypes.CapabilitiesAPIVersion,
		ServerVersion: in.serverVersion,
		Mode:          in.mode,
		Features: map[string]apitypes.FeatureState{
			"secrets":       feature(in.secretsReady, in.secretsReady),
			"shell.secrets": feature(in.secretsReady && in.shellSecrets, in.shellEnabled && in.shellSecrets),
			"code.secrets":  feature(in.secretsReady && in.codeSecrets, in.codeEnabled && in.codeSecrets),
			// Both exec routes are always registered, and the files contract is
			// always implemented; what varies is whether each is switched on.
			apitypes.FeatureShell: feature(true, in.shellEnabled),
			apitypes.FeatureCode:  feature(true, in.codeEnabled),
			apitypes.FeatureFiles: feature(true, filesEnabled),
			// cwd and env run end to end in all three modes (fe1a7ee,
			// tests/test_exec_cwd_env.py). A mode that loses that path must
			// report false here, not merely decode the fields.
			apitypes.FeatureShellCwd: feature(true, in.shellEnabled),
			apitypes.FeatureShellEnv: feature(true, in.shellEnabled),
			apitypes.FeatureCodeCwd:  feature(true, in.codeEnabled),
			apitypes.FeatureCodeEnv:  feature(true, in.codeEnabled),
			// Not implemented yet; reported explicitly rather than omitted.
			apitypes.FeatureShellStructuredResult: feature(false, false),
			apitypes.FeatureCodeStructuredResult:  feature(false, false),
		},
	}

	if in.shellEnabled {
		caps.Limits.Shell = &apitypes.ExecLimits{
			DefaultTimeoutSeconds: wholeSeconds(executor.DefaultShellTimeout),
			MaxTimeoutSeconds:     wholeSeconds(executor.MaxShellTimeout),
			StdoutMaxBytes:        executor.MaxShellOutputLength,
			StderrMaxBytes:        executor.MaxShellOutputLength,
		}
	}
	if in.codeEnabled {
		caps.Limits.Code = &apitypes.ExecLimits{
			DefaultTimeoutSeconds: wholeSeconds(executor.DefaultCodeTimeout),
			MaxTimeoutSeconds:     wholeSeconds(executor.MaxCodeTimeout),
			StdoutMaxBytes:        executor.MaxCodeOutputLength,
			StderrMaxBytes:        executor.MaxCodeOutputLength,
		}
	}
	if filesEnabled {
		upload := apitypes.UploadLimit{Unlimited: true}
		if limit := in.files.MaxUploadSize(); limit > 0 {
			upload = apitypes.UploadLimit{MaxBytes: &limit}
		}
		caps.Limits.Files = &apitypes.FileLimits{
			TextReadMaxBytes:      fstypes.MaxInlineSize,
			Base64ReadMaxBytes:    fstypes.MaxBase64Size,
			ReadManyMaxPaths:      fstypes.MaxReadMultipleFiles,
			GrepDefaultMaxResults: fstypes.MaxSearchResults,
			GrepMaxFileBytes:      fstypes.MaxSearchableSize,
			Upload:                upload,
		}
	}
	return caps
}

func wholeSeconds(d time.Duration) int { return int(d / time.Second) }

// encodeCapabilities validates and serializes the snapshot. It returns
// nil when the snapshot fails its own contract, which is a programming error:
// the route then answers 503 while every other endpoint keeps working.
func encodeCapabilities(caps apitypes.CapabilitiesResponse) []byte {
	if err := caps.Validate(); err != nil {
		log.Printf("capabilities snapshot is inconsistent, GET /capabilities will return 503: %v", err)
		return nil
	}
	body, err := json.Marshal(caps)
	if err != nil {
		log.Printf("capabilities snapshot cannot be encoded, GET /capabilities will return 503: %v", err)
		return nil
	}
	return append(body, '\n')
}

// makeCapabilitiesHandler closes over nothing but the pre-encoded snapshot. It
// holds no executor, runner or fsops reference, so it cannot acquire, create
// or wake a Computer or touch the filesystem — by construction, not by care.
func makeCapabilitiesHandler(body []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { writeCapabilities(w, r, body) }
}

func writeCapabilities(w http.ResponseWriter, r *http.Request, body []byte) {
	if body == nil {
		audit.Outcome(r.Context(), audit.Failure, "unavailable")
		writeJSON(w, http.StatusServiceUnavailable, apitypes.ErrorResponse{Error: "capabilities are unavailable"})
		return
	}
	audit.Outcome(r.Context(), audit.Success, "")
	h := w.Header()
	h.Set("Vary", "Authorization")
	h.Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// noStore marks responses uncacheable before the next layer runs, including
// authentication failures and handler errors.
func noStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}
