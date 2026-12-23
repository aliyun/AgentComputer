package mcpclient

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync/atomic"

	"agentcomputer/internal/config"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
)

var errHTTPTransportStopped = errors.New("MCP HTTP transport is stopped")

type httpDeleteResult struct{ err error }

type authenticatedTransport struct {
	base         *http.Transport
	origin       *url.URL
	bearer       string
	stopped      atomic.Bool
	deleteResult atomic.Pointer[httpDeleteResult]
}

func (t *authenticatedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.stopped.Load() {
		return nil, errHTTPTransportStopped
	}
	if !strings.EqualFold(req.URL.Scheme, t.origin.Scheme) || !strings.EqualFold(req.URL.Host, t.origin.Host) {
		return nil, fmt.Errorf("refusing MCP request outside configured origin")
	}
	clone := req.Clone(req.Context())
	clone.Header = req.Header.Clone()
	if t.bearer != "" {
		clone.Header.Set("Authorization", "Bearer "+t.bearer)
	}
	res, err := t.base.RoundTrip(clone)
	if req.Method == http.MethodDelete {
		// mcp-go's Close logs transport failures, ignores HTTP status, and
		// returns nil. Record whether its session DELETE was acknowledged.
		result := &httpDeleteResult{}
		switch {
		case err != nil:
			result.err = errors.New("MCP HTTP session DELETE did not receive a response")
		case res.StatusCode == http.StatusNotFound:
			// The upstream no longer recognizes the session.
		case res.StatusCode == http.StatusAccepted || res.StatusCode < 200 || res.StatusCode >= 300:
			result.err = fmt.Errorf("MCP HTTP session DELETE was not confirmed (status %d)", res.StatusCode)
		}
		t.deleteResult.Store(result)
	}
	return res, err
}

func (t *authenticatedTransport) stop() {
	t.stopped.Store(true)
	t.base.CloseIdleConnections()
}

func newConfiguredClient(ctx context.Context, cfg config.MCPServerCfg) (*client.Client, *exec.Cmd, *authenticatedTransport, error) {
	switch cfg.Transport {
	case "stdio":
		keys := make([]string, 0, len(cfg.Env))
		for key := range cfg.Env {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		env := make([]string, 0, len(keys))
		for _, key := range keys {
			env = append(env, fmt.Sprintf("%s=%s", key, cfg.Env[key]))
		}
		c, cmd, err := newStdioClient(cfg.Command, env, cfg.Args)
		return c, cmd, nil, err
	case "streamable-http":
		c, controlled, err := newStreamableHTTPClient(cfg)
		if err != nil {
			return nil, nil, nil, err
		}
		if err := c.Start(ctx); err != nil {
			controlled.stop()
			return nil, nil, nil, err
		}
		return c, nil, controlled, nil
	default:
		return nil, nil, nil, fmt.Errorf("unsupported transport %q", cfg.Transport)
	}
}

func newStreamableHTTPClient(cfg config.MCPServerCfg) (*client.Client, *authenticatedTransport, error) {
	endpoint, err := url.Parse(cfg.URL)
	if err != nil {
		return nil, nil, fmt.Errorf("parse URL: %w", err)
	}

	bearer := ""
	if cfg.BearerTokenFile != "" {
		bearer, err = readBearerToken(cfg.BearerTokenFile)
		if err != nil {
			return nil, nil, err
		}
	}

	base := http.DefaultTransport.(*http.Transport).Clone()
	if isLoopbackEndpoint(endpoint) {
		base.Proxy = nil
	}
	controlled := &authenticatedTransport{base: base, origin: endpoint, bearer: bearer}
	httpClient := &http.Client{
		Transport: controlled,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	c, err := client.NewStreamableHttpClient(cfg.URL, transport.WithHTTPBasicClient(httpClient))
	if err != nil {
		controlled.stop()
		return nil, nil, err
	}
	return c, controlled, nil
}

func readBearerToken(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("read bearer token file: %w", err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return "", fmt.Errorf("stat bearer token file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("bearer token file is not a regular file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("bearer token file permissions must not allow group or other access")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read bearer token file: %w", err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("bearer token file is empty")
	}
	if strings.ContainsAny(token, "\r\n") {
		return "", fmt.Errorf("bearer token file contains an invalid line break")
	}
	return token, nil
}

func isLoopbackEndpoint(endpoint *url.URL) bool {
	host := strings.TrimSuffix(endpoint.Hostname(), ".")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func closeMCPClient(name string, c *client.Client, cmd *exec.Cmd, httpTransport *authenticatedTransport, reap ...bool) error {
	if httpTransport == nil {
		_, err := shutdownStdioClient(name, c, cmd, len(reap) != 0 && reap[0])
		return err
	}
	defer httpTransport.stop()
	if c == nil {
		return nil
	}
	hadSession := c.GetSessionId() != ""
	closeErr := c.Close()
	if closeErr == nil && hadSession {
		if result := httpTransport.deleteResult.Load(); result != nil {
			closeErr = result.err
		} else {
			closeErr = errors.New("MCP HTTP session DELETE was not observed")
		}
	}
	if closeErr != nil {
		log.Printf("[mcpclient] error closing %q: %v", name, closeErr)
	}
	return closeErr
}
