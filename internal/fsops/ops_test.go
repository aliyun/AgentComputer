package fsops

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newTestOps returns an Ops confined to a fresh temp directory, plus that
// directory. t.TempDir on macOS is under /var, itself a symlink to /private/var,
// so the root is resolved first — otherwise every validatePath result would
// differ from the paths the test builds.
func newTestOps(t *testing.T) (*Ops, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	ops, err := New([]string{root}, 1024)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return ops, root
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// requireErrType asserts the operation failed with a specific classification,
// since both adapters map that type onto a status code or an error message.
func requireErrType(t *testing.T, err error, want ErrorType) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected a %s error, got nil", want)
	}
	fsErr, ok := AsError(err)
	if !ok {
		t.Fatalf("expected *fsops.Error, got %T: %v", err, err)
	}
	if fsErr.Type != want {
		t.Fatalf("error type is %s, not %s: %v", fsErr.Type, want, err)
	}
}

func TestNewRejectsBadRoots(t *testing.T) {
	file := filepath.Join(t.TempDir(), "a-file")
	writeTestFile(t, file, "x")

	for name, dirs := range map[string][]string{
		"no directories":  {},
		"missing":         {filepath.Join(t.TempDir(), "nope")},
		"not a directory": {file},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := New(dirs, 0); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestValidatePathConfinement(t *testing.T) {
	ops, root := newTestOps(t)
	writeTestFile(t, filepath.Join(root, "inside.txt"), "hello")

	// A sibling directory sharing a name prefix with the root is the case
	// trailing separators exist to reject.
	sibling := root + "-evil"
	if err := os.MkdirAll(sibling, 0o755); err != nil {
		t.Fatalf("mkdir sibling: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(sibling) })
	writeTestFile(t, filepath.Join(sibling, "outside.txt"), "secret")

	// A symlink inside the root pointing out of it must not become a way through.
	escape := filepath.Join(root, "escape")
	if err := os.Symlink(sibling, escape); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	t.Run("accepts a path inside the root", func(t *testing.T) {
		got, err := ops.validatePath("test", filepath.Join(root, "inside.txt"))
		if err != nil {
			t.Fatalf("validatePath: %v", err)
		}
		if got != filepath.Join(root, "inside.txt") {
			t.Fatalf("got %s", got)
		}
	})

	t.Run("accepts a file that does not exist yet", func(t *testing.T) {
		if _, err := ops.validatePath("test", filepath.Join(root, "new.txt")); err != nil {
			t.Fatalf("validatePath: %v", err)
		}
	})

	for name, path := range map[string]string{
		"prefix sibling":  filepath.Join(sibling, "outside.txt"),
		"parent escape":   filepath.Join(root, "..", "outside.txt"),
		"through symlink": filepath.Join(escape, "outside.txt"),
		"absolute etc":    "/etc/passwd",
	} {
		t.Run("denies "+name, func(t *testing.T) {
			_, err := ops.validatePath("test", path)
			requireErrType(t, err, TypeDenied)
		})
	}

	t.Run("rejects an empty path", func(t *testing.T) {
		_, err := ops.validatePath("test", "")
		requireErrType(t, err, TypeInvalidArg)
	})
}

// A root configured through a symlink is the common case on macOS, where /tmp
// and /var are links: confinement compares resolved paths, so an unresolved
// root would deny everything.
func TestSymlinkedRootIsUsable(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	target := filepath.Join(base, "target")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	ops, err := New([]string{link}, 0)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	t.Run("writes and reads through the linked root", func(t *testing.T) {
		if _, err := ops.Write(WriteRequest{Path: filepath.Join(link, "hello.txt"), Content: "hi"}); err != nil {
			t.Fatalf("Write: %v", err)
		}
		content, err := ops.Read(ReadRequest{Path: filepath.Join(link, "hello.txt")})
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
		if content.Content != "hi" {
			t.Fatalf("got %q", content.Content)
		}
	})

	t.Run("resolves an existing path under the linked root", func(t *testing.T) {
		got, err := ops.validatePath("test", filepath.Join(link, "hello.txt"))
		if err != nil {
			t.Fatalf("validatePath: %v", err)
		}
		if want := filepath.Join(target, "hello.txt"); got != want {
			t.Fatalf("got %s, want %s", got, want)
		}
	})

	t.Run("accepts a path that does not exist yet", func(t *testing.T) {
		if _, err := ops.validatePath("test", filepath.Join(link, "new.txt")); err != nil {
			t.Fatalf("validatePath: %v", err)
		}
	})

	t.Run("accepts the resolved root directly", func(t *testing.T) {
		if _, err := ops.validatePath("test", filepath.Join(target, "hello.txt")); err != nil {
			t.Fatalf("validatePath: %v", err)
		}
	})

	t.Run("still denies an escape out of the linked root", func(t *testing.T) {
		outside := filepath.Join(base, "outside")
		if err := os.MkdirAll(outside, 0o755); err != nil {
			t.Fatalf("mkdir outside: %v", err)
		}
		escape := filepath.Join(target, "escape")
		if err := os.Symlink(outside, escape); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		_, err := ops.validatePath("test", filepath.Join(link, "escape", "secret.txt"))
		requireErrType(t, err, TypeDenied)
	})

	t.Run("replacing the alias does not add a confinement root", func(t *testing.T) {
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(link, 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := ops.List(link)
		requireErrType(t, err, TypeDenied)
		if _, err := ops.List(target); err != nil {
			t.Fatalf("original target is no longer accessible: %v", err)
		}
	})
}

func TestConfinementAppliesToEveryOperation(t *testing.T) {
	for _, name := range []string{
		"Read", "Write", "Replace", "Delete", "List", "Mkdir", "Tree", "Stat",
		"Find", "Grep", "Open", "WriteFrom", "Copy source", "Move source",
		"Copy destination", "Move destination",
	} {
		t.Run(name, func(t *testing.T) {
			// Both roots are writable by this process: only application confinement
			// can reject these calls. Never use real system files as escape targets.
			base := t.TempDir()
			root := filepath.Join(base, "allowed")
			sibling := filepath.Join(base, "allowed-sibling")
			inside := filepath.Join(root, "source")
			outside := filepath.Join(sibling, "sentinel")
			const sentinel = "a sentinel that must remain unchanged\n"
			writeTestFile(t, inside, "inside")
			writeTestFile(t, outside, sentinel)
			ops, err := New([]string{root}, 1024)
			if err != nil {
				t.Fatal(err)
			}
			destination := filepath.Join(root, "destination")
			calls := map[string]func() error{
				"Read":    func() error { _, err := ops.Read(ReadRequest{Path: outside}); return err },
				"Write":   func() error { _, err := ops.Write(WriteRequest{Path: outside, Content: "x"}); return err },
				"Replace": func() error { _, err := ops.Replace(ReplaceRequest{Path: outside, Find: "a"}); return err },
				"Delete":  func() error { _, err := ops.Delete(outside, false); return err },
				"List":    func() error { _, err := ops.List(sibling); return err },
				"Mkdir":   func() error { _, err := ops.Mkdir(filepath.Join(sibling, "nope")); return err },
				"Tree":    func() error { _, err := ops.Tree(sibling, 0, false); return err },
				"Stat":    func() error { _, err := ops.Stat(outside); return err },
				"Find":    func() error { _, err := ops.Find(sibling, "*"); return err },
				"Grep":    func() error { _, err := ops.Grep(GrepRequest{Path: sibling, Substring: "sentinel"}); return err },
				"Open": func() error {
					file, _, err := ops.Open(outside)
					if file != nil {
						file.Close()
					}
					return err
				},
				"WriteFrom":        func() error { _, err := ops.WriteFrom(outside, strings.NewReader("x")); return err },
				"Copy source":      func() error { _, err := ops.Copy(outside, destination); return err },
				"Move source":      func() error { _, err := ops.Move(outside, destination); return err },
				"Copy destination": func() error { _, err := ops.Copy(inside, outside); return err },
				"Move destination": func() error { _, err := ops.Move(inside, outside); return err },
			}
			err = calls[name]()
			for path, want := range map[string]string{outside: sentinel, inside: "inside"} {
				got, readErr := os.ReadFile(path)
				if readErr != nil || string(got) != want {
					t.Errorf("%s changed: bytes=%q error=%v", path, got, readErr)
				}
			}
			for _, path := range []string{destination, filepath.Join(sibling, "nope")} {
				if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
					t.Errorf("unexpected escape side effect at %s: %v", path, statErr)
				}
			}
			requireErrType(t, err, TypeDenied)
			fsErr, _ := AsError(err)
			if fsErr.Unwrap() != nil {
				t.Errorf("expected application confinement, not an OS permission error: %v", err)
			}
		})
	}
}

func TestWriteAndRead(t *testing.T) {
	ops, root := newTestOps(t)
	path := filepath.Join(root, "nested", "note.txt")

	written, err := ops.Write(WriteRequest{Path: path, Content: "line one\nline two\n"})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if !written.Created {
		t.Error("expected Created on a new file")
	}
	if written.BytesWritten != 18 {
		t.Errorf("BytesWritten = %d, want 18", written.BytesWritten)
	}

	got, err := ops.Read(ReadRequest{Path: path})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if got.Content != "line one\nline two\n" {
		t.Errorf("Content = %q", got.Content)
	}
	if got.Encoding != EncodingText {
		t.Errorf("Encoding = %q, want %q", got.Encoding, EncodingText)
	}
	if got.LineCount != 2 {
		t.Errorf("LineCount = %d, want 2", got.LineCount)
	}

	appended, err := ops.Write(WriteRequest{Path: path, Content: "line three", Append: true})
	if err != nil {
		t.Fatalf("Write append: %v", err)
	}
	if appended.Created {
		t.Error("Created should be false when appending to an existing file")
	}
	if appended.Size != 28 {
		t.Errorf("Size = %d, want 28", appended.Size)
	}
}

func TestWriteBase64RoundTrip(t *testing.T) {
	ops, root := newTestOps(t)
	path := filepath.Join(root, "bin.dat")

	// 0xff is invalid UTF-8, so this also covers the text-read guard.
	if _, err := ops.Write(WriteRequest{Path: path, Content: "/w==", Encoding: EncodingBase64}); err != nil {
		t.Fatalf("Write: %v", err)
	}

	got, err := ops.Read(ReadRequest{Path: path, Encoding: EncodingBase64})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if got.Content != "/w==" {
		t.Errorf("Content = %q, want %q", got.Content, "/w==")
	}

	_, err = ops.Read(ReadRequest{Path: path, Encoding: EncodingText})
	requireErrType(t, err, TypeDecode)
}

func TestWriteRejectsBadInput(t *testing.T) {
	ops, root := newTestOps(t)

	t.Run("invalid base64", func(t *testing.T) {
		_, err := ops.Write(WriteRequest{
			Path: filepath.Join(root, "x"), Content: "not base64!", Encoding: EncodingBase64,
		})
		requireErrType(t, err, TypeDecode)
	})

	t.Run("unknown encoding", func(t *testing.T) {
		_, err := ops.Write(WriteRequest{
			Path: filepath.Join(root, "x"), Content: "x", Encoding: Encoding("latin1"),
		})
		requireErrType(t, err, TypeInvalidArg)
	})

	t.Run("target is a directory", func(t *testing.T) {
		_, err := ops.Write(WriteRequest{Path: root, Content: "x"})
		requireErrType(t, err, TypeIsDir)
	})
}

func TestWriteNewlineFlags(t *testing.T) {
	ops, root := newTestOps(t)
	path := filepath.Join(root, "wrapped.txt")

	if _, err := ops.Write(WriteRequest{
		Path: path, Content: "body", LeadingNewline: true, TrailingNewline: true,
	}); err != nil {
		t.Fatalf("Write: %v", err)
	}

	got, err := ops.Read(ReadRequest{Path: path})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if got.Content != "\nbody\n" {
		t.Errorf("Content = %q, want %q", got.Content, "\nbody\n")
	}
}

func TestReadLineRange(t *testing.T) {
	ops, root := newTestOps(t)
	path := filepath.Join(root, "many.txt")
	writeTestFile(t, path, "a\nb\nc\nd\ne\n")

	got, err := ops.Read(ReadRequest{Path: path, StartLine: 1, EndLine: 3})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if got.Content != "b\nc" {
		t.Errorf("Content = %q, want %q", got.Content, "b\nc")
	}
	if !got.Partial {
		t.Error("expected Partial on a ranged read")
	}

	t.Run("end before start", func(t *testing.T) {
		_, err := ops.Read(ReadRequest{Path: path, StartLine: 3, EndLine: 2})
		requireErrType(t, err, TypeInvalidArg)
	})

	t.Run("negative", func(t *testing.T) {
		_, err := ops.Read(ReadRequest{Path: path, StartLine: -1})
		requireErrType(t, err, TypeInvalidArg)
	})

	t.Run("range with base64", func(t *testing.T) {
		_, err := ops.Read(ReadRequest{Path: path, Encoding: EncodingBase64, EndLine: 2})
		requireErrType(t, err, TypeInvalidArg)
	})
}

func TestReadMissingAndDirectory(t *testing.T) {
	ops, root := newTestOps(t)

	_, err := ops.Read(ReadRequest{Path: filepath.Join(root, "absent.txt")})
	requireErrType(t, err, TypeNotFound)

	_, err = ops.Read(ReadRequest{Path: root})
	requireErrType(t, err, TypeIsDir)
}

func TestReadMultiple(t *testing.T) {
	ops, root := newTestOps(t)
	writeTestFile(t, filepath.Join(root, "one.txt"), "first")

	entries, err := ops.ReadMultiple([]string{
		filepath.Join(root, "one.txt"),
		filepath.Join(root, "missing.txt"),
	})
	if err != nil {
		t.Fatalf("ReadMultiple: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("got %d entries, want 2", len(entries))
	}
	if entries[0].Content != "first" {
		t.Errorf("entry 0 content = %q", entries[0].Content)
	}
	// A missing file has to surface per entry, or one bad path would sink the batch.
	if entries[1].ErrorType != TypeNotFound {
		t.Errorf("entry 1 error type = %q, want %q", entries[1].ErrorType, TypeNotFound)
	}

	t.Run("empty", func(t *testing.T) {
		_, err := ops.ReadMultiple(nil)
		requireErrType(t, err, TypeInvalidArg)
	})

	t.Run("over the limit", func(t *testing.T) {
		paths := make([]string, MaxReadMultipleFiles+1)
		for i := range paths {
			paths[i] = filepath.Join(root, "one.txt")
		}
		_, err := ops.ReadMultiple(paths)
		requireErrType(t, err, TypeInvalidArg)
	})
}

func TestReplace(t *testing.T) {
	ops, root := newTestOps(t)

	t.Run("all occurrences by default", func(t *testing.T) {
		path := filepath.Join(root, "all.txt")
		writeTestFile(t, path, "foo bar foo")

		got, err := ops.Replace(ReplaceRequest{Path: path, Find: "foo", Replace: "baz"})
		if err != nil {
			t.Fatalf("Replace: %v", err)
		}
		if got.Replacements != 2 {
			t.Errorf("Replacements = %d, want 2", got.Replacements)
		}
		assertFileContent(t, path, "baz bar baz")
	})

	t.Run("first occurrence only", func(t *testing.T) {
		path := filepath.Join(root, "first.txt")
		writeTestFile(t, path, "foo bar foo")

		all := false
		got, err := ops.Replace(ReplaceRequest{
			Path: path, Find: "foo", Replace: "baz", AllOccurrences: &all,
		})
		if err != nil {
			t.Fatalf("Replace: %v", err)
		}
		if got.Replacements != 1 {
			t.Errorf("Replacements = %d, want 1", got.Replacements)
		}
		assertFileContent(t, path, "baz bar foo")
	})

	t.Run("regex", func(t *testing.T) {
		path := filepath.Join(root, "re.txt")
		writeTestFile(t, path, "a1b22c333")

		got, err := ops.Replace(ReplaceRequest{Path: path, Find: `\d+`, Replace: "#", Regex: true})
		if err != nil {
			t.Fatalf("Replace: %v", err)
		}
		if got.Replacements != 3 {
			t.Errorf("Replacements = %d, want 3", got.Replacements)
		}
		assertFileContent(t, path, "a#b#c#")
	})

	t.Run("no match leaves the file alone", func(t *testing.T) {
		path := filepath.Join(root, "nomatch.txt")
		writeTestFile(t, path, "unchanged")

		got, err := ops.Replace(ReplaceRequest{Path: path, Find: "absent", Replace: "x"})
		if err != nil {
			t.Fatalf("Replace: %v", err)
		}
		if got.Replacements != 0 {
			t.Errorf("Replacements = %d, want 0", got.Replacements)
		}
		assertFileContent(t, path, "unchanged")
	})

	t.Run("empty find", func(t *testing.T) {
		_, err := ops.Replace(ReplaceRequest{Path: filepath.Join(root, "all.txt"), Find: ""})
		requireErrType(t, err, TypeInvalidArg)
	})

	t.Run("invalid regex", func(t *testing.T) {
		_, err := ops.Replace(ReplaceRequest{
			Path: filepath.Join(root, "all.txt"), Find: "([", Regex: true,
		})
		requireErrType(t, err, TypeInvalidArg)
	})
}

func assertFileContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back %s: %v", path, err)
	}
	if string(got) != want {
		t.Errorf("file content = %q, want %q", got, want)
	}
}

func TestDelete(t *testing.T) {
	ops, root := newTestOps(t)

	t.Run("file", func(t *testing.T) {
		path := filepath.Join(root, "gone.txt")
		writeTestFile(t, path, "x")

		got, err := ops.Delete(path, false)
		if err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if got.Type != KindFile {
			t.Errorf("Type = %q, want %q", got.Type, KindFile)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Error("file still exists")
		}
	})

	t.Run("directory needs recursive", func(t *testing.T) {
		dir := filepath.Join(root, "tree")
		writeTestFile(t, filepath.Join(dir, "child.txt"), "x")

		_, err := ops.Delete(dir, false)
		requireErrType(t, err, TypeIsDir)
		if _, err := os.Stat(dir); err != nil {
			t.Error("directory should survive a non-recursive delete")
		}

		if _, err := ops.Delete(dir, true); err != nil {
			t.Fatalf("Delete recursive: %v", err)
		}
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Error("directory still exists")
		}
	})

	t.Run("missing", func(t *testing.T) {
		_, err := ops.Delete(filepath.Join(root, "never"), false)
		requireErrType(t, err, TypeNotFound)
	})
}

func TestListAndMkdir(t *testing.T) {
	ops, root := newTestOps(t)
	writeTestFile(t, filepath.Join(root, "a.txt"), "aa")
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	listed, err := ops.List(root)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(listed.Entries) != 2 {
		t.Fatalf("got %d entries, want 2", len(listed.Entries))
	}
	byName := map[string]DirEntry{}
	for _, e := range listed.Entries {
		byName[e.Name] = e
	}
	if byName["a.txt"].Type != KindFile || byName["a.txt"].Size != 2 {
		t.Errorf("a.txt = %+v", byName["a.txt"])
	}
	if byName["sub"].Type != KindDir {
		t.Errorf("sub = %+v", byName["sub"])
	}

	t.Run("list a file", func(t *testing.T) {
		_, err := ops.List(filepath.Join(root, "a.txt"))
		requireErrType(t, err, TypeNotDir)
	})

	t.Run("mkdir creates", func(t *testing.T) {
		got, err := ops.Mkdir(filepath.Join(root, "deep", "deeper"))
		if err != nil {
			t.Fatalf("Mkdir: %v", err)
		}
		if !got.Created {
			t.Error("expected Created")
		}
	})

	t.Run("mkdir is idempotent", func(t *testing.T) {
		got, err := ops.Mkdir(filepath.Join(root, "sub"))
		if err != nil {
			t.Fatalf("Mkdir: %v", err)
		}
		if got.Created {
			t.Error("Created should be false for an existing directory")
		}
	})

	t.Run("mkdir over a file", func(t *testing.T) {
		_, err := ops.Mkdir(filepath.Join(root, "a.txt"))
		requireErrType(t, err, TypeExists)
	})
}

func TestTree(t *testing.T) {
	ops, root := newTestOps(t)
	writeTestFile(t, filepath.Join(root, "top.txt"), "x")
	writeTestFile(t, filepath.Join(root, "a", "b", "c", "deep.txt"), "x")

	t.Run("depth limits descent", func(t *testing.T) {
		node, err := ops.Tree(root, 1, false)
		if err != nil {
			t.Fatalf("Tree: %v", err)
		}
		for _, child := range node.Children {
			if child.Name == "a" && len(child.Children) != 0 {
				t.Error("depth 1 should not descend into a/")
			}
		}
	})

	t.Run("deeper depth descends", func(t *testing.T) {
		node, err := ops.Tree(root, 4, false)
		if err != nil {
			t.Fatalf("Tree: %v", err)
		}
		if !treeHas(node, "deep.txt") {
			t.Error("expected to reach deep.txt at depth 4")
		}
	})

	t.Run("negative depth", func(t *testing.T) {
		_, err := ops.Tree(root, -1, false)
		requireErrType(t, err, TypeInvalidArg)
	})
}

func treeHas(node *FileNode, name string) bool {
	if node.Name == name {
		return true
	}
	for _, child := range node.Children {
		if treeHas(child, name) {
			return true
		}
	}
	return false
}

func TestCopyAndMove(t *testing.T) {
	ops, root := newTestOps(t)

	t.Run("file", func(t *testing.T) {
		src := filepath.Join(root, "src.txt")
		writeTestFile(t, src, "payload")

		got, err := ops.Copy(src, filepath.Join(root, "copies", "dst.txt"))
		if err != nil {
			t.Fatalf("Copy: %v", err)
		}
		if got.Type != KindFile {
			t.Errorf("Type = %q", got.Type)
		}
		assertFileContent(t, filepath.Join(root, "copies", "dst.txt"), "payload")
		assertFileContent(t, src, "payload")
	})

	t.Run("directory", func(t *testing.T) {
		writeTestFile(t, filepath.Join(root, "tree", "nested", "f.txt"), "deep")

		got, err := ops.Copy(filepath.Join(root, "tree"), filepath.Join(root, "tree-copy"))
		if err != nil {
			t.Fatalf("Copy: %v", err)
		}
		if got.Type != KindDir {
			t.Errorf("Type = %q", got.Type)
		}
		assertFileContent(t, filepath.Join(root, "tree-copy", "nested", "f.txt"), "deep")
	})

	// Without this guard the recursion writes into its own source until the disk fills.
	t.Run("directory into itself", func(t *testing.T) {
		_, err := ops.Copy(filepath.Join(root, "tree"), filepath.Join(root, "tree", "inner"))
		requireErrType(t, err, TypeInvalidArg)
	})

	t.Run("missing source", func(t *testing.T) {
		_, err := ops.Copy(filepath.Join(root, "absent"), filepath.Join(root, "x"))
		requireErrType(t, err, TypeNotFound)
	})

	t.Run("move", func(t *testing.T) {
		src := filepath.Join(root, "movable.txt")
		writeTestFile(t, src, "moved")
		dst := filepath.Join(root, "moved", "here.txt")

		if _, err := ops.Move(src, dst); err != nil {
			t.Fatalf("Move: %v", err)
		}
		assertFileContent(t, dst, "moved")
		if _, err := os.Stat(src); !errors.Is(err, os.ErrNotExist) {
			t.Error("source should be gone after a move")
		}
	})
}

func TestFind(t *testing.T) {
	ops, root := newTestOps(t)
	writeTestFile(t, filepath.Join(root, "alpha.go"), "x")
	writeTestFile(t, filepath.Join(root, "sub", "beta.go"), "x")
	writeTestFile(t, filepath.Join(root, "sub", "gamma.txt"), "x")

	got, err := ops.Find(root, "*.go")
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if len(got.Matches) != 2 {
		t.Fatalf("got %d matches, want 2: %+v", len(got.Matches), got.Matches)
	}

	t.Run("no matches is not an error", func(t *testing.T) {
		got, err := ops.Find(root, "*.rs")
		if err != nil {
			t.Fatalf("Find: %v", err)
		}
		if len(got.Matches) != 0 {
			t.Errorf("got %d matches, want 0", len(got.Matches))
		}
	})

	t.Run("empty pattern", func(t *testing.T) {
		_, err := ops.Find(root, "")
		requireErrType(t, err, TypeInvalidArg)
	})
}

func TestGrep(t *testing.T) {
	ops, root := newTestOps(t)
	writeTestFile(t, filepath.Join(root, "a.txt"), "needle here\nnothing\n")
	writeTestFile(t, filepath.Join(root, "sub", "b.txt"), "also needle\n")

	got, err := ops.Grep(GrepRequest{Path: root, Substring: "needle"})
	if err != nil {
		t.Fatalf("Grep: %v", err)
	}
	if len(got.Matches) != 2 {
		t.Fatalf("got %d matches, want 2: %+v", len(got.Matches), got.Matches)
	}
	if got.Truncated {
		t.Error("should not be truncated")
	}
	for _, m := range got.Matches {
		if m.Line < 1 {
			t.Errorf("line numbers are 1-based, got %d", m.Line)
		}
	}

	t.Run("max results truncates", func(t *testing.T) {
		got, err := ops.Grep(GrepRequest{Path: root, Substring: "needle", MaxResults: 1})
		if err != nil {
			t.Fatalf("Grep: %v", err)
		}
		if len(got.Matches) != 1 {
			t.Errorf("got %d matches, want 1", len(got.Matches))
		}
		if !got.Truncated {
			t.Error("expected Truncated")
		}
	})

	t.Run("depth limits descent", func(t *testing.T) {
		got, err := ops.Grep(GrepRequest{Path: root, Substring: "needle", Depth: 1})
		if err != nil {
			t.Fatalf("Grep: %v", err)
		}
		if len(got.Matches) != 1 {
			t.Errorf("got %d matches at depth 1, want 1: %+v", len(got.Matches), got.Matches)
		}
	})

	t.Run("empty substring", func(t *testing.T) {
		_, err := ops.Grep(GrepRequest{Path: root})
		requireErrType(t, err, TypeInvalidArg)
	})
}

func TestStat(t *testing.T) {
	ops, root := newTestOps(t)
	path := filepath.Join(root, "stat-me.txt")
	writeTestFile(t, path, "12345")

	got, err := ops.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if got.Size != 5 {
		t.Errorf("Size = %d, want 5", got.Size)
	}
	if !got.IsFile || got.IsDirectory {
		t.Errorf("IsFile = %v, IsDirectory = %v", got.IsFile, got.IsDirectory)
	}
	if got.Permissions != "0644" {
		t.Errorf("Permissions = %q, want 0644", got.Permissions)
	}
	if got.Modified.IsZero() {
		t.Error("Modified should be set")
	}

	t.Run("directory", func(t *testing.T) {
		got, err := ops.Stat(root)
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		if !got.IsDirectory {
			t.Error("expected IsDirectory")
		}
	})
}

func TestUploadAndDownload(t *testing.T) {
	ops, root := newTestOps(t) // maxUpload is 1024
	path := filepath.Join(root, "uploaded.bin")

	got, err := ops.WriteFrom(path, strings.NewReader("streamed content"))
	if err != nil {
		t.Fatalf("WriteFrom: %v", err)
	}
	if got.BytesWritten != 16 || !got.Created {
		t.Errorf("result = %+v", got)
	}

	reader, info, err := ops.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer reader.Close()
	if info.Size != 16 {
		t.Errorf("Size = %d, want 16", info.Size)
	}
	body := make([]byte, 32)
	n, _ := reader.Read(body)
	if string(body[:n]) != "streamed content" {
		t.Errorf("downloaded %q", body[:n])
	}

	t.Run("over the limit", func(t *testing.T) {
		over := filepath.Join(root, "too-big.bin")
		_, err := ops.WriteFrom(over, strings.NewReader(strings.Repeat("x", 1025)))
		requireErrType(t, err, TypeTooLarge)
		// A rejected upload must not leave the partial file behind.
		if _, err := os.Stat(over); !errors.Is(err, os.ErrNotExist) {
			t.Error("partial upload should have been discarded")
		}
	})

	t.Run("an existing file survives a rejected upload", func(t *testing.T) {
		existing := filepath.Join(root, "existing.txt")
		writeTestFile(t, existing, "original")

		_, err := ops.WriteFrom(existing, strings.NewReader(strings.Repeat("x", 1025)))
		requireErrType(t, err, TypeTooLarge)
		assertFileContent(t, existing, "original")
	})

	t.Run("download a directory", func(t *testing.T) {
		_, _, err := ops.Open(root)
		requireErrType(t, err, TypeIsDir)
	})
}

func TestAllowedDirs(t *testing.T) {
	ops, root := newTestOps(t)
	got := ops.AllowedDirs()
	if len(got) != 1 || got[0] != root {
		t.Errorf("AllowedDirs = %v, want [%s]", got, root)
	}
	if strings.HasSuffix(got[0], string(filepath.Separator)) {
		t.Error("the internal trailing separator should not leak to callers")
	}
	if ops.MaxUploadSize() != 1024 {
		t.Errorf("MaxUploadSize = %d, want 1024", ops.MaxUploadSize())
	}
}
