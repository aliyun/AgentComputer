package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"agentcomputer/internal/execopts"
	"agentcomputer/internal/executor"
)

type errShellRunner struct{}

func (errShellRunner) RunWithOptions(ctx context.Context, command string, timeout time.Duration, options execopts.Options) (*executor.ExecResult, error) {
	return nil, errors.New("shell boom")
}

type errCodeRunner struct{}

func (errCodeRunner) RunWithOptions(ctx context.Context, language, code string, timeout time.Duration, options execopts.Options) (*executor.ExecResult, error) {
	return nil, errors.New("code boom")
}

func TestShellHandler_RunError(t *testing.T) {
	h := makeShellHandler(errShellRunner{})
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, "/exec/shell", strings.NewReader(`{"command":"echo hi"}`)))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "shell boom") {
		t.Errorf("expected error body, got %s", rec.Body.String())
	}
}

func TestCodeHandler_RunError(t *testing.T) {
	h := makeCodeHandler(errCodeRunner{})
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, "/exec/code", strings.NewReader(`{"language":"python","code":"print(1)"}`)))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "code boom") {
		t.Errorf("expected error body, got %s", rec.Body.String())
	}
}
