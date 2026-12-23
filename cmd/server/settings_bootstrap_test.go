package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/execopts"
	"agentcomputer/internal/executor"
	"agentcomputer/internal/restricted"
	"agentcomputer/internal/runtimeview"
	"agentcomputer/internal/secrets"
	"agentcomputer/internal/settings"
	"agentcomputer/internal/storage"
)

func bootstrapLayout(t *testing.T) (config.InstallationContext, settings.Location) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	layout, err := installationLayout(root)
	if err != nil {
		t.Fatal(err)
	}
	loc := settings.Location{DatabasePath: filepath.Join(layout.StateDir, "private-db", "test.db"), KeyPath: filepath.Join(layout.ConfigDir, "private-keys", "test.key")}
	for _, path := range []string{filepath.Dir(loc.DatabasePath), filepath.Dir(loc.KeyPath), layout.LogDir, layout.WorkspaceDir} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	return layout, loc
}

func writeLegacyFixture(t *testing.T, layout config.InstallationContext, loc settings.Location) (string, []byte, *config.Config) {
	t.Helper()
	cfg, err := factorySettings(layout, loc)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Auth.AdminOrigin = "https://admin.example.test"
	cfg.MCPServers = map[string]config.MCPServerCfg{}
	body, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatal(err)
	}
	fields["mcpServers"] = json.RawMessage(`{"explicitly-disabled":{"transport":"stdio","command":"example-fixture","modes":[]},"all-modes":{"transport":"stdio","command":"example-fixture"}}`)
	body, err = json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := config.Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	if err := storage.CreatePrivateFile(parsed.Auth.TokenPath, []byte("existing-install-auth-token\n")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(layout.ConfigDir, "legacy.json")
	if err := storage.CreatePrivateFile(path, body); err != nil {
		t.Fatal(err)
	}
	return path, body, parsed
}

func readBootstrapFixture(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func secretCiphertext(t *testing.T, db *storage.DB, id string) []byte {
	t.Helper()
	var result []byte
	if err := db.Read(context.Background(), func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT nonce || ciphertext FROM secrets WHERE id=?`, id).Scan(&result)
	}); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestLegacyV2SettingsImportPreservesSecretsAndInstallIdentity(t *testing.T) {
	ctx := context.Background()
	layout, loc := bootstrapLayout(t)
	path, legacyBytes, cfg := writeLegacyFixture(t, layout, loc)
	if err := secrets.Initialize(loc.DatabasePath, loc.KeyPath, false); err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(loc.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	originalID := db.DatabaseID()
	previous, err := secrets.New(db, loc.KeyPath)
	if err != nil {
		t.Fatal(err)
	}
	created, err := previous.Create(ctx, "fixture", "existing-secret-value", "old metadata")
	if err != nil {
		t.Fatal(err)
	}
	originalCiphertext := secretCiphertext(t, db, created.ID)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	key := readBootstrapFixture(t, loc.KeyPath)
	marker := readBootstrapFixture(t, loc.DatabasePath+".initialized")
	token := readBootstrapFixture(t, cfg.Auth.TokenPath)
	if err := migrateLegacySettings(ctx, path, loc, false); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string][]byte{loc.KeyPath: key, loc.DatabasePath + ".initialized": marker, cfg.Auth.TokenPath: token, path: legacyBytes} {
		if got := readBootstrapFixture(t, file); !bytes.Equal(got, want) {
			t.Fatalf("migration changed %s", filepath.Base(file))
		}
	}
	backups, err := filepath.Glob(loc.DatabasePath + ".pre-migration-2-*")
	if err != nil || len(backups) != 1 {
		t.Fatal("missing migration backup", err)
	}
	db, err = storage.Open(loc.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if db.DatabaseID() != originalID || !bytes.Equal(originalCiphertext, secretCiphertext(t, db, created.ID)) {
		t.Fatal("migration changed shared identity or encrypted record")
	}
	migratedSecrets, err := secrets.New(db, loc.KeyPath)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := migratedSecrets.Get(ctx, "fixture"); err != nil || got != created {
		t.Fatal("migration changed Secret metadata or version", err)
	}
	service, err := settings.New(ctx, db, loc)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	owner, err := dockerOwner(path)
	if err != nil || service.ComputerOwner() != owner || service.ComputerOwner() == originalID {
		t.Fatal("migration changed Computer ownership", err)
	}
	if _, err := service.BaselineConfig(ctx); err == nil {
		t.Fatal("import was reported as an activated baseline")
	}
	first, err := service.StartupConfig(ctx)
	if err != nil || !reflect.DeepEqual(first, cfg) {
		t.Fatal("initial snapshot differs from complete legacy settings", err)
	}
	local := first.Clone()
	local.Mode = config.ExecModeLocal
	runtime := &settingsRuntime{secrets: migratedSecrets}
	var spec runtimeview.Spec
	if err := runtime.buildExecutors(local, nil, nil, &spec); err != nil {
		t.Fatal(err)
	}
	const envKey = "AGC_MIGRATED_FIXTURE_SECRET"
	t.Setenv(envKey, "")
	if err := os.Unsetenv(envKey); err != nil {
		t.Fatal(err)
	}
	for name, run := range map[string]func(execopts.Options) (*executor.ExecResult, error){
		"shell": func(options execopts.Options) (*executor.ExecResult, error) {
			return spec.Shell.RunWithOptions(ctx, `printf '%s' "${AGC_MIGRATED_FIXTURE_SECRET-unset}"`, 10*time.Second, options)
		},
		"code": func(options execopts.Options) (*executor.ExecResult, error) {
			return spec.Code.RunWithOptions(ctx, "javascript", `process.stdout.write(process.env.AGC_MIGRATED_FIXTURE_SECRET ?? "unset")`, 10*time.Second, options)
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, referenced := range []bool{false, true, false} {
				options := execopts.Options{WorkingDir: layout.WorkspaceDir}
				want := "unset"
				if referenced {
					options.Secrets = map[string]string{envKey: created.Name}
					want = "existing-secret-value"
				}
				result, err := run(options)
				if err != nil || result == nil || result.ExitCode != 0 || result.Stdout != want {
					t.Fatalf("migrated Secret execution referenced=%t: result=%+v err=%v", referenced, result, err)
				}
				if _, inherited := os.LookupEnv(envKey); inherited {
					t.Fatal("migrated Secret leaked into the server environment")
				}
			}
		})
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := migrateLegacySettings(ctx, path, loc, false); err != nil {
		t.Fatal("completed migration depended on deleted legacy file", err)
	}
	if err := os.Remove(cfg.Auth.TokenPath); err != nil {
		t.Fatal(err)
	}
	if err := migrateLegacySettings(ctx, path, loc, false); err == nil {
		t.Fatal("successful repeat reported with original credential missing")
	}
	if _, err := os.Stat(cfg.Auth.TokenPath); !os.IsNotExist(err) {
		t.Fatal("migration replaced a missing original token")
	}
}

func TestLegacySettingsImportNeedsExplicitPreSecretsAuthorization(t *testing.T) {
	for _, existingV1 := range []bool{false, true} {
		name := "no_database"
		if existingV1 {
			name = "known_v1"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			layout, loc := bootstrapLayout(t)
			path, _, cfg := writeLegacyFixture(t, layout, loc)
			var originalID string
			if existingV1 {
				lock, err := storage.AcquireLock(loc.DatabasePath)
				if err != nil {
					t.Fatal(err)
				}
				defer lock.Close()
				if err := storage.CreatePrivateFile(loc.DatabasePath, nil); err != nil {
					t.Fatal(err)
				}
				db, err := storage.OpenLocked(loc.DatabasePath, lock, true)
				if err != nil {
					t.Fatal(err)
				}
				if err := db.InitializeSchema(ctx, nil); err != nil {
					t.Fatal(err)
				}
				originalID = db.DatabaseID()
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if err := migrateLegacySettings(ctx, path, loc, false); err == nil {
				t.Fatal("older installation migrated without explicit authorization")
			}
			if _, err := os.Stat(loc.KeyPath); !os.IsNotExist(err) {
				t.Fatal("unconfirmed migration created a key")
			}
			if err := migrateLegacySettings(ctx, path, loc, true); err != nil {
				t.Fatal(err)
			}
			db, err := storage.Open(loc.DatabasePath)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := validateInitializationMarker(db); err != nil {
				t.Fatal(err)
			}
			if existingV1 && db.DatabaseID() != originalID {
				t.Fatal("v1 database identity changed")
			}
			service, err := settings.New(ctx, db, loc)
			if err != nil {
				t.Fatal(err)
			}
			defer service.Close()
			first, err := service.StartupConfig(ctx)
			if err != nil || !reflect.DeepEqual(first, cfg) {
				t.Fatal("migration silently replaced legacy settings with defaults", err)
			}
			if token, err := config.ReadToken(cfg.Auth.TokenPath); err != nil || token != "existing-install-auth-token" {
				t.Fatal("migration did not preserve original credential", err)
			}
		})
	}
}

func TestLegacyV1SettingsImportResumesAfterCommitBeforeMarker(t *testing.T) {
	ctx := context.Background()
	layout, loc := bootstrapLayout(t)
	path, _, cfg := writeLegacyFixture(t, layout, loc)
	marker := loc.DatabasePath + ".initialized"
	lock, err := storage.AcquireLock(loc.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := storage.CreatePrivateFile(loc.DatabasePath, nil); err != nil {
		t.Fatal(err)
	}
	db, err := storage.OpenLocked(loc.DatabasePath, lock, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.InitializeSchema(ctx, nil); err != nil {
		t.Fatal(err)
	}
	id := db.DatabaseID()
	owner, err := dockerOwner(path)
	if err != nil {
		t.Fatal(err)
	}
	next := settings.InitialMigration(cfg, owner, "legacy:"+path)
	apply := next.Apply
	next.Apply = func(ctx context.Context, conn *sql.Conn, id string) error {
		if err := apply(ctx, conn, id); err != nil {
			return err
		}
		// Prevent marker publication after a successful v2/v3 commit.
		return storage.CreatePrivateFile(marker, nil)
	}
	if err := secrets.MigratePreSecrets(ctx, db, loc.KeyPath, next); err == nil {
		t.Fatal("migration accepted a partial marker")
	}
	if version, err := settingsSchemaVersion(ctx, db); err != nil || version != 3 {
		t.Fatal("fixture did not commit v2/v3", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	key := readBootstrapFixture(t, loc.KeyPath)
	if err := migrateLegacySettings(ctx, path, loc, true); err == nil || len(readBootstrapFixture(t, marker)) != 0 {
		t.Fatal("explicit retry replaced a partial marker")
	}
	// Remove the injected obstacle to simulate a stop before marker creation.
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := migrateLegacySettings(ctx, path, loc, false); err == nil {
		t.Fatal("unauthorized retry finalized the import")
	}
	otherSource := path + ".other"
	if err := storage.CopyPrivateFile(path, otherSource); err != nil {
		t.Fatal(err)
	}
	if err := migrateLegacySettings(ctx, otherSource, loc, true); err == nil {
		t.Fatal("unrelated import source finalized the import")
	}
	savedKey := loc.KeyPath + ".saved"
	if err := os.Rename(loc.KeyPath, savedKey); err != nil {
		t.Fatal(err)
	}
	if err := migrateLegacySettings(ctx, path, loc, true); err == nil {
		t.Fatal("retry accepted a missing committed key")
	}
	if _, err := os.Lstat(loc.KeyPath); !os.IsNotExist(err) {
		t.Fatal("retry recreated a missing committed key")
	}
	if err := os.Rename(savedKey, loc.KeyPath); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(marker); !os.IsNotExist(err) {
		t.Fatal("rejected retries published a marker")
	}
	if err := migrateLegacySettings(ctx, path, loc, true); err != nil {
		t.Fatal(err)
	}
	if string(readBootstrapFixture(t, marker)) != id || !bytes.Equal(readBootstrapFixture(t, loc.KeyPath), key) {
		t.Fatal("retry changed the original database identity or key")
	}
	if err := migrateLegacySettings(ctx, path, loc, false); err != nil {
		t.Fatal("completed import was not repeatable", err)
	}
}

func bootstrapModesMustNotProbe(t *testing.T) executionModeDependencies {
	t.Helper()
	return executionModeDependencies{
		platform: "linux",
		dockerSupport: func(context.Context) (bool, string) {
			t.Fatal("existing database must not reprobe Docker")
			return false, "docker_unavailable"
		},
		resolveRestricted: func(c config.RestrictedExecConfig) (config.RestrictedExecConfig, error) {
			t.Fatal("existing database must not rediscover restricted dependencies")
			return c, os.ErrPermission
		},
		newRestricted: func(config.RestrictedExecConfig) (*restricted.Runner, error) {
			t.Fatal("existing database must not construct a restricted runner")
			return nil, os.ErrPermission
		},
		probeRestricted: func(context.Context, *restricted.Runner) error {
			t.Fatal("existing database must not rerun isolation probes")
			return os.ErrPermission
		},
	}
}

func TestFactoryBootstrapSelectsVerifiedMode(t *testing.T) {
	for _, tc := range []struct {
		name, platform, want string
		dockerSupported      bool
		resolveErr, probeErr error
		calls                []string
	}{
		{name: "docker", platform: "darwin", dockerSupported: true, want: config.ExecModeDocker, calls: []string{"docker"}},
		{name: "restricted", platform: "linux", want: config.ExecModeLocalRestricted, calls: []string{"docker", "resolve", "create", "probe"}},
		{name: "local missing dependency", platform: "linux", resolveErr: &restricted.MissingDependencyError{Name: "confine"}, want: config.ExecModeLocal, calls: []string{"docker", "resolve"}},
		{name: "local failed isolation", platform: "linux", probeErr: errors.New("namespace denied"), want: config.ExecModeLocal, calls: []string{"docker", "resolve", "create", "probe"}},
		{name: "local nonlinux", platform: "darwin", want: config.ExecModeLocal, calls: []string{"docker"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			layout, loc := bootstrapLayout(t)
			canonical, err := factorySettings(layout, loc)
			if err != nil {
				t.Fatal(err)
			}
			var calls []string
			runner := &restricted.Runner{}
			deps := executionModeDependencies{
				platform: tc.platform,
				dockerSupport: func(context.Context) (bool, string) {
					calls = append(calls, "docker")
					return tc.dockerSupported, ""
				},
				resolveRestricted: func(c config.RestrictedExecConfig) (config.RestrictedExecConfig, error) {
					calls = append(calls, "resolve")
					if !reflect.DeepEqual(c, canonical.RestrictedExecution) {
						t.Fatal("fresh installation probe did not use factory policy")
					}
					c.BinaryPath, c.BwrapPath = "/resolved/confine", "/resolved/bwrap"
					return c, tc.resolveErr
				},
				newRestricted: func(c config.RestrictedExecConfig) (*restricted.Runner, error) {
					calls = append(calls, "create")
					if c.BinaryPath != "/resolved/confine" || c.BwrapPath != "/resolved/bwrap" {
						t.Fatal("bootstrap did not construct the resolved runner")
					}
					return runner, nil
				},
				probeRestricted: func(_ context.Context, got *restricted.Runner) error {
					calls = append(calls, "probe")
					if got != runner {
						t.Fatal("bootstrap did not verify the actual runner")
					}
					return tc.probeErr
				},
			}
			if err := initFactorySettingsWithModes(layout, loc, false, deps); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(calls, tc.calls) {
				t.Fatalf("bootstrap probes=%v, want %v", calls, tc.calls)
			}
			want := canonical.Clone()
			want.Mode = tc.want
			if tc.want != config.ExecModeDocker {
				playwright := want.MCPServers["playwright"]
				enabled := false
				playwright.Enabled = &enabled
				want.MCPServers["playwright"] = playwright
			}
			db, err := storage.Open(loc.DatabasePath)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := validateInitializationMarker(db); err != nil {
				t.Fatal("new installation identity was not marked complete", err)
			}
			if _, err := secrets.New(db, loc.KeyPath); err != nil {
				t.Fatal("new installation key does not match database identity", err)
			}
			if token, err := config.ReadToken(want.Auth.TokenPath); err != nil || token == "" {
				t.Fatal("new installation did not create a valid authentication token", err)
			}
			service, err := settings.New(t.Context(), db, loc)
			if err != nil {
				t.Fatal(err)
			}
			defer service.Close()
			owner := service.ComputerOwner()
			if !strings.HasPrefix(owner, "install-") || owner == "install-" || owner == db.DatabaseID() {
				t.Fatal("new installation is missing an independent Computer identity")
			}
			first, err := service.StartupConfig(t.Context())
			if err != nil || !reflect.DeepEqual(first, want) {
				t.Fatal("initial revision differs from selected factory mode and Playwright state", err)
			}
			if first.Auth.Token != "" {
				t.Fatal("bootstrap persisted the authentication token")
			}
			if _, err := service.BaselineConfig(t.Context()); err == nil {
				t.Fatal("support probing silently activated the initial revision")
			}
			again, err := factorySettings(layout, loc)
			if err != nil || !reflect.DeepEqual(again, canonical) || again.Mode != config.ExecModeDocker || !again.MCPServers["playwright"].IsEnabled() {
				t.Fatal("bootstrap changed canonical docker factory defaults", err)
			}
		})
	}
}

func TestFactoryBootstrapExistingSettingsNeverReprobeOrChange(t *testing.T) {
	for _, mode := range []string{config.ExecModeDocker, config.ExecModeLocalRestricted, config.ExecModeLocal} {
		for _, stage := range []string{"incomplete", "complete", "activated"} {
			t.Run(mode+"/"+stage, func(t *testing.T) {
				ctx := t.Context()
				layout, loc := bootstrapLayout(t)
				cfg, err := factorySettings(layout, loc)
				if err != nil {
					t.Fatal(err)
				}
				cfg.Mode = mode
				cfg.Auth.AdminOrigin = "https://preserved.example.test"
				cfg.DisabledTools = []string{"write_file"}
				if mode != config.ExecModeDocker {
					playwright := cfg.MCPServers["playwright"]
					enabled := false
					playwright.Enabled = &enabled
					cfg.MCPServers["playwright"] = playwright
				}
				const owner = "preserved-install-owner"
				if stage == "incomplete" {
					interrupted := errors.New("stop before initialization marker")
					reachedBoundary := false
					err := secrets.InitializeWithOptions(loc.DatabasePath, loc.KeyPath, false, secrets.InitializeOptions{
						AdditionalMigrations: []storage.Migration{settings.InitialMigration(cfg, owner, "factory")},
						BeforeComplete: func(context.Context, *storage.DB) error {
							if _, err := config.CreateToken(cfg.Auth.TokenPath); err != nil {
								return err
							}
							reachedBoundary = true
							return interrupted
						},
					})
					if err == nil || !reachedBoundary {
						t.Fatal("fixture did not stop after committed configuration and token", err)
					}
					if _, err := os.Lstat(loc.DatabasePath + ".initialized"); !os.IsNotExist(err) {
						t.Fatal("incomplete fixture unexpectedly has an initialization marker", err)
					}
				} else if err := initializeSettings(loc, cfg, false, owner, "factory", true); err != nil {
					t.Fatal(err)
				}
				db, err := storage.Open(loc.DatabasePath)
				if err != nil {
					t.Fatal(err)
				}
				if stage == "activated" {
					service, err := settings.New(ctx, db, loc)
					if err != nil {
						t.Fatal(err)
					}
					if err := service.Activate(ctx, cfg, nil); err != nil {
						t.Fatal(err)
					}
					service.Close()
				}
				id := db.DatabaseID()
				rows := settingsBootstrapRows(t, db)
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				identities := map[string]os.FileInfo{}
				contents := map[string][]byte{}
				paths := []string{loc.KeyPath, cfg.Auth.TokenPath}
				if stage != "incomplete" {
					paths = append(paths, loc.DatabasePath+".initialized")
				}
				for _, path := range paths {
					identities[path], err = os.Stat(path)
					if err != nil {
						t.Fatal(err)
					}
					contents[path] = readBootstrapFixture(t, path)
				}
				deps := bootstrapModesMustNotProbe(t)
				if err := initFactorySettingsWithModes(layout, loc, false, deps); err == nil {
					t.Fatal("existing installation was reused without explicit confirmation")
				}
				for range 2 {
					if err := initFactorySettingsWithModes(layout, loc, true, deps); err != nil {
						t.Fatal("confirmed validation/recovery failed", err)
					}
				}
				for path, identity := range identities {
					info, err := os.Stat(path)
					if err != nil || !os.SameFile(identity, info) || !bytes.Equal(contents[path], readBootstrapFixture(t, path)) {
						t.Fatalf("repeat bootstrap changed installation file %s: %v", path, err)
					}
				}
				db, err = storage.Open(loc.DatabasePath)
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				if db.DatabaseID() != id || validateInitializationMarker(db) != nil || !reflect.DeepEqual(settingsBootstrapRows(t, db), rows) {
					t.Fatal("repeat bootstrap changed database identity, stored settings, or activation state")
				}
				service, err := settings.New(ctx, db, loc)
				if err != nil {
					t.Fatal(err)
				}
				defer service.Close()
				first, err := service.StartupConfig(ctx)
				if err != nil || !reflect.DeepEqual(first, cfg) || service.ComputerOwner() != owner {
					t.Fatal("recovery reselected mode, changed Playwright, or replaced persisted configuration/owner", err)
				}
				if _, err := service.BaselineConfig(ctx); (err == nil) != (stage == "activated") {
					t.Fatal("repeat bootstrap changed the activation checkpoint boundary", err)
				}
			})
		}
	}
}

func TestFactoryBootstrapExistingUnusableDatabaseNeverProbes(t *testing.T) {
	for _, kind := range []string{"empty", "corrupt", "directory", "dangling_symlink"} {
		t.Run(kind, func(t *testing.T) {
			layout, loc := bootstrapLayout(t)
			var err error
			switch kind {
			case "empty":
				err = storage.CreatePrivateFile(loc.DatabasePath, nil)
			case "corrupt":
				err = storage.CreatePrivateFile(loc.DatabasePath, []byte("not a settings database"))
			case "directory":
				err = os.Mkdir(loc.DatabasePath, 0700)
			case "dangling_symlink":
				err = os.Symlink(filepath.Join(filepath.Dir(loc.DatabasePath), "missing-target"), loc.DatabasePath)
			}
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.Lstat(loc.DatabasePath)
			if err != nil {
				t.Fatal(err)
			}
			deps := bootstrapModesMustNotProbe(t)
			for _, recover := range []bool{false, true} {
				if err := initFactorySettingsWithModes(layout, loc, recover, deps); err == nil {
					t.Fatal("unusable existing database was treated as a new installation")
				}
			}
			after, err := os.Lstat(loc.DatabasePath)
			if err != nil || !os.SameFile(before, after) || before.Size() != after.Size() || before.Mode() != after.Mode() {
				t.Fatal("bootstrap changed unusable database evidence", err)
			}
			for _, path := range []string{loc.KeyPath, loc.DatabasePath + ".initialized", filepath.Join(layout.ConfigDir, "token")} {
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatalf("rejected existing database created %s: %v", path, err)
				}
			}
		})
	}
}

func TestFactoryBootstrapSurvivesProcessExit(t *testing.T) {
	const exitAtBoundary = 83
	if stage := os.Getenv("AGENT_COMPUTER_TEST_BOOTSTRAP_EXIT"); stage != "" {
		layout, err := installationLayout(os.Getenv("AGENT_COMPUTER_TEST_BOOTSTRAP_ROOT"))
		if err != nil {
			t.Fatal(err)
		}
		loc := settings.Location{DatabasePath: os.Getenv("AGENT_COMPUTER_TEST_BOOTSTRAP_DB"), KeyPath: os.Getenv("AGENT_COMPUTER_TEST_BOOTSTRAP_KEY")}
		cfg, err := factorySettings(layout, loc)
		if err != nil {
			t.Fatal(err)
		}
		switch stage {
		case "before_token", "after_token":
			err := secrets.InitializeWithOptions(loc.DatabasePath, loc.KeyPath, false, secrets.InitializeOptions{
				AdditionalMigrations: []storage.Migration{settings.InitialMigration(cfg, "original-owner", "factory")},
				BeforeComplete: func(_ context.Context, _ *storage.DB) error {
					if stage == "after_token" {
						if token, err := config.CreateToken(cfg.Auth.TokenPath); err != nil || !token.IsNewToken {
							t.Fatal("failed to create the initial token", err)
						}
					}
					os.Exit(exitAtBoundary)
					return nil
				},
			})
			t.Fatal("installation did not reach token boundary", err)
		case "after_marker", "after_activation":
			if err := initializeSettings(loc, cfg, false, "original-owner", "factory", true); err != nil {
				t.Fatal(err)
			}
			if stage == "after_activation" {
				ctx := t.Context()
				db, err := storage.Open(loc.DatabasePath)
				if err != nil {
					t.Fatal(err)
				}
				service, err := settings.New(ctx, db, loc)
				if err != nil {
					t.Fatal(err)
				}
				startup, err := service.StartupConfig(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if err := service.Activate(ctx, startup, nil); err != nil {
					t.Fatal(err)
				}
			}
			os.Exit(exitAtBoundary)
		default:
			t.Fatalf("unknown interruption boundary %q", stage)
		}
		return
	}

	for _, stage := range []string{"before_token", "after_token", "after_marker", "after_activation"} {
		t.Run(stage, func(t *testing.T) {
			layout, loc := bootstrapLayout(t)
			cfg, err := factorySettings(layout, loc)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestFactoryBootstrapSurvivesProcessExit$")
			child.Env = append(os.Environ(), "AGENT_COMPUTER_TEST_BOOTSTRAP_EXIT="+stage, "AGENT_COMPUTER_TEST_BOOTSTRAP_ROOT="+filepath.Dir(layout.StateDir),
				"AGENT_COMPUTER_TEST_BOOTSTRAP_DB="+loc.DatabasePath, "AGENT_COMPUTER_TEST_BOOTSTRAP_KEY="+loc.KeyPath)
			output, err := child.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != exitAtBoundary {
				t.Fatalf("child did not exit at %s: %v\n%s", stage, err, output)
			}
			before, err := os.Stat(cfg.Auth.TokenPath)
			if (stage == "before_token" && !os.IsNotExist(err)) || (stage != "before_token" && err != nil) {
				t.Fatal("incorrect token state at boundary", err)
			}
			var originalToken []byte
			if before != nil {
				originalToken = readBootstrapFixture(t, cfg.Auth.TokenPath)
			}
			originalKey := readBootstrapFixture(t, loc.KeyPath)
			db, err := storage.Open(loc.DatabasePath)
			if err != nil {
				t.Fatal(err)
			}
			databaseID := db.DatabaseID()
			if marked := validateInitializationMarker(db) == nil; marked != (stage == "after_marker" || stage == "after_activation") {
				t.Fatal("incorrect shared initialization marker state")
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			deps := bootstrapModesMustNotProbe(t)
			if err := initFactorySettingsWithModes(layout, loc, false, deps); err == nil {
				t.Fatal("reused interrupted or established storage without explicit confirmation")
			}
			if err := initFactorySettingsWithModes(layout, loc, true, deps); err != nil {
				t.Fatal(err)
			}
			if before != nil {
				info, err := os.Stat(cfg.Auth.TokenPath)
				if err != nil || !os.SameFile(before, info) || !bytes.Equal(originalToken, readBootstrapFixture(t, cfg.Auth.TokenPath)) {
					t.Fatal("recovery replaced an existing token", err)
				}
			}
			if _, err := config.ReadToken(cfg.Auth.TokenPath); err != nil {
				t.Fatal("recovery did not leave a valid token", err)
			}
			db, err = storage.Open(loc.DatabasePath)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if db.DatabaseID() != databaseID || validateInitializationMarker(db) != nil || !bytes.Equal(originalKey, readBootstrapFixture(t, loc.KeyPath)) {
				t.Fatal("recovery changed storage identity or failed to complete")
			}
			service, err := settings.New(ctx, db, loc)
			if err != nil {
				t.Fatal(err)
			}
			defer service.Close()
			if service.ComputerOwner() != "original-owner" {
				t.Fatal("recovery changed Computer owner")
			}
			first, err := service.StartupConfig(ctx)
			if err != nil || !reflect.DeepEqual(first, cfg) {
				t.Fatal("recovery changed stored mode, Playwright, or factory configuration", err)
			}
			if _, err := service.BaselineConfig(ctx); (err == nil) != (stage == "after_activation") {
				t.Fatal("storage recovery changed the activation checkpoint boundary", err)
			}
		})
	}
}

func settingsBootstrapMainChild() bool {
	if os.Getenv("AGENT_COMPUTER_TEST_SETTINGS_MAIN_CHILD") != "1" {
		return false
	}
	flag.CommandLine = flag.NewFlagSet("agentcomputer", flag.ExitOnError)
	os.Args = []string{"agentcomputer",
		"--database-path", os.Getenv("AGENT_COMPUTER_TEST_SETTINGS_MAIN_DB"),
		"--secrets-key-path", os.Getenv("AGENT_COMPUTER_TEST_SETTINGS_MAIN_KEY"),
		"--installation-root", os.Getenv("AGENT_COMPUTER_TEST_SETTINGS_MAIN_ROOT"),
	}
	if os.Getenv("AGENT_COMPUTER_TEST_SETTINGS_MAIN_MANAGED_RESTART") == "1" {
		os.Args = append(os.Args, "--managed-restart")
	}
	main()
	return true
}

func runRejectedSettingsMain(t *testing.T, layout config.InstallationContext, loc settings.Location, cfg *config.Config, diagnostic string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	name := strings.Split(t.Name(), "/")[0]
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+name+"$")
	child.Env = append(os.Environ(), "AGENT_COMPUTER_TEST_SETTINGS_MAIN_CHILD=1",
		"AGENT_COMPUTER_TEST_SETTINGS_MAIN_DB="+loc.DatabasePath,
		"AGENT_COMPUTER_TEST_SETTINGS_MAIN_KEY="+loc.KeyPath,
		"AGENT_COMPUTER_TEST_SETTINGS_MAIN_ROOT="+filepath.Dir(layout.StateDir))
	var output bytes.Buffer
	child.Stdout, child.Stderr = &output, &output
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	opened := make(chan bool, 1)
	go func() {
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			if conn, err := net.DialTimeout("tcp", cfg.ListenAddr(), 20*time.Millisecond); err == nil {
				conn.Close()
				opened <- true
				return
			}
			select {
			case <-done:
				opened <- false
				return
			case <-ticker.C:
			}
		}
	}()
	err := child.Wait()
	close(done)
	if <-opened {
		t.Error("normal main opened management during rejected startup")
	}
	var exit *exec.ExitError
	if ctx.Err() != nil || !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("normal main did not reject startup safely: %v\n%s", err, output.Bytes())
	}
	message := strings.TrimSpace(output.String())
	if strings.Count(message, "\n") != 0 || !strings.HasSuffix(message, diagnostic) {
		t.Fatalf("normal main did not stop at sanitized validation before opening management:\n%s", output.Bytes())
	}
	entries, err := os.ReadDir(layout.LogDir)
	if err != nil || len(entries) != 0 {
		t.Fatal("rejected startup opened service or management logs", err)
	}
	t.Logf("normal main rejected startup: %s", message)
}

func initializedSettingsMainFixture(t *testing.T) (config.InstallationContext, settings.Location, *config.Config, *storage.DB) {
	t.Helper()
	layout, loc := bootstrapLayout(t)
	cfg, err := factorySettings(layout, loc)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Transport, cfg.Mode = "http", config.ExecModeLocal
	cfg.HTTP.Addr, cfg.HTTP.Port = "127.0.0.1", listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	cfg.MCPServers = map[string]config.MCPServerCfg{}
	if err := initializeSettings(loc, cfg, false, "fixture-owner", "factory", true); err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(loc.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := validateInitializationMarker(db); err != nil {
		t.Fatal("fixture initialization was not confirmed", err)
	}
	return layout, loc, cfg, db
}

func settingsBootstrapRows(t *testing.T, db *storage.DB) map[string][]byte {
	t.Helper()
	result := map[string][]byte{}
	if err := db.Read(t.Context(), func(tx *sql.Tx) error {
		for _, table := range []string{"storage_meta", "schema_migrations", "secrets_state", "secrets", "settings_meta", "settings_revisions", "settings_checkpoints", "settings_operations", "settings_resource_boundaries"} {
			rows, err := tx.QueryContext(t.Context(), "SELECT * FROM "+table+" ORDER BY rowid")
			if err != nil {
				return err
			}
			columns, err := rows.Columns()
			if err != nil {
				rows.Close()
				return err
			}
			values := [][]any{}
			for rows.Next() {
				row := make([]any, len(columns))
				pointers := make([]any, len(columns))
				for i := range row {
					pointers[i] = &row[i]
				}
				if err := rows.Scan(pointers...); err != nil {
					rows.Close()
					return err
				}
				values = append(values, row)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
			result[table], err = json.Marshal(values)
			if err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return result
}

func bootstrapOperationJSON(t *testing.T, db *storage.DB, id string) []byte {
	t.Helper()
	var body []byte
	if err := db.Read(t.Context(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(t.Context(), "SELECT record_json FROM settings_operations WHERE operation_id=?", id).Scan(&body)
	}); err != nil {
		t.Fatal(err)
	}
	return body
}

func TestSettingsMainRejectsInvalidSecretsBeforeHistoryCompaction(t *testing.T) {
	if settingsBootstrapMainChild() {
		return
	}
	for _, fault := range []string{"wrong_master_key", "corrupt_ciphertext"} {
		t.Run(fault, func(t *testing.T) {
			ctx := t.Context()
			layout, loc, cfg, db := initializedSettingsMainFixture(t)
			secretService, err := secrets.New(db, loc.KeyPath)
			if err != nil {
				t.Fatal(err)
			}
			created, err := secretService.Create(ctx, "startup-fixture", "synthetic-startup-secret", "preexisting metadata")
			if err != nil {
				t.Fatal(err)
			}
			service, err := settings.New(ctx, db, loc)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(service.Close)
			if err := service.Activate(ctx, cfg, nil); err != nil {
				t.Fatal(err)
			}
			var earliest *settings.Operation
			var detailed []byte
			revision := int64(1)
			for i := range 67 {
				body, err := json.Marshal([]string{fmt.Sprintf("fixture-tool-%d", i)})
				if err != nil {
					t.Fatal(err)
				}
				op, err := service.Save(ctx, settings.Request{BaseRevision: revision, Scope: "tools",
					Changes: map[string]json.RawMessage{"disabled_tools": body}, IdempotencyKey: fmt.Sprintf("save-only-%d", i)})
				if err != nil || op.TargetRevision != revision+1 {
					t.Fatalf("save-only tools revision %d: %+v, %v", revision, op, err)
				}
				if i == 0 {
					earliest = op
					detailed = bootstrapOperationJSON(t, db, op.ID)
				}
				revision = op.TargetRevision
			}
			archived, err := service.Operation(ctx, earliest.ID)
			if err != nil || !archived.DetailsArchived || earliest.DetailsArchived || len(earliest.Plan.Changes) == 0 {
				t.Fatal("fixture history was not genuinely compaction-eligible", err)
			}
			service.Close()
			if err := db.Write(ctx, func(conn *sql.Conn) error {
				_, err := conn.ExecContext(ctx, "UPDATE settings_operations SET record_json=? WHERE operation_id=?", string(detailed), earliest.ID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			originalKey := readBootstrapFixture(t, loc.KeyPath)
			var originalCiphertext []byte
			if fault == "wrong_master_key" {
				wrongKey := bytes.Clone(originalKey)
				if len(wrongKey) != 32 {
					t.Fatal("fixture master key is not valid-length")
				}
				wrongKey[0] ^= 1
				if err := os.WriteFile(loc.KeyPath, wrongKey, 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := db.Read(ctx, func(tx *sql.Tx) error {
					return tx.QueryRowContext(ctx, "SELECT ciphertext FROM secrets WHERE id=?", created.ID).Scan(&originalCiphertext)
				}); err != nil {
					t.Fatal(err)
				}
				corrupt := bytes.Clone(originalCiphertext)
				corrupt[len(corrupt)-1] ^= 1
				if err := db.Write(ctx, func(conn *sql.Conn) error {
					_, err := conn.ExecContext(ctx, "UPDATE secrets SET ciphertext=? WHERE id=?", corrupt, created.ID)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			before := settingsBootstrapRows(t, db)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			runRejectedSettingsMain(t, layout, loc, cfg, "secrets storage validation failed; preserve existing files and restore matching backups")
			db, err = storage.Open(loc.DatabasePath)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if !bytes.Equal(bootstrapOperationJSON(t, db, earliest.ID), detailed) {
				t.Error("normal main compacted the old detailed Settings row before rejecting invalid Secrets")
			}
			for table, got := range settingsBootstrapRows(t, db) {
				if !bytes.Equal(got, before[table]) {
					t.Errorf("rejected startup changed %s", table)
				}
			}
			if fault == "wrong_master_key" {
				if err := os.WriteFile(loc.KeyPath, originalKey, 0600); err != nil {
					t.Fatal(err)
				}
			} else if err := db.Write(ctx, func(conn *sql.Conn) error {
				_, err := conn.ExecContext(ctx, "UPDATE secrets SET ciphertext=? WHERE id=?", originalCiphertext, created.ID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := secrets.New(db, loc.KeyPath); err != nil {
				t.Fatal("repairing only the injected fault did not restore Secrets", err)
			}
			reopened, err := settings.New(ctx, db, loc)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			receipt, err := reopened.Operation(ctx, earliest.ID)
			if err != nil || !receipt.DetailsArchived || receipt.UpdatedAt != earliest.UpdatedAt || receipt.Status != earliest.Status {
				t.Fatal("valid Secrets/Settings reopen did not retain the compacted receipt", err)
			}
			t.Log("positive control: repairing only the fault allowed Secrets and Settings to open with an archived receipt")
		})
	}
}

func TestSettingsMainRejectsFutureAndGappedSchemaHistory(t *testing.T) {
	if settingsBootstrapMainChild() {
		return
	}
	for _, fault := range []string{"future", "gapped"} {
		t.Run(fault, func(t *testing.T) {
			layout, loc, cfg, db := initializedSettingsMainFixture(t)
			if err := db.Write(t.Context(), func(conn *sql.Conn) error {
				statement := "INSERT INTO schema_migrations(version,applied_at) SELECT max(version)+1,? FROM schema_migrations"
				if fault == "gapped" {
					_, err := conn.ExecContext(t.Context(), "DELETE FROM schema_migrations WHERE version=2")
					return err
				}
				_, err := conn.ExecContext(t.Context(), statement, time.Now().UTC().Format(time.RFC3339Nano))
				return err
			}); err != nil {
				t.Fatal(err)
			}
			before := settingsBootstrapRows(t, db)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			identities := map[string]os.FileInfo{}
			contents := map[string][]byte{}
			for _, path := range []string{loc.DatabasePath, loc.KeyPath, loc.DatabasePath + ".initialized", cfg.Auth.TokenPath} {
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				identities[path] = info
				contents[path] = readBootstrapFixture(t, path)
			}
			runRejectedSettingsMain(t, layout, loc, cfg, "storage unavailable; initialize only a confirmed new installation or restore matching backups")
			for path, info := range identities {
				got, err := os.Stat(path)
				if err != nil || !os.SameFile(info, got) || !bytes.Equal(contents[path], readBootstrapFixture(t, path)) {
					t.Fatalf("rejected schema history changed or initialized %s: %v", path, err)
				}
			}
			lock, err := storage.AcquireLock(loc.DatabasePath)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			db, err = storage.OpenLocked(loc.DatabasePath, lock, true)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if !reflect.DeepEqual(settingsBootstrapRows(t, db), before) {
				t.Fatal("normal main migrated or initialized rejected schema history")
			}
		})
	}
}

func TestFactoryBootstrapCompletesCredentialsBeforeMarker(t *testing.T) {
	layout, loc := bootstrapLayout(t)
	ctx := context.Background()
	cfg, err := factorySettings(layout, loc)
	if err != nil {
		t.Fatal(err)
	}
	if err := storage.CreatePrivateFile(cfg.Auth.TokenPath, nil); err != nil {
		t.Fatal(err)
	}
	initial := executionModeDependencies{
		dockerSupport: func(context.Context) (bool, string) { return true, "" },
	}
	if err := initFactorySettingsWithModes(layout, loc, false, initial); err == nil {
		t.Fatal("empty token accepted")
	}
	deps := bootstrapModesMustNotProbe(t)
	if err := initFactorySettingsWithModes(layout, loc, true, deps); err == nil {
		t.Fatal("explicit recovery silently replaced an empty credential")
	}
	if _, err := os.Stat(loc.DatabasePath + ".initialized"); !os.IsNotExist(err) {
		t.Fatal("initialization marked complete before validating credentials")
	}
	if err := os.Remove(cfg.Auth.TokenPath); err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(loc.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	interrupted, err := settings.New(ctx, db, loc)
	if err != nil {
		t.Fatal(err)
	}
	owner := interrupted.ComputerOwner()
	interrupted.Close()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := initFactorySettingsWithModes(layout, loc, true, deps); err != nil {
		t.Fatal(err)
	}
	token, err := config.ReadToken(cfg.Auth.TokenPath)
	if err != nil || token == "" {
		t.Fatal("authorized recovery did not provision credential", err)
	}
	db, err = storage.Open(loc.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateInitializationMarker(db); err != nil {
		t.Fatal(err)
	}
	service, err := settings.New(ctx, db, loc)
	if err != nil || service.ComputerOwner() != owner {
		t.Fatal("recovery recreated Settings identity", err)
	}
	first, err := service.StartupConfig(ctx)
	if err != nil || first.Mode != config.ExecModeDocker || first.Auth.Token != "" {
		t.Fatal("factory recovery changed defaults or persisted credential", err)
	}
	if _, err := service.BaselineConfig(ctx); err == nil {
		t.Fatal("completion marker silently activated configuration")
	}
	service.Close()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(cfg.Auth.TokenPath); err != nil {
		t.Fatal(err)
	}
	if err := initFactorySettingsWithModes(layout, loc, true, deps); err == nil {
		t.Fatal("activation_pending authorized regeneration after completed bootstrap")
	}
	if _, err := os.Stat(cfg.Auth.TokenPath); !os.IsNotExist(err) {
		t.Fatal("completed installation regenerated missing token")
	}
}
