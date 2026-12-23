package fsops

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadEncodingAndByteLimits(t *testing.T) {
	ops, root := newTestOps(t)
	path := filepath.Join(root, "text.txt")
	// The limit counts UTF-8 bytes, not characters.
	content := strings.Repeat("é", MaxInlineSize/2)
	writeTestFile(t, path, content)
	got, err := ops.Read(ReadRequest{Path: path, Encoding: EncodingText})
	if err != nil || got.Content != content || got.Size != int64(len(content)) {
		t.Fatalf("exact byte limit read failed: %v", err)
	}
	_, err = ops.Read(ReadRequest{Path: path, Encoding: Encoding("latin1")})
	requireErrType(t, err, TypeInvalidArg)
	writeTestFile(t, path, content+"x")
	_, err = ops.Read(ReadRequest{Path: path, Encoding: EncodingText})
	requireErrType(t, err, TypeTooLarge)

	binary := filepath.Join(root, "binary.bin")
	raw := strings.Repeat("\x00\xff", MaxBase64Size/2)
	writeTestFile(t, binary, raw)
	got, err = ops.Read(ReadRequest{Path: binary})
	if err != nil || got.Encoding != EncodingBase64 {
		t.Fatalf("binary auto detection failed: %v", err)
	}
	decoded, err := base64.StdEncoding.DecodeString(got.Content)
	if err != nil || string(decoded) != raw {
		t.Fatal("binary bytes changed")
	}
	writeTestFile(t, binary, raw+"x")
	_, err = ops.Read(ReadRequest{Path: binary, Encoding: EncodingBase64})
	requireErrType(t, err, TypeTooLarge)
}

func TestReadRangeBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, content, want string
		start, end          int
		wantErr             ErrorType
	}{
		{"CRLF and Unicode", "zero\r\né\r\nlast", "é\nlast", 1, 3, ""},
		{"past EOF", "a\nb", "", 5, 8, ""},
		{"invalid UTF8 selected", "ok\n\xff", "", 1, 2, TypeDecode},
		{"invalid UTF8 excluded", "ok\n\xff", "ok", 0, 1, ""},
		{"huge excluded line", "ok\n" + strings.Repeat("x", MaxInlineSize+1), "ok", 0, 1, ""},
		{"exact line limit", strings.Repeat("x", MaxInlineSize), strings.Repeat("x", MaxInlineSize), 0, 1, ""},
		{"oversized line", strings.Repeat("x", MaxInlineSize+1), "", 0, 1, TypeTooLarge},
		{"oversized range", strings.Repeat("xx\n", MaxInlineSize/3+2), "", 0, MaxInlineSize, TypeTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ops, root := newTestOps(t)
			path := filepath.Join(root, "range.txt")
			writeTestFile(t, path, tc.content)
			got, err := ops.Read(ReadRequest{Path: path, Encoding: EncodingText, StartLine: tc.start, EndLine: tc.end})
			if tc.wantErr != "" {
				requireErrType(t, err, tc.wantErr)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.Content != tc.want || !got.Partial {
				t.Errorf("unexpected range: length=%d partial=%v", len(got.Content), got.Partial)
			}
		})
	}
}

func TestGrepSizeBinaryAndPartialScanBoundaries(t *testing.T) {
	ops, root := newTestOps(t)
	search := filepath.Join(root, "search")
	writeTestFile(t, filepath.Join(search, "a-long.txt"), "needle before\n"+strings.Repeat("x", MaxInlineSize+3)+"\nneedle after\n")
	writeTestFile(t, filepath.Join(search, "b-good.txt"), "needle good\n")
	// Invalid UTF-8 beyond the sniffing prefix must not be returned as JSON text.
	writeTestFile(t, filepath.Join(search, "c-invalid.txt"), strings.Repeat("plain\n", 2000)+"needle \xff\n")
	writeTestFile(t, filepath.Join(search, "d-binary.txt"), "\x00\xffneedle")
	large := filepath.Join(root, "large.txt")
	writeTestFile(t, large, "needle oversized")
	if err := os.Truncate(large, MaxSearchableSize+1); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, large, filepath.Join(search, "large-link.txt"))
	got, err := ops.Grep(GrepRequest{Path: search, Substring: "needle"})
	if err != nil {
		t.Fatal(err)
	}
	if !got.Truncated || len(got.Matches) != 2 {
		t.Fatalf("incorrect partial scan metadata: %+v", got)
	}
	if got.Matches[0].Text != "needle before" || got.Matches[1].Text != "needle good" {
		t.Errorf("unexpected partial results: %+v", got.Matches)
	}
}

func TestReadMultipleMixedFailuresStayOrdered(t *testing.T) {
	ops, root, outside := confinedSiblings(t)
	good, binary := filepath.Join(root, "good.txt"), filepath.Join(root, "binary")
	writeTestFile(t, good, "ok")
	writeTestFile(t, binary, "\xff\x00")
	paths := []string{filepath.Join(outside, "sentinel"), good, root, filepath.Join(root, "absent"), binary, good}
	got, err := ops.ReadMultiple(paths)
	if err != nil || len(got) != len(paths) {
		t.Fatalf("mixed read failed: %v", err)
	}
	for i, want := range []ErrorType{TypeDenied, "", TypeIsDir, TypeNotFound, "", ""} {
		if got[i].Path != paths[i] || got[i].ErrorType != want {
			t.Errorf("entry %d: %+v", i, got[i])
		}
	}
	if got[1].Content != "ok" || got[5].Content != "ok" || got[4].Encoding != EncodingBase64 {
		t.Errorf("successful entries were lost: %+v", got)
	}
}

func TestTreeFindAndDeleteDoNotTraverseExternalLinks(t *testing.T) {
	ops, root, outside := confinedSiblings(t)
	search := filepath.Join(root, "search")
	writeTestFile(t, filepath.Join(search, "good.txt"), "good")
	writeTestFile(t, filepath.Join(root, "target", "inside.txt"), "inside")
	writeTestFile(t, filepath.Join(outside, "secret.txt"), "sentinel")
	mustSymlink(t, "../target", filepath.Join(search, "internal"))
	mustSymlink(t, outside, filepath.Join(search, "external"))
	mustSymlink(t, "absent", filepath.Join(search, "dangling"))
	mustSymlink(t, ".", filepath.Join(search, "cycle"))
	for _, follow := range []bool{false, true} {
		node, err := ops.Tree(search, 3, follow)
		if err != nil {
			t.Fatal(err)
		}
		if treeHas(node, "secret.txt") || treeHas(node, "inside.txt") != follow {
			t.Errorf("tree follow=%v has incorrect link traversal", follow)
		}
		var checkDepth func(*FileNode, int)
		checkDepth = func(node *FileNode, depth int) {
			if depth > 3 {
				t.Fatal("tree cycle escaped depth bound")
			}
			for _, child := range node.Children {
				checkDepth(child, depth+1)
			}
		}
		checkDepth(node, 0)
	}
	found, err := ops.Find(search, "*.txt")
	if err != nil || len(found.Matches) != 1 || filepath.Base(found.Matches[0].Path) != "good.txt" {
		t.Fatalf("find followed a directory link: %+v %v", found, err)
	}
	if _, err := ops.Delete(search, true); err != nil {
		t.Fatal(err)
	}
	assertFileContent(t, filepath.Join(outside, "secret.txt"), "sentinel")
	assertFileContent(t, filepath.Join(root, "target", "inside.txt"), "inside")
}
