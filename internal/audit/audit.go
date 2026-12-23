package audit

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	MaxEventBytes        = 16 * 1024
	MaxInputPreviewBytes = 1024
)

const (
	Success  = "success"
	Failure  = "failure"
	Denied   = "denied"
	Partial  = "partial"
	Accepted = "accepted"
	Unknown  = "unknown"
)

type Event struct {
	SchemaVersion  int               `json:"schema_version"`
	Timestamp      string            `json:"timestamp"`
	EventID        string            `json:"event_id"`
	RequestID      string            `json:"request_id,omitempty"`
	Source         string            `json:"source"`
	Action         string            `json:"action"`
	PeerIP         string            `json:"peer_ip,omitempty"`
	ClientIP       string            `json:"client_ip,omitempty"`
	AuthMethod     string            `json:"auth_method"`
	AuthResult     string            `json:"auth_result"`
	DurationMS     int64             `json:"duration_ms"`
	Outcome        string            `json:"outcome"`
	ErrorType      string            `json:"error_type,omitempty"`
	ExitCode       *int              `json:"exit_code,omitempty"`
	HTTPMethod     string            `json:"http_method,omitempty"`
	HTTPRoute      string            `json:"http_route,omitempty"`
	HTTPStatus     int               `json:"http_status,omitempty"`
	MCPRequestID   any               `json:"mcp_request_id,omitempty"`
	ToolName       string            `json:"tool_name,omitempty"`
	UpstreamServer string            `json:"upstream_server,omitempty"`
	ExecutionMode  string            `json:"execution_mode,omitempty"`
	Resource       map[string]string `json:"resource,omitempty"`
	InputBytes     *int              `json:"input_bytes,omitempty"`
	InputSHA256    string            `json:"input_sha256,omitempty"`
	InputPreview   string            `json:"input_preview,omitempty"`
	Details        map[string]any    `json:"details,omitempty"`
	Truncated      bool              `json:"truncated,omitempty"`
}

type Recorder struct {
	mu          sync.Mutex
	writer      io.Writer
	failures    uint64
	lastWarning time.Time
}

func New(writer io.Writer) *Recorder {
	return &Recorder{writer: writer}
}

func (r *Recorder) Record(event Event) error {
	if r == nil {
		return nil
	}
	data, err := encode(event)
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil {
		var n int
		n, err = r.writer.Write(data)
		if err == nil && n != len(data) {
			err = io.ErrShortWrite
		}
	}
	if err != nil {
		r.failures++
		if time.Since(r.lastWarning) >= time.Minute {
			if strings.HasPrefix(event.Action, "secret.") || event.Details["secret_sensitive"] == true {
				log.Printf("audit write failed (total=%d) secret_sensitive=true", r.failures)
			} else {
				log.Printf("audit write failed (total=%d): %v", r.failures, err)
			}
			r.lastWarning = time.Now()
		}
	}
	return err
}

type spanKey struct{}

type Span struct {
	mu       sync.Mutex
	event    Event
	start    time.Time
	recorder *Recorder
	finished bool
}

func Begin(ctx context.Context, recorder *Recorder, source, action string) (context.Context, *Span) {
	meta, _ := ctx.Value(requestKey{}).(RequestInfo)
	s := &Span{
		recorder: recorder,
		start:    time.Now(),
		event: Event{
			SchemaVersion: 1, EventID: newID(), RequestID: meta.ID,
			Source: source, Action: action, PeerIP: meta.PeerIP, ClientIP: meta.PeerIP,
			AuthMethod: "none", AuthResult: "not_checked", Outcome: Unknown,
			Resource: make(map[string]string), Details: make(map[string]any),
		},
	}
	return context.WithValue(ctx, spanKey{}, s), s
}

func Update(ctx context.Context, update func(*Event)) {
	s, _ := ctx.Value(spanKey{}).(*Span)
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.finished {
		update(&s.event)
	}
}

func (s *Span) StartAt(start time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.finished && !start.IsZero() {
		s.start = start
	}
}

func (s *Span) Finish() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished {
		return nil
	}
	s.finished = true
	s.event.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	s.event.DurationMS = time.Since(s.start).Milliseconds()
	return s.recorder.Record(s.event)
}

func Outcome(ctx context.Context, outcome, errorType string) {
	Update(ctx, func(e *Event) { e.Outcome, e.ErrorType = outcome, errorType })
}

func Auth(ctx context.Context, method, result string) {
	Update(ctx, func(e *Event) { e.AuthMethod, e.AuthResult = method, result })
	if result == "failed" {
		Outcome(ctx, Denied, "unauthenticated")
	}
}

func Input(ctx context.Context, text string) {
	Update(ctx, func(e *Event) {
		n := len(text)
		sum := sha256.Sum256([]byte(text))
		e.InputBytes, e.InputSHA256 = &n, hex.EncodeToString(sum[:])
		e.InputPreview = clipInput(text, &e.Truncated)
	})
}

func Exec(ctx context.Context, exitCode int, mode string) {
	Update(ctx, func(e *Event) {
		e.ExitCode, e.ExecutionMode = &exitCode, mode
		e.Outcome, e.ErrorType = Success, ""
		if exitCode != 0 {
			e.Outcome, e.ErrorType = Failure, "execution_failed"
		}
		if exitCode == -1 {
			e.ErrorType = "execution_interrupted"
		}
	})
}

func Batch(ctx context.Context, total, failed int) {
	Update(ctx, func(e *Event) {
		e.Details["requested_count"], e.Details["success_count"], e.Details["failed_count"] = total, total-failed, failed
		e.Outcome, e.ErrorType = Success, ""
		if failed > 0 {
			e.Outcome, e.ErrorType = Partial, "batch_failed"
			if failed == total {
				e.Outcome = Failure
			}
		}
	})
}

func newID() string {
	return rand.Text()
}

func clip(s string, size int, truncated *bool) string {
	valid := strings.ToValidUTF8(s, "\uFFFD")
	if valid != s {
		*truncated = true
	}
	if len(valid) <= size {
		return valid
	}
	*truncated = true
	for !utf8.RuneStart(valid[size]) {
		size--
	}
	return valid[:size]
}

func clipInput(text string, truncated *bool) string {
	valid := strings.ToValidUTF8(text, "\uFFFD")
	if valid != text {
		*truncated = true
	}
	if len(valid) <= MaxInputPreviewBytes {
		return valid
	}
	return clip(valid, MaxInputPreviewBytes-len("..."), truncated) + "..."
}

func encode(e Event) ([]byte, error) {
	// Defense in depth: management writes never retain general input; sensitive
	// execution retains lengths even if an earlier layer called Input by mistake.
	if strings.HasPrefix(e.Action, "secret.") || e.Details["secret_sensitive"] == true {
		e.InputPreview, e.InputSHA256 = "", ""
		if strings.HasPrefix(e.Action, "secret.") {
			e.InputBytes = nil
		}
	}
	e.InputPreview = clipInput(e.InputPreview, &e.Truncated)
	for _, s := range []*string{&e.Timestamp, &e.EventID, &e.RequestID, &e.Source, &e.Action, &e.PeerIP, &e.ClientIP, &e.AuthMethod, &e.AuthResult, &e.Outcome, &e.ErrorType, &e.HTTPMethod, &e.ExecutionMode, &e.InputSHA256} {
		*s = clip(*s, 128, &e.Truncated)
	}
	e.ToolName = clip(e.ToolName, 512, &e.Truncated)
	e.UpstreamServer = clip(e.UpstreamServer, 256, &e.Truncated)
	e.HTTPRoute = clip(e.HTTPRoute, 256, &e.Truncated)
	switch id := e.MCPRequestID.(type) {
	case string:
		e.MCPRequestID = clip(id, 256, &e.Truncated)
	case nil, int, int64, float64, json.Number:
	default:
		e.MCPRequestID = nil
	}
	resources := make(map[string]string)
	for _, key := range []string{"path", "source_path", "destination_path", "container_id", "tool_name", "server_name", "secret_id"} {
		if value, ok := e.Resource[key]; ok {
			resources[key] = clip(value, 1024, &e.Truncated)
		}
	}
	e.Resource = resources
	details := make(map[string]any)
	for _, key := range []string{"language", "timeout_seconds", "cwd_provided", "env_count", "env_bytes", "encoding", "requested_count", "success_count", "failed_count", "transferred_bytes", "expected_bytes", "bytes_written", "bytes_read", "count", "paths", "changed_fields", "disabled", "recursive", "append", "find_provided", "replace_provided", "substring_provided", "secret_ref_count", "secret_sensitive", "secret_version", "secret_refs", "execution_id", "kind", "network_mode", "status", "cleanup_complete"} {
		if key == "secret_refs" {
			value, ok := e.Details[key].([]SecretReference)
			if !ok {
				continue
			}
			if len(value) > 64 {
				value, e.Truncated = value[:64], true
			}
			refs := make([]SecretReference, len(value))
			for i, ref := range value {
				refs[i] = SecretReference{ID: clip(ref.ID, 128, &e.Truncated), Version: ref.Version}
			}
			details[key] = refs
			continue
		}
		switch value := e.Details[key].(type) {
		case string:
			details[key] = clip(value, 256, &e.Truncated)
		case bool, int, int64, uint64, float64:
			details[key] = value
		case []string:
			limit := len(value)
			if limit > 8 {
				limit, e.Truncated = 8, true
			}
			items := make([]string, limit)
			for i := range items {
				items[i] = clip(value[i], 256, &e.Truncated)
			}
			details[key] = items
		}
	}
	e.Details = details
	data, err := json.Marshal(e)
	if err == nil && len(data)+1 > MaxEventBytes {
		e.Resource, e.Details, e.Truncated = nil, nil, true
		for _, s := range []*string{&e.Timestamp, &e.EventID, &e.RequestID, &e.Source, &e.Action, &e.PeerIP, &e.ClientIP, &e.AuthMethod, &e.AuthResult, &e.Outcome, &e.ErrorType, &e.HTTPMethod, &e.ExecutionMode, &e.ToolName, &e.UpstreamServer, &e.HTTPRoute} {
			*s = clip(*s, 64, &e.Truncated)
		}
		if id, ok := e.MCPRequestID.(string); ok {
			e.MCPRequestID = clip(id, 64, &e.Truncated)
		}
		data, err = json.Marshal(e)
	}
	return append(data, '\n'), err
}
