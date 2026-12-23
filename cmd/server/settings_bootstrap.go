package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"agentcomputer/internal/config"
	"agentcomputer/internal/secrets"
	"agentcomputer/internal/settings"
	"agentcomputer/internal/storage"

	"github.com/google/uuid"
)

var defaultLayout = config.InstallationContext{
	ProgramDir: "/usr/local/bin", WorkspaceDir: "/home/agentcomputer/workspace",
	LogDir: "/var/log/agentcomputer", StateDir: "/var/lib/agentcomputer", ConfigDir: "/etc/agentcomputer",
}

func installationLayout(root string) (config.InstallationContext, error) {
	if root == "" {
		executable, err := os.Executable()
		if err != nil {
			return config.InstallationContext{}, err
		}
		canonical, err := filepath.EvalSymlinks(executable)
		if err != nil {
			return config.InstallationContext{}, err
		}
		layout := defaultLayout
		if canonical == "/usr/bin/agentcomputer" {
			layout.ProgramDir = "/usr/libexec/agentcomputer"
		}
		return layout, nil
	}
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" {
		return config.InstallationContext{}, fmt.Errorf("installation root must be a clean absolute non-root path")
	}
	return config.InstallationContext{
		ProgramDir: filepath.Join(root, "bin"), WorkspaceDir: filepath.Join(root, "workspace"),
		LogDir: filepath.Join(root, "log"), StateDir: filepath.Join(root, "state"), ConfigDir: filepath.Join(root, "config"),
	}, nil
}

func factorySettings(layout config.InstallationContext, loc settings.Location) (*config.Config, error) {
	c, err := config.FactoryConfig(layout)
	if err != nil {
		return nil, err
	}
	return config.InjectStartupLocation(c, config.StartupLocation{DatabasePath: loc.DatabasePath, SecretsKeyPath: loc.KeyPath})
}

func initializeSettings(loc settings.Location, c *config.Config, recover bool, owner, source string, createToken bool) error {
	return secrets.InitializeWithOptions(loc.DatabasePath, loc.KeyPath, recover, secrets.InitializeOptions{
		AdditionalMigrations: []storage.Migration{settings.InitialMigration(c, owner, source)},
		ValidateIncomplete: func(ctx context.Context, db secrets.ReadOnlyDB) error {
			return settings.ValidateIncomplete(ctx, db, loc, source)
		},
		BeforeComplete: func(ctx context.Context, db *storage.DB) error {
			path, err := settings.InitialTokenPath(ctx, db, loc)
			if err != nil {
				return err
			}
			if createToken {
				_, err = config.CreateToken(path)
			} else {
				_, err = config.ReadToken(path)
			}
			return err
		},
		ValidateComplete: func(ctx context.Context, db secrets.ReadOnlyDB) error {
			return validateInitialSettings(ctx, db, loc)
		},
	})
}

func validateInitialSettings(ctx context.Context, db interface {
	Read(context.Context, func(*sql.Tx) error) error
}, loc settings.Location) error {
	if err := settings.ValidateStored(ctx, db, loc); err != nil {
		return err
	}
	path, err := settings.InitialTokenPath(ctx, db, loc)
	if err != nil {
		return err
	}
	if _, err := config.ReadToken(path); err != nil {
		return fmt.Errorf("authentication token is missing or unsafe; restore it before continuing")
	}
	return nil
}

func initFactorySettings(layout config.InstallationContext, loc settings.Location, recover bool) error {
	return initFactorySettingsWithModes(layout, loc, recover, defaultExecutionModeDependencies())
}

func initFactorySettingsWithModes(layout config.InstallationContext, loc settings.Location, recover bool, deps executionModeDependencies) error {
	c, err := factorySettings(layout, loc)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(loc.DatabasePath); os.IsNotExist(err) {
		if err := selectInitialExecutionMode(context.Background(), c, deps); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	return initializeSettings(loc, c, recover, "install-"+uuid.NewString(), "factory", true)
}

func validateInitializationMarker(db *storage.DB) error {
	marker, err := storage.OpenPrivateFile(db.Path() + ".initialized")
	if err != nil {
		return storage.ErrUnavailable
	}
	defer marker.Close()
	body, err := io.ReadAll(io.LimitReader(marker, 33))
	if err != nil || string(body) != db.DatabaseID() {
		return storage.ErrUnavailable
	}
	return nil
}

func migrateLegacySettings(ctx context.Context, path string, loc settings.Location, legacyUninitialized bool) error {
	exists, err := storage.Exists(loc.DatabasePath)
	if err != nil {
		return err
	}
	var db *storage.DB
	var version int
	if exists {
		db, err = storage.Open(loc.DatabasePath)
		if err != nil {
			return err
		}
		defer db.Close()
		version, err = settingsSchemaVersion(ctx, db)
		if err != nil {
			return err
		}
		if version >= 3 {
			markerExists, err := storage.Exists(loc.DatabasePath + ".initialized")
			if err != nil {
				return err
			}
			if markerExists {
				if err := validateInitializationMarker(db); err != nil {
					return err
				}
				if _, err := secrets.New(db, loc.KeyPath); err != nil {
					return err
				}
				return validateInitialSettings(ctx, db, loc)
			}
			if !legacyUninitialized {
				return storage.ErrUnavailable
			}
			canonical, err := dockerConfigPath(path)
			if err != nil {
				return storage.ErrUnavailable
			}
			source := "legacy:" + canonical
			if err := settings.ValidateIncomplete(ctx, db, loc, source); err != nil {
				return err
			}
			if err := validateInitialSettings(ctx, db, loc); err != nil {
				return err
			}
			return secrets.CompleteLegacyMigration(ctx, db, loc.KeyPath)
		}
	} else if !legacyUninitialized {
		return storage.ErrUnavailable
	}
	canonical, err := dockerConfigPath(path)
	if err != nil {
		return fmt.Errorf("the actual legacy configuration file is required")
	}
	f, err := os.Open(canonical)
	if err != nil {
		return fmt.Errorf("cannot read legacy configuration")
	}
	body, err := io.ReadAll(io.LimitReader(f, settings.MaxPayloadBytes+1))
	f.Close()
	if err != nil || len(body) > settings.MaxPayloadBytes {
		return fmt.Errorf("invalid legacy configuration size")
	}
	c, err := config.Parse(body)
	if err != nil {
		return fmt.Errorf("legacy configuration is invalid or unsupported")
	}
	if c.Storage.DatabasePath != loc.DatabasePath || c.Secrets.KeyPath != loc.KeyPath {
		return fmt.Errorf("startup database and key paths must match the legacy configuration")
	}
	if _, err := config.ReadToken(c.Auth.TokenPath); err != nil {
		return fmt.Errorf("legacy authentication token is missing or unsafe; restore it before migration")
	}
	owner, err := dockerOwner(canonical)
	if err != nil {
		return err
	}
	source := "legacy:" + canonical
	if !exists {
		return initializeSettings(loc, c, false, owner, source, false)
	}
	migration := settings.InitialMigration(c, owner, source)
	if version == 1 && legacyUninitialized {
		return secrets.MigratePreSecrets(ctx, db, loc.KeyPath, migration)
	}
	if version < 2 || validateInitializationMarker(db) != nil {
		return fmt.Errorf("shared storage initialization identity could not be verified")
	}
	if _, err := secrets.New(db, loc.KeyPath); err != nil {
		return err
	}
	if err := db.Migrate(ctx, []storage.Migration{migration}); err != nil {
		return err
	}
	return settings.ValidateStored(ctx, db, loc)
}

func settingsSchemaVersion(ctx context.Context, db *storage.DB) (int, error) {
	var version int
	err := db.Read(ctx, func(tx *sql.Tx) error {
		var err error
		version, err = storage.History(ctx, tx)
		return err
	})
	return version, err
}

func settingsDefaults(layout config.InstallationContext, loc settings.Location, current *config.Config, scope string) (map[string]json.RawMessage, error) {
	c, err := factorySettings(layout, loc)
	if err != nil {
		return nil, err
	}
	c.DockerExecution.StateDir = current.DockerExecution.StateDir
	if len(c.Filesystem.AllowedDirectories) > 1 {
		c.Filesystem.AllowedDirectories[1] = current.DockerExecution.StateDir
	}
	for name, entry := range c.MCPServers {
		entry.BearerTokenFile = filepath.Join(current.DockerExecution.StateDir, "api-token")
		c.MCPServers[name] = entry
	}
	return settings.DefaultValues(c, scope)
}

func settingsStartupError(err error) string {
	var e *settings.Error
	if errors.As(err, &e) {
		return e.Message
	}
	return "Settings storage could not be validated; preserve existing files and verify recovery state."
}
