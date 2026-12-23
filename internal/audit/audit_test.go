package audit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func events(t *testing.T, buf *bytes.Buffer) []Event {
	t.Helper()
	var out []Event
	decoder := json.NewDecoder(bytes.NewReader(buf.Bytes()))
	for {
		var e Event
		if err := decoder.Decode(&e); err == io.EOF {
			return out
		} else if err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
}

func TestSpanLifecycle(t *testing.T) {
	var buf bytes.Buffer
	ctx, span := Begin(context.Background(), New(&buf), "rest", "run_shell_cmd")
	Auth(ctx, "bearer", "passed")
	Input(ctx, "exit 2")
	Exec(ctx, 2, "local")
	if err := span.Finish(); err != nil {
		t.Fatal(err)
	}
	Outcome(ctx, Success, "")
	if err := span.Finish(); err != nil {
		t.Fatal(err)
	}
	got := events(t, &buf)
	if len(got) != 1 || got[0].Outcome != Failure || got[0].ExitCode == nil || *got[0].ExitCode != 2 {
		t.Fatalf("events=%+v", got)
	}
	if len(got[0].InputSHA256) != 64 || got[0].InputBytes == nil || *got[0].InputBytes != 6 || got[0].Timestamp == "" {
		t.Fatalf("event=%+v", got[0])
	}
	if got[0].InputPreview != "exit 2" || got[0].Truncated {
		t.Fatalf("incorrect source preview: %+v", got[0])
	}
}

func TestInputPreview(t *testing.T) {
	for _, tc := range []struct {
		name, source, preview string
		truncated             bool
	}{
		{name: "empty"},
		{name: "short", source: "exit 2", preview: "exit 2"},
		{name: "whitespace and controls", source: " \tprint(\"世界\")\r\n\x00<>&", preview: " \tprint(\"世界\")\r\n\x00<>&"},
		{name: "below limit", source: strings.Repeat("a", 1023), preview: strings.Repeat("a", 1023)},
		{name: "at limit", source: strings.Repeat("a", 1024), preview: strings.Repeat("a", 1024)},
		{name: "over limit", source: strings.Repeat("a", 1025), preview: strings.Repeat("a", 1021) + "...", truncated: true},
		{name: "unicode at limit", source: strings.Repeat("界", 341) + "a", preview: strings.Repeat("界", 341) + "a"},
		{name: "unicode boundary", source: strings.Repeat("界", 342), preview: strings.Repeat("界", 340) + "...", truncated: true},
		{name: "two byte boundary", source: strings.Repeat("a", 1020) + "éabc", preview: strings.Repeat("a", 1020) + "...", truncated: true},
		{name: "four byte boundary", source: strings.Repeat("a", 1019) + "\U00010437ab", preview: strings.Repeat("a", 1019) + "...", truncated: true},
		{name: "hidden suffix", source: strings.Repeat("a", 4096) + "OMITTED_SOURCE_SUFFIX", preview: strings.Repeat("a", 1021) + "...", truncated: true},
		{name: "invalid utf8", source: "a\xffb", preview: "a\uFFFDb", truncated: true},
		{name: "invalid utf8 expands past limit", source: strings.Repeat("a", 1022) + "\xff", preview: strings.Repeat("a", 1021) + "...", truncated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			ctx, span := Begin(context.Background(), New(&buf), "rest", "run_code")
			Input(ctx, tc.source)
			if span.event.InputPreview != tc.preview || span.event.Truncated != tc.truncated {
				t.Fatalf("unbounded or incorrect stored preview: %+v", span.event)
			}
			if err := span.Finish(); err != nil {
				t.Fatal(err)
			}
			e := events(t, &buf)[0]
			sum := sha256.Sum256([]byte(tc.source))
			if e.InputBytes == nil || *e.InputBytes != len(tc.source) || e.InputSHA256 != hex.EncodeToString(sum[:]) {
				t.Fatalf("full source digest changed: %+v", e)
			}
			if e.InputPreview != tc.preview || e.Truncated != tc.truncated || !utf8.ValidString(e.InputPreview) || len(e.InputPreview) > MaxInputPreviewBytes {
				t.Fatalf("incorrect preview: %+v", e)
			}
			if bytes.Count(buf.Bytes(), []byte{'\n'}) != 1 || !json.Valid(buf.Bytes()) || buf.Len() > MaxEventBytes {
				t.Fatalf("invalid audit line: %q", buf.Bytes())
			}
			if strings.Contains(buf.String(), "OMITTED_SOURCE_SUFFIX") {
				t.Fatal("omitted source suffix leaked")
			}
		})
	}
}

func TestEncodeInputPreviewBounds(t *testing.T) {
	for _, source := range []string{strings.Repeat("界", 4096), strings.Repeat("\x00", 4096)} {
		data, err := encode(Event{Action: "run_shell_cmd", InputPreview: source})
		if err != nil {
			t.Fatal(err)
		}
		var e Event
		if err := json.Unmarshal(data, &e); err != nil {
			t.Fatal(err)
		}
		if !e.Truncated || !utf8.ValidString(e.InputPreview) || len(e.InputPreview) > MaxInputPreviewBytes || !strings.HasSuffix(e.InputPreview, "...") {
			t.Fatalf("unbounded preview: %+v", e)
		}
	}
}

func TestConcurrentEvents(t *testing.T) {
	var buf bytes.Buffer
	recorder := New(&buf)
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(exit int) {
			defer wg.Done()
			ctx, span := Begin(context.Background(), recorder, "rest", "run_code")
			Exec(ctx, exit, "docker")
			_ = span.Finish()
		}(i)
	}
	wg.Wait()
	got := events(t, &buf)
	ids := make(map[string]bool)
	exits := make(map[int]bool)
	for _, e := range got {
		ids[e.EventID] = true
		exits[*e.ExitCode] = true
	}
	if len(got) != 100 || len(ids) != 100 || len(exits) != 100 {
		t.Fatalf("events=%d unique_ids=%d unique_exits=%d", len(got), len(ids), len(exits))
	}
}

func TestEventBoundsAndAllowlist(t *testing.T) {
	var buf bytes.Buffer
	ctx, span := Begin(context.Background(), New(&buf), "mcp", "external_tool_call")
	Update(ctx, func(e *Event) {
		e.ToolName = strings.Repeat("\x00\n界", 10000)
		e.Resource["path"] = strings.Repeat("\x00", 20000)
		e.Resource["token"] = "secret-resource"
		e.Details["authorization"] = "secret-header"
		e.Details["paths"] = make([]string, 100)
		for i := range e.Details["paths"].([]string) {
			e.Details["paths"].([]string)[i] = strings.Repeat("\x00", 1000)
		}
	})
	if err := span.Finish(); err != nil {
		t.Fatal(err)
	}
	if buf.Len() > MaxEventBytes || bytes.Count(buf.Bytes(), []byte{'\n'}) != 1 {
		t.Fatalf("invalid line length=%d", buf.Len())
	}
	got := events(t, &buf)[0]
	if !got.Truncated || strings.Contains(buf.String(), "secret-") {
		t.Fatalf("unsafe event=%s", buf.String())
	}
}

func TestAllStringFieldsStayWithinEventLimit(t *testing.T) {
	e := Event{}
	value := reflect.ValueOf(&e).Elem()
	for i := 0; i < value.NumField(); i++ {
		if value.Field(i).Kind() == reflect.String {
			value.Field(i).SetString(strings.Repeat("\x00", MaxEventBytes))
		}
	}
	data, err := encode(e)
	if err != nil || len(data) > MaxEventBytes || !json.Valid(data) {
		t.Fatalf("encoded size=%d err=%v", len(data), err)
	}
}

func TestInputPreviewSurvivesEventSizeFallback(t *testing.T) {
	var buf bytes.Buffer
	ctx, span := Begin(context.Background(), New(&buf), "rest", "run_code")
	source := strings.Repeat("\x00", 4096)
	Input(ctx, source)
	Update(ctx, func(e *Event) {
		for _, key := range []string{"path", "source_path", "destination_path", "container_id", "tool_name", "server_name"} {
			e.Resource[key] = source
		}
	})
	if err := span.Finish(); err != nil {
		t.Fatal(err)
	}
	e := events(t, &buf)[0]
	sum := sha256.Sum256([]byte(source))
	if buf.Len() > MaxEventBytes || len(e.Resource) != 0 || !e.Truncated {
		t.Fatalf("event size fallback failed: size=%d event=%+v", buf.Len(), e)
	}
	if e.InputPreview != strings.Repeat("\x00", 1021)+"..." || e.InputSHA256 != hex.EncodeToString(sum[:]) || e.InputBytes == nil || *e.InputBytes != len(source) {
		t.Fatalf("event size fallback lost source metadata: %+v", e)
	}
}

func TestExecAndBatchOutcomes(t *testing.T) {
	for _, tc := range []struct {
		exit          int
		outcome, kind string
	}{
		{0, Success, ""}, {7, Failure, "execution_failed"}, {-1, Failure, "execution_interrupted"},
	} {
		ctx, span := Begin(context.Background(), nil, "rest", "run_code")
		Exec(ctx, tc.exit, "local")
		if span.event.Outcome != tc.outcome || span.event.ErrorType != tc.kind {
			t.Fatalf("exit=%d event=%+v", tc.exit, span.event)
		}
	}
	for _, tc := range []struct {
		failed  int
		outcome string
	}{{0, Success}, {1, Partial}, {2, Failure}} {
		ctx, span := Begin(context.Background(), nil, "rest", "read_multiple_files")
		Batch(ctx, 2, tc.failed)
		if span.event.Outcome != tc.outcome {
			t.Fatalf("failed=%d event=%+v", tc.failed, span.event)
		}
	}
}

type failingWriter struct {
	calls int
	short bool
}

func (w *failingWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.short {
		return len(p) - 1, nil
	}
	return 0, errors.New("disk unavailable")
}

func TestWriteFailureAndRateLimitedWarning(t *testing.T) {
	var warnings bytes.Buffer
	old := log.Writer()
	log.SetOutput(&warnings)
	defer log.SetOutput(old)
	writer := &failingWriter{}
	recorder := New(writer)
	for i := 0; i < 3; i++ {
		_, span := Begin(context.Background(), recorder, "rest", "write_file")
		if err := span.Finish(); err == nil {
			t.Fatal("missing write error")
		}
		if err := span.Finish(); err != nil {
			t.Fatal("duplicate finish retried")
		}
	}
	if recorder.failures != 3 || writer.calls != 3 || strings.Count(warnings.String(), "audit write failed") != 1 {
		t.Fatalf("failures=%d calls=%d warnings=%s", recorder.failures, writer.calls, warnings.String())
	}
	short := New(&failingWriter{short: true})
	if err := short.Record(Event{}); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short write err=%v", err)
	}
}

func TestCanceledContextStillRecords(t *testing.T) {
	var buf bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	ctx, span := Begin(ctx, New(&buf), "rest", "run_shell_cmd")
	cancel()
	Exec(ctx, -1, "local")
	if err := span.Finish(); err != nil || len(events(t, &buf)) != 1 {
		t.Fatalf("canceled audit missing: %v", err)
	}
}

func TestSecretAuditInputAndSnapshotWhitelist(t *testing.T) {
	for _, action := range []string{"run_shell_cmd", "run_code", "secret.create", "secret.update", "secret.delete", "secret.get", "secret.list"} {
		t.Run(action, func(t *testing.T) {
			var buf bytes.Buffer
			ctx, span := Begin(context.Background(), New(&buf), "rest", action)
			ExecutionInput(ctx, "TEST_ONLY_PRIVATE_SOURCE", true)
			if span.event.InputPreview != "" || span.event.InputSHA256 != "" {
				t.Fatal("sensitive input was retained before encoding")
			}
			refs := []SecretReference{{ID: "snapshot-id", Version: 7}, {ID: "snapshot-id", Version: 7}}
			SecretReferences(ctx, refs, 2)
			refs[0].ID = "TEST_ONLY_MUTATED_ID"
			Secret(ctx, "metadata-id", 8)
			Update(ctx, func(e *Event) {
				e.Resource["secret_name"] = "TEST_ONLY_PRIVATE_NAME"
				e.Details["value"] = "TEST_ONLY_PRIVATE_VALUE"
				e.Details["description"] = "TEST_ONLY_PRIVATE_DESCRIPTION"
			})
			// Defensive encoding must also suppress accidental later Input calls.
			Input(ctx, "TEST_ONLY_PRIVATE_SOURCE")
			if err := span.Finish(); err != nil {
				t.Fatal(err)
			}
			e := events(t, &buf)[0]
			if strings.Contains(buf.String(), "TEST_ONLY_") || e.InputPreview != "" || e.InputSHA256 != "" || e.Resource["secret_id"] != "metadata-id" || e.Details["secret_version"] != float64(8) || e.Details["secret_ref_count"] != float64(2) {
				t.Fatalf("unsafe or missing metadata: %s", buf.String())
			}
			if strings.HasPrefix(action, "secret.") {
				if e.InputBytes != nil {
					t.Fatal("management body length must not be audited")
				}
			} else if e.InputBytes == nil || *e.InputBytes != len("TEST_ONLY_PRIVATE_SOURCE") {
				t.Fatal("execution source byte length was lost")
			}
			identities := e.Details["secret_refs"].([]any)
			if len(identities) != 1 || len(identities[0].(map[string]any)) != 2 || identities[0].(map[string]any)["id"] != "snapshot-id" || identities[0].(map[string]any)["version"] != float64(7) {
				t.Fatalf("snapshot identities not cloned/deduplicated: %+v", identities)
			}
		})
	}
	for _, invalid := range []any{"TEST_ONLY_PRIVATE_VALUE", []string{"TEST_ONLY_PRIVATE_VALUE"}, []map[string]any{{"id": "id", "value": "TEST_ONLY_PRIVATE_VALUE"}}} {
		data, err := encode(Event{Details: map[string]any{"secret_refs": invalid}})
		if err != nil || bytes.Contains(data, []byte("secret_refs")) || bytes.Contains(data, []byte("TEST_ONLY_")) {
			t.Fatalf("untyped snapshot data accepted: %s, %v", data, err)
		}
	}
}

func TestSecretHTTPPolicyAndPanicSafety(t *testing.T) {
	for _, tc := range []struct{ method, path, action, route string }{
		{"POST", "/api/v1/secrets", "secret.create", "/api/v1/secrets"},
		{"GET", "/api/v1/secrets", "secret.list", "/api/v1/secrets"},
		{"GET", "/api/v1/secrets/private-name", "secret.get", "/api/v1/secrets/{name}"},
		{"PATCH", "/api/v1/secrets/private-name", "secret.update", "/api/v1/secrets/{name}"},
		{"DELETE", "/api/v1/secrets/private-name", "secret.delete", "/api/v1/secrets/{name}"},
	} {
		policy, ok := SecretsHTTPPolicy(tc.path, tc.method, "/api/v1/secrets")
		if !ok || policy.Action != tc.action || policy.Route != tc.route || policy.FailuresOnly {
			t.Fatalf("incorrect management audit policy: %+v", policy)
		}
	}
	if _, ok := SecretsHTTPPolicy("/api/v1/secrets-other", "GET", "/api/v1/secrets"); ok {
		t.Fatal("unrelated route classified as management")
	}
	for _, action := range []string{"secret.create", "run_shell_cmd", "ordinary.request"} {
		var buf bytes.Buffer
		handler := HTTP(New(&buf), "rest", func(*http.Request) HTTPPolicy { return HTTPPolicy{Action: action} })(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if action == "run_shell_cmd" {
				ExecutionInput(r.Context(), "TEST_ONLY_PRIVATE_SOURCE", true)
			}
			panic("TEST_ONLY_PRIVATE_PANIC")
		}))
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/", nil))
		}()
		if action == "ordinary.request" {
			if recovered != "TEST_ONLY_PRIVATE_PANIC" {
				t.Fatal("ordinary panic behavior changed")
			}
		} else if recovered != "secret-sensitive request failed" {
			t.Fatalf("sensitive panic was not sanitized: %v", recovered)
		}
		e := events(t, &buf)[0]
		if e.ErrorType != "panic" || e.Outcome != Failure || strings.Contains(buf.String(), "TEST_ONLY_") {
			t.Fatal("panic audit leaked private data or lost classification")
		}
	}
}

type privateErrorWriter struct{}

func (privateErrorWriter) Write([]byte) (int, error) {
	return 0, errors.New("TEST_ONLY_PRIVATE_ERROR_CHAIN")
}

func TestSecretAuditWriterFailureLogsOnlyClassification(t *testing.T) {
	var warnings bytes.Buffer
	old := log.Writer()
	log.SetOutput(&warnings)
	defer log.SetOutput(old)
	for _, event := range []Event{{Action: "secret.create"}, {Action: "run_shell_cmd", Details: map[string]any{"secret_sensitive": true}}} {
		if err := New(privateErrorWriter{}).Record(event); err == nil {
			t.Fatal("writer failure was swallowed")
		}
	}
	if strings.Contains(warnings.String(), "TEST_ONLY_") || strings.Count(warnings.String(), "secret_sensitive=true") != 2 {
		t.Fatal("sensitive audit writer errors leaked to service logs")
	}
}

func BenchmarkRecord(b *testing.B) {
	recorder := New(io.Discard)
	for b.ResetTimer(); b.Loop(); {
		ctx, span := Begin(context.Background(), recorder, "rest", "run_shell_cmd")
		Input(ctx, "printf hello")
		Exec(ctx, 0, "local")
		_ = span.Finish()
	}
}
