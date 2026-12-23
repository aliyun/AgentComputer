package mcpclient

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agentcomputer/internal/config"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func TestStreamableHTTP_BearerCoversProtocolAndClose(t *testing.T) {
	const token = "test-computer-token"
	upstream := server.NewMCPServer("http-helper", "1.0.0", server.WithToolCapabilities(true))
	upstream.AddTool(mcp.NewTool("echo", mcp.WithString("text", mcp.Required())),
		func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			text, err := req.RequireString("text")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return mcp.NewToolResultText(text), nil
		})
	protocol := server.NewStreamableHTTPServer(upstream)

	var mu sync.Mutex
	var methods []string
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+token {
			t.Errorf("%s request missing bearer token: %q", r.Method, got)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mu.Lock()
		methods = append(methods, r.Method)
		mu.Unlock()
		protocol.ServeHTTP(w, r)
	}))
	defer httpServer.Close()

	m := NewManager()
	aggregator := server.NewMCPServer("agentcomputer-test", "1.0.0", server.WithToolCapabilities(true))
	m.RegisterToolsToServer(aggregator)
	m.Start(context.Background(), map[string]config.MCPServerCfg{
		"browser": {
			Transport:       "streamable-http",
			URL:             httpServer.URL,
			BearerTokenFile: writeTokenFile(t, token, 0o600),
			Modes:           config.MCPModes{config.ExecModeDocker},
		},
	}, config.ExecModeDocker)
	awaitState(t, m, "browser", StateConnected)
	awaitTool(t, aggregator, "browser_echo", true)

	request := mcp.CallToolRequest{}
	request.Params.Arguments = map[string]any{"text": "hello"}
	result, err := m.makeProxyHandler("browser", "echo")(context.Background(), request)
	if err != nil || result == nil || result.IsError {
		t.Fatalf("HTTP proxy call failed: result=%+v err=%v", result, err)
	}
	m.Close()

	mu.Lock()
	defer mu.Unlock()
	var posts, deletes int
	for _, method := range methods {
		switch method {
		case http.MethodPost:
			posts++
		case http.MethodDelete:
			deletes++
		}
	}
	if posts < 3 {
		t.Fatalf("expected initialize, tools/list, and tools/call POSTs, got %v", methods)
	}
	if deletes == 0 {
		t.Fatalf("expected authenticated session DELETE, got %v", methods)
	}
}

func TestStreamableHTTP_RejectsRedirect(t *testing.T) {
	var targetRequests atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		targetRequests.Add(1)
	}))
	defer target.Close()

	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()

	m := NewManager()
	defer m.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := m.connect(ctx, "redirect", config.MCPServerCfg{
		Transport:       "streamable-http",
		URL:             redirect.URL,
		BearerTokenFile: writeTokenFile(t, "must-not-leak", 0o600),
		InitTimeout:     "500ms",
	})
	if err == nil || !strings.Contains(err.Error(), "status 307") {
		t.Fatalf("expected redirect refusal, got %v", err)
	}
	if got := targetRequests.Load(); got != 0 {
		t.Fatalf("redirect target received %d request(s)", got)
	}
}

func TestVerifyComputerEndpointDoesNotPublishClient(t *testing.T) {
	const token = "test-computer-token"
	protocol := server.NewStreamableHTTPServer(server.NewMCPServer("computer", "1.0.0"))
	var closed atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodDelete {
			closed.Store(true)
		}
		protocol.ServeHTTP(w, r)
	}))
	defer upstream.Close()
	m := NewManager()
	defer m.Close()
	cfg := config.MCPServerCfg{Transport: "streamable-http", URL: upstream.URL, BearerTokenFile: writeTokenFile(t, token, 0o600)}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := m.VerifyComputerEndpoint(ctx, "browser", cfg); err != nil {
		t.Fatal(err)
	}
	if !closed.Load() || m.clientFor("browser") != nil {
		t.Fatal("the readiness probe must close its session and not publish a client")
	}
	cfg.BearerTokenFile = writeTokenFile(t, "wrong-token", 0o600)
	if err := m.VerifyComputerEndpoint(ctx, "browser", cfg); err == nil {
		t.Fatal("a rejected token must fail readiness")
	}
}

func TestModesNotApplicablePerformNoIO(t *testing.T) {
	var requests atomic.Int32
	httpServer := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests.Add(1)
	}))
	defer httpServer.Close()

	m := NewManager()
	defer m.Close()
	m.Start(context.Background(), map[string]config.MCPServerCfg{
		"browser": {
			Transport:       "streamable-http",
			URL:             httpServer.URL + "/mcp?secret=redacted",
			BearerTokenFile: filepath.Join(t.TempDir(), "missing-token"),
			Modes:           config.MCPModes{config.ExecModeLocal},
		},
	}, config.ExecModeDocker)

	status := awaitState(t, m, "browser", StateNotApplicable)
	if status.Applicable || status.Attempts != 0 || !status.NextRetry.IsZero() {
		t.Fatalf("not-applicable server has active connection state: %+v", status)
	}
	if status.Transport != "streamable-http" || status.Endpoint != httpServer.URL+"/mcp" || strings.Contains(status.Endpoint, "secret") {
		t.Fatalf("status exposed an incorrect or unredacted endpoint: %+v", status)
	}
	if err := m.Reconnect("browser"); err == nil {
		t.Fatal("reconnect bypassed mode filtering")
	}
	if err := m.SetEnabled("browser", false); err != nil {
		t.Fatalf("disable: %v", err)
	}
	awaitState(t, m, "browser", StateDisabled)
	if err := m.SetEnabled("browser", true); err != nil {
		t.Fatalf("enable: %v", err)
	}
	awaitState(t, m, "browser", StateNotApplicable)
	if got := requests.Load(); got != 0 {
		t.Fatalf("not-applicable server performed %d request(s)", got)
	}
}

func TestReadBearerTokenRejectsUnsafeFiles(t *testing.T) {
	if _, err := readBearerToken(writeTokenFile(t, "secret", 0o644)); err == nil {
		t.Fatal("accepted group/world-readable token file")
	}
	if _, err := readBearerToken(writeTokenFile(t, "\n", 0o600)); err == nil {
		t.Fatal("accepted empty token file")
	}
}

func TestStreamableHTTPTransportProxyPolicy(t *testing.T) {
	loopback, controlled, err := newStreamableHTTPClient(config.MCPServerCfg{Transport: "streamable-http", URL: "http://127.0.0.1:8931/mcp"})
	if err != nil {
		t.Fatal(err)
	}
	defer closeMCPClient("loopback", loopback, nil, controlled)
	if controlled.base.Proxy != nil {
		t.Fatal("loopback MCP transport still uses an environment proxy")
	}

	external, controlledExternal, err := newStreamableHTTPClient(config.MCPServerCfg{Transport: "streamable-http", URL: "https://example.invalid/mcp"})
	if err != nil {
		t.Fatal(err)
	}
	defer closeMCPClient("external", external, nil, controlledExternal)
	if controlledExternal.base.Proxy == nil {
		t.Fatal("external HTTPS MCP transport lost normal proxy behavior")
	}
}

type recordingComputer struct {
	acquires atomic.Int32
	active   atomic.Int32
}

func (c *recordingComputer) Acquire(context.Context) (string, func(), error) {
	c.acquires.Add(1)
	c.active.Add(1)
	var once sync.Once
	return "computer-1", func() { once.Do(func() { c.active.Add(-1) }) }, nil
}

func (*recordingComputer) Running() bool { return true }

type onDemandComputer struct {
	recordingComputer
	running atomic.Bool
	pins    atomic.Int32
}

func (c *onDemandComputer) Running() bool { return c.running.Load() }

func (c *onDemandComputer) PinRunning() (string, func(), error) {
	if !c.Running() {
		return "", nil, errors.New("computer is not running")
	}
	c.pins.Add(1)
	c.active.Add(1)
	return "computer-1", func() { c.active.Add(-1) }, nil
}

func TestManagedHTTPDiscoversToolsAfterHostStartsComputer(t *testing.T) {
	computer := &onDemandComputer{}
	upstream := server.NewMCPServer("managed-helper", "1.0.0", server.WithToolCapabilities(true))
	upstream.AddTool(mcp.NewTool("echo"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	httpServer := httptest.NewServer(server.NewStreamableHTTPServer(upstream))
	defer httpServer.Close()
	manager := NewManager()
	if err := manager.BindComputer("browser", computer); err != nil {
		t.Fatal(err)
	}
	manager.Start(context.Background(), map[string]config.MCPServerCfg{
		"browser": {Transport: "streamable-http", URL: httpServer.URL},
	}, config.ExecModeDocker)
	defer manager.Close()
	awaitState(t, manager, "browser", StateDisconnected)
	computer.running.Store(true)
	manager.ComputerReady(computer)
	awaitState(t, manager, "browser", StateConnected)
	if got := statusOf(t, manager, "browser"); got.ContainerID != "computer-1" || got.ToolCount != 1 || computer.acquires.Load() != 0 || computer.pins.Load() != 1 {
		t.Fatalf("unexpected managed connection: %+v, wake calls=%d, pins=%d", got, computer.acquires.Load(), computer.pins.Load())
	}
	if err := manager.ForgetComputers(context.Background()); err != nil {
		t.Fatal(err)
	}
	awaitState(t, manager, "browser", StateSuspended)
	manager.ComputerReady(computer)
	awaitState(t, manager, "browser", StateConnected)
	if computer.acquires.Load() != 0 || computer.pins.Load() != 2 {
		t.Fatal("rediscovery attempted to wake the Computer or reused a destroyed connection")
	}
}

func TestManagedHTTP_ForgetComputersDropsDestroyedComputer(t *testing.T) {
	upstream := server.NewMCPServer("managed-helper", "1.0.0", server.WithToolCapabilities(true))
	upstream.AddTool(mcp.NewTool("echo"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	httpServer := httptest.NewServer(server.NewStreamableHTTPServer(upstream))
	defer httpServer.Close()

	manager := NewManager()
	if err := manager.BindComputer("browser", &recordingComputer{}); err != nil {
		t.Fatal(err)
	}
	manager.Start(context.Background(), map[string]config.MCPServerCfg{
		"browser": {
			Transport: "streamable-http", URL: httpServer.URL,
			Modes: config.MCPModes{config.ExecModeDocker},
		},
	}, config.ExecModeDocker)
	defer manager.Close()
	awaitState(t, manager, "browser", StateConnected)
	if result, err := manager.makeProxyHandler("browser", "echo")(context.Background(), mcp.CallToolRequest{}); err != nil || result == nil || result.IsError {
		t.Fatalf("call before destroy failed: %+v, %v", result, err)
	}
	if got := statusOf(t, manager, "browser").ContainerID; got != "computer-1" {
		t.Fatalf("connected computer ID = %q", got)
	}

	if err := manager.ForgetComputers(context.Background()); err != nil {
		t.Fatal(err)
	}
	status := statusOf(t, manager, "browser")
	if status.State != StateSuspended || status.ContainerID != "" {
		t.Fatalf("destroyed computer still reported: %+v", status)
	}

	result, err := manager.makeProxyHandler("browser", "echo")(context.Background(), mcp.CallToolRequest{})
	if err != nil || result == nil || result.IsError {
		t.Fatalf("call after destroy failed: %+v, %v", result, err)
	}
	status = statusOf(t, manager, "browser")
	if status.State != StateConnected || status.ContainerID != "computer-1" {
		t.Fatalf("call did not attach the new computer: %+v", status)
	}
}

func TestManagedHTTP_SuspendPreservesToolsAndConcurrentCallsReconnectOnce(t *testing.T) {
	upstream := server.NewMCPServer("managed-helper", "1.0.0", server.WithToolCapabilities(true))
	started := make(chan struct{}, 2)
	unblock := make(chan struct{})
	upstream.AddTool(mcp.NewTool("wait"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		started <- struct{}{}
		select {
		case <-unblock:
			return mcp.NewToolResultText("done"), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	protocol := server.NewStreamableHTTPServer(upstream)
	var initializes, deletes atomic.Int32
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletes.Add(1)
		}
		if r.Method == http.MethodPost {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read request: %v", err)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			if bytes.Contains(body, []byte(`"method":"initialize"`)) {
				initializes.Add(1)
			}
		}
		protocol.ServeHTTP(w, r)
	}))
	defer httpServer.Close()

	computer := &recordingComputer{}
	manager := NewManager()
	aggregator := server.NewMCPServer("agentcomputer-test", "1.0.0", server.WithToolCapabilities(true))
	manager.RegisterToolsToServer(aggregator)
	if err := manager.BindComputer("browser", computer); err != nil {
		t.Fatal(err)
	}
	cfg := config.MCPServerCfg{
		Transport: "streamable-http", URL: httpServer.URL,
		Modes: config.MCPModes{config.ExecModeDocker}, HealthInterval: "20ms",
	}
	manager.Start(context.Background(), map[string]config.MCPServerCfg{"browser": cfg}, config.ExecModeDocker)
	defer manager.Close()
	awaitState(t, manager, "browser", StateConnected)
	awaitTool(t, aggregator, "browser_wait", true)
	initialAcquireCount := computer.acquires.Load()
	initialInitializeCount := initializes.Load()
	time.Sleep(100 * time.Millisecond)
	if computer.acquires.Load() != initialAcquireCount || initializes.Load() != initialInitializeCount {
		t.Fatal("managed health maintenance acquired or reinitialized the computer")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := manager.SuspendComputers(ctx); err != nil {
		t.Fatal(err)
	}
	if statusOf(t, manager, "browser").State != StateSuspended {
		t.Fatal("managed server was not suspended")
	}
	if deletes.Load() != 1 {
		t.Fatalf("suspend sent %d session DELETE requests, want 1", deletes.Load())
	}
	awaitTool(t, aggregator, "browser_wait", true)
	time.Sleep(100 * time.Millisecond)
	if computer.acquires.Load() != initialAcquireCount || initializes.Load() != initialInitializeCount {
		t.Fatal("suspended server performed background maintenance")
	}

	results := make(chan *mcp.CallToolResult, 2)
	for range 2 {
		go func() {
			result, _ := manager.makeProxyHandler("browser", "wait")(context.Background(), mcp.CallToolRequest{})
			results <- result
		}()
	}
	for range 2 {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("managed call did not reach upstream")
		}
	}
	if got := computer.active.Load(); got != 2 {
		t.Fatalf("calls did not retain active references: %d", got)
	}
	if got := initializes.Load(); got != initialInitializeCount+1 {
		t.Fatalf("concurrent wake initialized %d times", got-initialInitializeCount)
	}
	close(unblock)
	for range 2 {
		result := <-results
		if result == nil || result.IsError {
			t.Fatalf("managed call failed: %+v", result)
		}
	}
	if got := computer.active.Load(); got != 0 {
		t.Fatalf("active references leaked: %d", got)
	}
	if got := computer.acquires.Load(); got != initialAcquireCount+3 {
		t.Fatalf("expected one acquire per real call and one for the shared handshake, got %d", got-initialAcquireCount)
	}
}

func TestManagedHTTP_PrepareSurvivesFirstCallerCancellation(t *testing.T) {
	upstream := server.NewMCPServer("managed-helper", "1.0.0", server.WithToolCapabilities(true))
	protocol := server.NewStreamableHTTPServer(upstream)
	var initializes atomic.Int32
	var blockInitialize atomic.Bool
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read request: %v", err)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			if bytes.Contains(body, []byte(`"method":"initialize"`)) {
				initializes.Add(1)
				if blockInitialize.Load() {
					select {
					case entered <- struct{}{}:
					default:
					}
					<-release
				}
			}
		}
		protocol.ServeHTTP(w, r)
	}))
	defer httpServer.Close()

	manager := NewManager()
	computer := &recordingComputer{}
	if err := manager.BindComputer("browser", computer); err != nil {
		t.Fatal(err)
	}
	manager.Start(context.Background(), map[string]config.MCPServerCfg{
		"browser": {
			Transport: "streamable-http", URL: httpServer.URL,
			Modes: config.MCPModes{config.ExecModeDocker},
		},
	}, config.ExecModeDocker)
	defer manager.Close()
	awaitState(t, manager, "browser", StateConnected)
	if err := manager.SuspendComputers(context.Background()); err != nil {
		t.Fatal(err)
	}

	initial := initializes.Load()
	blockInitialize.Store(true)
	s := manager.supervisorFor("browser")
	firstCtx, cancelFirst := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { first <- s.prepareConnection(firstCtx) }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("shared initialization did not start")
	}
	cancelFirst()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("first caller error = %v, want cancellation", err)
	}

	second := make(chan error, 1)
	go func() { second <- s.prepareConnection(context.Background()) }()
	close(release)
	if err := <-second; err != nil {
		t.Fatalf("second caller did not share initialization: %v", err)
	}
	if got := initializes.Load() - initial; got != 1 {
		t.Fatalf("caller cancellation caused %d initialization attempts, want 1", got)
	}
	if statusOf(t, manager, "browser").State != StateConnected {
		t.Fatal("shared initialization did not publish the connection")
	}
}

func TestManagedHTTP_RestartedGatewayDoesNotReplay(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reject func(http.ResponseWriter)
	}{
		{"playwright 400", func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","error":{"code":-32000,"message":"Bad Request: Server not initialized"},"id":null}`)
		}},
		{"spec 404", func(w http.ResponseWriter) { w.WriteHeader(http.StatusNotFound) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := server.NewMCPServer("restarting-helper", "1.0.0", server.WithToolCapabilities(true))
			var executions atomic.Int32
			upstream.AddTool(mcp.NewTool("work"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				executions.Add(1)
				return mcp.NewToolResultText("done"), nil
			})
			protocol := server.NewStreamableHTTPServer(upstream)
			var initializes atomic.Int32
			var mu sync.Mutex
			var current, stale string
			httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				session := r.Header.Get("Mcp-Session-Id")
				mu.Lock()
				rejected := session != "" && session == stale
				if session != "" && !rejected {
					current = session
				}
				mu.Unlock()
				if rejected {
					tc.reject(w)
					return
				}
				if r.Method == http.MethodPost {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Errorf("read request: %v", err)
						return
					}
					r.Body = io.NopCloser(bytes.NewReader(body))
					if bytes.Contains(body, []byte(`"method":"initialize"`)) {
						initializes.Add(1)
					}
				}
				protocol.ServeHTTP(w, r)
			}))
			defer httpServer.Close()

			manager := NewManager()
			aggregator := server.NewMCPServer("agentcomputer-test", "1.0.0", server.WithToolCapabilities(true))
			manager.RegisterToolsToServer(aggregator)
			if err := manager.BindComputer("browser", &recordingComputer{}); err != nil {
				t.Fatal(err)
			}
			cfg := config.MCPServerCfg{
				Transport: "streamable-http", URL: httpServer.URL, Modes: config.MCPModes{config.ExecModeDocker},
			}
			manager.Start(context.Background(), map[string]config.MCPServerCfg{"browser": cfg}, config.ExecModeDocker)
			defer manager.Close()
			awaitState(t, manager, "browser", StateConnected)
			awaitTool(t, aggregator, "browser_work", true)

			mu.Lock()
			if current == "" {
				mu.Unlock()
				t.Fatal("upstream issued no session")
			}
			stale = current
			mu.Unlock()
			before := initializes.Load()

			failed, err := manager.makeProxyHandler("browser", "work")(context.Background(), mcp.CallToolRequest{})
			if err != nil || failed == nil || !failed.IsError {
				t.Fatalf("lost-session call was not reported as failed: result=%+v err=%v", failed, err)
			}
			awaitState(t, manager, "browser", StateDisconnected)
			if got := initializes.Load() - before; got != 0 {
				t.Fatalf("lost session initiated background recovery (%d sessions)", got)
			}
			if got := executions.Load(); got != 0 {
				t.Fatalf("sent tool calls were replayed (%d executions)", got)
			}
			awaitTool(t, aggregator, "browser_work", true)
			result, err := manager.makeProxyHandler("browser", "work")(context.Background(), mcp.CallToolRequest{})
			if err != nil || result == nil || result.IsError || executions.Load() != 1 || initializes.Load() != before+1 {
				t.Fatalf("next real call did not prepare exactly one fresh session: result=%+v err=%v", result, err)
			}
		})
	}
}

func TestManagedHTTP_PreparedClientWithdrawnBeforeSend(t *testing.T) {
	for _, cancelBeforePublish := range []bool{false, true} {
		name := "republish"
		if cancelBeforePublish {
			name = "cancel"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			upstream := server.NewMCPServer("preparing-helper", "1.0.0", server.WithToolCapabilities(true))
			var executions atomic.Int32
			upstream.AddTool(mcp.NewTool("work"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				executions.Add(1)
				return mcp.NewToolResultText("done"), nil
			})
			httpServer := httptest.NewServer(server.NewStreamableHTTPServer(upstream))
			defer httpServer.Close()
			manager := NewManager()
			defer manager.Close()
			if err := manager.BindComputer("browser", &recordingComputer{}); err != nil {
				t.Fatal(err)
			}
			if err := manager.connect(ctx, "browser", config.MCPServerCfg{
				Transport: "streamable-http", URL: httpServer.URL,
			}); err != nil {
				t.Fatal(err)
			}
			s := &supervisor{name: "browser", m: manager, ctx: ctx, prepare: make(chan prepareRequest)}
			manager.mu.Lock()
			manager.supervisors["browser"] = s
			wrapper := manager.clients["browser"]
			manager.mu.Unlock()
			defer func() {
				manager.mu.Lock()
				manager.clients["browser"] = wrapper
				manager.mu.Unlock()
			}()
			callCtx, cancelCall := context.WithCancel(ctx)
			defer cancelCall()
			results := make(chan *mcp.CallToolResult, 1)
			go func() {
				result, _ := manager.makeProxyHandler("browser", "work")(callCtx, mcp.CallToolRequest{})
				results <- result
			}()
			var request prepareRequest
			select {
			case request = <-s.prepare:
			case <-ctx.Done():
				t.Fatal("initial preparation did not arrive")
			}
			manager.mu.Lock()
			delete(manager.clients, "browser")
			manager.mu.Unlock()
			request.done <- nil
			select {
			case request = <-s.prepare:
			case result := <-results:
				t.Fatalf("call returned before re-preparation: %+v", result)
			case <-ctx.Done():
				t.Fatal("withdrawn client did not trigger re-preparation")
			}
			if got := executions.Load(); got != 0 {
				t.Fatalf("tool ran %d times before publication", got)
			}
			if cancelBeforePublish {
				cancelCall()
				request.done <- context.Canceled
			} else {
				manager.mu.Lock()
				manager.clients["browser"] = wrapper
				manager.mu.Unlock()
				request.done <- nil
			}
			select {
			case result := <-results:
				if result == nil || result.IsError != cancelBeforePublish {
					t.Fatalf("unexpected call outcome: %+v", result)
				}
			case <-ctx.Done():
				t.Fatal("call did not finish after preparation or cancellation")
			}
			wantExecutions := int32(1)
			if cancelBeforePublish {
				wantExecutions = 0
			}
			if got := executions.Load(); got != wantExecutions {
				t.Fatalf("tool ran %d times, want %d", got, wantExecutions)
			}
		})
	}
}

func TestConnectWaitsForStartingComputerGateway(t *testing.T) {
	previousMin, previousMax := computerReadyPollMin, computerReadyPollMax
	computerReadyPollMin, computerReadyPollMax = 5*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { computerReadyPollMin, computerReadyPollMax = previousMin, previousMax })

	upstream := server.NewMCPServer("starting-helper", "1.0.0", server.WithToolCapabilities(true))
	protocol := server.NewStreamableHTTPServer(upstream)
	gateway := func(status int, notReady int32) (*httptest.Server, *atomic.Int32) {
		var initializes atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read request: %v", err)
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
				if bytes.Contains(body, []byte(`"method":"initialize"`)) && initializes.Add(1) <= notReady {
					w.WriteHeader(status)
					return
				}
			}
			protocol.ServeHTTP(w, r)
		}))
		t.Cleanup(srv.Close)
		return srv, &initializes
	}

	for _, tc := range []struct {
		name      string
		status    int
		managed   bool
		wantErr   bool
		wantTries int32
	}{
		{"managed gateway still starting", http.StatusBadGateway, true, false, 4},
		{"managed gateway rejects token", http.StatusUnauthorized, true, true, 1},
		{"external server is not retried", http.StatusBadGateway, false, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, initializes := gateway(tc.status, 3)
			manager := NewManager()
			defer manager.Close()
			if tc.managed {
				if err := manager.BindComputer("browser", &recordingComputer{}); err != nil {
					t.Fatal(err)
				}
			}
			err := manager.connect(context.Background(), "browser", config.MCPServerCfg{
				Transport: "streamable-http", URL: srv.URL, InitTimeout: "2s",
			})
			if (err != nil) != tc.wantErr {
				t.Fatalf("connect error = %v, wantErr %v", err, tc.wantErr)
			}
			if got := initializes.Load(); got != tc.wantTries {
				t.Fatalf("initialize attempts = %d, want %d", got, tc.wantTries)
			}
		})
	}
}

func TestConnectCannotPublishAfterManagerClose(t *testing.T) {
	upstream := server.NewMCPServer("late-helper", "1.0.0", server.WithToolCapabilities(true))
	protocol := server.NewStreamableHTTPServer(upstream)
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read request: %v", err)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			if bytes.Contains(body, []byte(`"method":"initialize"`)) {
				once.Do(func() { close(entered) })
				<-release
			}
		}
		protocol.ServeHTTP(w, r)
	}))
	defer httpServer.Close()

	manager := NewManager()
	connected := make(chan error, 1)
	go func() {
		connected <- manager.connect(context.Background(), "browser", config.MCPServerCfg{
			Transport: "streamable-http", URL: httpServer.URL, InitTimeout: "2s",
		})
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("connection did not reach initialization")
	}
	manager.Close()
	close(release)
	if err := <-connected; !errors.Is(err, errManagerClosed) {
		t.Fatalf("late connection error = %v, want manager closed", err)
	}
	if len(manager.GetConnectedServers()) != 0 {
		t.Fatal("late connection was published after manager close")
	}
}

func writeTokenFile(t *testing.T, token string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(token), mode); err != nil {
		t.Fatal(err)
	}
	return path
}
