package admin

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"agentcomputer/internal/audit"
	"agentcomputer/internal/config"
	"agentcomputer/internal/docker"

	"github.com/felixge/httpsnoop"
	"github.com/go-chi/chi/v5"
)

type desktopRunner interface {
	WakeComputer(context.Context, string) error
	PinComputer(string) (func(), error)
}

func sameDesktopOrigin(r *http.Request) bool {
	origin, err := url.Parse(r.Header.Get("Origin"))
	return err == nil && (origin.Scheme == "http" || origin.Scheme == "https") &&
		origin.Host == r.Host && origin.User == nil && origin.Path == "" && origin.RawQuery == "" && origin.Fragment == ""
}

func (h *AdminHandler) desktopComputer(w http.ResponseWriter, r *http.Request) (desktopRunner, config.DockerExecConfig, string) {
	id := chi.URLParam(r, "id")
	audit.Update(r.Context(), func(e *audit.Event) { e.Resource["container_id"] = id })
	cfg, computer := h.currentComputer()
	runner, ok := computer.(desktopRunner)
	if !cfg.IsDockerMode() || !ok {
		writeError(w, http.StatusServiceUnavailable, "computer desktop is only available in docker mode")
		return nil, config.DockerExecConfig{}, ""
	}
	containers, err := computer.ListContainers(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "cannot read computer state")
		return nil, config.DockerExecConfig{}, ""
	}
	for _, c := range containers {
		if c.ID == id {
			return runner, cfg.DockerExecution, c.Status
		}
	}
	writeError(w, http.StatusNotFound, "computer not found")
	return nil, config.DockerExecConfig{}, ""
}

func (h *AdminHandler) HandleWakeComputer(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Origin") != "" && !sameDesktopOrigin(r) {
		writeError(w, http.StatusForbidden, "foreign origin")
		return
	}
	done := h.busy.Begin()
	defer done()
	runner, _, state := h.desktopComputer(w, r)
	if runner == nil {
		return
	}
	if state != "running" && state != "frozen" && state != "exited" {
		writeError(w, http.StatusConflict, "computer is not available to wake")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
	defer cancel()
	if err := runner.WakeComputer(ctx, chi.URLParam(r, "id")); err != nil {
		writeError(w, http.StatusConflict, "computer could not be woken")
		return
	}
	audit.Outcome(r.Context(), audit.Success, "")
	w.WriteHeader(http.StatusNoContent)
}

func desktopTarget(cfg config.DockerExecConfig) (*url.URL, string, *http.Transport, error) {
	ports, err := docker.ParsePortMappings(cfg.Ports)
	if err != nil {
		return nil, "", nil, err
	}
	var target *url.URL
	for _, port := range ports {
		if port.ContainerPort == 6080 {
			host := port.HostIP
			if host == "0.0.0.0" {
				host = "127.0.0.1"
			}
			target = &url.URL{Scheme: "https", Host: net.JoinHostPort(host, strconv.Itoa(int(port.HostPort))), Path: "/websockify"}
			break
		}
	}
	if target == nil {
		return nil, "", nil, fmt.Errorf("computer noVNC port is not published")
	}
	password, err := os.ReadFile(filepath.Join(cfg.StateDir, "novnc-password"))
	if err != nil {
		return nil, "", nil, err
	}
	roots, err := x509.SystemCertPool()
	if err != nil {
		return nil, "", nil, err
	}
	ca, err := os.ReadFile(filepath.Join(cfg.StateDir, "ca.crt"))
	if err == nil {
		if !roots.AppendCertsFromPEM(ca) {
			return nil, "", nil, fmt.Errorf("invalid computer CA certificate")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, "", nil, err
	}
	var serverName string
	for _, san := range strings.Split(cfg.Env["TLS_SAN"], ",") {
		if name, ok := strings.CutPrefix(strings.TrimSpace(san), "DNS:"); ok {
			serverName = name
			break
		}
	}
	transport := &http.Transport{
		TLSClientConfig:       &tls.Config{RootCAs: roots, ServerName: serverName, MinVersion: tls.VersionTLS12},
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
	}
	return target, string(password), transport, nil
}

func (h *AdminHandler) HandleDesktop(w http.ResponseWriter, r *http.Request) {
	if !sameDesktopOrigin(r) {
		writeError(w, http.StatusForbidden, "foreign or missing origin")
		return
	}
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		writeError(w, http.StatusBadRequest, "websocket upgrade required")
		return
	}
	done := h.busy.Begin()
	defer done()
	runner, cfg, state := h.desktopComputer(w, r)
	if runner == nil {
		return
	}
	if state != "running" {
		writeError(w, http.StatusConflict, "computer is not running; wake it first")
		return
	}
	release, err := runner.PinComputer(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, http.StatusConflict, "computer is no longer running")
		return
	}
	defer release()
	target, password, transport, err := desktopTarget(cfg)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "computer desktop gateway is unavailable")
		return
	}
	defer transport.CloseIdleConnections()
	user := cfg.Env["NOVNC_USER"]
	if user == "" {
		user = "agentcomputer"
	}
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL = target
			pr.Out.Host = target.Host
			// Never forward admin cookies or caller-selected credentials to the computer.
			pr.Out.Header = make(http.Header)
			for _, key := range []string{"Sec-WebSocket-Key", "Sec-WebSocket-Version", "Sec-WebSocket-Protocol", "Sec-WebSocket-Extensions"} {
				pr.Out.Header[http.CanonicalHeaderKey(key)] = pr.In.Header.Values(key)
			}
			pr.Out.Header.Set("Connection", "Upgrade")
			pr.Out.Header.Set("Upgrade", "websocket")
			pr.Out.Header.Set("Origin", "https://"+target.Host)
			pr.Out.SetBasicAuth(user, password)
		},
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode != http.StatusSwitchingProtocols {
				return fmt.Errorf("desktop gateway refused websocket upgrade")
			}
			resp.Header.Del("Set-Cookie")
			resp.Header.Del("WWW-Authenticate")
			audit.Outcome(r.Context(), audit.Success, "")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, _ error) {
			writeError(w, http.StatusBadGateway, "computer desktop connection failed")
		},
	}
	var stopClose func() bool
	defer func() {
		if stopClose != nil {
			stopClose()
		}
	}()
	wrapped := httpsnoop.Wrap(w, httpsnoop.Hooks{
		Hijack: func(next httpsnoop.HijackFunc) httpsnoop.HijackFunc {
			return func() (net.Conn, *bufio.ReadWriter, error) {
				conn, rw, err := next()
				if err == nil {
					// Cancellation must also unblock writes to a client that stopped reading.
					stopClose = context.AfterFunc(r.Context(), func() { _ = conn.Close() })
				}
				return conn, rw, err
			}
		},
	})
	proxy.ServeHTTP(wrapped, r)
}
