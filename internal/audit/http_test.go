package audit

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHTTPResultAndRequestContext(t *testing.T) {
	var buf bytes.Buffer
	handler := HTTP(New(&buf), "rest", func(*http.Request) HTTPPolicy {
		return HTTPPolicy{Action: "run_shell_cmd", Route: "/api/v1/exec/shell"}
	})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		Auth(r.Context(), "bearer", "passed")
		Exec(r.Context(), 3, "local")
		w.WriteHeader(http.StatusEarlyHints)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("result"))
	}))
	req := httptest.NewRequest("POST", "/api/v1/exec/shell?token=do-not-record", nil)
	req.RemoteAddr = "[::1]:1234"
	req.Header.Set("X-Forwarded-For", "203.0.113.1")
	req.Header.Set("X-Real-IP", "203.0.113.2")
	req.Header.Set("X-Request-ID", "forged")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	e := events(t, &buf)[0]
	if e.HTTPStatus != 200 || e.Outcome != Failure || e.ClientIP != "::1" || e.PeerIP != "::1" {
		t.Fatalf("event=%+v", e)
	}
	if e.RequestID == "forged" || e.RequestID == "" || e.RequestID != response.Header().Get("X-Request-ID") {
		t.Fatalf("request id=%q", e.RequestID)
	}
	if strings.Contains(buf.String(), "do-not-record") {
		t.Fatal("query leaked")
	}
}

func TestHTTPFilteringAndUnknownOutcome(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy HTTPPolicy
		status int
		want   int
	}{
		{"health", HTTPPolicy{Skip: true}, 200, 0},
		{"poll", HTTPPolicy{FailuresOnly: true}, 200, 0},
		{"denied poll", HTTPPolicy{FailuresOnly: true}, 401, 1},
		{"unknown result", HTTPPolicy{Action: "operation"}, 200, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			h := HTTP(New(&buf), "admin", func(*http.Request) HTTPPolicy { return tc.policy })(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(tc.status) }))
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
			got := events(t, &buf)
			if len(got) != tc.want {
				t.Fatalf("events=%+v", got)
			}
			if tc.name == "unknown result" && got[0].Outcome != Unknown {
				t.Fatal("assumed success")
			}
		})
	}
}

func TestHTTPPanicRecordsThenPropagates(t *testing.T) {
	var buf bytes.Buffer
	h := HTTP(New(&buf), "rest", func(*http.Request) HTTPPolicy { return HTTPPolicy{Action: "run_code"} })(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("sensitive panic value")
	}))
	func() {
		defer func() {
			if recover() == nil {
				t.Error("panic swallowed")
			}
		}()
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/", nil))
	}()
	got := events(t, &buf)
	if len(got) != 1 || got[0].ErrorType != "panic" || got[0].Outcome != Failure || got[0].HTTPStatus != 0 {
		t.Fatalf("events=%+v", got)
	}
	if strings.Contains(buf.String(), "sensitive") {
		t.Fatal("panic text leaked")
	}
}

type streamWriter struct {
	header  http.Header
	status  int
	flushed bool
	read    bool
}

func (w *streamWriter) Header() http.Header { return w.header }
func (w *streamWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}
func (w *streamWriter) Write(p []byte) (int, error) { return 0, errors.New("broken pipe") }
func (w *streamWriter) Flush()                      { w.flushed = true }
func (w *streamWriter) ReadFrom(r io.Reader) (int64, error) {
	w.read = true
	return 2, errors.New("broken pipe")
}

func TestHTTPStreamingInterfacesAndFailure(t *testing.T) {
	var buf bytes.Buffer
	h := HTTP(New(&buf), "rest", func(*http.Request) HTTPPolicy { return HTTPPolicy{Action: "download_file"} })(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		Outcome(r.Context(), Success, "")
		w.(http.Flusher).Flush()
		_, _ = w.(io.ReaderFrom).ReadFrom(strings.NewReader("data"))
		if _, ok := w.(http.Hijacker); ok {
			t.Error("invented Hijacker interface")
		}
	}))
	w := &streamWriter{header: make(http.Header)}
	h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	e := events(t, &buf)[0]
	if !w.flushed || !w.read || e.HTTPStatus != 200 || e.ErrorType != "transfer_failed" {
		t.Fatalf("writer=%+v event=%+v", w, e)
	}
}

func TestHTTPWriteErrorDoesNotAlterBusinessResponse(t *testing.T) {
	var buf bytes.Buffer
	h := HTTP(New(&buf), "rest", func(*http.Request) HTTPPolicy { return HTTPPolicy{Action: "read_file"} })(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		Outcome(r.Context(), Success, "")
		if _, err := w.Write([]byte("data")); err == nil {
			t.Error("write error swallowed")
		}
	}))
	h.ServeHTTP(&streamWriter{header: make(http.Header)}, httptest.NewRequest("GET", "/", nil))
	got := events(t, &buf)[0]
	if got.HTTPStatus != 200 || got.Outcome != Failure || got.ErrorType != "transfer_failed" {
		t.Fatalf("event=%+v", got)
	}
}

func TestNestedRequestContextKeepsID(t *testing.T) {
	var buf bytes.Buffer
	h := HTTPContextMiddleware(HTTP(New(&buf), "rest", func(*http.Request) HTTPPolicy { return HTTPPolicy{Action: "read_file"} })(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		before := Request(r.Context())
		after := Request(RequestContext(r.Context(), r))
		if before != after {
			t.Error("request info overwritten")
		}
	})))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if events(t, &buf)[0].RequestID != w.Header().Get("X-Request-ID") {
		t.Fatal("request id mismatch")
	}
}
