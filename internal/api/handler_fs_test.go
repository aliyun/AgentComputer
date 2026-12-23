package api

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/fsops"
)

// newFileTestServer serves the file API over a fresh temporary directory. The
// temporary path is resolved through EvalSymlinks because macOS puts /var behind
// a symlink, which confinement would otherwise reject.
func newFileTestServer(t *testing.T, maxUpload int64) (string, string) {
	t.Helper()

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	ops, err := fsops.New([]string{root}, maxUpload)
	if err != nil {
		t.Fatalf("new ops: %v", err)
	}

	shell, code, det := buildDeps(t)
	srv := httptest.NewServer(NewRouter(shell, code, det, ops, "secret", "local", nil, nil))
	t.Cleanup(srv.Close)
	return srv.URL, root
}

func postFile(t *testing.T, baseURL, endpoint, body string) (*http.Response, apitypes.FileResponse) {
	t.Helper()

	req, err := http.NewRequest(http.MethodPost, baseURL+endpoint, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post %s: %v", endpoint, err)
	}
	defer resp.Body.Close()

	var env apitypes.FileResponse
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("decode %s response: %v", endpoint, err)
	}
	return resp, env
}

func dataMap(t *testing.T, env apitypes.FileResponse) map[string]any {
	t.Helper()
	data, ok := env.Data.(map[string]any)
	if !ok {
		t.Fatalf("expected an object under data, got %T", env.Data)
	}
	return data
}

func TestFileAPI_WriteReadDeleteRoundTrip(t *testing.T) {
	baseURL, root := newFileTestServer(t, 0)
	path := filepath.Join(root, "notes", "a.txt")

	resp, env := postFile(t, baseURL, "/file/write_file",
		`{"path":"`+path+`","content":"hello"}`)
	if resp.StatusCode != http.StatusOK || !env.Success {
		t.Fatalf("write: got %d success=%v", resp.StatusCode, env.Success)
	}
	written := dataMap(t, env)
	if written["created"] != true {
		t.Errorf("expected created=true, got %v", written["created"])
	}
	if written["bytes_written"] != float64(5) {
		t.Errorf("expected 5 bytes written, got %v", written["bytes_written"])
	}

	resp, env = postFile(t, baseURL, "/file/read_file", `{"path":"`+path+`"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("read: got %d (%s)", resp.StatusCode, env.Message)
	}
	if content := dataMap(t, env)["content"]; content != "hello" {
		t.Errorf("expected content hello, got %v", content)
	}

	resp, env = postFile(t, baseURL, "/file/get_file_info", `{"path":"`+path+`"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get_file_info: got %d (%s)", resp.StatusCode, env.Message)
	}
	if isFile := dataMap(t, env)["is_file"]; isFile != true {
		t.Errorf("expected is_file=true, got %v", isFile)
	}

	resp, _ = postFile(t, baseURL, "/file/delete_file", `{"path":"`+path+`"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete: got %d", resp.StatusCode)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("expected the file to be gone, stat returned %v", err)
	}

	resp, env = postFile(t, baseURL, "/file/read_file", `{"path":"`+path+`"}`)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("read after delete: expected 404, got %d", resp.StatusCode)
	}
	if env.Success {
		t.Error("expected success=false on a failed call")
	}
}

// TestFileAPI_EveryRoute hits each endpoint once, so a mistyped route or a
// request struct whose field names do not match the JSON body is caught here
// rather than by a client.
func TestFileAPI_EveryRoute(t *testing.T) {
	baseURL, root := newFileTestServer(t, 0)
	src := filepath.Join(root, "src.txt")
	if err := os.WriteFile(src, []byte("alpha\nbeta\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		endpoint string
		body     string
		check    func(t *testing.T, data map[string]any)
	}{
		{"/file/list_directory", `{"path":"` + root + `"}`, func(t *testing.T, data map[string]any) {
			if entries, ok := data["entries"].([]any); !ok || len(entries) != 1 {
				t.Errorf("expected 1 entry, got %v", data["entries"])
			}
		}},
		{"/file/create_directory", `{"path":"` + filepath.Join(root, "sub") + `"}`, func(t *testing.T, data map[string]any) {
			if data["created"] != true {
				t.Errorf("expected created=true, got %v", data["created"])
			}
		}},
		{"/file/tree", `{"path":"` + root + `","depth":2}`, func(t *testing.T, data map[string]any) {
			if data["type"] != fsops.KindDir {
				t.Errorf("expected a directory node, got %v", data["type"])
			}
		}},
		{"/file/copy_file", `{"source":"` + src + `","destination":"` + filepath.Join(root, "copy.txt") + `"}`, func(t *testing.T, data map[string]any) {
			if data["type"] != fsops.KindFile {
				t.Errorf("expected a file transfer, got %v", data["type"])
			}
		}},
		{"/file/move_file", `{"source":"` + filepath.Join(root, "copy.txt") + `","destination":"` + filepath.Join(root, "moved.txt") + `"}`, func(t *testing.T, data map[string]any) {
			if data["destination"] != filepath.Join(root, "moved.txt") {
				t.Errorf("unexpected destination %v", data["destination"])
			}
		}},
		{"/file/modify_file", `{"path":"` + src + `","find":"alpha","replace":"omega"}`, func(t *testing.T, data map[string]any) {
			if data["replacements"] != float64(1) {
				t.Errorf("expected 1 replacement, got %v", data["replacements"])
			}
		}},
		{"/file/read_multiple_files", `{"paths":["` + src + `","` + filepath.Join(root, "missing.txt") + `"]}`, func(t *testing.T, data map[string]any) {
			files, ok := data["files"].([]any)
			if !ok || len(files) != 2 {
				t.Fatalf("expected 2 entries, got %v", data["files"])
			}
			failed := files[1].(map[string]any)
			if failed["error_type"] != string(fsops.TypeNotFound) {
				t.Errorf("expected the missing file reported as not_found, got %v", failed["error_type"])
			}
		}},
		{"/file/search_files", `{"path":"` + root + `","pattern":"*.txt"}`, func(t *testing.T, data map[string]any) {
			if matches, ok := data["matches"].([]any); !ok || len(matches) == 0 {
				t.Errorf("expected at least one match, got %v", data["matches"])
			}
		}},
		{"/file/search_within_files", `{"path":"` + root + `","substring":"beta"}`, func(t *testing.T, data map[string]any) {
			matches, ok := data["matches"].([]any)
			if !ok || len(matches) == 0 {
				t.Fatalf("expected at least one match, got %v", data["matches"])
			}
			if line := matches[0].(map[string]any)["line"]; line != float64(2) {
				t.Errorf("expected the match on line 2, got %v", line)
			}
		}},
		{"/file/list_allowed_directories", "", func(t *testing.T, data map[string]any) {
			dirs, ok := data["directories"].([]any)
			if !ok || len(dirs) != 1 || dirs[0] != root {
				t.Errorf("expected the allowed root %s, got %v", root, data["directories"])
			}
		}},
	}

	for _, tc := range cases {
		t.Run(strings.TrimPrefix(tc.endpoint, "/file/"), func(t *testing.T) {
			resp, env := postFile(t, baseURL, tc.endpoint, tc.body)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("got %d (%s)", resp.StatusCode, env.Message)
			}
			if !env.Success {
				t.Fatal("expected success=true")
			}
			tc.check(t, dataMap(t, env))
		})
	}
}

func TestFileAPI_ErrorStatuses(t *testing.T) {
	baseURL, root := newFileTestServer(t, 0)

	cases := []struct {
		name      string
		endpoint  string
		body      string
		status    int
		errorType fsops.ErrorType
		errnoName string
	}{
		{"missing file", "/file/read_file", `{"path":"` + filepath.Join(root, "nope.txt") + `"}`,
			http.StatusNotFound, fsops.TypeNotFound, "ENOENT"},
		{"outside allowed dirs", "/file/read_file", `{"path":"/etc/passwd"}`,
			http.StatusForbidden, fsops.TypeDenied, ""},
		{"read a directory", "/file/read_file", `{"path":"` + root + `"}`,
			http.StatusConflict, fsops.TypeIsDir, ""},
		{"list a file", "/file/list_directory", `{"path":"` + filepath.Join(root, "file.txt") + `"}`,
			http.StatusNotFound, fsops.TypeNotFound, "ENOENT"},
		{"delete a directory without recursive", "/file/delete_file", `{"path":"` + root + `"}`,
			http.StatusConflict, fsops.TypeIsDir, ""},
		{"empty find", "/file/modify_file", `{"path":"` + root + `","find":"","replace":"x"}`,
			http.StatusBadRequest, fsops.TypeInvalidArg, ""},
		{"malformed body", "/file/write_file", `{not json`,
			http.StatusBadRequest, fsops.TypeInvalidArg, ""},
		{"missing path", "/file/get_file_info", `{}`,
			http.StatusBadRequest, fsops.TypeInvalidArg, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, env := postFile(t, baseURL, tc.endpoint, tc.body)
			if resp.StatusCode != tc.status {
				t.Errorf("expected %d, got %d (%s)", tc.status, resp.StatusCode, env.Message)
			}
			if env.Success {
				t.Error("expected success=false")
			}
			if env.Message == "" {
				t.Error("expected a message explaining the failure")
			}

			data := dataMap(t, env)
			if data["error_type"] != string(tc.errorType) {
				t.Errorf("expected error_type %s, got %v", tc.errorType, data["error_type"])
			}
			if tc.errnoName != "" && data["errno_name"] != tc.errnoName {
				t.Errorf("expected errno_name %s, got %v", tc.errnoName, data["errno_name"])
			}
		})
	}
}

func uploadRequest(t *testing.T, baseURL, query, pathField, filename string, content []byte, fileFirst bool) *http.Response {
	t.Helper()

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)

	writeField := func() {
		if pathField == "" {
			return
		}
		if err := writer.WriteField("path", pathField); err != nil {
			t.Fatal(err)
		}
	}
	writeFile := func() {
		part, err := writer.CreateFormFile("file", filename)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(content); err != nil {
			t.Fatal(err)
		}
	}

	if fileFirst {
		writeFile()
		writeField()
	} else {
		writeField()
		writeFile()
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	req, err := http.NewRequest(http.MethodPost, baseURL+"/file/upload"+query, &body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	return resp
}

func TestFileAPI_Upload(t *testing.T) {
	baseURL, root := newFileTestServer(t, 0)

	t.Run("path as a form field", func(t *testing.T) {
		dest := filepath.Join(root, "field.bin")
		resp := uploadRequest(t, baseURL, "", dest, "ignored.bin", []byte("payload"), false)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d", resp.StatusCode)
		}
		if content, err := os.ReadFile(dest); err != nil || string(content) != "payload" {
			t.Errorf("expected the uploaded bytes at %s, got %q (%v)", dest, content, err)
		}
	})

	t.Run("path as a query parameter", func(t *testing.T) {
		dest := filepath.Join(root, "query.bin")
		resp := uploadRequest(t, baseURL, "?path="+dest, "", "ignored.bin", []byte("payload"), false)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d", resp.StatusCode)
		}
		if _, err := os.Stat(dest); err != nil {
			t.Errorf("expected the file at %s: %v", dest, err)
		}
	})

	t.Run("path naming a directory keeps the uploaded name", func(t *testing.T) {
		resp := uploadRequest(t, baseURL, "", root, "../escape.txt", []byte("payload"), false)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d", resp.StatusCode)
		}
		if _, err := os.Stat(filepath.Join(root, "escape.txt")); err != nil {
			t.Errorf("expected the file inside the directory, stripped of its path: %v", err)
		}
	})

	t.Run("file part before the path field", func(t *testing.T) {
		resp := uploadRequest(t, baseURL, "", filepath.Join(root, "late.bin"), "late.bin", []byte("payload"), true)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", resp.StatusCode)
		}
	})

	t.Run("not multipart", func(t *testing.T) {
		resp, _ := postFile(t, baseURL, "/file/upload", `{"path":"x"}`)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", resp.StatusCode)
		}
	})
}

func TestFileAPI_UploadTooLarge(t *testing.T) {
	baseURL, root := newFileTestServer(t, 8)
	dest := filepath.Join(root, "big.bin")

	resp := uploadRequest(t, baseURL, "", dest, "big.bin", bytes.Repeat([]byte("x"), 64), false)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d", resp.StatusCode)
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Errorf("expected the partial upload to be discarded, stat returned %v", err)
	}
}

func TestFileAPI_Download(t *testing.T) {
	baseURL, root := newFileTestServer(t, 0)
	path := filepath.Join(root, "report.txt")
	if err := os.WriteFile(path, []byte("downloadable"), 0o644); err != nil {
		t.Fatal(err)
	}

	get := func(t *testing.T, query string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, baseURL+"/file/download"+query, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer secret")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("download: %v", err)
		}
		return resp
	}

	t.Run("streams the file", func(t *testing.T) {
		resp := get(t, "?path="+path)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d", resp.StatusCode)
		}

		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if string(body) != "downloadable" {
			t.Errorf("unexpected body %q", body)
		}
		if got := resp.Header.Get("Content-Length"); got != "12" {
			t.Errorf("expected Content-Length 12, got %q", got)
		}

		_, params, err := mime.ParseMediaType(resp.Header.Get("Content-Disposition"))
		if err != nil {
			t.Fatalf("parse Content-Disposition: %v", err)
		}
		if params["filename"] != "report.txt" {
			t.Errorf("expected filename report.txt, got %q", params["filename"])
		}
	})

	t.Run("a directory cannot be downloaded", func(t *testing.T) {
		resp := get(t, "?path="+root)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("expected 409, got %d", resp.StatusCode)
		}
	})

	t.Run("missing path", func(t *testing.T) {
		resp := get(t, "")
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", resp.StatusCode)
		}
	})
}

func TestFileAPI_RequiresAuth(t *testing.T) {
	baseURL, root := newFileTestServer(t, 0)

	resp, err := http.Post(baseURL+"/file/read_file", "application/json",
		strings.NewReader(`{"path":"`+root+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", resp.StatusCode)
	}
}

func TestFileAPI_Disabled(t *testing.T) {
	shell, code, det := buildDeps(t)
	srv := httptest.NewServer(NewRouter(shell, code, det, nil, "secret", "local", nil, nil))
	defer srv.Close()

	resp, env := postFile(t, srv.URL, "/file/read_file", `{"path":"/tmp/x"}`)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", resp.StatusCode)
	}
	if env.Success {
		t.Error("expected success=false")
	}
	if data := dataMap(t, env); data["error_type"] != "unavailable" {
		t.Errorf("expected error_type unavailable, got %v", data["error_type"])
	}
}
