package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/audit"
	"agentcomputer/internal/config"
	"agentcomputer/internal/execopts"
	"agentcomputer/internal/executor"
	"agentcomputer/internal/inflight"
	"agentcomputer/internal/secrets"
	"agentcomputer/internal/storage"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

type metadataLister struct {
	calls int
	err   error
	items []apitypes.SecretInfo
}

func (l *metadataLister) List(context.Context) ([]apitypes.SecretInfo, error) {
	l.calls++
	return l.items, l.err
}

func TestSecretsToolProjectionAcrossAllChannels(t *testing.T) {
	lister := &metadataLister{items: []apitypes.SecretInfo{{ID: "TEST_ONLY_HIDDEN_ID", Name: "z-key", Description: "purpose z", Version: 42, ETag: "TEST_ONLY_HIDDEN_ETAG", CreatedAt: "TEST_ONLY_HIDDEN_TIME"}, {Name: "a-key", Description: "purpose a"}}}
	req := mcp.CallToolRequest{}
	req.Params.Name = ToolNameSecrets
	req.Params.Arguments = map[string]any{}
	var logs bytes.Buffer
	result, err := auditMiddleware(audit.New(&logs))(secretsToolHandler(lister))(context.Background(), req)
	if err != nil || result.IsError || result.Meta != nil || lister.calls != 1 {
		t.Fatal("discovery did not use read-only metadata seam")
	}
	data, _ := json.Marshal(result)
	for _, text := range []string{"HIDDEN", `version`, `created_at`, `etag`, `ciphertext`, `value`} {
		if strings.Contains(string(data), text) {
			t.Fatal("extra metadata in a result channel")
		}
	}
	projected, _ := json.Marshal(result.StructuredContent)
	want := `{"items":[{"name":"a-key","description":"purpose a"},{"name":"z-key","description":"purpose z"}]}`
	if string(projected) != want || len(result.Content) != 1 || result.Content[0].(mcp.TextContent).Text != want {
		t.Fatal("text and structured projections differ")
	}
	e := oneAuditEvent(t, &logs)
	if e.Action != "secret.list" || e.Details["count"] != float64(2) || strings.Contains(logs.String(), "purpose") || strings.Contains(logs.String(), "a-key") {
		t.Fatal("metadata directory leaked to audit")
	}
	for _, args := range []any{nil, map[string]any(nil), map[string]any{"extra": "TEST_ONLY_PRIVATE"}, []any{}, "TEST_ONLY_PRIVATE", false, float64(0)} {
		req.Params.Arguments = args
		before := lister.calls
		result, err = secretsToolHandler(lister)(context.Background(), req)
		if err != nil || !result.IsError || lister.calls != before {
			t.Fatal("invalid discovery parameters reached service")
		}
	}
	lister.err = errors.New("TEST_ONLY_STORAGE_PRIVATE")
	req.Params.Arguments = map[string]any{}
	result, _ = secretsToolHandler(lister)(context.Background(), req)
	data, _ = json.Marshal(result)
	if !result.IsError || strings.Contains(string(data), "STORAGE_PRIVATE") || !strings.Contains(string(data), "secrets_unavailable") {
		t.Fatal("unsafe/unavailable discovery result")
	}
	lister.err = nil
	lister.items = nil
	result, _ = secretsToolHandler(lister)(context.Background(), req)
	projected, _ = json.Marshal(result.StructuredContent)
	if string(projected) != `{"items":[]}` {
		t.Fatal("empty directory must be a nonnull list")
	}
}

func TestListSecretsRegistrationAuthenticationAndToggle(t *testing.T) {
	gate := NewToolGate([]string{ToolNameSecrets})
	var logs bytes.Buffer
	srv := NewServer("token", audit.New(&logs), gate, nil)
	RegisterSecretsTool(srv, nil)
	// Inspect the registered schema through the MCP discovery protocol.
	w := auditPost(auditedHTTP(srv), `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, "token")
	if strings.Contains(w.Body.String(), `"name":"list_secrets"`) {
		t.Fatal("disabled discovery tool was visible")
	}
	gate.SetDisabled(ToolNameSecrets, false)
	w = auditPost(auditedHTTP(srv), `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`, "token")
	var response struct {
		Result struct {
			Tools []mcp.Tool `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	if len(response.Result.Tools) != 1 {
		t.Fatal("list_secrets was not discovered")
	}
	tool := response.Result.Tools[0]
	if !strings.Contains(tool.Description, "list the matching Secret names and explicitly ask the user which name to use") || !strings.Contains(tool.Description, "do not end with only a refusal or ask for credential values") {
		t.Fatal("actionable ambiguous credential guidance missing")
	}
	encoded, _ := json.Marshal(tool)
	if tool.Name != ToolNameSecrets || tool.InputSchema.Type != "object" || tool.InputSchema.AdditionalProperties != false || len(tool.InputSchema.Properties) != 0 || len(tool.InputSchema.Required) != 0 || !strings.Contains(string(encoded), `"readOnlyHint":true`) {
		t.Fatal("discovery schema/read-only contract incorrect")
	}
	call := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_secrets","arguments":{}}}`
	logs.Reset()
	w = auditPost(auditedHTTP(srv), call, "")
	e := oneAuditEvent(t, &logs)
	result := secretsHTTPResult(t, w)
	if !result.IsError || !strings.Contains(w.Body.String(), "authentication required") {
		t.Fatalf("anonymous call was not rejected: %s", w.Body.String())
	}
	if e.AuthResult != "failed" || e.Outcome != audit.Denied || e.ErrorType != "unauthenticated" {
		t.Fatalf("anonymous call was rejected but audit is incorrect: %s", logs.String())
	}
	t.Logf("anonymous response: %s; audit: %s", w.Body.String(), logs.String())
	gate.SetDisabled(ToolNameSecrets, true)
	logs.Reset()
	w = auditPost(auditedHTTP(srv), call, "token")
	e = oneAuditEvent(t, &logs)
	if !secretsHTTPResult(t, w).IsError || !strings.Contains(w.Body.String(), "disabled") || e.Outcome != audit.Denied || e.ErrorType != "tool_disabled" || e.AuthResult != "passed" {
		t.Fatalf("disabled tool response/audit incorrect: %s; %s", w.Body.String(), logs.String())
	}
	gate.SetDisabled(ToolNameSecrets, false)
	logs.Reset()
	w = auditPost(auditedHTTP(srv), call, "token")
	e = oneAuditEvent(t, &logs)
	if !secretsHTTPResult(t, w).IsError || !strings.Contains(w.Body.String(), "secrets_unavailable") || e.Action != "secret.list" || e.AuthResult != "passed" || e.Outcome != audit.Failure || e.ErrorType != "secrets_unavailable" {
		t.Fatalf("unavailable tool response/audit incorrect: %s; %s", w.Body.String(), logs.String())
	}
}

func secretsHTTPResult(t *testing.T, w *httptest.ResponseRecorder) *mcp.CallToolResult {
	t.Helper()
	var response struct {
		JSONRPC string              `json:"jsonrpc"`
		Result  *mcp.CallToolResult `json:"result"`
		Error   json.RawMessage     `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode tools/call: %v", err)
	}
	if w.Code != http.StatusOK || response.JSONRPC != "2.0" || response.Result == nil || len(response.Error) != 0 {
		t.Fatalf("unexpected tools/call envelope (HTTP %d): %s", w.Code, w.Body.String())
	}
	return response.Result
}

func TestSecretsHTTPInputAuthAndMetadataOnly(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"data", "keys"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	database, key := filepath.Join(root, "data", "agentcomputer.db"), filepath.Join(root, "keys", "secrets.key")
	if err := secrets.Initialize(database, key, false); err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	service, err := secrets.New(db, key)
	if err != nil {
		t.Fatal(err)
	}
	info, err := service.Create(context.Background(), "api-key", "TEST_ONLY_PRIVATE_VALUE", "purpose")
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	gate := NewToolGate(nil)
	srv := NewServer("token", audit.New(&logs), gate, nil)
	RegisterSecretsTool(srv, service)
	shell, code := &capturingShell{}, &capturingShell{}
	srv.AddTool(mcp.NewTool(ToolNameShell), shellToolHandler(shell))
	srv.AddTool(mcp.NewTool(ToolNameCode), codeToolHandler(capturingCode{code}))
	h := auditedHTTP(srv)
	for _, tc := range []struct {
		name, arguments, token, outcome, errorType, auth string
		disabled                                         bool
	}{
		{"missing auth", `,"arguments":{}`, "", audit.Denied, "unauthenticated", "failed", false},
		{"invalid auth", `,"arguments":{}`, "wrong", audit.Denied, "unauthenticated", "failed", false},
		{"auth before gate", `,"arguments":{}`, "", audit.Denied, "unauthenticated", "failed", true},
		{"invalid auth before gate", `,"arguments":{}`, "wrong", audit.Denied, "unauthenticated", "failed", true},
		{"disabled", `,"arguments":{}`, "token", audit.Denied, "tool_disabled", "passed", true},
		{"missing arguments", "", "token", audit.Failure, "invalid_argument", "passed", false},
		{"null arguments", `,"arguments":null`, "token", audit.Failure, "invalid_argument", "passed", false},
		{"array arguments", `,"arguments":[]`, "token", audit.Failure, "invalid_argument", "passed", false},
		{"string arguments", `,"arguments":"TEST_ONLY_PRIVATE_INPUT"`, "token", audit.Failure, "invalid_argument", "passed", false},
		{"boolean arguments", `,"arguments":false`, "token", audit.Failure, "invalid_argument", "passed", false},
		{"number arguments", `,"arguments":0`, "token", audit.Failure, "invalid_argument", "passed", false},
		{"extra property", `,"arguments":{"value":"TEST_ONLY_PRIVATE_INPUT"}`, "token", audit.Failure, "invalid_argument", "passed", false},
		{"enabled", `,"arguments":{}`, "token", audit.Success, "", "passed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate.SetDisabled(ToolNameSecrets, tc.disabled)
			logs.Reset()
			w := auditPost(h, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_secrets"`+tc.arguments+`}}`, tc.token)
			result := secretsHTTPResult(t, w)
			e := oneAuditEvent(t, &logs)
			if result.IsError != (tc.outcome != audit.Success) || e.Action != "secret.list" || e.ToolName != ToolNameSecrets || e.Outcome != tc.outcome || e.ErrorType != tc.errorType || e.AuthResult != tc.auth {
				t.Fatalf("unexpected response/audit: %s; %s", w.Body.String(), logs.String())
			}
			if result.Meta != nil || e.InputBytes != nil || e.InputSHA256 != "" || e.InputPreview != "" {
				t.Fatal("discovery retained extra metadata/input")
			}
			for _, forbidden := range []string{"TEST_ONLY_PRIVATE", info.ID, info.ETag, `"version"`, `"value"`, `"ciphertext"`, `"nonce"`, `"created_at"`, `"updated_at"`} {
				if strings.Contains(w.Body.String(), forbidden) || strings.Contains(logs.String(), forbidden) {
					t.Fatalf("discovery leaked forbidden field: %s", forbidden)
				}
			}
			if strings.Contains(logs.String(), info.Name) || strings.Contains(logs.String(), info.Description) {
				t.Fatal("audit copied the secret directory")
			}
			if tc.outcome == audit.Success {
				want := `{"items":[{"name":"api-key","description":"purpose"}]}`
				structured, err := json.Marshal(result.StructuredContent)
				// Compare JSON semantically: decoded maps need not retain field order.
				var projected, expected any
				if err != nil || json.Unmarshal(structured, &projected) != nil || json.Unmarshal([]byte(want), &expected) != nil || !reflect.DeepEqual(projected, expected) || len(result.Content) != 1 || result.Content[0].(mcp.TextContent).Text != want || e.Details["count"] != float64(1) {
					t.Fatalf("incorrect discovery projection: %s; %s", w.Body.String(), logs.String())
				}
			} else if result.StructuredContent != nil || strings.Contains(w.Body.String(), info.Name) || strings.Contains(w.Body.String(), info.Description) || len(e.Details) != 0 {
				t.Fatal("rejected call exposed the secret directory")
			}
			if shell.calls != 0 || code.calls != 0 {
				t.Fatal("secret discovery invoked an executor")
			}
		})
	}
}

type capturingShell struct {
	calls   int
	options execopts.Options
	err     error
}

func (r *capturingShell) RunWithOptions(ctx context.Context, command string, timeout time.Duration, o execopts.Options) (*executor.ExecResult, error) {
	r.calls++
	r.options = o
	if r.err != nil {
		return nil, r.err
	}
	return &executor.ExecResult{Stdout: "TEST_ONLY_OUTPUT", Stderr: "TEST_ONLY_OUTPUT", ExitCode: 2}, nil
}

type capturingCode struct{ *capturingShell }

func (r capturingCode) RunWithOptions(ctx context.Context, language, code string, timeout time.Duration, o execopts.Options) (*executor.ExecResult, error) {
	return r.capturingShell.RunWithOptions(ctx, code, timeout, o)
}

func TestMCPExecutionOptionsValidateAndPreserveOutputChannels(t *testing.T) {
	for _, isCode := range []bool{false, true} {
		runner := &capturingShell{}
		handler := shellToolHandler(runner)
		name := ToolNameShell
		args := map[string]any{"command": "TEST_ONLY_SOURCE", "cwd": "/srv/app", "env": map[string]any{"REGION": "literal"}, "secrets": map[string]any{"KEY": "api-key"}}
		if isCode {
			handler = codeToolHandler(capturingCode{runner})
			name = ToolNameCode
			args["code"], args["language"] = "TEST_ONLY_SOURCE", "python"
		}
		req := mcp.CallToolRequest{}
		req.Params.Name, req.Params.Arguments = name, args
		var logs bytes.Buffer
		result, err := auditMiddleware(audit.New(&logs))(handler)(context.Background(), req)
		if err != nil || !result.IsError || runner.calls != 1 || runner.options.WorkingDir != "/srv/app" || runner.options.Env["REGION"] != "literal" || runner.options.Secrets["KEY"] != "api-key" || !runner.options.SecretSensitive {
			t.Fatal("options were discarded")
		}
		data, _ := json.Marshal(result.StructuredContent)
		if !strings.Contains(string(data), "TEST_ONLY_OUTPUT") || result.Meta.AdditionalFields["stdout"] != "TEST_ONLY_OUTPUT" || result.Meta.AdditionalFields["stderr"] != "TEST_ONLY_OUTPUT" || !strings.Contains(result.Content[0].(mcp.TextContent).Text, "TEST_ONLY_OUTPUT") {
			t.Fatal("an execution output channel scrubbed content")
		}
		e := oneAuditEvent(t, &logs)
		if e.InputBytes == nil || *e.InputBytes != len("TEST_ONLY_SOURCE") || e.InputSHA256 != "" || e.InputPreview != "" || strings.Contains(logs.String(), "TEST_ONLY_SOURCE") || strings.Contains(logs.String(), "TEST_ONLY_OUTPUT") {
			t.Fatal("sensitive audit copied source/output")
		}
		for _, bad := range []map[string]any{
			{"env": map[string]any{"KEY": "ordinary"}},
			{"secrets": map[string]any{"KEY": nil}},
			{"secrets": map[string]any{"PWD": "api-key"}},
			{"secrets": map[string]any{"KEY": "Upper"}},
			{"secrets": []any{}}, {"cwd": "relative"},
		} {
			invalid := map[string]any{}
			for key, value := range args {
				invalid[key] = value
			}
			for key, value := range bad {
				invalid[key] = value
			}
			req.Params.Arguments = invalid
			before := runner.calls
			result, err = handler(context.Background(), req)
			if err != nil || !result.IsError || runner.calls != before {
				t.Fatal("invalid options reached runner")
			}
		}
		runner.err = &secrets.Error{Type: "secret_not_found", Status: 404, Message: "TEST_ONLY_PRIVATE_CHAIN"}
		req.Params.Arguments = args
		result, _ = handler(context.Background(), req)
		data, _ = json.Marshal(result)
		if !result.IsError || strings.Contains(string(data), "PRIVATE_CHAIN") || !strings.Contains(string(data), "secret_not_found") {
			t.Fatal("unsafe reference error")
		}
	}
}

func TestMCPExecutionSchemasIncludeOptions(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	shell, _ := executor.NewShellExecutor(cfg, nil, nil)
	code, _ := executor.NewCodeExecutor(cfg, nil, nil)
	srv := NewServer("token", nil, nil, nil)
	RegisterShellTool(srv, shell)
	RegisterCodeTool(srv, code)
	w := auditPost(auditedHTTP(srv), `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, "token")
	var response struct {
		Result struct {
			Tools []mcp.Tool `json:"tools"`
		} `json:"result"`
	}
	json.Unmarshal(w.Body.Bytes(), &response)
	if len(response.Result.Tools) != 2 {
		t.Fatal("execution tools missing")
	}
	for _, tool := range response.Result.Tools {
		for _, key := range []string{"cwd", "env", "secrets"} {
			if _, ok := tool.InputSchema.Properties[key]; !ok {
				t.Fatal("execution option schema missing")
			}
		}
		for _, key := range tool.InputSchema.Required {
			if key == "cwd" || key == "env" || key == "secrets" {
				t.Fatal("new options became required")
			}
		}
		if !strings.Contains(tool.Description, "list_secrets") || !strings.Contains(tool.Description, "NOT automatically scrubbed") {
			t.Fatal("generic secret guidance missing")
		}
	}
	// Maps are cloned before a fake runner receives them, not shared with callers.
	args := map[string]any{"secrets": map[string]string{"KEY": "api-key"}}
	req := mcp.CallToolRequest{}
	req.Params.Arguments = args
	o, err := toolExecOptions(req, execopts.Shell)
	if err != nil {
		t.Fatal(err)
	}
	args["secrets"].(map[string]string)["KEY"] = "changed"
	if reflect.DeepEqual(o.Secrets, args["secrets"]) {
		t.Fatal("request reference map shared")
	}
}

// These messages must stay raw: marshaling a map would erase the regression.
func rawSecretsCall(name, fields string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":"raw-secrets","method":"tools/call","params":{"name":%q,"arguments":{"command":"TEST_ONLY_PRIVATE_SOURCE","language":"python","code":"TEST_ONLY_PRIVATE_SOURCE"%s}}}`, name, fields)
}

func rawSecretsResponse(t *testing.T, srv *server.MCPServer, boundary, body, token string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	switch boundary {
	case "http":
		// Send the literal bytes over a real HTTP connection, without MCP client
		// argument decoding or map reserialization on the way to the server.
		httpServer := httptest.NewServer(auditedHTTP(srv))
		defer httpServer.Close()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, httpServer.URL+"/mcp", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		response, err := httpServer.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != http.StatusOK {
			t.Fatalf("HTTP response: status=%d err=%v", response.StatusCode, err)
		}
		return data
	case "handle":
		data, err := json.Marshal(srv.HandleMessage(ctx, json.RawMessage(body)))
		if err != nil {
			t.Fatal(err)
		}
		return data
	case "stdio":
		var output, diagnostics bytes.Buffer
		stdio := server.NewStdioServer(srv)
		server.WithErrorLogger(log.New(&diagnostics, "", 0))(stdio)
		server.WithWorkerPoolSize(1)(stdio)
		if err := stdio.Listen(ctx, strings.NewReader(body+"\n"), &output); err != nil {
			t.Fatalf("stdio: %v", err)
		}
		if diagnostics.Len() != 0 {
			t.Fatal("stdio produced diagnostics")
		}
		return bytes.TrimSpace(output.Bytes())
	default:
		t.Fatalf("unknown boundary %q", boundary)
		return nil
	}
}

func TestRawSecretsDuplicatesRejectedBeforeExecution(t *testing.T) {
	for _, boundary := range []string{"http", "handle", "stdio"} {
		for _, name := range []string{ToolNameShell, ToolNameCode} {
			for _, tc := range []struct{ name, fields string }{
				{"literal targets", `,"secrets":{"TEST_ONLY_PRIVATE_TARGET":"TEST_ONLY_PRIVATE_FIRST","TEST_ONLY_PRIVATE_TARGET":"TEST_ONLY_PRIVATE_LAST"}`},
				{"escaped target", `,"secrets":{"KEY":"TEST_ONLY_PRIVATE_FIRST","\u004bEY":"TEST_ONLY_PRIVATE_LAST"}`},
				{"escaped targets", `,"secrets":{"\u004b\u0045Y":"TEST_ONLY_PRIVATE_FIRST","K\u0045\u0059":"TEST_ONLY_PRIVATE_LAST"}`},
				{"secrets fields", `,"secrets":{"KEY":"TEST_ONLY_PRIVATE_FIRST"},"secrets":{"OTHER":"TEST_ONLY_PRIVATE_LAST"}`},
				{"escaped secrets field", `,"secrets":{"KEY":"TEST_ONLY_PRIVATE_FIRST"},"se\u0063rets":{}`},
				{"null secrets fields", `,"secrets":null,"secrets":null`},
				{"invalid secrets fields", `,"secrets":[],"secrets":false`},
				{"duplicate with invalid value", `,"secrets":{"KEY":null,"KEY":{"value":"TEST_ONLY_PRIVATE_LAST"}}`},
			} {
				t.Run(boundary+"/"+name+"/"+tc.name, func(t *testing.T) {
					var logs bytes.Buffer
					busy := inflight.New()
					// Gate.Idle uses its stored wall-clock UnixNano timestamp.
					started := time.Unix(0, time.Now().UnixNano())
					srv := NewServer("token", audit.New(&logs), nil, busy)
					shell, code := &capturingShell{}, &capturingShell{}
					srv.AddTool(mcp.NewTool(ToolNameShell), shellToolHandler(shell))
					srv.AddTool(mcp.NewTool(ToolNameCode), codeToolHandler(capturingCode{code}))
					data := rawSecretsResponse(t, srv, boundary, rawSecretsCall(name, tc.fields), "token")
					var response struct {
						ID     string                   `json:"id"`
						Result json.RawMessage          `json:"result"`
						Error  *mcp.JSONRPCErrorDetails `json:"error"`
					}
					if err := json.Unmarshal(data, &response); err != nil {
						t.Fatal(err)
					}
					if response.ID != "raw-secrets" || len(response.Result) != 0 || response.Error == nil || response.Error.Code != mcp.INVALID_REQUEST || response.Error.Message != "invalid_argument: duplicate secrets fields or targets" || response.Error.Data != nil {
						t.Fatalf("unexpected duplicate rejection: %s", data)
					}
					e := oneAuditEvent(t, &logs)
					if e.Action != "mcp.request_rejected" || e.Source != "mcp" || e.ToolName != name || e.MCPRequestID != "raw-secrets" || e.Outcome != audit.Failure || e.ErrorType != "invalid_argument" || e.AuthResult != "not_checked" {
						t.Fatalf("unexpected rejection audit: %s", logs.String())
					}
					if e.InputBytes != nil || e.InputSHA256 != "" || e.InputPreview != "" || len(e.Details) != 1 || e.Details["secret_sensitive"] != true || len(e.Resource) != 0 || e.ExitCode != nil || e.ExecutionMode != "" {
						t.Fatal("rejection retained execution/input metadata")
					}
					for _, forbidden := range []string{"TEST_ONLY_PRIVATE", `"command"`, `"language"`, `"arguments"`, `"KEY"`, `"OTHER"`} {
						if bytes.Contains(data, []byte(forbidden)) || strings.Contains(logs.String(), forbidden) {
							t.Fatalf("rejection leaked %s", forbidden)
						}
					}
					if shell.calls != 0 || code.calls != 0 {
						t.Fatal("raw duplicate reached executor/resolution seam")
					}
					// A Begin/Done pair would reset the quiet period even if no work
					// remains. Rejection must leave the original activity stamp intact.
					if !busy.Freeze(time.Since(started)) {
						t.Fatal("rejection entered inflight or reset its quiet period")
					}
					busy.Unfreeze()
				})
			}
		}
	}
}

func TestRawSecretsPreserveTypedValidation(t *testing.T) {
	for _, boundary := range []string{"http", "handle", "stdio"} {
		for _, name := range []string{ToolNameShell, ToolNameCode} {
			for _, tc := range []struct {
				name, fields string
				calls        int
				refs         map[string]string
			}{
				{"unique", `,"secrets":{"KEY":"api-key","OTHER":"other-key"}`, 1, map[string]string{"KEY": "api-key", "OTHER": "other-key"}},
				{"escaped unique", `,"se\u0063rets":{"\u004bEY":"api-key"}`, 1, map[string]string{"KEY": "api-key"}},
				{"missing", "", 1, nil},
				{"empty", `,"secrets":{}`, 1, nil},
				{"null", `,"secrets":null`, 1, nil},
				{"array", `,"secrets":[]`, 0, nil},
				{"string", `,"secrets":"TEST_ONLY_PRIVATE"`, 0, nil},
				{"number", `,"secrets":12`, 0, nil},
				{"boolean", `,"secrets":false`, 0, nil},
				{"null target", `,"secrets":{"KEY":null}`, 0, nil},
				{"nested value duplicates", `,"secrets":{"KEY":{"nested":1,"nested":2}}`, 0, nil},
				{"invalid target", `,"secrets":{"PWD":"api-key"}`, 0, nil},
				{"invalid reference", `,"secrets":{"KEY":"TEST_ONLY_PRIVATE"}`, 0, nil},
				{"env collision", `,"env":{"KEY":"TEST_ONLY_PRIVATE"},"secrets":{"KEY":"api-key"}`, 0, nil},
				{"ordinary duplicates", `,"env":{"REGION":"first","REGION":"last"},"extra":{"secrets":{"KEY":1,"KEY":2}},"secrets":{}`, 1, nil},
			} {
				t.Run(boundary+"/"+name+"/"+tc.name, func(t *testing.T) {
					var logs bytes.Buffer
					srv := NewServer("token", audit.New(&logs), nil, nil)
					authResult := "passed"
					if boundary != "http" {
						// The stdio/direct SDK has no HTTP Authorization header. Keep
						// the same raw hook and typed handler, without HTTP auth.
						srv = server.NewMCPServer("test", "1", server.WithToolCapabilities(true), server.WithHooks(auditHooks(audit.New(&logs))), server.WithToolHandlerMiddleware(auditMiddleware(audit.New(&logs))))
						authResult = "not_checked"
					}
					runner := &capturingShell{}
					handler := shellToolHandler(runner)
					if name == ToolNameCode {
						handler = codeToolHandler(capturingCode{runner})
					}
					srv.AddTool(mcp.NewTool(name), handler)
					data := rawSecretsResponse(t, srv, boundary, rawSecretsCall(name, tc.fields), "token")
					var response struct {
						Result *mcp.CallToolResult `json:"result"`
						Error  json.RawMessage     `json:"error"`
					}
					if err := json.Unmarshal(data, &response); err != nil {
						t.Fatal(err)
					}
					e := oneAuditEvent(t, &logs)
					if len(response.Error) != 0 || response.Result == nil || runner.calls != tc.calls || e.Action != name || e.AuthResult != authResult || (tc.calls == 0 && e.ErrorType != "invalid_argument") {
						t.Fatalf("typed behavior changed: calls=%d response=%s audit=%s", runner.calls, data, logs.String())
					}
					if tc.calls != 0 && (len(runner.options.Secrets) != len(tc.refs) || len(tc.refs) > 0 && !reflect.DeepEqual(runner.options.Secrets, tc.refs)) {
						t.Fatalf("unique references changed: %+v", runner.options)
					}
					if tc.name == "ordinary duplicates" && runner.options.Env["REGION"] != "last" {
						t.Fatal("ordinary env no longer uses existing map semantics")
					}
					if bytes.Contains(data, []byte("TEST_ONLY_PRIVATE")) {
						t.Fatal("typed response leaked private input")
					}
				})
			}
		}
	}
}
