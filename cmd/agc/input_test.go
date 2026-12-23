package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentcomputer/internal/apitypes"
)

// A regular temporary file stands in for piped stdin without a pipe buffer
// deadlock for the 5 MiB cases. These tests must not run in parallel.
func withStdin(t *testing.T, data []byte) {
	t.Helper()
	name := filepath.Join(t.TempDir(), "stdin")
	writeTestFile(t, name, data)
	f, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	os.Stdin = f
	t.Cleanup(func() { os.Stdin = old; f.Close() })
}

func TestSourceLimitsThroughCLI(t *testing.T) {
	for _, command := range []string{"run", "code", "fs-write"} {
		for _, kind := range []string{"file", "stdin", "argument"} {
			for _, size := range []int{maxSourceSize, maxSourceSize + 1} {
				t.Run(fmt.Sprintf("%s/%s/%d", command, kind, size), func(t *testing.T) {
					body := strings.Repeat("x", size)
					var steps []httpStep
					if size == maxSourceSize && command == "fs-write" {
						steps = append(steps, httpStep{"POST", "/file/write_file", func(w http.ResponseWriter, r *http.Request) {
							var req map[string]any
							decodeRequest(t, r, &req)
							if req["content"] != body {
								t.Error("write content changed")
							}
							jsonReply(t, w, fileResponse(map[string]any{"path": "/target", "bytes_written": size}))
						}})
					}
					srv := scriptedServer(t, steps)
					args := []string{"--server", srv.URL}
					switch command {
					case "run":
						args = append(args, "run", "--dry-run")
					case "code":
						args = append(args, "code", "--language", "python", "--dry-run")
					case "fs-write":
						args = append(args, "fs", "write", "/target")
					}
					switch kind {
					case "file":
						file := filepath.Join(t.TempDir(), "source")
						writeTestFile(t, file, []byte(body))
						args = append(args, "--file", file)
					case "stdin":
						withStdin(t, []byte(body))
						args = append(args, "-")
					case "argument":
						args = append(args, body)
					}
					stdout, _, err := cliExecute(context.Background(), args...)
					if size == maxSourceSize {
						if err != nil {
							t.Fatal(err)
						}
						if command == "run" {
							if !strings.Contains(stdout, fmt.Sprintf("command: %d bytes", size)) || !strings.Contains(stdout, "no network in dry run") {
								t.Error("long dry run did not preserve the source length or remain offline")
							}
						} else if command == "code" && !strings.Contains(stdout, body) {
							t.Error("source bytes not preserved")
						}
					} else if err == nil || !strings.Contains(err.Error(), "larger than 5242880 bytes") {
						t.Fatalf("oversized input accepted or wrong error: %v", err)
					}
				})
			}
		}
	}
}

func TestSourceRefusalsThroughCLI(t *testing.T) {
	for _, command := range []string{"run", "code", "fs-write"} {
		for _, kind := range []string{"invalid-stdin", "invalid-argument", "inline-file", "empty-inline-file", "stdin-file", "too-many", "empty-inline"} {
			t.Run(command+"/"+kind, func(t *testing.T) {
				srv := scriptedServer(t, nil)
				args := []string{"--server", srv.URL}
				switch command {
				case "run":
					args = append(args, "run")
				case "code":
					args = append(args, "code", "-l", "python")
				case "fs-write":
					args = append(args, "fs", "write", "/target")
				}
				file := filepath.Join(t.TempDir(), "source")
				writeTestFile(t, file, []byte("valid"))
				want := "not both"
				switch kind {
				case "invalid-stdin":
					withStdin(t, []byte{0xff, 0xfe})
					args = append(args, "-")
					want = "not valid UTF-8"
				case "invalid-argument":
					args = append(args, string([]byte{0xff}))
					want = "not valid UTF-8"
				case "inline-file":
					args = append(args, "inline", "--file", file)
				case "empty-inline-file":
					args = append(args, "", "--file", file)
				case "stdin-file":
					withStdin(t, []byte("piped"))
					args = append(args, "-", "--file", file)
				case "too-many":
					args = append(args, "one", "two")
					want = "accepts"
				case "empty-inline":
					args = append(args, "")
					want = "in argument"
				}
				_, _, err := cliExecute(context.Background(), args...)
				if cliExit(err) != exitFailure || !strings.Contains(err.Error(), want) {
					t.Fatalf("want %q, got %v", want, err)
				}
			})
		}
	}
}

func TestTokenPrecedenceThroughCLI(t *testing.T) {
	for _, tc := range []struct {
		name, flag, file, env, want string
		fail                        bool
	}{
		{"none", "", "", "", "", false},
		{"env", "", "", "environment", "environment", false},
		{"flag", "flag", "", "", "flag", false},
		{"file", "", "file", "", "file-token", false},
		{"file-beats-env", "", "file", "environment", "file-token", false},
		{"flag-beats-env", "flag", "", "environment", "flag", false},
		{"flag-beats-file", "flag", "file", "", "flag", false},
		{"flag-beats-both", "flag", "file", "environment", "flag", false},
		{"flag-ignores-missing-file", "flag", "missing", "environment", "flag", false},
		{"flag-ignores-empty-file", "flag", "empty", "environment", "flag", false},
		{"empty-flag-falls-back-file", "", "file", "environment", "file-token", false},
		{"empty-flag-falls-back-env", "", "", "environment", "environment", false},
		{"empty-file-does-not-fall-back", "", "empty", "environment", "", true},
		{"missing-file-does-not-fall-back", "", "missing", "environment", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envToken, tc.env)
			var steps []httpStep
			if !tc.fail {
				steps = append(steps, httpStep{"GET", "/languages", func(w http.ResponseWriter, r *http.Request) {
					want := tc.want
					if want != "" {
						want = "Bearer " + want
					}
					if got := r.Header.Get("Authorization"); got != want {
						t.Errorf("auth=%q, want %q", got, want)
					}
					jsonReply(t, w, apitypes.LanguagesResponse{Mode: modeLocal})
				}})
			}
			srv := scriptedServer(t, steps)
			args := []string{"--server", srv.URL, "--token", tc.flag, "languages"}
			if tc.file != "" {
				file := filepath.Join(t.TempDir(), "token")
				if tc.file == "file" {
					writeTestFile(t, file, []byte(" \tfile-token\r\n\n"))
				}
				if tc.file == "empty" {
					writeTestFile(t, file, []byte(" \t\r\n"))
				}
				args = append(args, "--token-file", file)
			}
			_, _, err := cliExecute(context.Background(), args...)
			if (err != nil) != tc.fail {
				t.Fatalf("want failure %t: %v", tc.fail, err)
			}
			if tc.fail && !strings.Contains(err.Error(), "token file") {
				t.Fatal(err)
			}
		})
	}
}

func TestTimeoutSecondsAndCLI(t *testing.T) {
	for _, max := range []time.Duration{maxShellTimeout, maxCodeTimeout} {
		for _, tc := range []struct {
			d       time.Duration
			seconds int
			clamped bool
		}{
			{-time.Second, 0, false}, {0, 0, false}, {time.Nanosecond, 1, false},
			{499 * time.Millisecond, 1, false}, {500 * time.Millisecond, 1, false},
			{1499 * time.Millisecond, 1, false}, {1500 * time.Millisecond, 2, false},
			{max, int(max / time.Second), false}, {max + time.Nanosecond, int(max / time.Second), true},
		} {
			got, clamped := timeoutSeconds(tc.d, max)
			if got != tc.seconds || clamped != tc.clamped {
				t.Errorf("%v/%v: %d %t", tc.d, max, got, clamped)
			}
		}
	}
	for _, command := range []string{"run", "code"} {
		for _, tc := range []struct{ duration, seconds string }{{"1ns", "1"}, {"499ms", "1"}, {"1499ms", "1"}, {"1500ms", "2"}, {"0s", "0"}} {
			args := []string{"--server", "http://127.0.0.1:1", command, "x", "--dry-run", "--timeout", tc.duration}
			if command == "code" {
				args = append(args, "-l", "python")
			}
			stdout, _, err := cliExecute(context.Background(), args...)
			if err != nil || !strings.Contains(stdout, "timeout: "+tc.seconds+"\n") {
				t.Errorf("%s/%s: %s %v", command, tc.duration, stdout, err)
			}
		}
	}
}
