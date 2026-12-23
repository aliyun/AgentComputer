package mcpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"agentcomputer/internal/audit"
	"agentcomputer/internal/config"
	"agentcomputer/internal/mcpserver"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func initializeAuditClient(t *testing.T, c *client.Client) {
	t.Helper()
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	req := mcp.InitializeRequest{}
	req.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	req.Params.ClientInfo = mcp.Implementation{Name: "audit-test", Version: "1"}
	if _, err := c.Initialize(context.Background(), req); err != nil {
		t.Fatal(err)
	}
}

func TestProxyAuditSingleEventAndSafeMetadata(t *testing.T) {
	for _, tc := range []struct {
		name               string
		exit               any
		isError            bool
		err                error
		outcome, errorType string
	}{
		{"arbitrary exit object", map[string]any{"secret": "meta"}, false, nil, audit.Success, ""},
		{"nonzero exit is not process semantics", 57, false, nil, audit.Success, ""},
		{"tool error", 0, true, nil, audit.Failure, "upstream_tool_error"},
		{"RPC error", nil, false, errors.New("secret upstream error"), audit.Failure, "upstream_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := server.NewMCPServer("upstream", "1", server.WithToolCapabilities(true))
			tool := mcp.NewTool("b_c")
			calls := 0
			upstream.AddTool(tool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				calls++
				if req.GetString("command", "") != "secret command" || req.GetString("token", "") != "secret token" {
					t.Error("proxy changed arbitrary business parameters")
				}
				if tc.err != nil {
					return nil, tc.err
				}
				result := mcp.NewToolResultText("secret upstream content")
				result.IsError = tc.isError
				result.Meta = &mcp.Meta{AdditionalFields: map[string]any{"exit": tc.exit, "secret": "meta"}}
				return result, nil
			})
			c, err := client.NewInProcessClient(upstream)
			if err != nil {
				t.Fatal(err)
			}
			initializeAuditClient(t, c)
			defer c.Close()
			manager := NewManager()
			// This owner cannot be inferred by splitting a_b_c at underscores.
			manager.clients["a"] = &ClientWrapper{Name: "a", Client: c, Tools: []mcp.Tool{tool}}
			var buf bytes.Buffer
			srv := mcpserver.NewServer("token", audit.New(&buf), nil, nil)
			manager.RegisterToolsToServer(srv)
			h := audit.HTTPContextMiddleware(server.NewStreamableHTTPServer(srv,
				server.WithStateLess(true), server.WithDisableStreaming(true),
				server.WithHTTPContextFunc(mcpserver.HTTPContextFunc)))
			r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":"rpc-proxy","method":"tools/call","params":{"name":"a_b_c","arguments":{"command":"secret command","token":"secret token","password":"secret password"}}}`))
			r.Header.Set("Authorization", "Bearer token")
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Accept", "application/json, text/event-stream")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if calls != 1 {
				t.Fatalf("calls=%d, response=%s", calls, w.Body.String())
			}
			if bytes.Count(buf.Bytes(), []byte("\n")) != 1 {
				t.Fatalf("duplicate/missing event: %s", buf.String())
			}
			var event audit.Event
			if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &event); err != nil {
				t.Fatal(err)
			}
			if event.Action != "external_tool_call" || event.ToolName != "a_b_c" || event.UpstreamServer != "a" || event.Outcome != tc.outcome || event.ErrorType != tc.errorType || event.MCPRequestID != "rpc-proxy" {
				t.Fatalf("unexpected proxy audit: %+v", event)
			}
			if event.ExitCode != nil || event.InputSHA256 != "" || event.InputBytes != nil || event.InputPreview != "" || strings.Contains(buf.String(), `"input_preview"`) || len(event.Resource) != 0 || len(event.Details) != 0 || strings.Contains(buf.String(), "secret") {
				t.Fatalf("proxy audit inferred process semantics/leaked data: %s", buf.String())
			}
			if tc.err == nil && !strings.Contains(w.Body.String(), "secret upstream content") {
				t.Fatal("upstream response was changed")
			}
		})
	}
}

func TestProxyAuditUnavailableAndTimeout(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		var buf bytes.Buffer
		manager := NewManager()
		if timeout {
			upstream := server.NewMCPServer("upstream", "1", server.WithToolCapabilities(true))
			upstream.AddTool(mcp.NewTool("wait"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			})
			c, err := client.NewInProcessClient(upstream)
			if err != nil {
				t.Fatal(err)
			}
			initializeAuditClient(t, c)
			defer c.Close()
			manager.clients["owner"] = &ClientWrapper{Client: c}
			manager.configs["owner"] = config.MCPServerCfg{CallTimeout: time.Millisecond.String()}
		}
		ctx, span := audit.Begin(context.Background(), audit.New(&buf), "mcp", "owner_wait")
		res, err := manager.makeProxyHandler("owner", "wait")(ctx, mcp.CallToolRequest{})
		if err != nil || !res.IsError {
			t.Fatalf("unexpected response: %+v, %v", res, err)
		}
		if buf.Len() != 0 {
			t.Fatal("proxy wrote its own event")
		}
		if err := span.Finish(); err != nil {
			t.Fatal(err)
		}
		var event audit.Event
		if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &event); err != nil {
			t.Fatal(err)
		}
		want := "upstream_error"
		if timeout {
			want = "timeout"
		}
		if event.Outcome != audit.Failure || event.ErrorType != want || event.Action != "external_tool_call" || event.UpstreamServer != "owner" {
			t.Fatalf("unexpected proxy failure: %+v", event)
		}
	}
}
