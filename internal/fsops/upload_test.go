package fsops

import (
	"bytes"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

type failingUploadReader struct {
	err error
}

func (r failingUploadReader) Read(p []byte) (int, error) {
	return copy(p, "partial"), r.err
}

func directoryNames(t *testing.T, path string) []string {
	t.Helper()
	entries, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != want {
		t.Errorf("permissions = %o, want %o", info.Mode().Perm(), want)
	}
}

func TestUploadFailurePreservesDestinationAndCleansTemporaryFiles(t *testing.T) {
	readErr := errors.New("upload interrupted")
	for _, existing := range []bool{false, true} {
		for _, failure := range []string{"over limit", "read error", "unexpected EOF"} {
			name := "new/" + failure
			if existing {
				name = "existing/" + failure
			}
			t.Run(name, func(t *testing.T) {
				ops, root := newTestOps(t)
				path := filepath.Join(root, "upload.bin")
				const original = "original\x00\xffbytes\n"
				if existing {
					writeTestFile(t, path, original)
					if err := os.Chmod(path, 0o640); err != nil {
						t.Fatal(err)
					}
				}
				before := directoryNames(t, root)
				var reader io.Reader = strings.NewReader(strings.Repeat("x", 1025))
				wantType := TypeTooLarge
				var wantCause error
				if failure != "over limit" {
					wantType, wantCause = TypeIO, readErr
					if failure == "unexpected EOF" {
						wantCause = io.ErrUnexpectedEOF
					}
					reader = io.MultiReader(strings.NewReader("first chunk"), failingUploadReader{wantCause})
				}
				result, err := ops.WriteFrom(path, reader)
				if result != nil {
					t.Errorf("failed upload returned a result: %+v", result)
				}
				if existing {
					assertFileContent(t, path, original)
					assertMode(t, path, 0o640)
				} else {
					assertAbsent(t, path)
				}
				if got := directoryNames(t, root); !reflect.DeepEqual(got, before) {
					t.Errorf("temporary files left behind: before=%v after=%v", before, got)
				}
				requireErrType(t, err, wantType)
				if wantCause != nil && !errors.Is(err, wantCause) {
					t.Errorf("lost reader error: %v", err)
				}
			})
		}
	}
}

func TestUploadExactLimitEmptyAndUnlimited(t *testing.T) {
	for _, tc := range []struct {
		name    string
		limit   int64
		payload []byte
	}{
		{"exact limit", 1024, bytes.Repeat([]byte{0, 0xff, 0xc3, 0xa9}, 256)},
		{"empty", 1024, nil},
		{"unlimited", 0, bytes.Repeat([]byte("a"), 2048)},
		{"maximum int64 limit", math.MaxInt64, []byte("not empty")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, existing := range []bool{false, true} {
				_, root := newTestOps(t)
				ops, err := New([]string{root}, tc.limit)
				if err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(root, "nested", "upload.bin")
				if existing {
					writeTestFile(t, path, "old content longer than empty")
					if err := os.Chmod(path, 0o751); err != nil {
						t.Fatal(err)
					}
				}
				got, err := ops.WriteFrom(path, bytes.NewReader(tc.payload))
				if err != nil {
					t.Fatal(err)
				}
				if got.Created == existing || got.Size != int64(len(tc.payload)) || got.BytesWritten != got.Size || got.Path != path {
					t.Errorf("incorrect result: %+v", got)
				}
				assertFileContent(t, path, string(tc.payload))
				if existing {
					assertMode(t, path, 0o751)
				}
				if got := directoryNames(t, filepath.Dir(path)); !reflect.DeepEqual(got, []string{"upload.bin"}) {
					t.Errorf("temporary files left behind: %v", got)
				}
			}
		})
	}
}

func TestUploadPermissionsRespectUmask(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("requires a POSIX umask")
	}
	const childEnv = "AGENT_COMPUTER_UPLOAD_UMASK_TEST"
	if os.Getenv(childEnv) != "1" {
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		// Set the umask only in a subprocess, never in the shared test process.
		cmd := exec.Command("/bin/sh", "-c", `umask 077; exec "$@"`,
			"upload-umask-test", executable, "-test.run=^TestUploadPermissionsRespectUmask$", "-test.v")
		cmd.Env = append(os.Environ(), childEnv+"=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("upload tests with umask 077: %v\n%s", err, output)
		}
		return
	}

	for _, existing := range []bool{false, true} {
		name, wantMode := "new", os.FileMode(0o600)
		if existing {
			name, wantMode = "existing", 0o640
		}
		t.Run(name, func(t *testing.T) {
			ops, root := newTestOps(t)
			path := filepath.Join(root, "upload.bin")
			if existing {
				writeTestFile(t, path, "old")
				if err := os.Chmod(path, wantMode); err != nil {
					t.Fatal(err)
				}
			}
			result, err := ops.WriteFrom(path, strings.NewReader("new"))
			if err != nil {
				t.Fatal(err)
			}
			if result.Created == existing {
				t.Errorf("incorrect result: %+v", result)
			}
			assertFileContent(t, path, "new")
			assertMode(t, path, wantMode)
			if got := directoryNames(t, root); !reflect.DeepEqual(got, []string{"upload.bin"}) {
				t.Errorf("temporary files left behind: %v", got)
			}
		})
	}
	t.Run("failure cleanup", TestUploadFailurePreservesDestinationAndCleansTemporaryFiles)
	t.Run("rename failure cleanup", TestUploadRenameFailureCleansTemporaryFile)
}

type uploadReadFunc func([]byte) (int, error)

func (f uploadReadFunc) Read(p []byte) (int, error) { return f(p) }

func TestUploadStopsAfterLimitLookahead(t *testing.T) {
	ops, root := newTestOps(t)
	path := filepath.Join(root, "target")
	writeTestFile(t, path, "old")
	consumed := 0
	_, err := ops.WriteFrom(path, uploadReadFunc(func(p []byte) (int, error) {
		for i := range p {
			p[i] = 'x'
		}
		consumed += len(p)
		return len(p), nil
	}))
	requireErrType(t, err, TypeTooLarge)
	if consumed != 1025 {
		t.Errorf("read %d bytes from oversized stream, want limit + 1", consumed)
	}
	assertFileContent(t, path, "old")
	if got := directoryNames(t, root); !reflect.DeepEqual(got, []string{"target"}) {
		t.Errorf("temporary files left behind: %v", got)
	}
}

func TestUploadRenameFailureCleansTemporaryFile(t *testing.T) {
	ops, root := newTestOps(t)
	path := filepath.Join(root, "target")
	// A concurrent creator installs a directory before publication. The failed
	// rename must leave that directory intact and remove only our temporary file.
	_, err := ops.WriteFrom(path, uploadReadFunc(func(p []byte) (int, error) {
		writeTestFile(t, filepath.Join(path, "sentinel"), "keep")
		return copy(p, "new bytes"), io.EOF
	}))
	if err == nil {
		t.Fatal("expected rename over a directory to fail")
	}
	assertFileContent(t, filepath.Join(path, "sentinel"), "keep")
	if got := directoryNames(t, root); !reflect.DeepEqual(got, []string{"target"}) {
		t.Errorf("temporary files left behind: %v", got)
	}
}

type observedUploadReader struct {
	t      *testing.T
	path   string
	reader io.Reader
}

func (r observedUploadReader) Read(p []byte) (int, error) {
	assertFileContent(r.t, r.path, "old")
	temps, err := filepath.Glob(filepath.Join(filepath.Dir(r.path), ".upload-*"))
	if err != nil || len(temps) != 1 {
		r.t.Fatalf("expected one upload temporary file, got %v: %v", temps, err)
	}
	assertMode(r.t, temps[0], 0o600)
	return r.reader.Read(p)
}

func TestUploadOldBytesRemainVisibleUntilCommit(t *testing.T) {
	ops, root := newTestOps(t)
	path := filepath.Join(root, "target")
	writeTestFile(t, path, "old")
	_, err := ops.WriteFrom(path, observedUploadReader{t, path, strings.NewReader("new")})
	if err != nil {
		t.Fatal(err)
	}
	assertFileContent(t, path, "new")
}

func TestUploadThroughInternalLinks(t *testing.T) {
	for _, existing := range []bool{false, true} {
		ops, root := newTestOps(t)
		target, link := filepath.Join(root, "target"), filepath.Join(root, "link")
		if existing {
			writeTestFile(t, target, "old")
		}
		mustSymlink(t, "target", link)
		if _, err := ops.WriteFrom(link, strings.NewReader("new")); err != nil {
			t.Fatal(err)
		}
		assertFileContent(t, target, "new")
		if dest, err := os.Readlink(link); err != nil || dest != "target" {
			t.Errorf("upload replaced link: %q %v", dest, err)
		}
	}
}
