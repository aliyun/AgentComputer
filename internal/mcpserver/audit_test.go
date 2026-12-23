package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"agentcomputer/internal/audit"
	"agentcomputer/internal/inflight"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func TestRawSecretsRejectionAuthGateAndDeduplication(t *testing.T) {
	for _, name := range []string{ToolNameShell, ToolNameCode} {
		for _, token := range []string{"", "wrong", "token"} {
			t.Run(name+"/"+token, func(t *testing.T) {
				var logs bytes.Buffer
				srv := NewServer("token", audit.New(&logs), NewToolGate([]string{name}), nil)
				runner := &capturingShell{}
				handler := shellToolHandler(runner)
				if name == ToolNameCode {
					handler = codeToolHandler(capturingCode{runner})
				}
				srv.AddTool(mcp.NewTool(name), handler)
				data := rawSecretsResponse(t, srv, "http", rawSecretsCall(name, `,"secrets":{},"secrets":{}`), token)
				e := oneAuditEvent(t, &logs)
				if e.Action != "mcp.request_rejected" || e.AuthResult != "not_checked" || e.ErrorType != "invalid_argument" || e.Details["secret_sensitive"] != true || runner.calls != 0 || !bytes.Contains(data, []byte("invalid_argument")) {
					t.Fatalf("duplicate crossed decode/auth/gate boundary: %s; %s", data, logs.String())
				}
			})
		}
	}
	var logs bytes.Buffer
	hooks := auditHooks(audit.New(&logs))
	ctx := context.WithValue(context.Background(), callStateKey{}, &callState{})
	raw := json.RawMessage(rawSecretsCall(ToolNameCode, `,"secrets":{},"secrets":{}`))
	err := hooks.OnRequestInitialization[0](ctx, "raw-secrets", raw)
	if err == nil {
		t.Fatal("raw hook accepted duplicate")
	}
	// The SDK currently returns directly on initialization failure. Even if an
	// error callback follows, the HTTP rejection state must suppress a second event.
	hooks.OnError[0](ctx, "raw-secrets", mcp.MethodToolsCall, &mcp.CallToolRequest{}, server.ErrToolNotFound)
	if e := oneAuditEvent(t, &logs); e.ErrorType != "invalid_argument" {
		t.Fatal("duplicate rejection audit changed")
	}
}

func TestRawSecretsRejectionWriterFailureUsesSensitiveClassification(t *testing.T) {
	for _, name := range []string{ToolNameShell, ToolNameCode} {
		for _, kind := range []string{"duplicate", "decode"} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				var diagnostics bytes.Buffer
				old := log.Writer()
				log.SetOutput(&diagnostics)
				defer log.SetOutput(old)
				writer := &brokenAuditWriter{}
				srv := NewServer("token", audit.New(writer), nil, nil)
				runner := &capturingShell{}
				handler := shellToolHandler(runner)
				if name == ToolNameCode {
					handler = codeToolHandler(capturingCode{runner})
				}
				srv.AddTool(mcp.NewTool(name), handler)
				body := rawSecretsCall(name, `,"secrets":{"KEY":"TEST_ONLY_PRIVATE"},"secrets":{}`)
				if kind == "decode" {
					body = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":{"TEST_ONLY_PRIVATE":"` + name + `"}}}`
				}
				data := rawSecretsResponse(t, srv, "http", body, "token")
				var response mcp.JSONRPCError
				if err := json.Unmarshal(data, &response); err != nil || response.Error.Code >= 0 || writer.calls != 1 || runner.calls != 0 {
					t.Fatalf("audit failure changed rejection or replayed it: %s writes=%d calls=%d", data, writer.calls, runner.calls)
				}
				if strings.Count(diagnostics.String(), "secret_sensitive=true") != 1 || strings.Contains(diagnostics.String(), "disk failure") || strings.Contains(diagnostics.String(), "TEST_ONLY_PRIVATE") {
					t.Fatalf("raw rejection writer diagnostic retained an error chain: %s", diagnostics.String())
				}
			})
		}
	}
}

func TestRawSecretsRejectionDoesNotWaitForFrozenInflight(t *testing.T) {
	busy := inflight.New()
	if !busy.Freeze(0) {
		t.Fatal("could not freeze unused gate")
	}
	defer busy.Unfreeze()
	var logs bytes.Buffer
	// Omit HTTP auth so it cannot mask accidental entry into the frozen gate.
	srv := server.NewMCPServer("test", "1", server.WithToolCapabilities(true), server.WithHooks(auditHooks(audit.New(&logs))), server.WithToolHandlerMiddleware(auditMiddleware(audit.New(&logs))), server.WithToolHandlerMiddleware(inflightMiddleware(busy)))
	runner := &capturingShell{}
	srv.AddTool(mcp.NewTool(ToolNameShell), shellToolHandler(runner))
	done := make(chan mcp.JSONRPCMessage, 1)
	go func() {
		done <- srv.HandleMessage(context.Background(), json.RawMessage(rawSecretsCall(ToolNameShell, `,"secrets":{"KEY":"first","KEY":"last"}`)))
	}()
	select {
	case response := <-done:
		if _, ok := response.(mcp.JSONRPCError); !ok || runner.calls != 0 {
			t.Fatal("duplicate did not reject ahead of inflight/executor")
		}
		oneAuditEvent(t, &logs)
	case <-time.After(5 * time.Second):
		t.Fatal("raw rejection waited on inflight gate")
	}
}

func TestRawSecretsConcurrentRejectionsWithoutHTTPState(t *testing.T) {
	var logs bytes.Buffer
	srv := NewServer("token", audit.New(&logs), nil, nil)
	const count = 40
	var wg sync.WaitGroup
	for range count {
		wg.Add(1)
		go func() {
			defer wg.Done()
			srv.HandleMessage(context.Background(), json.RawMessage(rawSecretsCall(ToolNameCode, `,"secrets":null,"secrets":{}`)))
		}()
	}
	wg.Wait()
	events := readAuditEvents(t, &logs)
	if len(events) != count {
		t.Fatalf("shared context deduplicated independent messages: got %d", len(events))
	}
	ids := make(map[string]bool)
	for _, e := range events {
		if ids[e.EventID] || e.Action != "mcp.request_rejected" || e.AuthResult != "not_checked" || e.ErrorType != "invalid_argument" {
			t.Fatal("independent raw rejections shared audit state")
		}
		ids[e.EventID] = true
	}
}

func TestRawSecretsOtherToolsPreserveProtocol(t *testing.T) {
	for _, boundary := range []string{"http", "handle", "stdio"} {
		for _, name := range []string{"external", "upstream.run_code", "run_shell_cmd_external", ToolNameLanguages, ToolNameReadFile, ToolNameSecrets} {
			t.Run(boundary+"/"+name, func(t *testing.T) {
				var logs bytes.Buffer
				// No auth middleware here: directly compare the shared hook's effect
				// with the SDK's original protocol on every transport boundary.
				srv := server.NewMCPServer("test", "1", server.WithToolCapabilities(true), server.WithHooks(auditHooks(audit.New(&logs))), server.WithToolHandlerMiddleware(auditMiddleware(audit.New(&logs))))
				baseline := server.NewMCPServer("test", "1", server.WithToolCapabilities(true))
				var captured []mcp.CallToolRequest
				handler := func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					captured = append(captured, req)
					return mcp.NewToolResultText("ok"), nil
				}
				srv.AddTool(mcp.NewTool(name), handler)
				baseline.AddTool(mcp.NewTool(name), handler)
				body := rawSecretsCall(name, `,"secrets":{"KEY":"first","KEY":"second"},"se\u0063rets":{"KEY":"first","\u004bEY":"last"}`)
				data := rawSecretsResponse(t, srv, boundary, body, "")
				original := rawSecretsResponse(t, baseline, boundary, body, "")
				if !bytes.Equal(data, original) || len(captured) != 2 {
					t.Fatalf("non-execution tool protocol changed: %s vs %s", data, original)
				}
				for _, req := range captured {
					refs := req.GetArguments()["secrets"].(map[string]any)
					if len(refs) != 1 || refs["KEY"] != "last" {
						t.Fatal("other tools no longer use SDK last-wins decoding")
					}
				}
				if e := oneAuditEvent(t, &logs); e.Action == "mcp.request_rejected" || strings.Contains(logs.String(), "TEST_ONLY_PRIVATE") {
					t.Fatal("other tool was rejected or leaked arguments")
				}
			})
		}
	}
}

func TestRawSecretsNonObjectArgumentsRemainTypedErrors(t *testing.T) {
	for _, name := range []string{ToolNameShell, ToolNameCode} {
		for _, args := range []string{"", `,"arguments":null`, `,"arguments":[]`, `,"arguments":"TEST_ONLY_PRIVATE"`, `,"arguments":false`, `,"arguments":1`} {
			var logs bytes.Buffer
			srv := NewServer("token", audit.New(&logs), nil, nil)
			runner := &capturingShell{}
			handler := shellToolHandler(runner)
			if name == ToolNameCode {
				handler = codeToolHandler(capturingCode{runner})
			}
			srv.AddTool(mcp.NewTool(name), handler)
			body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + name + `"` + args + `}}`
			w := auditPost(auditedHTTP(srv), body, "token")
			e := oneAuditEvent(t, &logs)
			if !secretsHTTPResult(t, w).IsError || e.Action != name || e.AuthResult != "passed" || e.ErrorType != "invalid_argument" || runner.calls != 0 {
				t.Fatalf("non-object input was newly rejected at raw boundary: %s; %s", w.Body.String(), logs.String())
			}
		}
	}
}

func TestRawSecretsHookIgnoresOtherProtocolMessages(t *testing.T) {
	for _, message := range []any{
		mcp.CallToolRequest{}, []byte(rawSecretsCall(ToolNameCode, `,"secrets":{},"secrets":{}`)),
		json.RawMessage(`{"method":"ping","params":{"name":"run_code","arguments":{"secrets":{},"secrets":{}}}}`),
		json.RawMessage(`{"method":"tools/list","params":{"name":"run_code","arguments":{"secrets":{},"secrets":{}}}}`),
		json.RawMessage(`{"method":"tools/call","params":{"name":false,"arguments":{"secrets":{},"secrets":{}}}}`),
		json.RawMessage(`{"method":"tools/call","params":[]}`), json.RawMessage(`{"method":`),
	} {
		var logs bytes.Buffer
		if err := auditHooks(audit.New(&logs)).OnRequestInitialization[0](context.Background(), 1, message); err != nil || logs.Len() != 0 {
			t.Fatal("hook altered unrelated protocol/typed validation")
		}
	}
}
