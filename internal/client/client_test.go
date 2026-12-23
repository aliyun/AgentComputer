package client

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/fstypes"
)

func newTestClient(t *testing.T, handler http.Handler) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	c, err := New(Options{BaseURL: srv.URL, Token: "secret"})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	return c
}

func writeJSON(t *testing.T, w http.ResponseWriter, status int, v any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Errorf("encode test response: %v", err)
	}
}

func TestNormalizeBaseURL(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"http://host:8080", "http://host:8080/api/v1"},
		{"http://host:8080/", "http://host:8080/api/v1"},
		{"host:8080", "http://host:8080/api/v1"},
		{"https://box.example", "https://box.example/api/v1"},
		{"https://box.example/api/v1", "https://box.example/api/v1"},
		{"https://box.example/api/v1/", "https://box.example/api/v1"},
		{"http://host:8080/gateway", "http://host:8080/gateway/api/v1"},
		{"http://host:8080?x=1", "http://host:8080/api/v1"},
	}
	for _, tc := range cases {
		got, err := normalizeBaseURL(tc.in)
		if err != nil {
			t.Errorf("normalizeBaseURL(%q): %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("normalizeBaseURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	for _, bad := range []string{"", "   ", "ftp://host", "http://"} {
		if _, err := normalizeBaseURL(bad); err == nil {
			t.Errorf("normalizeBaseURL(%q) accepted an unusable address", bad)
		}
	}
}

func TestShellSendsBearerTokenAndDecodesResult(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/exec/shell" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer secret" {
			t.Errorf("Authorization = %q", got)
		}
		var req apitypes.ShellRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if req.Command != "echo hi" || req.Timeout != 5 {
			t.Errorf("unexpected request %+v", req)
		}
		writeJSON(t, w, http.StatusOK, apitypes.ExecResponse{Stdout: "hi\n", ExitCode: 0})
	}))

	res, err := c.Shell(context.Background(), apitypes.ShellRequest{Command: "echo hi", Timeout: 5})
	if err != nil {
		t.Fatalf("shell: %v", err)
	}
	if res.Stdout != "hi\n" || res.ExitCode != 0 {
		t.Errorf("unexpected result %+v", res)
	}
}

// A non-zero exit code means the command failed, not the call. Reporting it as
// an error would make `agc run 'exit 3'` indistinguishable from a server that
// never ran anything.
func TestShellNonZeroExitIsNotAnError(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, apitypes.ExecResponse{Stderr: "boom\n", ExitCode: 3})
	}))

	res, err := c.Shell(context.Background(), apitypes.ShellRequest{Command: "exit 3"})
	if err != nil {
		t.Fatalf("expected no error for a non-zero exit, got %v", err)
	}
	if res.ExitCode != 3 {
		t.Errorf("exit code = %d, want 3", res.ExitCode)
	}
}

// Replaying a shell command that may already have run is worse than reporting
// the failure, so a severed connection must not be retried.
func TestShellIsNeverRetried(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		// Hijack and close without a response, which is what the transport sees
		// as a connection-layer failure.
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		conn.Close()
	}))
	defer srv.Close()

	c, err := New(Options{BaseURL: srv.URL, Token: "secret", Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	if _, err := c.Shell(context.Background(), apitypes.ShellRequest{Command: "touch /tmp/x"}); err == nil {
		t.Fatal("expected a transport error")
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("shell was attempted %d times, want exactly 1", got)
	}
}

// A read that never reached the server is safe to replay, so /languages retries.
func TestReadOperationRetriesConnectionFailure(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			conn.Close()
			return
		}
		writeJSON(t, w, http.StatusOK, apitypes.LanguagesResponse{
			Languages: []string{"python"},
			Mode:      "local",
		})
	}))
	defer srv.Close()

	c, err := New(Options{BaseURL: srv.URL, Token: "secret", Timeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	got, err := c.Languages(context.Background())
	if err != nil {
		t.Fatalf("languages: %v", err)
	}
	if got.Mode != "local" {
		t.Errorf("mode = %q, want local", got.Mode)
	}
	if n := calls.Load(); n != 3 {
		t.Errorf("languages was attempted %d times, want 3", n)
	}
}

// A 5xx is a response, not a connection failure: the server was reached and may
// have acted, so even a read must not be replayed.
func TestServerErrorIsNotRetried(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		writeJSON(t, w, http.StatusInternalServerError, apitypes.ErrorResponse{Error: "boom"})
	}))

	if _, err := c.Languages(context.Background()); err == nil {
		t.Fatal("expected an error")
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("languages was attempted %d times, want exactly 1", n)
	}
}

// The exec dialect: {"error": "..."}.
func TestAPIErrorFromExecDialect(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusBadRequest, apitypes.ErrorResponse{Error: "command is required"})
	}))

	_, err := c.Shell(context.Background(), apitypes.ShellRequest{Command: "x"})
	apiErr, ok := AsAPIError(err)
	if !ok {
		t.Fatalf("expected an *APIError, got %T: %v", err, err)
	}
	if apiErr.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d", apiErr.StatusCode)
	}
	if apiErr.Message != "command is required" {
		t.Errorf("message = %q", apiErr.Message)
	}
	if apiErr.Type != "" {
		t.Errorf("expected no classification from the exec dialect, got %q", apiErr.Type)
	}
	if !strings.Contains(apiErr.Error(), "POST /exec/shell") {
		t.Errorf("error text should name the operation: %s", apiErr.Error())
	}
}

// The file dialect: {"success":false,"message":"...","data":{...}}. Both dialects
// have to land in the same APIError so callers need not know which they hit.
func TestAPIErrorFromFileDialect(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusNotFound, map[string]any{
			"success":    false,
			"message":    "read /srv/missing.txt: no such file or directory",
			"error_type": "top-level classification must not override file data",
			"data": apitypes.FileErrorData{
				ErrorType: fstypes.TypeNotFound,
				ErrnoName: "ENOENT",
				Path:      "/srv/missing.txt",
				Retryable: true,
			},
		})
	}))

	_, err := c.ReadFile(context.Background(), fstypes.ReadRequest{Path: "/srv/missing.txt"})
	apiErr, ok := AsAPIError(err)
	if !ok {
		t.Fatalf("expected an *APIError, got %T: %v", err, err)
	}
	if apiErr.Type != fstypes.TypeNotFound {
		t.Errorf("type = %q, want %q", apiErr.Type, fstypes.TypeNotFound)
	}
	if apiErr.ErrnoName != "ENOENT" || apiErr.Path != "/srv/missing.txt" || !apiErr.Retryable {
		t.Errorf("unexpected error detail %+v", apiErr)
	}
	if !IsNotFound(err) {
		t.Error("IsNotFound should recognise a not_found classification")
	}
}

// A body in neither dialect still has to produce a usable message rather than a
// bare status code.
func TestAPIErrorFromNonJSONBody(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		io.WriteString(w, "<html>nginx</html>")
	}))

	err := c.Health(context.Background())
	apiErr, ok := AsAPIError(err)
	if !ok {
		t.Fatalf("expected an *APIError, got %T: %v", err, err)
	}
	if !strings.Contains(apiErr.Message, "nginx") {
		t.Errorf("message should carry the body, got %q", apiErr.Message)
	}
}

func TestIsUnauthorized(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusUnauthorized, apitypes.ErrorResponse{Error: "unauthorized"})
	}))

	_, err := c.Languages(context.Background())
	if !IsUnauthorized(err) {
		t.Errorf("expected IsUnauthorized for a 401, got %v", err)
	}
}

// /health is outside the auth group, so the client must not send a token it was
// configured with — the probe has to work before the user has logged in.
func TestHealthIsAnonymous(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("health sent an Authorization header %q", got)
		}
		writeJSON(t, w, http.StatusOK, map[string]string{"status": "ok"})
	}))

	if err := c.Health(context.Background()); err != nil {
		t.Fatalf("health: %v", err)
	}
}

func TestFileOperationsUnwrapEnvelope(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/file/write_file":
			writeJSON(t, w, http.StatusOK, apitypes.FileResponse{
				Success: true,
				Data:    fstypes.WriteResult{Path: "/srv/a.txt", BytesWritten: 4, Size: 4, Created: true},
			})
		case "/api/v1/file/list_directory":
			writeJSON(t, w, http.StatusOK, apitypes.FileResponse{
				Success: true,
				Data: fstypes.ListResult{Path: "/srv", Entries: []fstypes.DirEntry{
					{Name: "a.txt", Path: "/srv/a.txt", Type: fstypes.KindFile, Size: 4},
				}},
			})
		case "/api/v1/file/read_multiple_files":
			writeJSON(t, w, http.StatusOK, apitypes.FileResponse{
				Success: true,
				Data: apitypes.MultiReadResponse{Files: []fstypes.MultiReadEntry{
					{Path: "/srv/a.txt", Content: "abcd"},
					{Path: "/srv/b.txt", Error: "not found", ErrorType: fstypes.TypeNotFound},
				}},
			})
		case "/api/v1/file/list_allowed_directories":
			writeJSON(t, w, http.StatusOK, apitypes.FileResponse{
				Success: true,
				Data:    apitypes.AllowedDirsResponse{Directories: []string{"/srv"}},
			})
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	ctx := context.Background()

	wrote, err := c.WriteFile(ctx, fstypes.WriteRequest{Path: "/srv/a.txt", Content: "abcd"})
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	if wrote.BytesWritten != 4 || !wrote.Created {
		t.Errorf("unexpected write result %+v", wrote)
	}

	list, err := c.ListDirectory(ctx, "/srv")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list.Entries) != 1 || list.Entries[0].Name != "a.txt" {
		t.Errorf("unexpected list result %+v", list)
	}

	entries, err := c.ReadMultipleFiles(ctx, []string{"/srv/a.txt", "/srv/b.txt"})
	if err != nil {
		t.Fatalf("read multiple: %v", err)
	}
	if len(entries) != 2 || entries[1].ErrorType != fstypes.TypeNotFound {
		t.Errorf("unexpected multi-read result %+v", entries)
	}

	dirs, err := c.ListAllowedDirectories(ctx)
	if err != nil {
		t.Fatalf("allowed dirs: %v", err)
	}
	if len(dirs) != 1 || dirs[0] != "/srv" {
		t.Errorf("unexpected allowed dirs %v", dirs)
	}
}

func TestUploadStreamsMultipart(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("path"); got != "/srv/big.bin" {
			t.Errorf("path query = %q", got)
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Fatalf("parse multipart: %v", err)
		}
		file, header, err := r.FormFile("file")
		if err != nil {
			t.Fatalf("form file: %v", err)
		}
		defer file.Close()
		if header.Filename != "big.bin" {
			t.Errorf("filename = %q", header.Filename)
		}
		body, _ := io.ReadAll(file)
		if string(body) != "payload" {
			t.Errorf("body = %q", body)
		}
		writeJSON(t, w, http.StatusOK, apitypes.FileResponse{
			Success: true,
			Data:    fstypes.WriteResult{Path: "/srv/big.bin", BytesWritten: int64(len(body)), Created: true},
		})
	}))

	res, err := c.Upload(context.Background(), "/srv/big.bin", "", strings.NewReader("payload"))
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	if res.BytesWritten != 7 {
		t.Errorf("bytes written = %d, want 7", res.BytesWritten)
	}
}

func TestDownloadStreamsBodyAndFilename(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("path"); got != "/srv/a.txt" {
			t.Errorf("path query = %q", got)
		}
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Disposition", `attachment; filename="a.txt"`)
		io.WriteString(w, "contents")
	}))

	body, name, _, err := c.Download(context.Background(), "/srv/a.txt")
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	defer body.Close()

	got, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if string(got) != "contents" {
		t.Errorf("body = %q", got)
	}
	if name != "a.txt" {
		t.Errorf("name = %q", name)
	}
}

// A caller asking the server for a nine-minute command must not be cut off by a
// shorter client default.
func TestExecDeadlineOutlivesRequestedTimeout(t *testing.T) {
	clientDefault := 2 * time.Minute

	if got := execDeadline(0, clientDefault); got != clientDefault {
		t.Errorf("execDeadline(0) = %v, want the client default %v", got, clientDefault)
	}
	if got := execDeadline(5, clientDefault); got != clientDefault {
		t.Errorf("execDeadline(5) = %v, want the client default %v", got, clientDefault)
	}
	if got, want := execDeadline(600, clientDefault), 600*time.Second+execDeadlineMargin; got != want {
		t.Errorf("execDeadline(600) = %v, want %v", got, want)
	}
}

// Regression: the request deadline used to be released as soon as do returned,
// which cancelled the body read the caller had not performed yet. A small
// response hid it, because the transport had already buffered the whole thing;
// anything larger failed with "context canceled".
func TestLargeResponseBodySurvivesRequestReturn(t *testing.T) {
	payload := strings.Repeat("a", 512<<10)

	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, apitypes.ExecResponse{Stdout: payload})
	}))

	res, err := c.Shell(context.Background(), apitypes.ShellRequest{Command: "yes"})
	if err != nil {
		t.Fatalf("shell with a large response: %v", err)
	}
	if len(res.Stdout) != len(payload) {
		t.Errorf("stdout is %d bytes, want %d", len(res.Stdout), len(payload))
	}
}

// The same fault, on the path where the caller owns the body: a download must
// stay readable after Download returns, and closing it must release the deadline.
func TestLargeDownloadStaysReadableAfterReturn(t *testing.T) {
	payload := strings.Repeat("b", 512<<10)

	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		io.WriteString(w, payload)
	}))

	body, _, _, err := c.Download(context.Background(), "/srv/big.bin")
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	defer body.Close()

	got, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("read a large download: %v", err)
	}
	if len(got) != len(payload) {
		t.Errorf("downloaded %d bytes, want %d", len(got), len(payload))
	}
}

func callExecForTest(c *Client, path string, refs map[string]string) (*apitypes.ExecResponse, error) {
	if path == shellPath {
		return c.Shell(context.Background(), apitypes.ShellRequest{Command: "true", Secrets: refs})
	}
	return c.Code(context.Background(), apitypes.CodeRequest{Language: "python", Code: "pass", Secrets: refs})
}

func TestExecNeverFollowsRedirects(t *testing.T) {
	for _, path := range []string{shellPath, codePath} {
		for _, status := range []int{301, 302, 303, 307, 308} {
			for _, withRefs := range []bool{false, true} {
				for _, customPolicy := range []bool{false, true} {
					name := path + "/" + http.StatusText(status)
					if withRefs {
						name += "/refs"
					}
					if customPolicy {
						name += "/caller-policy"
					}
					t.Run(name, func(t *testing.T) {
						var targetCalls, execCalls, capCalls, policyCalls atomic.Int32
						target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							targetCalls.Add(1)
							writeJSON(t, w, http.StatusOK, apitypes.ExecResponse{Stdout: "replayed"})
						}))
						defer target.Close()
						caps := validCaps()
						caps.Features["shell.secrets"] = apitypes.FeatureState{Supported: true, Enabled: true}
						caps.Features["code.secrets"] = apitypes.FeatureState{Supported: true, Enabled: true}
						srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							switch r.URL.Path {
							case capsPath:
								capCalls.Add(1)
								writeJSON(t, w, http.StatusOK, caps)
							case path:
								execCalls.Add(1)
								if r.Method != http.MethodPost {
									t.Errorf("execution method = %s, want POST", r.Method)
								}
								http.Redirect(w, r, target.URL+path, status)
							default:
								t.Errorf("unexpected original request: %s", r.URL.Path)
								w.WriteHeader(http.StatusNotFound)
							}
						}))
						defer srv.Close()
						httpClient := srv.Client()
						if customPolicy {
							httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
								policyCalls.Add(1)
								return nil
							}
						}
						c, err := New(Options{BaseURL: srv.URL, HTTPClient: httpClient})
						if err != nil {
							t.Fatal(err)
						}
						var refs map[string]string
						var wantCaps int32
						if withRefs {
							refs = map[string]string{"KEY": "test-key"}
							wantCaps = 1
						}
						_, err = callExecForTest(c, path, refs)
						apiErr, ok := AsAPIError(err)
						if !ok || apiErr.StatusCode != status {
							t.Fatalf("redirect error = %v, want APIError status %d", err, status)
						}
						if got := execCalls.Load(); got != 1 {
							t.Errorf("original execution requests = %d, want 1", got)
						}
						if got := capCalls.Load(); got != wantCaps {
							t.Errorf("original capability requests = %d, want %d", got, wantCaps)
						}
						if got := targetCalls.Load(); got != 0 {
							t.Errorf("redirect target requests = %d, want 0 (including discovery)", got)
						}
						if got := policyCalls.Load(); got != 0 {
							t.Errorf("caller redirect policy invoked %d times, want 0", got)
						}
						if c.http != httpClient || (httpClient.CheckRedirect != nil) != customPolicy {
							t.Error("caller-owned HTTP client was replaced or modified")
						}
					})
				}
			}
		}
	}
}

func TestReadRedirectPolicyIsUnchanged(t *testing.T) {
	var targetCalls, policyCalls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetCalls.Add(1)
		writeJSON(t, w, http.StatusOK, apitypes.LanguagesResponse{Languages: []string{"python"}, Mode: "local"})
	}))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	httpClient := srv.Client()
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		policyCalls.Add(1)
		return nil
	}
	c, err := New(Options{BaseURL: srv.URL, HTTPClient: httpClient})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := callExecForTest(c, shellPath, nil); err == nil {
		t.Fatal("expected an execution redirect error")
	}
	out, err := c.Languages(context.Background())
	if err != nil || out.Mode != "local" {
		t.Fatalf("read redirect failed: %v", err)
	}
	if targetCalls.Load() != 1 || policyCalls.Load() != 1 {
		t.Fatalf("read policy changed: target=%d policy=%d", targetCalls.Load(), policyCalls.Load())
	}
}

func TestExecSuccessOutputIsUnchanged(t *testing.T) {
	for _, path := range []string{shellPath, codePath} {
		for _, withRefs := range []bool{false, true} {
			name := path
			if withRefs {
				name += "/refs"
			}
			t.Run(name, func(t *testing.T) {
				want := apitypes.ExecResponse{
					Stdout:   strings.Repeat("temporary-test-value=雪\n", 1024) + "\x1b[31m",
					Stderr:   "unchanged stderr\n",
					ExitCode: 3,
				}
				c := secretTestClient(t, func(w http.ResponseWriter, r *http.Request) {
					writeJSON(t, w, http.StatusOK, want)
				})
				var refs map[string]string
				if withRefs {
					refs = map[string]string{"KEY": "test-key"}
				}
				out, err := callExecForTest(c, path, refs)
				if err != nil {
					t.Fatal(err)
				}
				if out.Stdout != want.Stdout || out.Stderr != want.Stderr || out.ExitCode != want.ExitCode {
					t.Error("execution success output was filtered or changed")
				}
			})
		}
	}
}

func TestExecSecretErrorClassificationIsNotRetried(t *testing.T) {
	for _, path := range []string{shellPath, codePath} {
		for _, tc := range []struct {
			status  int
			errType string
			message string
		}{
			{http.StatusNotFound, "secret_not_found", "referenced secret not found"},
			{http.StatusServiceUnavailable, "secrets_unavailable", "secrets are unavailable"},
		} {
			t.Run(path+"/"+tc.errType, func(t *testing.T) {
				var calls atomic.Int32
				c := secretTestClient(t, func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					writeJSON(t, w, tc.status, map[string]string{"error": tc.message, "error_type": tc.errType})
				})
				_, err := callExecForTest(c, path, map[string]string{"KEY": "test-key"})
				apiErr, ok := AsAPIError(err)
				if !ok {
					t.Fatalf("expected APIError, got %T: %v", err, err)
				}
				if apiErr.Type != fstypes.ErrorType(tc.errType) || apiErr.StatusCode != tc.status || apiErr.Message != tc.message {
					t.Errorf("execution error classification changed: %+v", apiErr)
				}
				if apiErr.OutcomeUnknown || apiErr.Retryable || apiErr.Body != "" {
					t.Errorf("unexpected execution error fields: %+v", apiErr)
				}
				if got := calls.Load(); got != 1 {
					t.Errorf("execution requests = %d, want 1", got)
				}
			})
		}
	}
}
