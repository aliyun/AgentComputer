package client

import (
	"context"
	"net/http"
	"time"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/execopts"
)

// Shell runs a shell command on the server. It is never retried: a command that
// may have already run must not be replayed, even when the connection dropped
// before the response arrived.
//
// A non-zero ExitCode is not an error — the call succeeded, the command failed.
// Only a transport or server failure is returned as one.
//
// A request without Cwd or Env is sent as is, with no extra round trip. With
// either, the options are first checked locally against the same contract the
// server enforces, then the server must confirm through /capabilities that it
// honours them: an older server ignores both fields and would run the command
// in its default directory. See CheckExecOptions for the errors, and
// Options.AssumeExecOptions to skip the confirmation.
func (c *Client) Shell(ctx context.Context, req apitypes.ShellRequest) (*apitypes.ExecResponse, error) {
	options, err := prepareExecOptions(execopts.Shell, req.Cwd, req.Env, req.Secrets)
	if err != nil {
		return nil, err
	}
	if err := c.checkExecOptions(ctx, execopts.Shell, options); err != nil {
		return nil, err
	}
	req.Cwd, req.Env = wireOptions(options)
	req.Secrets = options.Secrets

	var out apitypes.ExecResponse
	err = c.doJSON(ctx, request{
		method:     http.MethodPost,
		path:       "/exec/shell",
		body:       req,
		deadline:   execDeadline(req.Timeout, c.timeout),
		noRedirect: true,
	}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// Code runs a source file on the server, with the same semantics as Shell,
// Cwd and Env included; Env additionally cannot set the variables the code
// executor reserves.
func (c *Client) Code(ctx context.Context, req apitypes.CodeRequest) (*apitypes.ExecResponse, error) {
	options, err := prepareExecOptions(execopts.Code, req.Cwd, req.Env, req.Secrets)
	if err != nil {
		return nil, err
	}
	if err := c.checkExecOptions(ctx, execopts.Code, options); err != nil {
		return nil, err
	}
	req.Cwd, req.Env = wireOptions(options)
	req.Secrets = options.Secrets

	var out apitypes.ExecResponse
	err = c.doJSON(ctx, request{
		method:     http.MethodPost,
		path:       "/exec/code",
		body:       req,
		deadline:   execDeadline(req.Timeout, c.timeout),
		noRedirect: true,
	}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// execDeadline keeps the HTTP deadline behind the execution timeout the caller
// asked the server for. Without this, a client-side default shorter than the
// command's own budget would sever the connection while the command was still
// running and report a transport error for something that had not failed.
func execDeadline(timeoutSeconds int, clientDefault time.Duration) time.Duration {
	if timeoutSeconds <= 0 {
		return clientDefault
	}
	want := time.Duration(timeoutSeconds)*time.Second + execDeadlineMargin
	if want > clientDefault {
		return want
	}
	return clientDefault
}

// Languages lists the languages the server can run, along with its execution
// mode. The mode is what tells a caller whether a long script has to be staged
// as a file before it can be run.
func (c *Client) Languages(ctx context.Context) (*apitypes.LanguagesResponse, error) {
	var out apitypes.LanguagesResponse
	err := c.doJSON(ctx, request{
		method: http.MethodGet,
		path:   "/languages",
		retry:  true,
	}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// Health probes the server. The endpoint sits outside the auth group, so this
// reports reachability without saying anything about whether the token is valid.
func (c *Client) Health(ctx context.Context) error {
	return c.doJSON(ctx, request{
		method:    http.MethodGet,
		path:      "/health",
		retry:     true,
		anonymous: true,
	}, nil)
}
