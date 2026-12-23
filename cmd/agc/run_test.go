package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/client"
)

type httpStep struct {
	method, endpoint string
	handle           func(http.ResponseWriter, *http.Request)
}

// A strict, ordered server: extra, missing or reordered requests fail the test.
func scriptedServer(t *testing.T, steps []httpStep) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	next := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		i := next
		next++
		mu.Unlock()
		if i >= len(steps) {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.Error(w, "unexpected request", 500)
			return
		}
		s := steps[i]
		if r.Method != s.method || r.URL.Path != client.APIPrefix+s.endpoint {
			t.Errorf("request %d: got %s %s, want %s %s", i, r.Method, r.URL.Path, s.method, s.endpoint)
			http.Error(w, "wrong request", 500)
			return
		}
		s.handle(w, r)
	}))
	t.Cleanup(func() {
		srv.Close()
		mu.Lock()
		defer mu.Unlock()
		if next != len(steps) {
			t.Errorf("got %d requests, want %d", next, len(steps))
		}
	})
	return srv
}

func jsonReply(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Error(err)
	}
}

func responseStep(t *testing.T, method, endpoint string, v any) httpStep {
	return httpStep{method, endpoint, func(w http.ResponseWriter, r *http.Request) { jsonReply(t, w, v) }}
}

func fileResponse(v any) any { return map[string]any{"success": true, "data": v} }

func decodeRequest(t *testing.T, r *http.Request, dst any) {
	t.Helper()
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		t.Error(err)
	}
}

func cliExecute(ctx context.Context, args ...string) (string, string, error) {
	var stdout, stderr bytes.Buffer
	cmd := newRootCommand()
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(ctx)
	return stdout.String(), stderr.String(), err
}

func cliExit(err error) int {
	if err == nil {
		return 0
	}
	var exit *exitError
	if errors.As(err, &exit) {
		return exit.code
	}
	return exitFailure
}

func testOptions() (*globalOptions, *bytes.Buffer, *bytes.Buffer) {
	var stdout, stderr bytes.Buffer
	return &globalOptions{out: &printer{stdout: &stdout, stderr: &stderr, format: formatText}}, &stdout, &stderr
}

func testClient(t *testing.T, srv *httptest.Server) *client.Client {
	t.Helper()
	c, err := client.New(client.Options{BaseURL: srv.URL, Timeout: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func writeTestFile(t *testing.T, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(name, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestExecutionTimeoutExitCodePassthrough(t *testing.T) {
	for _, command := range []string{"run", "code"} {
		for _, format := range []string{"text", "json"} {
			t.Run(command+"/"+format, func(t *testing.T) {
				diagnostic := "Execution timed out after 1s (exit_code=124)."
				endpoint := "/exec/shell"
				args := []string{command, "sleep 5"}
				if command == "code" {
					endpoint = "/exec/code"
					args = []string{command, "-l", "python", "import time; time.sleep(5)"}
				}
				srv := scriptedServer(t, []httpStep{responseStep(t, "POST", endpoint, apitypes.ExecResponse{Stdout: "started", Stderr: diagnostic, ExitCode: 124})})
				out, stderr, err := cliExecute(context.Background(), append([]string{"--server", srv.URL, "-o", format}, args...)...)
				if cliExit(err) != 124 {
					t.Fatalf("exit=%d err=%v", cliExit(err), err)
				}
				if format == "json" {
					var res apitypes.ExecResponse
					if err := json.Unmarshal([]byte(out), &res); err != nil || res.ExitCode != 124 || res.Stderr != diagnostic {
						t.Fatalf("response=%q err=%v", out, err)
					}
				} else if out != "started" || stderr != diagnostic {
					t.Fatalf("stdout=%q stderr=%q", out, stderr)
				}
			})
		}
	}
}

func TestHealthDisplaysServerBaseURL(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			srv := scriptedServer(t, []httpStep{
				responseStep(t, "GET", "/health", map[string]any{"status": "ok"}),
				responseStep(t, "GET", "/languages", map[string]any{"mode": "local", "languages": []string{"python"}}),
			})
			out, _, err := cliExecute(context.Background(), "--server", srv.URL+client.APIPrefix, "-o", format, "health")
			if err != nil {
				t.Fatal(err)
			}
			if format == "json" {
				var report healthReport
				if err := json.Unmarshal([]byte(out), &report); err != nil || report.Server != srv.URL {
					t.Fatalf("health report=%q err=%v", out, err)
				}
			} else if !strings.Contains(out, "server: "+srv.URL+"\n") {
				t.Fatalf("health output=%q", out)
			}
		})
	}
}

func TestRunInlineBoundaryRequestSequences(t *testing.T) {
	for _, mode := range []string{modeLocal, modeLocalRestricted, modeDocker} {
		for _, size := range []int{maxInlineCommand, maxInlineCommand + 1} {
			t.Run(fmt.Sprintf("%s/%d", mode, size), func(t *testing.T) {
				body := "#" + strings.Repeat("x", size-1)
				script := filepath.Join(t.TempDir(), "script.sh")
				writeTestFile(t, script, []byte(body))
				var steps []httpStep
				var staged string
				if size > maxInlineCommand {
					steps = append(steps, responseStep(t, "GET", "/languages", map[string]any{"mode": mode}))
					if mode == modeLocal {
						steps = append(steps,
							responseStep(t, "POST", "/file/list_allowed_directories", fileResponse(map[string]any{"directories": []string{"/first allowed/it's here", "/wrong-directory"}})),
							httpStep{"POST", "/file/upload", func(w http.ResponseWriter, r *http.Request) {
								staged = r.URL.Query().Get("path")
								if path.Dir(staged) != "/first allowed/it's here" || !strings.HasPrefix(path.Base(staged), ".agc-stage-") {
									t.Errorf("wrong staging path: %q", staged)
								}
								mr, err := r.MultipartReader()
								if err != nil {
									t.Error(err)
									return
								}
								part, err := mr.NextPart()
								if err != nil {
									t.Error(err)
									return
								}
								got, err := io.ReadAll(part)
								if err != nil || string(got) != body || part.FileName() != path.Base(staged) || part.FormName() != "file" {
									t.Errorf("upload content/filename mismatch: %v", err)
								}
								if _, err := mr.NextPart(); err != io.EOF {
									t.Errorf("extra multipart data: %v", err)
								}
								jsonReply(t, w, fileResponse(map[string]any{"path": staged, "bytes_written": size}))
							}},
						)
					}
				}
				refused := size > maxInlineCommand && mode == modeDocker
				if !refused {
					steps = append(steps, httpStep{"POST", "/exec/shell", func(w http.ResponseWriter, r *http.Request) {
						var req apitypes.ShellRequest
						decodeRequest(t, r, &req)
						want := body
						if staged != "" {
							want = "bash " + shellQuote(staged)
						}
						if req.Command != want || req.Timeout != 2 {
							t.Errorf("wrong shell command or timeout: %d", req.Timeout)
						}
						jsonReply(t, w, apitypes.ExecResponse{Stdout: "ok", ExitCode: 7})
					}})
					if size > maxInlineCommand && mode == modeLocal {
						steps = append(steps, httpStep{"POST", "/file/delete_file", func(w http.ResponseWriter, r *http.Request) {
							var req apitypes.DeleteRequest
							decodeRequest(t, r, &req)
							if req.Path != staged || req.Recursive {
								t.Errorf("wrong cleanup: %+v", req)
							}
							jsonReply(t, w, fileResponse(map[string]any{}))
						}})
					}
				}
				srv := scriptedServer(t, steps)
				out, _, err := cliExecute(context.Background(), "--server", srv.URL, "run", "--file", script, "--timeout", "1500ms")
				if refused {
					if cliExit(err) != exitFailure || !strings.Contains(err.Error(), "agc upload") || !strings.Contains(err.Error(), script) {
						t.Fatalf("docker refusal: %v", err)
					}
				} else if cliExit(err) != 7 || out != "ok" {
					t.Fatalf("exit=%d output=%q err=%v", cliExit(err), out, err)
				}
			})
		}
	}
}

func TestStagingFailuresAndDryRun(t *testing.T) {
	for _, failure := range []string{"mode-probe", "unknown-mode", "dirs-probe", "no-dirs", "upload", "exec", "cleanup", "cleanup-success", "dry-run"} {
		t.Run(failure, func(t *testing.T) {
			var staged string
			var steps []httpStep
			exitCode := 23
			if failure == "cleanup-success" {
				exitCode = 0
			}
			fail := func(w http.ResponseWriter, r *http.Request) { http.Error(w, "injected failure", 500) }
			mode := modeLocal
			if failure == "unknown-mode" {
				mode = "future-mode"
			}
			langs := responseStep(t, "GET", "/languages", map[string]any{"mode": mode})
			if failure == "mode-probe" {
				langs.handle = fail
			}
			steps = append(steps, langs)
			if failure != "mode-probe" && failure != "unknown-mode" {
				dirs := []string{"/first"}
				if failure == "no-dirs" {
					dirs = nil
				}
				dirStep := responseStep(t, "POST", "/file/list_allowed_directories", fileResponse(map[string]any{"directories": dirs}))
				if failure == "dirs-probe" {
					dirStep.handle = fail
				}
				steps = append(steps, dirStep)
				if failure != "dirs-probe" && failure != "no-dirs" && failure != "dry-run" {
					steps = append(steps, httpStep{"POST", "/file/upload", func(w http.ResponseWriter, r *http.Request) {
						staged = r.URL.Query().Get("path")
						if _, err := io.Copy(io.Discard, r.Body); err != nil {
							t.Error(err)
						}
						if failure == "upload" {
							fail(w, r)
							return
						}
						jsonReply(t, w, fileResponse(map[string]any{"path": staged}))
					}})
					if failure != "upload" {
						exec := responseStep(t, "POST", "/exec/shell", apitypes.ExecResponse{ExitCode: exitCode})
						if failure == "exec" {
							exec.handle = fail
						}
						steps = append(steps, exec, httpStep{"POST", "/file/delete_file", func(w http.ResponseWriter, r *http.Request) {
							var req apitypes.DeleteRequest
							decodeRequest(t, r, &req)
							if req.Path != staged || req.Recursive {
								t.Errorf("wrong cleanup: %+v", req)
							}
							if strings.HasPrefix(failure, "cleanup") {
								fail(w, r)
								return
							}
							jsonReply(t, w, fileResponse(map[string]any{}))
						}})
					}
				}
			}
			if failure == "dry-run" {
				steps = nil
			}
			srv := scriptedServer(t, steps)
			opts, stdout, stderr := testOptions()
			err := runShell(context.Background(), testClient(t, srv), opts, source{content: strings.Repeat("x", maxInlineCommand+1)}, 0, execOptions{}, failure == "dry-run")
			if failure == "dry-run" {
				if err != nil || !strings.Contains(stdout.String(), "no network in dry run") || stderr.Len() != 0 {
					t.Fatalf("dry-run: %v %s %s", err, stdout, stderr)
				}
			} else if strings.HasPrefix(failure, "cleanup") {
				if cliExit(err) != exitCode || !strings.Contains(stderr.String(), "could not remove the staged script "+staged) {
					t.Fatalf("cleanup lost exit code/warning: %v %s", err, stderr)
				}
			} else {
				want := map[string]string{"mode-probe": "execution mode could not be determined", "unknown-mode": "unknown execution mode", "dirs-probe": "allowed directories could not be read", "no-dirs": "allows no directories", "upload": "stage the command", "exec": "500"}[failure]
				if cliExit(err) != exitFailure || !strings.Contains(err.Error(), want) {
					t.Fatalf("want %q failure, got %v", want, err)
				}
			}
		})
	}
}

func TestCancellationStillCleansStagedCommand(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var uploaded, deleted string
	srv := scriptedServer(t, []httpStep{
		responseStep(t, "GET", "/languages", map[string]any{"mode": modeLocal}),
		responseStep(t, "POST", "/file/list_allowed_directories", fileResponse(map[string]any{"directories": []string{"/allowed"}})),
		{"POST", "/file/upload", func(w http.ResponseWriter, r *http.Request) {
			uploaded = r.URL.Query().Get("path")
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Error(err)
			}
			jsonReply(t, w, fileResponse(map[string]any{"path": uploaded}))
		}},
		{"POST", "/exec/shell", func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Error(err)
			}
			cancel()
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
				t.Error("execution request not cancelled")
			}
		}},
		{"POST", "/file/delete_file", func(w http.ResponseWriter, r *http.Request) {
			var req apitypes.DeleteRequest
			decodeRequest(t, r, &req)
			deleted = req.Path
			if r.Context().Err() != nil {
				t.Error("cleanup inherited cancellation")
			}
			jsonReply(t, w, fileResponse(map[string]any{}))
		}},
	})
	opts, _, stderr := testOptions()
	err := runShell(ctx, testClient(t, srv), opts, source{content: strings.Repeat("x", maxInlineCommand+1)}, 0, execOptions{}, false)
	if !errors.Is(err, context.Canceled) || uploaded == "" || deleted != uploaded || strings.Contains(stderr.String(), "could not remove") {
		t.Fatalf("err=%v uploaded=%q deleted=%q stderr=%s", err, uploaded, deleted, stderr)
	}
}

func TestReadMultiPartialFailureFormats(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		for _, failed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%t", format, failed), func(t *testing.T) {
				files := []map[string]any{{"path": "/good", "content": "readable", "encoding": "utf-8"}, {"path": "/other", "content": "other"}}
				if failed {
					files[1] = map[string]any{"path": "/other", "error": "not found"}
				}
				srv := scriptedServer(t, []httpStep{{"POST", "/file/read_multiple_files", func(w http.ResponseWriter, r *http.Request) {
					var req apitypes.MultiReadRequest
					decodeRequest(t, r, &req)
					if !reflect.DeepEqual(req.Paths, []string{"/good", "/other"}) {
						t.Errorf("paths: %v", req.Paths)
					}
					jsonReply(t, w, fileResponse(map[string]any{"files": files}))
				}}})
				stdout, _, err := cliExecute(context.Background(), "--server", srv.URL, "fs", "read-multi", "/good", "/other", "-o", format)
				wantExit := 0
				if failed {
					wantExit = exitFailure
				}
				if cliExit(err) != wantExit || !strings.Contains(stdout, "readable") {
					t.Fatalf("exit=%d out=%s err=%v", cliExit(err), stdout, err)
				}
				if failed && !strings.Contains(err.Error(), "1 of 2 files could not be read") {
					t.Fatal(err)
				}
				if format == "json" {
					var got []map[string]any
					if err := json.Unmarshal([]byte(stdout), &got); err != nil || len(got) != 2 {
						t.Fatalf("invalid JSON: %s %v", stdout, err)
					}
				}
			})
		}
	}
}
