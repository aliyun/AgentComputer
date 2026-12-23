package executor

import (
	"context"
	"errors"

	"agentcomputer/internal/execopts"
	"agentcomputer/internal/secrets"
)

// SecretsResolver is injected at startup, before the executors are shared.
type SecretsResolver interface {
	Resolve(context.Context, execopts.Options, execopts.Kind) (execopts.Options, error)
}

func (e *ShellExecutor) SetSecretsResolver(resolver SecretsResolver) { e.secretsResolver = resolver }
func (e *CodeExecutor) SetSecretsResolver(resolver SecretsResolver)  { e.secretsResolver = resolver }
func (e *ShellExecutor) HasSecretsResolver() bool                    { return e.secretsResolver != nil }
func (e *CodeExecutor) HasSecretsResolver() bool                     { return e.secretsResolver != nil }

func resolveOptions(ctx context.Context, resolver SecretsResolver, options execopts.Options, kind execopts.Kind) (execopts.Options, error) {
	checked, err := execopts.ValidateAndClone(options, kind)
	if err != nil {
		return execopts.Options{}, err
	}
	if len(checked.Secrets) == 0 {
		return checked, nil
	}
	if resolver == nil {
		return execopts.Options{}, &secrets.Error{Status: 503, Type: "secrets_unavailable", Message: "secrets are unavailable"}
	}
	resolved, err := resolver.Resolve(ctx, checked, kind)
	if err != nil {
		var safe *secrets.Error
		var invalid *execopts.InvalidArgumentError
		if errors.As(err, &safe) {
			return execopts.Options{}, safe
		}
		if errors.As(err, &invalid) {
			return execopts.Options{}, invalid
		}
		return execopts.Options{}, &secrets.Error{Status: 503, Type: "secrets_unavailable", Message: "secrets are unavailable"}
	}
	resolved.Secrets = nil
	resolved.SecretSensitive = true
	return execopts.ValidateAndClone(resolved, kind)
}
