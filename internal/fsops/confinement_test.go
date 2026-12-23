package fsops

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func confinedSiblings(t *testing.T) (*Ops, string, string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, outside := filepath.Join(base, "allowed"), filepath.Join(base, "allowed-sibling")
	for _, path := range []string{root, outside} {
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ops, err := New([]string{root}, 1024)
	if err != nil {
		t.Fatal(err)
	}
	return ops, root, outside
}

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func assertAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Errorf("expected %s to be absent, got %v", path, err)
	}
}

func TestGrepConfinesLinksBeforeSniffingAndOpening(t *testing.T) {
	ops, root, outside := confinedSiblings(t)
	search := filepath.Join(root, "search")
	writeTestFile(t, filepath.Join(search, "plain.txt"), "needle plain\n")
	writeTestFile(t, filepath.Join(root, "internal.txt"), "needle internal\n")
	writeTestFile(t, filepath.Join(outside, "secret.txt"), "needle secret\n")
	mustSymlink(t, "../internal.txt", filepath.Join(search, "internal.txt"))
	mustSymlink(t, filepath.Join(outside, "secret.txt"), filepath.Join(search, "external.txt"))
	mustSymlink(t, filepath.Join(outside, "secret.txt"), filepath.Join(search, "extensionless"))
	mustSymlink(t, outside, filepath.Join(search, "directory.txt"))
	mustSymlink(t, "missing", filepath.Join(search, "dangling.txt"))
	mustSymlink(t, "loop.txt", filepath.Join(search, "loop.txt"))
	mustSymlink(t, ".", filepath.Join(search, "parent"))

	got, err := ops.Grep(GrepRequest{Path: search, Substring: "needle"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Truncated || len(got.Matches) != 2 {
		t.Fatalf("unexpected matches: %+v", got)
	}
	for _, match := range got.Matches {
		if match.Text != "needle plain" && match.Text != "needle internal" {
			t.Errorf("leaked external content: %+v", match)
		}
		if match.Line != 1 || filepath.Dir(match.Path) != search {
			t.Errorf("unexpected match metadata: %+v", match)
		}
	}
	assertFileContent(t, filepath.Join(outside, "secret.txt"), "needle secret\n")
}

func TestCopyRejectsEscapingDestinationLinks(t *testing.T) {
	for _, directory := range []bool{false, true} {
		for _, dangling := range []bool{false, true} {
			name := "file"
			if directory {
				name = "directory"
			}
			if dangling {
				name += "-dangling"
			}
			t.Run(name, func(t *testing.T) {
				ops, root, outside := confinedSiblings(t)
				src, dst := filepath.Join(root, "src"), filepath.Join(root, "dst")
				writeTestFile(t, filepath.Join(src, "a-good.txt"), "copied before failure")
				writeTestFile(t, filepath.Join(dst, "keep.txt"), "keep")
				target := filepath.Join(outside, "target")
				link := filepath.Join(dst, "z-bad")
				if directory {
					writeTestFile(t, filepath.Join(src, "z-bad", "payload.txt"), "replacement")
					if !dangling {
						writeTestFile(t, filepath.Join(target, "payload.txt"), "sentinel")
					}
				} else {
					writeTestFile(t, filepath.Join(src, "z-bad"), "replacement")
					if !dangling {
						writeTestFile(t, target, "sentinel")
					}
				}
				mustSymlink(t, target, link)
				result, err := ops.Copy(src, dst)
				if result != nil {
					t.Errorf("failed recursive copy returned success: %+v", result)
				}
				if dangling {
					assertAbsent(t, target)
				} else if directory {
					assertFileContent(t, filepath.Join(target, "payload.txt"), "sentinel")
				} else {
					assertFileContent(t, target, "sentinel")
				}
				assertFileContent(t, filepath.Join(dst, "keep.txt"), "keep")
				// Recursive copy is not a transaction: earlier safe entries remain.
				assertFileContent(t, filepath.Join(dst, "a-good.txt"), "copied before failure")
				requireErrType(t, err, TypeDenied)
			})
		}
	}
}

func TestDanglingLinkParentTraversalPreservesVictim(t *testing.T) {
	for _, absolute := range []bool{false, true} {
		for _, operation := range []string{"delete", "write", "upload"} {
			name := "relative/" + operation
			if absolute {
				name = "absolute/" + operation
			}
			t.Run(name, func(t *testing.T) {
				ops, root := newTestOps(t)
				if err := os.MkdirAll(filepath.Join(root, "nested", "dir"), 0o755); err != nil {
					t.Fatal(err)
				}
				victim := filepath.Join(root, "victim")
				intended := filepath.Join(root, "nested", "victim")
				writeTestFile(t, victim, "sentinel")
				mustSymlink(t, "nested/dir", filepath.Join(root, "hop"))
				link := filepath.Join(root, "link")
				target := "hop/../victim"
				if absolute {
					// Join would erase the very traversal this fixture exercises.
					target = root + "/" + target
				}
				mustSymlink(t, target, link)
				if _, err := filepath.EvalSymlinks(link); !os.IsNotExist(err) {
					t.Fatalf("expected dangling link, got %v", err)
				}

				var result *WriteResult
				var err error
				switch operation {
				case "delete":
					var deleted *DeleteResult
					deleted, err = ops.Delete(link, false)
					if deleted != nil {
						t.Errorf("dangling delete returned success: %+v", deleted)
					}
				case "write":
					result, err = ops.Write(WriteRequest{Path: link, Content: "replacement"})
				case "upload":
					result, err = ops.WriteFrom(link, strings.NewReader("replacement"))
				}
				assertFileContent(t, victim, "sentinel")
				if got, readErr := os.Readlink(link); readErr != nil || got != target {
					t.Errorf("link changed: target=%q, err=%v", got, readErr)
				}
				if operation == "delete" {
					assertAbsent(t, intended)
					requireErrType(t, err, TypeNotFound)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if result == nil || result.Path != intended || !result.Created {
					t.Fatalf("unexpected write result: %+v", result)
				}
				assertFileContent(t, intended, "replacement")
				assertFileContent(t, link, "replacement")
			})
		}
	}
}

func TestDeleteUnlinksTheLinkNotItsTarget(t *testing.T) {
	for _, directory := range []bool{false, true} {
		for _, recursive := range []bool{false, true} {
			name := "file"
			if directory {
				name = "directory"
			}
			if recursive {
				name += "/recursive"
			}
			t.Run(name, func(t *testing.T) {
				ops, root := newTestOps(t)
				target := filepath.Join(root, "target")
				canary := target
				if directory {
					canary = filepath.Join(target, "canary.txt")
				}
				writeTestFile(t, canary, "sentinel")
				link := filepath.Join(root, "link")
				mustSymlink(t, target, link)

				got, err := ops.Delete(link, recursive)
				if err != nil {
					t.Fatalf("Delete: %v", err)
				}
				if got.Path != link || got.Type != KindSymlink {
					t.Errorf("result describes the target rather than the link: %+v", got)
				}
				assertAbsent(t, link)
				assertFileContent(t, canary, "sentinel")
			})
		}
	}
}

func TestDeleteLinkThroughLinkedParent(t *testing.T) {
	for _, recursive := range []bool{false, true} {
		t.Run(fmt.Sprintf("recursive=%v", recursive), func(t *testing.T) {
			ops, root := newTestOps(t)
			parent := filepath.Join(root, "parent")
			if err := os.Mkdir(parent, 0o755); err != nil {
				t.Fatal(err)
			}
			canary := filepath.Join(root, "target", "canary.txt")
			writeTestFile(t, canary, "sentinel")
			link := filepath.Join(parent, "link")
			mustSymlink(t, "../target", link)
			mustSymlink(t, "parent", filepath.Join(root, "alias"))
			requestedPath := filepath.Join(root, "alias", "link")

			got, err := ops.Delete(requestedPath, recursive)
			if err != nil {
				t.Fatal(err)
			}
			if got.Path != requestedPath || got.Type != KindSymlink {
				t.Errorf("unexpected result: %+v", got)
			}
			assertAbsent(t, link)
			assertFileContent(t, canary, "sentinel")
		})
	}
}

func TestDeleteRejectsLinkWithExternalParent(t *testing.T) {
	for _, recursive := range []bool{false, true} {
		t.Run(fmt.Sprintf("recursive=%v", recursive), func(t *testing.T) {
			ops, root, outside := confinedSiblings(t)
			target := filepath.Join(root, "target")
			writeTestFile(t, target, "sentinel")
			link := filepath.Join(outside, "link")
			mustSymlink(t, target, link)
			mustSymlink(t, outside, filepath.Join(root, "alias"))

			_, err := ops.Delete(filepath.Join(root, "alias", "link"), recursive)
			requireErrType(t, err, TypeDenied)
			if got, err := os.Readlink(link); err != nil || got != target {
				t.Errorf("external link changed: target=%q, err=%v", got, err)
			}
			assertFileContent(t, target, "sentinel")
		})
	}
}

func TestLinkParentTraversalRejectsExternalTargets(t *testing.T) {
	for _, dangling := range []bool{false, true} {
		for _, operation := range []string{"delete", "write", "upload"} {
			name := "existing/" + operation
			if dangling {
				name = "dangling/" + operation
			}
			t.Run(name, func(t *testing.T) {
				ops, root, outside := confinedSiblings(t)
				if err := os.Mkdir(filepath.Join(outside, "dir"), 0o755); err != nil {
					t.Fatal(err)
				}
				victim := filepath.Join(root, "victim")
				intended := filepath.Join(outside, "victim")
				writeTestFile(t, victim, "inside sentinel")
				if !dangling {
					writeTestFile(t, intended, "outside sentinel")
				}
				mustSymlink(t, filepath.Join(outside, "dir"), filepath.Join(root, "hop"))
				link := filepath.Join(root, "link")
				mustSymlink(t, "hop/../victim", link)
				var err error
				switch operation {
				case "delete":
					_, err = ops.Delete(link, false)
				case "write":
					_, err = ops.Write(WriteRequest{Path: link, Content: "bad"})
				case "upload":
					_, err = ops.WriteFrom(link, strings.NewReader("bad"))
				}
				assertFileContent(t, victim, "inside sentinel")
				if dangling {
					assertAbsent(t, intended)
				} else {
					assertFileContent(t, intended, "outside sentinel")
				}
				requireErrType(t, err, TypeDenied)
			})
		}
	}
}

func TestMissingLinkParentTraversalFailsSafely(t *testing.T) {
	for _, operation := range []string{"delete", "write", "upload"} {
		t.Run(operation, func(t *testing.T) {
			ops, root := newTestOps(t)
			victim := filepath.Join(root, "victim")
			nestedVictim := filepath.Join(root, "nested", "victim")
			writeTestFile(t, victim, "root sentinel")
			writeTestFile(t, nestedVictim, "nested sentinel")
			mustSymlink(t, "nested/missing", filepath.Join(root, "hop"))
			link := filepath.Join(root, "link")
			mustSymlink(t, "hop/../victim", link)
			var err error
			switch operation {
			case "delete":
				_, err = ops.Delete(link, false)
			case "write":
				_, err = ops.Write(WriteRequest{Path: link, Content: "bad"})
			case "upload":
				_, err = ops.WriteFrom(link, strings.NewReader("bad"))
			}
			assertFileContent(t, victim, "root sentinel")
			assertFileContent(t, nestedVictim, "nested sentinel")
			assertAbsent(t, filepath.Join(root, "nested", "missing"))
			requireErrType(t, err, TypeNotFound)
		})
	}
}

func TestResolveMissingPathLinkBudget(t *testing.T) {
	_, root := newTestOps(t)
	mustSymlink(t, "loop", filepath.Join(root, "loop"))
	mustSymlink(t, "second", filepath.Join(root, "first"))
	mustSymlink(t, "first", filepath.Join(root, "second"))
	mustSymlink(t, filepath.Join(root, "tail"), filepath.Join(root, "chain"))
	mustSymlink(t, "missing/leaf", filepath.Join(root, "tail"))
	for _, tc := range []struct {
		name    string
		path    string
		initial int
		want    int
		loop    bool
	}{
		{name: "self loop", path: "loop", want: 256, loop: true},
		{name: "mutual loop", path: "first", want: 256, loop: true},
		{name: "last two links", path: "chain", initial: 253, want: 255},
		{name: "exhausted across absolute target", path: "chain", initial: 254, want: 256, loop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			links := tc.initial
			got, err := resolveMissingPath(filepath.Join(root, tc.path), &links)
			if links != tc.want {
				t.Errorf("followed %d links, want %d", links, tc.want)
			}
			if tc.loop {
				if !errors.Is(err, syscall.ELOOP) || got != "" {
					t.Fatalf("expected ELOOP and no path, got %q, %v", got, err)
				}
				return
			}
			if err != nil || got != filepath.Join(root, "missing", "leaf") {
				t.Fatalf("unexpected dangling resolution: %q, %v", got, err)
			}
		})
	}
}

func TestCopyAllowsInternalDestinationLinks(t *testing.T) {
	for _, dangling := range []bool{false, true} {
		t.Run(map[bool]string{false: "existing", true: "dangling"}[dangling], func(t *testing.T) {
			ops, root := newTestOps(t)
			src, dst := filepath.Join(root, "src"), filepath.Join(root, "dst")
			writeTestFile(t, filepath.Join(src, "dir", "data.txt"), "directory data")
			writeTestFile(t, filepath.Join(src, "file.txt"), "file data")
			if err := os.Mkdir(dst, 0o755); err != nil {
				t.Fatal(err)
			}
			if !dangling {
				writeTestFile(t, filepath.Join(root, "real-dir", "data.txt"), "old")
				writeTestFile(t, filepath.Join(root, "real-file.txt"), "old")
			}
			mustSymlink(t, "../real-dir", filepath.Join(dst, "dir"))
			mustSymlink(t, "../real-file.txt", filepath.Join(dst, "file.txt"))
			if _, err := ops.Copy(src, dst); err != nil {
				t.Fatal(err)
			}
			assertFileContent(t, filepath.Join(root, "real-dir", "data.txt"), "directory data")
			assertFileContent(t, filepath.Join(root, "real-file.txt"), "file data")
		})
	}
}

func TestCopySourceLinksAndDestinationCycles(t *testing.T) {
	ops, root, outside := confinedSiblings(t)
	src := filepath.Join(root, "src")
	writeTestFile(t, filepath.Join(src, "good.txt"), "good")
	writeTestFile(t, filepath.Join(outside, "sentinel"), "secret")
	mustSymlink(t, "good.txt", filepath.Join(src, "internal"))
	mustSymlink(t, filepath.Join(outside, "sentinel"), filepath.Join(src, "external"))
	mustSymlink(t, "absent", filepath.Join(src, "dangling"))
	mustSymlink(t, ".", filepath.Join(src, "cycle"))
	copy := filepath.Join(root, "copy")
	if _, err := ops.Copy(src, copy); err != nil {
		t.Fatal(err)
	}
	assertFileContent(t, filepath.Join(copy, "good.txt"), "good")
	for _, name := range []string{"internal", "external", "dangling", "cycle"} {
		assertAbsent(t, filepath.Join(copy, name))
	}
	// An explicitly requested internal source link still works.
	if _, err := ops.Copy(filepath.Join(src, "internal"), filepath.Join(root, "direct")); err != nil {
		t.Fatal(err)
	}
	assertFileContent(t, filepath.Join(root, "direct"), "good")

	mustSymlink(t, "loop", filepath.Join(root, "loop"))
	_, err := ops.Copy(src, filepath.Join(root, "loop"))
	requireErrType(t, err, TypeIO)
	// Resolving an alias before the subtree check prevents unbounded recursion.
	mustSymlink(t, src, filepath.Join(root, "alias"))
	_, err = ops.Copy(src, filepath.Join(root, "alias", "missing", "copy"))
	requireErrType(t, err, TypeInvalidArg)
	assertAbsent(t, filepath.Join(src, "missing"))
	// A nested destination link into the source must not overwrite the source.
	mustSymlink(t, filepath.Join(src, "good.txt"), filepath.Join(root, "copy", "alias"))
	writeTestFile(t, filepath.Join(src, "alias"), "bad")
	_, err = ops.Copy(src, copy)
	requireErrType(t, err, TypeInvalidArg)
	assertFileContent(t, filepath.Join(src, "good.txt"), "good")
}

func TestCopyOntoSameFileDoesNotTruncate(t *testing.T) {
	for _, hardlink := range []bool{false, true} {
		t.Run(map[bool]string{false: "same path", true: "hardlink"}[hardlink], func(t *testing.T) {
			ops, root := newTestOps(t)
			src := filepath.Join(root, "source")
			writeTestFile(t, src, "original")
			dst := src
			if hardlink {
				dst = filepath.Join(root, "alias")
				if err := os.Link(src, dst); err != nil {
					t.Fatal(err)
				}
			}
			_, err := ops.Copy(src, dst)
			assertFileContent(t, src, "original")
			requireErrType(t, err, TypeInvalidArg)
		})
	}
}

func TestDanglingExternalLinksCannotCreateTargets(t *testing.T) {
	for _, operation := range []string{"write", "upload", "copy", "move", "mkdir"} {
		t.Run(operation, func(t *testing.T) {
			ops, root, outside := confinedSiblings(t)
			writeTestFile(t, filepath.Join(outside, "sentinel"), "unchanged")
			target := filepath.Join(outside, "missing", "target")
			link := filepath.Join(root, "dangling")
			mustSymlink(t, target, link)
			src := filepath.Join(root, "source")
			writeTestFile(t, src, "source")
			var err error
			switch operation {
			case "write":
				_, err = ops.Write(WriteRequest{Path: link, Content: "bad"})
			case "upload":
				_, err = ops.WriteFrom(link, strings.NewReader("bad"))
			case "copy":
				_, err = ops.Copy(src, link)
			case "move":
				_, err = ops.Move(src, link)
			case "mkdir":
				_, err = ops.Mkdir(filepath.Join(link, "child"))
			}
			assertAbsent(t, filepath.Join(outside, "missing"))
			assertFileContent(t, filepath.Join(outside, "sentinel"), "unchanged")
			assertFileContent(t, src, "source")
			requireErrType(t, err, TypeDenied)
		})
	}
}
