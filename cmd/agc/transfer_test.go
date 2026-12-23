package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentcomputer/internal/client"
	"agentcomputer/internal/fstypes"

	"github.com/spf13/cobra"
)

func assertFileBody(t *testing.T, name, want string) {
	t.Helper()
	got, err := os.ReadFile(name)
	if err != nil || string(got) != want {
		t.Fatalf("%s: got %q err=%v, want %q", name, got, err, want)
	}
}

func assertNoTransferTemps(t *testing.T, dir string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(name string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.Contains(entry.Name(), ".agc-") {
			t.Errorf("temporary file left behind: %s", name)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestDownloadAtomicity(t *testing.T) {
	for _, name := range []string{"dest", strings.Repeat("x", 230), strings.Repeat("x", 255)} {
		for _, scenario := range []string{"404", "short-body", "interrupted", "rename-failure", "success", "empty"} {
			for _, existing := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/name=%d/existing=%t", scenario, len(name), existing), func(t *testing.T) {
					dir := t.TempDir()
					dest := filepath.Join(dir, name)
					if scenario == "rename-failure" {
						if err := os.Mkdir(dest, 0o700); err != nil {
							t.Fatal(err)
						}
						writeTestFile(t, filepath.Join(dest, "keep"), []byte("old"))
					} else if existing {
						writeTestFile(t, dest, []byte("old"))
					}
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					srv := scriptedServer(t, []httpStep{{"GET", "/file/download", func(w http.ResponseWriter, r *http.Request) {
						if r.URL.Query().Get("path") != "/remote" {
							t.Error("wrong remote path")
						}
						switch scenario {
						case "404":
							http.Error(w, "not found", 404)
						case "short-body":
							w.Header().Set("Content-Length", "100")
							_, _ = io.WriteString(w, "partial")
						case "interrupted":
							w.Header().Set("Content-Length", "100")
							_, _ = io.WriteString(w, "partial")
							w.(http.Flusher).Flush()
							cancel()
						case "empty":
							w.Header().Set("Content-Length", "0")
						default:
							_, _ = io.WriteString(w, "new")
						}
					}}})
					n, err := downloadTo(ctx, testClient(t, srv), "/remote", dest)
					switch scenario {
					case "success", "empty":
						want := "new"
						if scenario == "empty" {
							want = ""
						}
						if err != nil || n != int64(len(want)) {
							t.Fatalf("download: %d %v", n, err)
						}
						assertFileBody(t, dest, want)
					default:
						if err == nil || n != 0 {
							t.Fatalf("failure was hidden: %d %v", n, err)
						}
						if scenario == "rename-failure" {
							if !strings.Contains(err.Error(), "move the download into place") {
								t.Fatal(err)
							}
							assertFileBody(t, filepath.Join(dest, "keep"), "old")
						} else if existing {
							assertFileBody(t, dest, "old")
						} else if _, err := os.Lstat(dest); !os.IsNotExist(err) {
							t.Fatalf("failed download created destination: %v", err)
						}
					}
					assertNoTransferTemps(t, dir)
				})
			}
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDownloadSilentShortReadIsRejected(t *testing.T) {
	// HTTP normally reports unexpected EOF. Also test a transport that returns
	// clean EOF with a mismatching advertised size, exercising the explicit check.
	c, err := client.New(client.Options{BaseURL: "http://offline", HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("abc")), ContentLength: 4, Request: r}, nil
	})}})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	dest := filepath.Join(dir, "dest")
	writeTestFile(t, dest, []byte("old"))
	if _, err := downloadTo(context.Background(), c, "/remote", dest); err == nil || !strings.Contains(err.Error(), "got 3 bytes of 4") {
		t.Fatalf("short body accepted: %v", err)
	}
	assertFileBody(t, dest, "old")
	assertNoTransferTemps(t, dir)
}

type readFunc func([]byte) (int, error)

func (f readFunc) Read(p []byte) (int, error) { return f(p) }

func TestDownloadCancellationAfterPartialWrite(t *testing.T) {
	for _, name := range []string{"dest", strings.Repeat("x", 230), strings.Repeat("x", 255)} {
		for _, existing := range []bool{false, true} {
			t.Run(fmt.Sprintf("name=%d/existing=%t", len(name), existing), func(t *testing.T) {
				dir := t.TempDir()
				dest := filepath.Join(dir, name)
				if existing {
					writeTestFile(t, dest, []byte("old"))
				}
				assertDestination := func() {
					if existing {
						assertFileBody(t, dest, "old")
					} else if _, err := os.Lstat(dest); !os.IsNotExist(err) {
						t.Fatalf("partial download created destination: %v", err)
					}
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				interrupted := false
				body := io.MultiReader(strings.NewReader("partial"), readFunc(func([]byte) (int, error) {
					// io.Copy has written the preceding bytes before asking for more.
					files, err := filepath.Glob(filepath.Join(dir, ".agc-download-*"))
					if err != nil || len(files) != 1 {
						t.Errorf("partial transfer temp file missing: %v %v", files, err)
					} else {
						assertFileBody(t, files[0], "partial")
					}
					assertDestination()
					interrupted = true
					cancel()
					return 0, ctx.Err()
				}))
				c, err := client.New(client.Options{BaseURL: "http://offline", HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(body), ContentLength: 100, Request: r}, nil
				})}})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := downloadTo(ctx, c, "/remote", dest); !errors.Is(err, context.Canceled) || !interrupted {
					t.Fatalf("mid-transfer cancellation not propagated: %v", err)
				}
				assertDestination()
				assertNoTransferTemps(t, dir)
			})
		}
	}
}

func dirInfoStep(t *testing.T) httpStep {
	return responseStep(t, "POST", "/file/get_file_info", fileResponse(fstypes.FileInfo{Path: "/tree", IsDirectory: true}))
}
func listingStep(t *testing.T, remote string, entries ...fstypes.DirEntry) httpStep {
	return httpStep{"POST", "/file/list_directory", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]string
		decodeRequest(t, r, &req)
		if req["path"] != remote {
			t.Errorf("listing %s, want %s", req["path"], remote)
		}
		jsonReply(t, w, fileResponse(fstypes.ListResult{Path: remote, Entries: entries}))
	}}
}

func TestRecursiveDownloadRejectsInvalidNames(t *testing.T) {
	for _, name := range []string{"", ".", "..", "../escape", "/absolute", "sub/file", `..\escape`, `C:\escape`, "stream:ads", "nul\x00name"} {
		for _, kind := range []string{fstypes.KindFile, fstypes.KindDir, fstypes.KindSymlink} {
			t.Run(fmt.Sprintf("%q/%s", name, kind), func(t *testing.T) {
				dir := t.TempDir()
				srv := scriptedServer(t, []httpStep{dirInfoStep(t), listingStep(t, "/tree", fstypes.DirEntry{Name: name, Path: "/tree/entry", Type: kind})})
				opts, _, _ := testOptions()
				err := runDownloadDir(context.Background(), testClient(t, srv), opts, "/tree", filepath.Join(dir, "copy"), false)
				if err == nil || !strings.Contains(err.Error(), "invalid directory entry name") {
					t.Fatalf("name %q accepted: %v", name, err)
				}
				entries, err := os.ReadDir(filepath.Join(dir, "copy"))
				if err != nil || len(entries) != 0 {
					t.Fatalf("invalid entry created output: %v %v", entries, err)
				}
			})
		}
	}
}

func TestRecursiveDownloadRejectsDestinationEscape(t *testing.T) {
	for _, target := range []string{"root-link", "absolute-dir-link", "relative-dir-link", "dangling-dir-link"} {
		t.Run(target, func(t *testing.T) {
			dir := t.TempDir()
			local := filepath.Join(dir, "local")
			outside := filepath.Join(dir, "outside")
			if err := os.MkdirAll(local, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(outside, 0o700); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, filepath.Join(outside, "keep"), []byte("old"))
			base := filepath.Join(local, "tree")
			steps := []httpStep{dirInfoStep(t)}
			if target == "root-link" {
				if err := os.Symlink(outside, base); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Mkdir(base, 0o700); err != nil {
					t.Fatal(err)
				}
				link := outside
				if target == "relative-dir-link" {
					link = "../../outside"
				}
				if target == "dangling-dir-link" {
					link = filepath.Join(outside, "absent")
				}
				if err := os.Symlink(link, filepath.Join(base, "sub")); err != nil {
					t.Fatal(err)
				}
				steps = append(steps, listingStep(t, "/tree", fstypes.DirEntry{Name: "sub", Path: "/tree/sub", Type: fstypes.KindDir}), listingStep(t, "/tree/sub", fstypes.DirEntry{Name: "keep", Path: "/tree/sub/keep", Type: fstypes.KindFile}))
			}
			srv := scriptedServer(t, steps)
			opts, _, _ := testOptions()
			err := runDownloadDir(context.Background(), testClient(t, srv), opts, "/tree", local, false)
			if err == nil {
				t.Fatal("destination escape accepted")
			}
			assertFileBody(t, filepath.Join(outside, "keep"), "old")
			entries, err := os.ReadDir(outside)
			if err != nil || len(entries) != 1 {
				t.Fatalf("escaped writes: %v %v", entries, err)
			}
			assertNoTransferTemps(t, dir)
		})
	}
}

func TestRecursiveDownloadNormalTreeAndFileSymlink(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprint(existing), func(t *testing.T) {
			dir := t.TempDir()
			local := filepath.Join(dir, "local")
			base := local
			if existing {
				base = filepath.Join(local, "tree")
				if err := os.MkdirAll(filepath.Join(base, "nested"), 0o700); err != nil {
					t.Fatal(err)
				}
				victim := filepath.Join(dir, "victim")
				writeTestFile(t, victim, []byte("untouched"))
				if err := os.Symlink(victim, filepath.Join(base, "nested", "file.txt")); err != nil {
					t.Fatal(err)
				}
			}
			srv := scriptedServer(t, []httpStep{
				dirInfoStep(t),
				listingStep(t, "/tree", fstypes.DirEntry{Name: "nested", Path: "/tree/nested", Type: fstypes.KindDir}, fstypes.DirEntry{Name: "empty", Path: "/tree/empty", Type: fstypes.KindDir}),
				listingStep(t, "/tree/nested", fstypes.DirEntry{Name: "file.txt", Path: "/tree/nested/file.txt", Type: fstypes.KindFile}),
				{"GET", "/file/download", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "new\x00bytes") }},
				listingStep(t, "/tree/empty"),
			})
			opts, stdout, _ := testOptions()
			if err := runDownloadDir(context.Background(), testClient(t, srv), opts, "/tree", local, false); err != nil {
				t.Fatal(err)
			}
			assertFileBody(t, filepath.Join(base, "nested", "file.txt"), "new\x00bytes")
			if st, err := os.Stat(filepath.Join(base, "empty")); err != nil || !st.IsDir() {
				t.Fatalf("empty directory lost: %v", err)
			}
			if !strings.Contains(stdout.String(), "1 file(s), 3 directory(ies), 9 bytes") {
				t.Fatal(stdout.String())
			}
			if existing {
				assertFileBody(t, filepath.Join(dir, "victim"), "untouched")
			}
			assertNoTransferTemps(t, dir)
		})
	}
}

func TestDownloadParentSymlinkSwapCannotRedirectWrite(t *testing.T) {
	dir := t.TempDir()
	base, outside := filepath.Join(dir, "base"), filepath.Join(dir, "outside")
	if err := os.MkdirAll(filepath.Join(base, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(outside, "dest"), []byte("old"))
	root, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	srv := scriptedServer(t, []httpStep{{"GET", "/file/download", func(w http.ResponseWriter, r *http.Request) {
		if err := os.Rename(filepath.Join(base, "sub"), filepath.Join(base, "moved")); err != nil {
			t.Error(err)
			return
		}
		if err := os.Symlink(outside, filepath.Join(base, "sub")); err != nil {
			t.Error(err)
			return
		}
		_, _ = io.WriteString(w, "new")
	}}})
	if _, err := downloadToRoot(context.Background(), testClient(t, srv), "/remote", root, filepath.Join("sub", "dest")); err != nil {
		t.Fatal(err)
	}
	assertFileBody(t, filepath.Join(outside, "dest"), "old")
	assertFileBody(t, filepath.Join(base, "moved", "dest"), "new")
	assertNoTransferTemps(t, dir)
}

func TestCompletionInstallAtomicAndPermissions(t *testing.T) {
	for _, scenario := range []string{"new", "reinstall", "symlink", "dangling-symlink", "generation-failure", "rename-failure"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			target, victim := filepath.Join(dir, "completion"), filepath.Join(dir, "victim")
			writeTestFile(t, victim, []byte("old"))
			switch scenario {
			case "reinstall", "generation-failure":
				writeTestFile(t, target, []byte("previous"))
				if err := os.Chmod(target, 0o666); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Symlink(victim, target); err != nil {
					t.Fatal(err)
				}
			case "dangling-symlink":
				if err := os.Symlink(filepath.Join(dir, "absent"), target); err != nil {
					t.Fatal(err)
				}
			case "rename-failure":
				if err := os.Mkdir(target, 0o700); err != nil {
					t.Fatal(err)
				}
				writeTestFile(t, filepath.Join(target, "keep"), []byte("previous"))
			}
			shell := shellCompletion{
				target: func() (string, error) { return target, nil },
				hint:   func(string) string { return "hint" },
				gen: func(cmd *cobra.Command, w io.Writer) error {
					if _, err := io.WriteString(w, "new script"); err != nil {
						return err
					}
					if scenario == "generation-failure" {
						return errors.New("generation failed")
					}
					return nil
				},
			}
			opts, _, _ := testOptions()
			err := installCompletionScript(newRootCommand(), opts, shell)
			switch scenario {
			case "generation-failure":
				if err == nil {
					t.Fatal("generation failure hidden")
				}
				assertFileBody(t, target, "previous")
			case "rename-failure":
				if err == nil {
					t.Fatal("rename failure hidden")
				}
				assertFileBody(t, filepath.Join(target, "keep"), "previous")
			default:
				if err != nil {
					t.Fatal(err)
				}
				assertFileBody(t, target, "new script")
				st, err := os.Lstat(target)
				if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0o644 {
					t.Fatalf("script mode: %v %v", st, err)
				}
			}
			assertFileBody(t, victim, "old")
			if _, err := os.Stat(filepath.Join(dir, "absent")); !os.IsNotExist(err) {
				t.Fatalf("followed dangling symlink: %v", err)
			}
			assertNoTransferTemps(t, dir)
		})
	}
}
