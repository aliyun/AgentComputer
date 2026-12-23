package executor

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/execopts"
	"agentcomputer/internal/secrets"
	"agentcomputer/internal/storage"
)

type resolverFunc func(context.Context, execopts.Options, execopts.Kind) (execopts.Options, error)

func (f resolverFunc) Resolve(ctx context.Context, o execopts.Options, k execopts.Kind) (execopts.Options, error) {
	return f(ctx, o, k)
}

func TestSecretsResolveBeforeBackendAndClearReferences(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	runner := &mockRunner{bashStdout: "TEST_ONLY_INJECTED", codeStdout: "TEST_ONLY_INJECTED"}
	shell, err := NewShellExecutor(cfg, runner, nil)
	if err != nil {
		t.Fatal(err)
	}
	code, err := NewCodeExecutor(cfg, runner, nil)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	resolver := resolverFunc(func(ctx context.Context, o execopts.Options, k execopts.Kind) (execopts.Options, error) {
		calls++
		if runner.lastImage != "" || o.Secrets["KEY"] != "api-key" {
			t.Fatal("backend ran before resolution")
		}
		o.Env["KEY"] = "TEST_ONLY_INJECTED"
		// Even an alternative resolver that retains refs cannot leak them downstream.
		return o, nil
	})
	shell.SetSecretsResolver(resolver)
	code.SetSecretsResolver(resolver)
	for _, run := range []func() (*ExecResult, error){
		func() (*ExecResult, error) {
			return shell.RunWithOptions(context.Background(), "true", time.Second, execopts.Options{Env: map[string]string{"REGION": "literal"}, Secrets: map[string]string{"KEY": "api-key"}})
		},
		func() (*ExecResult, error) {
			return code.RunWithOptions(context.Background(), "python", "pass", time.Second, execopts.Options{Env: map[string]string{"REGION": "literal"}, Secrets: map[string]string{"KEY": "api-key"}})
		},
	} {
		runner.lastImage = ""
		result, err := run()
		if err != nil || result.Stdout != "TEST_ONLY_INJECTED" {
			t.Fatal("output was changed or resolution failed")
		}
		if len(runner.lastOptions.Secrets) != 0 || !runner.lastOptions.SecretSensitive || runner.lastOptions.Env["KEY"] != "TEST_ONLY_INJECTED" {
			t.Fatal("invalid backend options")
		}
	}
	if calls != 2 {
		t.Fatal("unexpected resolution count")
	}
}

func TestSecretsFailureHasNoExecutionSideEffects(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	shell, _ := NewShellExecutor(cfg, nil, nil)
	code, _ := NewCodeExecutor(cfg, nil, nil)
	marker := filepath.Join(t.TempDir(), "must-not-exist")
	resolverCalls := 0
	resolver := resolverFunc(func(context.Context, execopts.Options, execopts.Kind) (execopts.Options, error) {
		resolverCalls++
		return execopts.Options{}, &secrets.Error{Status: 404, Type: "secret_not_found", Message: "referenced secret was not found"}
	})
	shell.SetSecretsResolver(resolver)
	code.SetSecretsResolver(resolver)
	staged := false
	code.localLangMap["probe"] = LocalLanguageSpec{Name: "probe", Command: "bash", PrepareCommand: func(string) ([]string, []string, func(), error) {
		staged = true
		return nil, nil, nil, errors.New("must not stage")
	}}
	options := execopts.Options{Secrets: map[string]string{"KEY": "missing"}}
	if _, err := shell.RunWithOptions(context.Background(), "touch "+shellQuote(marker), time.Second, options); err == nil {
		t.Fatal("missing reference executed")
	}
	if _, err := code.RunWithOptions(context.Background(), "probe", "source", time.Second, options); err == nil {
		t.Fatal("missing reference staged")
	}
	if staged {
		t.Fatal("source staging before resolution")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("user process started")
	}
	options.Env = map[string]string{"KEY": "ordinary"}
	before := resolverCalls
	if _, err := shell.RunWithOptions(context.Background(), "true", time.Second, options); err == nil {
		t.Fatal("conflict accepted")
	}
	if resolverCalls != before {
		t.Fatal("shape validation touched service")
	}
	shell.SetSecretsResolver(nil)
	if _, err := shell.RunWithOptions(context.Background(), "true", time.Second, execopts.Options{Secrets: map[string]string{"KEY": "api-key"}}); err == nil {
		t.Fatal("unwired resolver allowed references")
	}
	if result, err := shell.Run(context.Background(), "true", time.Second); err != nil || result.ExitCode != 0 {
		t.Fatal("old empty-options path changed")
	}
}

func TestResolvedEnvLimitsAndSafeResolverErrors(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	runner := &mockRunner{}
	shell, _ := NewShellExecutor(cfg, runner, nil)
	shell.SetSecretsResolver(resolverFunc(func(ctx context.Context, o execopts.Options, k execopts.Kind) (execopts.Options, error) {
		o.Env = map[string]string{"KEY": strings.Repeat("x", 8193)}
		return o, nil
	}))
	if _, err := shell.RunWithOptions(context.Background(), "true", time.Second, execopts.Options{Secrets: map[string]string{"KEY": "api-key"}}); err == nil || runner.lastImage != "" {
		t.Fatal("oversized resolved value started backend")
	}
	shell.SetSecretsResolver(resolverFunc(func(context.Context, execopts.Options, execopts.Kind) (execopts.Options, error) {
		return execopts.Options{}, errors.New("TEST_ONLY_PRIVATE_CHAIN")
	}))
	_, err := shell.RunWithOptions(context.Background(), "true", time.Second, execopts.Options{Secrets: map[string]string{"KEY": "api-key"}})
	if err == nil || strings.Contains(err.Error(), "PRIVATE_CHAIN") {
		t.Fatal("unsafe resolver error exposed")
	}
}

func TestLocalSecretOutputIsNotRedactedOrInherited(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	shell, _ := NewShellExecutor(cfg, nil, nil)
	const key = "AGC_TEST_ONLY_SECRETS_ENV"
	shell.SetSecretsResolver(resolverFunc(func(ctx context.Context, o execopts.Options, k execopts.Kind) (execopts.Options, error) {
		o.Env = map[string]string{key: "TEST_ONLY_LITERAL_$()_value"}
		return o, nil
	}))
	result, err := shell.RunWithOptions(context.Background(), `printf '%s' "$AGC_TEST_ONLY_SECRETS_ENV"; printf '%s' "$AGC_TEST_ONLY_SECRETS_ENV" >&2`, time.Second, execopts.Options{Secrets: map[string]string{key: "api-key"}})
	if err != nil || result.Stdout != "TEST_ONLY_LITERAL_$()_value" || result.Stderr != result.Stdout {
		t.Fatal("caller output was modified")
	}
	result, err = shell.Run(context.Background(), `printf '%s' "${AGC_TEST_ONLY_SECRETS_ENV-unset}"`, time.Second)
	if err != nil || result.Stdout != "unset" || os.Getenv(key) != "" {
		t.Fatal("request environment leaked")
	}
}

func TestLocalResolvedSecretMutationBeforeProcessStart(t *testing.T) {
	testResolvedSecretMutationBeforeStart(t, func(t *testing.T, _ string) (*ShellExecutor, *CodeExecutor) {
		cfg := config.DefaultConfig()
		shell, err := NewShellExecutor(cfg, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		code, err := NewCodeExecutor(cfg, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return shell, code
	})
}

func testResolvedSecretMutationBeforeStart(t *testing.T, executors func(*testing.T, string) (*ShellExecutor, *CodeExecutor)) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("requires python3 for actual HMAC execution")
	}
	for _, kind := range []string{"shell", "code"} {
		for _, mutation := range []string{"rotate", "delete"} {
			t.Run(kind+"/"+mutation, func(t *testing.T) {
				root, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{"data", "keys", "workspace"} {
					if err := os.Mkdir(filepath.Join(root, name), 0700); err != nil {
						t.Fatal(err)
					}
				}
				database, key := filepath.Join(root, "data", "store.db"), filepath.Join(root, "keys", "master.key")
				if err := secrets.Initialize(database, key, false); err != nil {
					t.Fatal(err)
				}
				db, err := storage.Open(database)
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				service, err := secrets.New(db, key)
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				const oldValue = "TEST_ONLY_PRESTART_OLD_VALUE"
				info, err := service.Create(ctx, "prestart", oldValue, "")
				if err != nil {
					t.Fatal(err)
				}
				workspace := filepath.Join(root, "workspace")
				shell, code := executors(t, workspace)
				marker := filepath.Join(workspace, "process-started")
				options := execopts.Options{Secrets: map[string]string{"AGC_SECRET": info.Name}, Env: map[string]string{"AGC_MARKER": marker}}
				const source = "import os,hmac,hashlib\nfrom pathlib import Path\nPath(os.environ['AGC_MARKER']).write_text('started')\nprint(hmac.new(os.environ['AGC_SECRET'].encode(),b'prestart-message',hashlib.sha256).hexdigest())\n"
				run := func() (*ExecResult, error) {
					if kind == "shell" {
						return shell.RunWithOptions(ctx, "python3 -c "+shellQuote(source), 30*time.Second, options)
					}
					return code.RunWithOptions(ctx, "python", source, 30*time.Second, options)
				}
				resolved, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
				var once sync.Once
				resolver := resolverFunc(func(ctx context.Context, o execopts.Options, kind execopts.Kind) (execopts.Options, error) {
					o, err := service.Resolve(ctx, o, kind)
					if err != nil {
						return o, err
					}
					close(resolved)
					select {
					case <-release:
						return o, nil
					case <-ctx.Done():
						return execopts.Options{}, ctx.Err()
					}
				})
				shell.SetSecretsResolver(resolver)
				code.SetSecretsResolver(resolver)
				type outcome struct {
					result *ExecResult
					err    error
				}
				result := make(chan outcome, 1)
				go func() {
					defer close(finished)
					r, err := run()
					result <- outcome{r, err}
				}()
				defer func() {
					cancel()
					once.Do(func() { close(release) })
					select {
					case <-finished:
					case <-time.After(20 * time.Second):
						t.Error("actual execution did not finish after cancellation")
					}
				}()
				select {
				case <-resolved:
				case <-time.After(10 * time.Second):
					t.Fatal("real storage resolution did not reach the pre-start barrier")
				}
				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Fatal("process started before resolver returned")
				}
				select {
				case <-finished:
					t.Fatal("execution finished before the pre-start barrier was released")
				default:
				}
				writeCtx, stopWrite := context.WithTimeout(ctx, 2*time.Second)
				const newValue = "TEST_ONLY_PRESTART_NEW_VALUE"
				if mutation == "rotate" {
					value := newValue
					_, err = service.Update(writeCtx, info.Name, &value, nil, info.ETag)
				} else {
					err = service.Delete(writeCtx, info.Name, info.ETag)
				}
				stopWrite()
				if err != nil {
					t.Fatal("mutation was blocked after snapshot resolution")
				}
				once.Do(func() { close(release) })
				first := <-result
				assertDigest := func(r *ExecResult, err error, value string) {
					t.Helper()
					mac := hmac.New(sha256.New, []byte(value))
					mac.Write([]byte("prestart-message"))
					if err != nil || r == nil {
						t.Fatalf("actual HMAC execution failed: missing_result=%t error_type=%T", r == nil, err)
					}
					if r.ExitCode != 0 || strings.TrimSpace(r.Stdout) != hex.EncodeToString(mac.Sum(nil)) {
						t.Fatalf("actual HMAC execution failed: exit_code=%d stdout_bytes=%d stderr_bytes=%d missing_path=%t", r.ExitCode, len(r.Stdout), len(r.Stderr), strings.Contains(r.Stderr, "FileNotFoundError"))
					}
				}
				assertDigest(first.result, first.err, oldValue)
				if data, err := os.ReadFile(marker); err != nil || string(data) != "started" {
					t.Fatal("actual process did not create its start marker")
				}
				if err := os.Remove(marker); err != nil {
					t.Fatal(err)
				}
				shell.SetSecretsResolver(service)
				code.SetSecretsResolver(service)
				next, err := run()
				if mutation == "rotate" {
					assertDigest(next, err, newValue)
				} else {
					var safe *secrets.Error
					if !errors.As(err, &safe) || safe.Type != "secret_not_found" || safe.Status != 404 {
						t.Fatal("future reference was not rejected after deletion")
					}
					if _, err := os.Stat(marker); !os.IsNotExist(err) {
						t.Fatal("failed future resolution started a user process")
					}
				}
			})
		}
	}
}
