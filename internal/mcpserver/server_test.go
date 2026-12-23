package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"agentcomputer/internal/audit"
	"agentcomputer/internal/docker/execsupervisor"
	"agentcomputer/internal/inflight"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == execsupervisor.Argument {
		os.Exit(execsupervisor.Main())
	}
	os.Exit(m.Run())
}

func TestNewServer(t *testing.T) {
	if srv := NewServer("token", audit.New(io.Discard), nil, nil); srv == nil {
		t.Error("expected non-nil server")
	}
}

func TestInflightMiddleware(t *testing.T) {
	busy := inflight.New()
	handler := inflightMiddleware(busy)(func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if busy.Freeze(0) {
			t.Error("the gate was freezable while a tool call was running")
		}
		return mcp.NewToolResultText("ok"), nil
	})
	if _, err := handler(context.Background(), mcp.CallToolRequest{}); err != nil {
		t.Fatal(err)
	}
	if !busy.Freeze(0) {
		t.Fatal("the gate stayed held after the call returned")
	}
	busy.Unfreeze()
	nilGated := inflightMiddleware(nil)(func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	if _, err := nilGated(context.Background(), mcp.CallToolRequest{}); err != nil {
		t.Fatal(err)
	}
}

func readAuditEvents(t *testing.T, buf *bytes.Buffer) []audit.Event {
	t.Helper()
	var events []audit.Event
	for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		if len(line)+1 > audit.MaxEventBytes {
			t.Fatalf("oversized audit event: %d", len(line))
		}
		var event audit.Event
		if err := json.Unmarshal(line, &event); err != nil {
			t.Fatalf("not JSONL: %v: %s", err, line)
		}
		if event.InputBytes == nil || *event.InputBytes == 0 || (event.Action != ToolNameShell && event.Action != ToolNameCode) {
			if event.InputPreview != "" || bytes.Contains(line, []byte(`"input_preview"`)) {
				t.Fatalf("unexpected input preview: %+v", event)
			}
		}
		events = append(events, event)
	}
	return events
}

func oneAuditEvent(t *testing.T, buf *bytes.Buffer) audit.Event {
	t.Helper()
	events := readAuditEvents(t, buf)
	if len(events) != 1 {
		t.Fatalf("want exactly one audit event, got %d: %s", len(events), buf.String())
	}
	return events[0]
}

func auditedHTTP(srv *server.MCPServer) http.Handler {
	return audit.HTTPContextMiddleware(server.NewStreamableHTTPServer(srv,
		server.WithStateLess(true), server.WithDisableStreaming(true),
		server.WithHTTPContextFunc(HTTPContextFunc)))
}

func auditPost(handler http.Handler, body, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	r.RemoteAddr = "192.0.2.7:9876"
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("X-Forwarded-For", "203.0.113.1")
	r.Header.Set("X-Real-IP", "203.0.113.2")
	r.Header.Set("X-Request-ID", "untrusted-request-id")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func TestHTTPContextFunc(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.RemoteAddr = "192.0.2.7:9876"
	r.Header.Set("X-Forwarded-For", "203.0.113.1")
	outer := audit.RequestContext(context.Background(), r)
	ctx := HTTPContextFunc(outer, r)
	if audit.Request(ctx) != audit.Request(outer) || audit.Request(ctx).PeerIP != "192.0.2.7" {
		t.Fatal("request context was reset or trusted forwarded headers")
	}
	other := HTTPContextFunc(outer, r)
	if ctx.Value(callStateKey{}) == other.Value(callStateKey{}) {
		t.Fatal("calls share mutable state")
	}
}

func TestAuditMiddleware(t *testing.T) {
	for _, tc := range []struct {
		name               string
		result             *mcp.CallToolResult
		err                error
		outcome, errorType string
	}{
		{"MCP error", mcp.NewToolResultError("secret error"), nil, audit.Failure, "tool_error"},
		{"Go error", nil, errors.New("secret error"), audit.Failure, "tool_error"},
		{"canceled", nil, context.Canceled, audit.Failure, "canceled"},
		{"no result", nil, nil, audit.Unknown, ""},
		{"non-error is not evidence", mcp.NewToolResultText("secret output"), nil, audit.Unknown, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			h := auditMiddleware(audit.New(&buf))(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return tc.result, tc.err
			})
			req := mcp.CallToolRequest{}
			req.Params.Name = "test_tool"
			req.Params.Arguments = map[string]any{"password": "secret params"}
			result, err := h(context.Background(), req)
			if result != tc.result || err != tc.err {
				t.Fatal("business response changed")
			}
			e := oneAuditEvent(t, &buf)
			if e.Action != "external_tool_call" || e.ToolName != "test_tool" || e.Outcome != tc.outcome || e.ErrorType != tc.errorType || e.ExitCode != nil {
				t.Fatalf("unexpected event: %+v", e)
			}
			if strings.Contains(buf.String(), "secret") {
				t.Fatal("sensitive data leaked")
			}
		})
	}
}

func TestAuditMiddlewarePanicAndCanceledContext(t *testing.T) {
	var buf bytes.Buffer
	h := auditMiddleware(audit.New(&buf))(func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		audit.Outcome(ctx, audit.Success, "")
		panic("secret panic")
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	func() {
		defer func() {
			if recover() != "secret panic" {
				t.Error("panic did not propagate")
			}
		}()
		_, _ = h(ctx, mcp.CallToolRequest{})
	}()
	e := oneAuditEvent(t, &buf)
	if e.Outcome != audit.Failure || e.ErrorType != "panic" || strings.Contains(buf.String(), "secret") {
		t.Fatalf("unexpected panic event: %+v", e)
	}
}

func TestAuditSDKHooksAndRejections(t *testing.T) {
	for _, tc := range []struct {
		name, body, token, tool, outcome, errorType, auth string
		calls                                             int
	}{
		{"unknown", `{"jsonrpc":"2.0","id":"rpc-unknown","method":"tools/call","params":{"name":"missing","arguments":{"command":"secret params"}}}`, "token", "missing", audit.Failure, "tool_not_found", "not_checked", 0},
		{"decode", `{"jsonrpc":"2.0","id":42,"method":"tools/call","params":{"name":{"secret":"params"}}}`, "token", "", audit.Failure, "invalid_argument", "not_checked", 0},
		{"missing auth", `{"jsonrpc":"2.0","id":43,"method":"tools/call","params":{"name":"work"}}`, "", "work", audit.Denied, "unauthenticated", "failed", 0},
		{"bad auth", `{"jsonrpc":"2.0","id":44,"method":"tools/call","params":{"name":"work"}}`, "secret token", "work", audit.Denied, "unauthenticated", "failed", 0},
		{"gate", `{"jsonrpc":"2.0","id":45,"method":"tools/call","params":{"name":"disabled"}}`, "token", "disabled", audit.Denied, "tool_disabled", "passed", 0},
		{"shell missing auth", `{"jsonrpc":"2.0","id":49,"method":"tools/call","params":{"name":"run_shell_cmd","arguments":{"command":"secret source"}}}`, "", ToolNameShell, audit.Denied, "unauthenticated", "failed", 0},
		{"code bad auth", `{"jsonrpc":"2.0","id":50,"method":"tools/call","params":{"name":"run_code","arguments":{"language":"python","code":"secret source"}}}`, "secret token", ToolNameCode, audit.Denied, "unauthenticated", "failed", 0},
		{"shell gate", `{"jsonrpc":"2.0","id":51,"method":"tools/call","params":{"name":"run_shell_cmd","arguments":{"command":"secret source"}}}`, "token", ToolNameShell, audit.Denied, "tool_disabled", "passed", 0},
		{"code gate", `{"jsonrpc":"2.0","id":52,"method":"tools/call","params":{"name":"run_code","arguments":{"language":"python","code":"secret source"}}}`, "token", ToolNameCode, audit.Denied, "tool_disabled", "passed", 0},
		{"handler Go error", `{"jsonrpc":"2.0","id":46,"method":"tools/call","params":{"name":"work"}}`, "token", "work", audit.Failure, "tool_error", "passed", 1},
		// A handler may return an error matching the same SDK sentinel. The
		// entered flag must still prevent a second protocol rejection event.
		{"handler sentinel", `{"jsonrpc":"2.0","id":47,"method":"tools/call","params":{"name":"sentinel"}}`, "token", "sentinel", audit.Failure, "tool_error", "passed", 1},
		{"MCP error after hook", `{"jsonrpc":"2.0","id":48,"method":"tools/call","params":{"name":"mcp_error"}}`, "token", "mcp_error", audit.Failure, "tool_error", "passed", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			busy := inflight.New()
			srv := NewServer("token", audit.New(&buf), NewToolGate([]string{"disabled", ToolNameShell, ToolNameCode}), busy)
			srv.AddTool(mcp.NewTool(ToolNameShell), shellToolHandler(auditShellRunner{}))
			srv.AddTool(mcp.NewTool(ToolNameCode), codeToolHandler(auditCodeRunner{}))
			called := 0
			for _, name := range []string{"work", "disabled", "sentinel", "mcp_error"} {
				srv.AddTool(mcp.NewTool(name), func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					called++
					switch req.Params.Name {
					case "sentinel":
						return nil, fmt.Errorf("secret error: %w", server.ErrToolNotFound)
					case "mcp_error":
						return mcp.NewToolResultError("secret error"), nil
					default:
						return nil, errors.New("secret error")
					}
				})
			}
			w := auditPost(auditedHTTP(srv), tc.body, tc.token)
			e := oneAuditEvent(t, &buf)
			if e.Outcome != tc.outcome || e.ErrorType != tc.errorType || e.ToolName != tc.tool || e.AuthResult != tc.auth || called != tc.calls {
				t.Fatalf("unexpected event/calls (%d): %+v", called, e)
			}
			if e.PeerIP != "192.0.2.7" || e.ClientIP != e.PeerIP || e.RequestID == "" || e.RequestID != w.Header().Get("X-Request-ID") || e.RequestID == "untrusted-request-id" || e.MCPRequestID == nil {
				t.Fatalf("bad request metadata: %+v", e)
			}
			wantDetails := 0
			if tc.name == "decode" {
				wantDetails = 1
				if e.Details["secret_sensitive"] != true {
					t.Fatal("raw decode rejection lost sensitive classification")
				}
			}
			if e.InputBytes != nil || e.InputSHA256 != "" || e.InputPreview != "" || len(e.Resource) != 0 || len(e.Details) != wantDetails {
				t.Fatalf("rejection leaked input: %s", buf.String())
			}
			for _, forbidden := range []string{"secret params", "secret source", "secret error", "secret token", `"params"`} {
				if strings.Contains(buf.String(), forbidden) {
					t.Fatalf("rejection leaked input: %s", buf.String())
				}
			}
			if !busy.Freeze(0) {
				t.Fatal("inflight leaked")
			}
		})
	}
}

func TestAuditSDKProtocolNonGoals(t *testing.T) {
	for _, body := range []string{
		`{"jsonrpc":`,
		`{"jsonrpc":"1.0","id":1,"method":"tools/call"}`,
		`{"jsonrpc":"2.0","id":1,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
	} {
		var buf bytes.Buffer
		srv := NewServer("token", audit.New(&buf), nil, nil)
		auditPost(auditedHTTP(srv), body, "token")
		if buf.Len() != 0 {
			t.Fatalf("ordinary protocol interaction or unsupported malformed message produced audit: %s", buf.String())
		}
	}
}

func TestAuditConcurrentHTTPCalls(t *testing.T) {
	var buf bytes.Buffer
	srv := NewServer("token", audit.New(&buf), nil, nil)
	srv.AddTool(mcp.NewTool("work"), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		value, _ := req.RequireString("value")
		audit.Update(ctx, func(e *audit.Event) { e.Resource["path"] = value })
		audit.Outcome(ctx, audit.Success, "")
		return mcp.NewToolResultText("secret output"), nil
	})
	h := auditedHTTP(srv)
	const n = 40
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			auditPost(h, fmt.Sprintf(`{"jsonrpc":"2.0","id":"rpc-%d","method":"tools/call","params":{"name":"work","arguments":{"value":"path-%d"}}}`, i, i), "token")
		}(i)
	}
	wg.Wait()
	events := readAuditEvents(t, &buf)
	if len(events) != n {
		t.Fatalf("got %d events, want %d", len(events), n)
	}
	ids, requests := map[string]bool{}, map[string]bool{}
	for _, e := range events {
		if ids[e.EventID] || requests[e.RequestID] || e.Outcome != audit.Success || e.AuthResult != "passed" {
			t.Fatalf("shared event/request state: %+v", e)
		}
		ids[e.EventID], requests[e.RequestID] = true, true
		id, ok := e.MCPRequestID.(string)
		if !ok || e.Resource["path"] != strings.Replace(id, "rpc-", "path-", 1) {
			t.Fatalf("RPC ID/input cross-talk: %+v", e)
		}
	}
}

type brokenAuditWriter struct{ calls int }

func (w *brokenAuditWriter) Write([]byte) (int, error) {
	w.calls++
	return 0, errors.New("disk failure")
}

func TestAuditWriteFailurePreservesBusinessResult(t *testing.T) {
	writer := &brokenAuditWriter{}
	called := 0
	expected := mcp.NewToolResultText("ok")
	h := auditMiddleware(audit.New(writer))(func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		called++
		audit.Outcome(ctx, audit.Success, "")
		return expected, nil
	})
	result, err := h(context.Background(), mcp.CallToolRequest{})
	if result != expected || err != nil || called != 1 || writer.calls != 1 {
		t.Fatal("audit failure changed/retried business operation")
	}
}
