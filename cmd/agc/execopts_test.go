package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/client"
)

// capsReply answers GET /capabilities with a valid snapshot in which every
// cwd/env feature is supported and enabled, except those in off, which are
// supported but disabled. It is cacheable, as the real server's is, so the
// execution that follows reuses it.
func capsReply(t *testing.T, off ...string) httpStep {
	return capsReplyWithCacheControl(t, "private, max-age=60", off...)
}

func capsReplyWithCacheControl(t *testing.T, cacheControl string, off ...string) httpStep {
	return httpStep{"GET", "/capabilities", func(w http.ResponseWriter, r *http.Request) {
		features := map[string]apitypes.FeatureState{}
		for _, key := range apitypes.RequiredFeatures() {
			features[key] = apitypes.FeatureState{Supported: true, Enabled: true}
		}
		features[apitypes.FeatureShellStructuredResult] = apitypes.FeatureState{}
		features[apitypes.FeatureCodeStructuredResult] = apitypes.FeatureState{}
		features[apitypes.FeatureFiles] = apitypes.FeatureState{Supported: true}
		for _, key := range off {
			features[key] = apitypes.FeatureState{Supported: true}
		}
		limits := &apitypes.ExecLimits{DefaultTimeoutSeconds: 1, MaxTimeoutSeconds: 2, StdoutMaxBytes: 3, StderrMaxBytes: 3}
		if cacheControl != "" {
			w.Header().Set("Cache-Control", cacheControl)
		}
		jsonReply(t, w, apitypes.CapabilitiesResponse{
			APIVersion: "v1", ServerVersion: "test", Mode: modeLocal, Features: features,
			Limits: apitypes.CapabilityLimits{Shell: limits, Code: limits},
		})
	}}
}

// The files feature is reported off in capsReply, so its limits are null.
func TestCapsReplyIsValid(t *testing.T) {
	srv := scriptedServer(t, []httpStep{capsReply(t)})
	if _, err := testClient(t, srv).Capabilities(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func shellExecStep(t *testing.T, check func(apitypes.ShellRequest)) httpStep {
	return httpStep{"POST", "/exec/shell", func(w http.ResponseWriter, r *http.Request) {
		var req apitypes.ShellRequest
		decodeRequest(t, r, &req)
		check(req)
		jsonReply(t, w, apitypes.ExecResponse{Stdout: "ok"})
	}}
}

func TestEnvFlagValuesAreLiteral(t *testing.T) {
	t.Setenv("AGC_TEST_FROM_LOCAL", "local,value=1")
	want := map[string]string{
		"LIST":                "a,b",
		"EQ":                  "x=y=z",
		"EMPTY":               "",
		"NL":                  "line1\nline2",
		"AGC_TEST_FROM_LOCAL": "local,value=1",
		"TMPDIR":              "/x", // reserved for code only
	}
	srv := scriptedServer(t, []httpStep{capsReply(t), shellExecStep(t, func(req apitypes.ShellRequest) {
		if req.Cwd == nil || *req.Cwd != "/work dir" || !reflect.DeepEqual(req.Env, want) || req.Command != "true" {
			t.Errorf("request = %+v", req)
		}
	})})
	out, _, err := cliExecute(context.Background(), "--server", srv.URL, "run", "--cwd", "/work dir",
		"--env", "LIST=a,b", "--env", "EQ=x=y=z", "--env", "EMPTY=", "--env", "NL=line1\nline2",
		"--env", "AGC_TEST_FROM_LOCAL", "--env", "TMPDIR=/x", "true")
	if err != nil || out != "ok" {
		t.Fatalf("out=%q err=%v", out, err)
	}
}

func TestEnvDuplicateCheckedBeforeLocalLookup(t *testing.T) {
	const name = "AGC_TEST_DUPLICATE_LOCAL"
	t.Setenv(name, "unused") // Restore any original value at test cleanup.
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"run", "code"} {
		for _, tc := range []struct {
			name, first, want string
		}{
			{"explicit value", name + "=hidden-value", "invalid --env #2: sets the same variable as --env #1"},
			{"explicit empty", name + "=", "invalid --env #2: sets the same variable as --env #1"},
			// An invalid first entry still fails immediately, before any duplicate exists.
			{"first entry unset", name, "invalid --env #1: no value given, and the variable is not set in the local environment"},
		} {
			t.Run(command+"/"+tc.name, func(t *testing.T) {
				srv := scriptedServer(t, nil)
				args := []string{"--server", srv.URL, command}
				if command == "code" {
					args = append(args, "-l", "python")
				}
				args = append(args, "--env", tc.first, "--env", name, "true")
				_, stderr, err := cliExecute(context.Background(), args...)
				if cliExit(err) != exitFailure || err == nil || err.Error() != tc.want {
					t.Fatalf("err=%v, want %q", err, tc.want)
				}
				if strings.Contains(err.Error()+stderr, "hidden-value") {
					t.Fatalf("error echoes the value: %v %q", err, stderr)
				}
			})
		}
	}
}

func TestInlineCommandChecksCapabilitiesOnce(t *testing.T) {
	for _, cacheControl := range []string{"private, max-age=60", "", "no-store", "no-cache", "max-age=0"} {
		for _, size := range []int{4, maxInlineCommand} {
			t.Run(fmt.Sprintf("%s/%d", cacheControl, size), func(t *testing.T) {
				command := strings.Repeat("x", size)
				srv := scriptedServer(t, []httpStep{
					capsReplyWithCacheControl(t, cacheControl),
					shellExecStep(t, func(req apitypes.ShellRequest) {
						if req.Command != command || req.Cwd == nil || *req.Cwd != "/w" || req.Env["A"] != "1" {
							t.Errorf("request = %+v", req)
						}
					}),
				})
				out, _, err := cliExecute(context.Background(), "--server", srv.URL, "run", "--cwd", "/w", "--env", "A=1", command)
				if err != nil || out != "ok" {
					t.Fatalf("out=%q err=%v", out, err)
				}
			})
		}
	}
}

func TestCodeSendsExecOptions(t *testing.T) {
	srv := scriptedServer(t, []httpStep{capsReply(t), {"POST", "/exec/code", func(w http.ResponseWriter, r *http.Request) {
		var req apitypes.CodeRequest
		decodeRequest(t, r, &req)
		if req.Cwd == nil || *req.Cwd != "/w" || !reflect.DeepEqual(req.Env, map[string]string{"A": "1"}) {
			t.Errorf("request = %+v", req)
		}
		jsonReply(t, w, apitypes.ExecResponse{Stdout: "ok"})
	}}})
	out, _, err := cliExecute(context.Background(), "--server", srv.URL, "code", "-l", "python", "--cwd", "/w", "--env", "A=1", "print(1)")
	if err != nil || out != "ok" {
		t.Fatalf("out=%q err=%v", out, err)
	}
}

// A bad flag is rejected before agc creates a client: the strict server takes
// no requests, and a server URL that newClient would reject is never parsed.
func TestExecFlagsRejectedLocally(t *testing.T) {
	const secret = "s3cr3t-value"
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"cwd dot", []string{"run", "--cwd", ".", "true"}, "does not resolve it against the local working directory"},
		{"cwd relative", []string{"run", "--cwd", "work", "true"}, "does not resolve it against the local working directory"},
		{"cwd empty", []string{"code", "-l", "python", "--cwd", "", "print(1)"}, "invalid --cwd: must not be empty"},
		{"cwd nul", []string{"run", "--cwd", "/a\x00b", "true"}, "invalid --cwd: must be valid UTF-8 without NUL"},
		{"env no name", []string{"run", "--env", "A=1", "--env", "=" + secret, "true"}, "invalid --env #2: expected NAME=VALUE or NAME"},
		{"env empty", []string{"run", "--env", "", "true"}, "invalid --env #1: expected NAME=VALUE or NAME"},
		{"env bad name", []string{"run", "--env", "BAD-" + secret + "=x", "true"}, "invalid --env #1: name must match"},
		{"env unset local", []string{"run", "--env", "AGC_TEST_SURELY_UNSET_7d1c", "true"}, "invalid --env #1: no value given, and the variable is not set in the local environment"},
		{"env duplicate", []string{"run", "--env", "A=1", "--env", "B=2", "--env", "A=" + secret, "true"}, "invalid --env #3: sets the same variable as --env #1"},
		{"env nul value", []string{"run", "--env", "A=" + secret + "\x00", "true"}, "invalid --env #1: value must be valid UTF-8 without NUL"},
		{"env PWD run", []string{"run", "--env", "PWD=" + secret, "true"}, "invalid --env #1: name PWD is reserved"},
		{"env PWD code", []string{"code", "-l", "python", "--env", "PWD=" + secret, "print(1)"}, "invalid --env #1: name PWD is reserved"},
		{"env TMPDIR code", []string{"code", "-l", "python", "--env", "TMPDIR=" + secret, "print(1)"}, "TMPDIR is reserved for code execution"},
		{"env GOCACHE code", []string{"code", "-l", "python", "--env", "GOCACHE=" + secret, "print(1)"}, "GOCACHE is reserved for code execution"},
		{"dry run still validates", []string{"run", "--dry-run", "--cwd", "rel", "true"}, "invalid --cwd"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := cliExecute(context.Background(), append([]string{"--server", "ftp://not-a-server"}, tc.args...)...)
			if cliExit(err) != exitFailure || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v, want %q", err, tc.want)
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error echoes the argument: %v", err)
			}
		})
	}
	// The same flags against a strict server: nothing is requested.
	srv := scriptedServer(t, nil)
	if _, _, err := cliExecute(context.Background(), "--server", srv.URL, "run", "--cwd", "rel", "true"); cliExit(err) != exitFailure {
		t.Fatalf("err=%v", err)
	}
}

func TestDryRunExecOptions(t *testing.T) {
	srv := scriptedServer(t, nil) // a dry run asks the server nothing
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"run", "--dry-run", "echo hi"}, "POST /exec/shell\ntimeout: 0\ncommand:\necho hi\n"},
		{[]string{"code", "--dry-run", "-l", "python", "print(1)"}, "POST /exec/code\nlanguage: python\ntimeout: 0\ncode:\nprint(1)\n"},
		{[]string{"run", "--dry-run", "--cwd", "/workspace/app", "--env", "GOFLAGS=-mod=mod", "--env", "CI=hidden-value", "make test"},
			"POST /exec/shell\ntimeout: 0\ncwd: /workspace/app\nenv: CI, GOFLAGS (values not shown)\ncapabilities: not checked in a dry run\ncommand:\nmake test\n"},
		{[]string{"code", "--dry-run", "-l", "python", "--env", "TOKEN=hidden-value", "print(1)"},
			"POST /exec/code\nlanguage: python\ntimeout: 0\nenv: TOKEN (values not shown)\ncapabilities: not checked in a dry run\ncode:\nprint(1)\n"},
	}
	for _, tc := range cases {
		out, stderr, err := cliExecute(context.Background(), append([]string{"--server", srv.URL, "-v"}, tc.args...)...)
		if err != nil || out != tc.want {
			t.Errorf("%v: out=%q err=%v", tc.args, out, err)
		}
		if strings.Contains(out+stderr, "hidden-value") || strings.Contains(out+stderr, "-mod=mod") {
			t.Errorf("%v: a value was shown: %q %q", tc.args, out, stderr)
		}
	}
}

// An over-long command is staged by uploading it. When the server cannot
// confirm the options, agc must refuse before that upload, not after it.
func TestCapabilityRefusalPrecedesStaging(t *testing.T) {
	script := filepath.Join(t.TempDir(), "long.sh")
	writeTestFile(t, script, []byte("#"+strings.Repeat("x", maxInlineCommand)))
	for _, tc := range []struct {
		name   string
		step   httpStep
		reason string
	}{
		{"old server", httpStep{"GET", "/capabilities", func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		}}, client.CapabilityUnknown},
		{"disabled", capsReply(t, apitypes.FeatureShellCwd), client.CapabilityDisabled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := scriptedServer(t, []httpStep{tc.step})
			_, _, err := cliExecute(context.Background(), "--server", srv.URL, "run", "--cwd", "/x", "--file", script)
			var capErr *client.CapabilityError
			if cliExit(err) != exitFailure || !errors.As(err, &capErr) || capErr.Reason != tc.reason || capErr.Feature != apitypes.FeatureShellCwd {
				t.Fatalf("err=%v", err)
			}
		})
	}
}

func TestCodeCapabilityRefused(t *testing.T) {
	srv := scriptedServer(t, []httpStep{capsReply(t, apitypes.FeatureCodeEnv)})
	_, _, err := cliExecute(context.Background(), "--server", srv.URL, "code", "-l", "python", "--env", "A=1", "print(1)")
	if cliExit(err) != exitFailure || !errors.Is(err, client.ErrCapabilityUnavailable) || !strings.Contains(err.Error(), "code.env is disabled") {
		t.Fatalf("err=%v", err)
	}
}

// Staging in local mode with options: one discovery before the upload, which
// the execution then reuses, and the staged bash runs with cwd and env.
func TestStagedCommandCarriesExecOptions(t *testing.T) {
	var staged string
	srv := scriptedServer(t, []httpStep{
		capsReply(t),
		responseStep(t, "GET", "/languages", map[string]any{"mode": modeLocal}),
		responseStep(t, "POST", "/file/list_allowed_directories", fileResponse(map[string]any{"directories": []string{"/allowed"}})),
		{"POST", "/file/upload", func(w http.ResponseWriter, r *http.Request) {
			staged = r.URL.Query().Get("path")
			jsonReply(t, w, fileResponse(map[string]any{"path": staged}))
		}},
		shellExecStep(t, func(req apitypes.ShellRequest) {
			if req.Command != "bash "+shellQuote(staged) || req.Cwd == nil || *req.Cwd != "/elsewhere" || req.Env["A"] != "1" {
				t.Errorf("request = %+v", req)
			}
		}),
		responseStep(t, "POST", "/file/delete_file", fileResponse(map[string]any{})),
	})
	opts, _, _ := testOptions()
	cwd := "/elsewhere"
	err := runShell(context.Background(), testClient(t, srv), opts, source{content: strings.Repeat("x", maxInlineCommand+1)}, 0,
		execOptions{cwd: &cwd, env: map[string]string{"A": "1"}}, false)
	if err != nil {
		t.Fatal(err)
	}
}

func TestStagedCommandRechecksUncacheableCapabilities(t *testing.T) {
	for _, cacheControl := range []string{"", "no-store", "no-cache", "max-age=0"} {
		t.Run(cacheControl, func(t *testing.T) {
			var staged string
			srv := scriptedServer(t, []httpStep{
				capsReplyWithCacheControl(t, cacheControl),
				responseStep(t, "GET", "/languages", map[string]any{"mode": modeLocal}),
				responseStep(t, "POST", "/file/list_allowed_directories", fileResponse(map[string]any{"directories": []string{"/allowed"}})),
				{"POST", "/file/upload", func(w http.ResponseWriter, r *http.Request) {
					staged = r.URL.Query().Get("path")
					jsonReply(t, w, fileResponse(map[string]any{"path": staged}))
				}},
				// Fresh discovery refuses execution, but the upload must still be removed.
				capsReplyWithCacheControl(t, cacheControl, apitypes.FeatureShellCwd),
				{"POST", "/file/delete_file", func(w http.ResponseWriter, r *http.Request) {
					var req struct {
						Path string `json:"path"`
					}
					decodeRequest(t, r, &req)
					if staged == "" || req.Path != staged {
						t.Errorf("cleanup path=%q, uploaded=%q", req.Path, staged)
					}
					jsonReply(t, w, fileResponse(map[string]any{}))
				}},
			})
			opts, stdout, _ := testOptions()
			cwd := "/w"
			err := runShell(context.Background(), testClient(t, srv), opts,
				source{content: strings.Repeat("x", maxInlineCommand+1)}, 0, execOptions{cwd: &cwd}, false)
			var capErr *client.CapabilityError
			if !errors.As(err, &capErr) || capErr.Reason != client.CapabilityDisabled || stdout.Len() != 0 {
				t.Fatalf("out=%q err=%v", stdout.String(), err)
			}
		})
	}
}

func TestCapabilityHint(t *testing.T) {
	unknown := capabilityHint(&client.CapabilityError{Feature: "shell.cwd", Reason: client.CapabilityUnknown})
	if !strings.Contains(unknown, "upgrade the server") || !strings.Contains(unknown, "cd/export") {
		t.Errorf("unknown hint = %q", unknown)
	}
	disabled := capabilityHint(&client.CapabilityError{Feature: "shell.cwd", Reason: client.CapabilityDisabled})
	if strings.Contains(disabled, "upgrade") || !strings.Contains(disabled, "cd/export") {
		t.Errorf("disabled hint = %q", disabled)
	}
	if capabilityHint(errors.New("other")) != "" {
		t.Error("hint for an unrelated error")
	}
}
