package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/client"
)

func secretCapsReply(t *testing.T) httpStep {
	return httpStep{"GET", "/capabilities", func(w http.ResponseWriter, r *http.Request) {
		features := map[string]apitypes.FeatureState{}
		for _, key := range apitypes.RequiredFeatures() {
			features[key] = apitypes.FeatureState{Supported: true, Enabled: true}
		}
		features[apitypes.FeatureFiles] = apitypes.FeatureState{Supported: true}
		features[apitypes.FeatureShellStructuredResult] = apitypes.FeatureState{}
		features[apitypes.FeatureCodeStructuredResult] = apitypes.FeatureState{}
		for _, key := range []string{"secrets", "shell.secrets", "code.secrets"} {
			features[key] = apitypes.FeatureState{Supported: true, Enabled: true}
		}
		limits := &apitypes.ExecLimits{DefaultTimeoutSeconds: 1, MaxTimeoutSeconds: 2, StdoutMaxBytes: 3, StderrMaxBytes: 3}
		w.Header().Set("Cache-Control", "private, max-age=60")
		jsonReply(t, w, apitypes.CapabilitiesResponse{APIVersion: "v1", ServerVersion: "test", Mode: modeLocal, Features: features, Limits: apitypes.CapabilityLimits{Shell: limits, Code: limits}})
	}}
}

func cliSecretInfo() apitypes.SecretInfo {
	return apitypes.SecretInfo{ID: "sec_test", Name: "test-key", Version: 1, ETag: `"sec_test:1"`, CreatedAt: "2026-12-01T00:00:00Z", UpdatedAt: "2026-12-01T00:00:00Z"}
}

func executeSecretInput(input string, args ...string) (string, string, error) {
	var out, stderr bytes.Buffer
	cmd := newRootCommand()
	cmd.SetOut(&out)
	cmd.SetErr(&stderr)
	cmd.SetIn(strings.NewReader(input))
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(context.Background())
	return out.String(), stderr.String(), err
}

func TestCLISecretCreateSourcesAndOutput(t *testing.T) {
	const value = "temporary-input=雪\n\n"
	for _, format := range []string{"text", "json"} {
		for _, fileInput := range []bool{true, false} {
			t.Run(format+map[bool]string{true: "/file", false: "/stdin"}[fileInput], func(t *testing.T) {
				srv := scriptedServer(t, []httpStep{secretCapsReply(t), {"POST", "/secrets", func(w http.ResponseWriter, r *http.Request) {
					var body map[string]string
					decodeRequest(t, r, &body)
					if body["value"] != value {
						t.Error("input bytes changed")
					}
					jsonReply(t, w, cliSecretInfo())
				}}})
				args := []string{"--server", srv.URL, "--output", format, "--verbose", "secrets", "create", "test-key"}
				if fileInput {
					file := filepath.Join(t.TempDir(), "value")
					if err := os.WriteFile(file, []byte(value), 0600); err != nil {
						t.Fatal(err)
					}
					args = append(args, "--value-file", file)
				} else {
					args = append(args, "--value-stdin")
				}
				out, stderr, err := executeSecretInput(value, args...)
				if err != nil || strings.Contains(out+stderr, "temporary-input") || !strings.Contains(out, "test-key") {
					t.Fatalf("unsafe create output: %v", err)
				}
				if format == "json" {
					var body map[string]any
					if json.Unmarshal([]byte(out), &body) != nil || body["value"] != nil {
						t.Fatal("invalid metadata output")
					}
				}
			})
		}
	}
}

func TestCLISecretConditionalUpdateAndDelete(t *testing.T) {
	for _, action := range []string{"update", "delete"} {
		info := cliSecretInfo()
		method := "PATCH"
		if action == "delete" {
			method = "DELETE"
		}
		srv := scriptedServer(t, []httpStep{secretCapsReply(t), responseStep(t, "GET", "/secrets/test-key", info), {method, "/secrets/test-key", func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("If-Match") != info.ETag {
				t.Error("missing exact ETag")
			}
			if action == "update" {
				var body map[string]string
				decodeRequest(t, r, &body)
				if len(body) != 1 || body["description"] != "" {
					t.Error("description-only update sent a value")
				}
				jsonReply(t, w, info)
			} else {
				w.WriteHeader(204)
			}
		}}})
		args := []string{"--server", srv.URL, "--quiet", "--output", "json", "secrets", action, "test-key"}
		if action == "update" {
			args = append(args, "--description", "")
		} else {
			args = append(args, "--yes")
		}
		out, stderr, err := executeSecretInput("", args...)
		if err != nil || stderr != "" || out == "" {
			t.Fatalf("%s failed: %v", action, err)
		}
	}
}

func TestCLISecretInputsRejectedLocally(t *testing.T) {
	for _, args := range [][]string{
		{"secrets", "create", "test-key"},
		{"secrets", "update", "test-key"},
		{"secrets", "delete", "test-key"},
		{"secrets", "create", "test-key", "plaintext"},
		{"secrets", "create", "test-key", "--value", "plaintext"},
		{"secrets", "create", "test-key", "--value-file", "x", "--value-stdin"},
		{"secrets", "create", "UPPER", "--value-stdin"},
	} {
		_, _, err := executeSecretInput("fake", args...)
		if err == nil {
			t.Fatal("invalid invocation accepted")
		}
	}
	for _, value := range []string{"", "a\x00b", string([]byte{0xff}), strings.Repeat("x", 8193), strings.Repeat("雪", 2731)} {
		if _, err := readSecretLimited(strings.NewReader(value)); err == nil {
			t.Fatal("invalid value accepted")
		}
	}
	for _, value := range []string{" ", "\n", strings.Repeat("x", 8192), strings.Repeat("雪", 2730) + "ab"} {
		got, err := readSecretLimited(strings.NewReader(value))
		if err != nil || got != value {
			t.Fatal("valid input not preserved")
		}
	}
}

func TestCLISecretWriteDoesNotAdoptLocalEnvironment(t *testing.T) {
	const marker = "fake-local-environment-value-not-a-secret"
	for _, key := range []string{"SECRET_VALUE", "AGENT_COMPUTER_SECRET_VALUE", "AGC_SECRET_VALUE", "API_KEY", "OPENAI_API_KEY", "TEST_KEY", "test-key", "TEST_KEY_VALUE", "SECRET_TEST_KEY"} {
		t.Setenv(key, marker)
	}
	for _, action := range []string{"create", "update"} {
		for _, source := range []string{"none", "value-flag", "positional-value"} {
			t.Run(action+"/"+source, func(t *testing.T) {
				var requests atomic.Int32
				srv := scriptedServer(t, nil)
				handler := srv.Config.Handler
				srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					handler.ServeHTTP(w, r)
				})
				args := []string{"--server", srv.URL, "--token", "fake-cli-test-token", "--verbose", "secrets", action, "test-key"}
				want := "secret value input requires a TTY; use --value-file or --value-stdin in automation"
				if source == "value-flag" {
					args = append(args, "--value", marker)
					want = "unknown flag: --value"
				} else if source == "positional-value" {
					args = append(args, marker)
					want = "accepts 1 arg(s), received 2"
				}
				out, stderr, err := executeSecretInput(marker, args...)
				srv.Close()
				t.Logf("stage=local-rejection requests=%d capabilities=0 crud=0", requests.Load())
				if requests.Load() != 0 || err == nil || err.Error() != want {
					t.Fatalf("local rejection failed: requests=%d error=%v", requests.Load(), err)
				}
				if strings.Contains(out+stderr+err.Error(), marker) {
					t.Fatal("local value leaked")
				}
			})
		}
	}
}

func TestCLISecretManagementRedirectsNotReplayed(t *testing.T) {
	const inputMarker = "fake-redirect-input-value"
	const bodyMarker = "fake-redirect-response-body"
	const locationMarker = "fake-redirect-location-path"
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		for _, action := range []string{"create", "update", "delete"} {
			t.Run(fmt.Sprintf("%d/%s", status, action), func(t *testing.T) {
				var requests, capabilities, metadata, writes, targetRequests atomic.Int32
				target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					targetRequests.Add(1)
					w.WriteHeader(http.StatusNoContent)
				}))
				defer target.Close()
				info := cliSecretInfo()
				caps := secretCapsReply(t)
				capsHandler := caps.handle
				caps.handle = func(w http.ResponseWriter, r *http.Request) {
					capabilities.Add(1)
					capsHandler(w, r)
				}
				steps := []httpStep{caps}
				method, endpoint := http.MethodPost, "/secrets"
				if action != "create" {
					steps = append(steps, httpStep{http.MethodGet, "/secrets/test-key", func(w http.ResponseWriter, r *http.Request) {
						metadata.Add(1)
						jsonReply(t, w, info)
					}})
					method, endpoint = http.MethodPatch, "/secrets/test-key"
					if action == "delete" {
						method = http.MethodDelete
					}
				}
				steps = append(steps, httpStep{method, endpoint, func(w http.ResponseWriter, r *http.Request) {
					writes.Add(1)
					if action != "create" && r.Header.Get("If-Match") != info.ETag {
						t.Error("missing exact metadata ETag")
					}
					if action != "delete" {
						var body map[string]string
						decodeRequest(t, r, &body)
						if body["value"] != inputMarker {
							t.Error("explicit input value changed")
						}
					}
					w.Header().Set("Location", target.URL+"/"+locationMarker)
					w.Header().Set("Content-Type", "text/html")
					w.WriteHeader(status)
					_, _ = w.Write([]byte("<html>" + bodyMarker + "</html>"))
				}})
				srv := scriptedServer(t, steps)
				handler := srv.Config.Handler
				srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					handler.ServeHTTP(w, r)
				})
				args := []string{"--server", srv.URL, "--token", "fake-cli-test-token", "--verbose", "secrets", action, "test-key"}
				if action == "delete" {
					args = append(args, "--yes")
				} else {
					args = append(args, "--value-stdin")
				}
				var out, stderr string
				var err error
				func() {
					defer func() {
						if recovered := recover(); recovered != nil {
							t.Errorf("CLI panicked instead of returning a safe error: %v", recovered)
						}
					}()
					out, stderr, err = executeSecretInput(inputMarker, args...)
				}()
				srv.Close()
				target.Close()
				wantMetadata := int32(0)
				if action != "create" {
					wantMetadata = 1
				}
				t.Logf("stage=redirect status=%d requests=%d capabilities=%d metadata=%d writes=%d target=%d", status, requests.Load(), capabilities.Load(), metadata.Load(), writes.Load(), targetRequests.Load())
				if requests.Load() != 2+wantMetadata || capabilities.Load() != 1 || metadata.Load() != wantMetadata || writes.Load() != 1 || targetRequests.Load() != 0 {
					t.Fatal("redirect followed, replayed, or required stage missing")
				}
				want := fmt.Sprintf("%s %s: %d %s: secret management request failed", method, endpoint, status, http.StatusText(status))
				if err == nil || err.Error() != want {
					t.Fatalf("unexpected redirect error: %v", err)
				}
				for _, marker := range []string{inputMarker, bodyMarker, locationMarker, target.URL} {
					if strings.Contains(out+stderr+err.Error(), marker) {
						t.Fatal("redirect content leaked")
					}
				}
			})
		}
	}
}

func TestCLISecretReferenceValidation(t *testing.T) {
	for _, args := range [][]string{
		{"--secret", "KEY"}, {"--secret", "=test-key"}, {"--secret", "KEY="},
		{"--secret", "KEY=UPPER"}, {"--secret", "BAD-NAME=test-key"},
		{"--secret", "KEY=test-key", "--secret", "KEY=other"},
		{"--env", "KEY=ordinary", "--secret", "KEY=test-key"},
		{"--secret", "PWD=test-key"}, {"--secret", "TMPDIR=test-key"},
	} {
		srv := scriptedServer(t, nil)
		full := append([]string{"--server", srv.URL, "code", "-l", "python"}, args...)
		full = append(full, "print(1)")
		if _, _, err := cliExecute(context.Background(), full...); err == nil {
			t.Fatal("invalid references accepted")
		}
	}
}

func TestCLISecretExecutionAndLongDryRun(t *testing.T) {
	for _, command := range []string{"run", "code"} {
		endpoint := "/exec/shell"
		if command == "code" {
			endpoint = "/exec/code"
		}
		srv := scriptedServer(t, []httpStep{secretCapsReply(t), {"POST", endpoint, func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			decodeRequest(t, r, &body)
			if refs, ok := body["secrets"].(map[string]any); !ok || refs["KEY"] != "test-key" {
				t.Error("reference lost")
			}
			jsonReply(t, w, apitypes.ExecResponse{Stdout: "ok"})
		}}})
		args := []string{"--server", srv.URL, command, "--secret", "KEY=test-key"}
		if command == "code" {
			args = append(args, "-l", "python")
		}
		args = append(args, "true")
		if _, _, err := cliExecute(context.Background(), args...); err != nil {
			t.Fatal(err)
		}
	}
	srv := scriptedServer(t, nil)
	out, _, err := cliExecute(context.Background(), "--server", srv.URL, "run", "--secret", "KEY=test-key", "--dry-run", strings.Repeat("x", maxInlineCommand+1))
	if err != nil || !strings.Contains(out, "KEY=test-key") || !strings.Contains(out, "no network") {
		t.Fatalf("dry run contacted server or lost refs: %v", err)
	}
}

func TestCLISecretLongStagingPreservesReferences(t *testing.T) {
	var staged string
	srv := scriptedServer(t, []httpStep{
		secretCapsReply(t),
		responseStep(t, "GET", "/languages", map[string]any{"mode": modeLocal}),
		responseStep(t, "POST", "/file/list_allowed_directories", fileResponse(map[string]any{"directories": []string{"/allowed"}})),
		{"POST", "/file/upload", func(w http.ResponseWriter, r *http.Request) {
			staged = r.URL.Query().Get("path")
			jsonReply(t, w, fileResponse(map[string]any{"path": staged}))
		}},
		shellExecStep(t, func(req apitypes.ShellRequest) {
			if req.Command != "bash "+shellQuote(staged) || req.Secrets["KEY"] != "test-key" || len(req.Secrets) != 1 {
				t.Error("long command lost secret references")
			}
		}),
		responseStep(t, "POST", "/file/delete_file", fileResponse(map[string]any{})),
	})
	opts, _, _ := testOptions()
	if err := runShell(context.Background(), testClient(t, srv), opts, source{content: strings.Repeat("x", maxInlineCommand+1)}, 0,
		execOptions{secrets: map[string]string{"KEY": "test-key"}}, false); err != nil {
		t.Fatal(err)
	}
}

func TestCLISecretCodeFilePreservesReferences(t *testing.T) {
	file := filepath.Join(t.TempDir(), "script.py")
	if err := os.WriteFile(file, []byte("print(1)\n"), 0600); err != nil {
		t.Fatal(err)
	}
	srv := scriptedServer(t, []httpStep{secretCapsReply(t), {"POST", "/exec/code", func(w http.ResponseWriter, r *http.Request) {
		var req apitypes.CodeRequest
		decodeRequest(t, r, &req)
		if req.Code != "print(1)\n" || req.Language != "python" || req.Secrets["KEY"] != "test-key" {
			t.Error("code file lost reference/source")
		}
		jsonReply(t, w, apitypes.ExecResponse{})
	}}})
	if _, _, err := cliExecute(context.Background(), "--server", srv.URL, "code", "--file", file, "--secret", "KEY=test-key"); err != nil {
		t.Fatal(err)
	}
}

func TestCLISecretManagementErrorsSafe(t *testing.T) {
	srv := scriptedServer(t, []httpStep{secretCapsReply(t), {"POST", "/secrets", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(503)
		_, _ = w.Write([]byte(`{"error":"temporary-value","error_type":"secrets_unavailable"}`))
	}}})
	out, stderr, err := executeSecretInput("temporary-value", "--server", srv.URL, "--verbose", "secrets", "create", "test-key", "--value-stdin")
	if err == nil || strings.Contains(out+stderr+err.Error(), "temporary-value") || !strings.Contains(err.Error(), "outcome unknown") {
		t.Fatalf("unsafe management failure: %v", err)
	}
	const inputMarker = "fake-management-input-value"
	const bodyMarker = "fake-management-response-body"
	const typeMarker = "fake-unknown-error-type"
	for _, action := range []string{"get", "create", "update", "delete"} {
		for _, status := range []int{503, 400, 401, 409, 412} {
			for _, boundary := range []string{"json-known", "json-unknown", "html"} {
				t.Run(fmt.Sprintf("%s/%d/%s", action, status, boundary), func(t *testing.T) {
					var requests, capabilities, metadata, management atomic.Int32
					info := cliSecretInfo()
					caps := secretCapsReply(t)
					capsHandler := caps.handle
					caps.handle = func(w http.ResponseWriter, r *http.Request) {
						capabilities.Add(1)
						capsHandler(w, r)
					}
					steps := []httpStep{caps}
					method, endpoint := http.MethodGet, "/secrets/test-key"
					if action == "create" {
						method, endpoint = http.MethodPost, "/secrets"
					} else if action == "update" || action == "delete" {
						steps = append(steps, httpStep{http.MethodGet, endpoint, func(w http.ResponseWriter, r *http.Request) {
							metadata.Add(1)
							jsonReply(t, w, info)
						}})
						method = http.MethodPatch
						if action == "delete" {
							method = http.MethodDelete
						}
					}
					knownType := map[int]string{503: "secrets_unavailable", 400: "invalid_argument", 401: "forbidden", 409: "secret_already_exists", 412: "secret_version_conflict"}[status]
					steps = append(steps, httpStep{method, endpoint, func(w http.ResponseWriter, r *http.Request) {
						management.Add(1)
						if (action == "update" || action == "delete") && r.Header.Get("If-Match") != info.ETag {
							t.Error("missing exact metadata ETag")
						}
						if action == "create" || action == "update" {
							var body map[string]string
							decodeRequest(t, r, &body)
							if body["value"] != inputMarker {
								t.Error("explicit input value changed")
							}
						}
						w.Header().Set("Content-Type", "application/json")
						if boundary == "html" {
							w.Header().Set("Content-Type", "text/html")
						}
						w.WriteHeader(status)
						if boundary == "html" {
							_, _ = w.Write([]byte("<html>" + bodyMarker + inputMarker + typeMarker + "</html>"))
						} else {
							errorType := knownType
							if boundary == "json-unknown" {
								errorType = typeMarker
							}
							jsonReply(t, w, map[string]any{"error": bodyMarker + inputMarker, "error_type": errorType, "message": bodyMarker, "data": map[string]any{"path": bodyMarker, "retryable": true, "errno_name": bodyMarker}})
						}
					}})
					srv := scriptedServer(t, steps)
					handler := srv.Config.Handler
					srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						requests.Add(1)
						handler.ServeHTTP(w, r)
					})
					args := []string{"--server", srv.URL, "--token", "fake-cli-test-token", "--verbose", "secrets", action, "test-key"}
					if action == "delete" {
						args = append(args, "--yes")
					} else if action != "get" {
						args = append(args, "--value-stdin")
					}
					var out, stderr string
					var err error
					func() {
						defer func() {
							if recovered := recover(); recovered != nil {
								t.Errorf("CLI panicked instead of returning a safe error: %v", recovered)
							}
						}()
						out, stderr, err = executeSecretInput(inputMarker, args...)
					}()
					srv.Close()
					wantMetadata := int32(0)
					if action == "update" || action == "delete" {
						wantMetadata = 1
					}
					t.Logf("stage=management-error status=%d boundary=%s requests=%d capabilities=%d metadata=%d management=%d", status, boundary, requests.Load(), capabilities.Load(), metadata.Load(), management.Load())
					if requests.Load() != 2+wantMetadata || capabilities.Load() != 1 || metadata.Load() != wantMetadata || management.Load() != 1 {
						t.Fatal("management request replayed or required stage missing")
					}
					message := "secret management request failed"
					unknown := action != "get" && status == 503
					if unknown {
						message += "; outcome unknown; verify before writing again"
					}
					want := fmt.Sprintf("%s %s: %d %s: %s", method, endpoint, status, http.StatusText(status), message)
					if err == nil || err.Error() != want {
						t.Fatalf("unsafe management failure: %v", err)
					}
					apiErr, ok := client.AsAPIError(err)
					wantType := ""
					if boundary == "json-known" {
						wantType = knownType
					}
					if !ok || apiErr.StatusCode != status || string(apiErr.Type) != wantType || apiErr.OutcomeUnknown != unknown || apiErr.Body != "" || apiErr.Path != "" || apiErr.ErrnoName != "" || apiErr.Retryable {
						t.Fatal("unsafe management error fields")
					}
					for _, marker := range []string{inputMarker, bodyMarker, typeMarker} {
						if strings.Contains(out+stderr+err.Error(), marker) {
							t.Fatal("management response or input leaked")
						}
					}
				})
			}
		}
	}
}
