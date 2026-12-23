package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStorageDefaultsAndClone(t *testing.T) {
	cfg, err := Parse([]byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Storage.DatabasePath != "/var/lib/agentcomputer/data/agentcomputer.db" || cfg.Secrets.KeyPath != "/etc/agentcomputer/secrets.key" {
		t.Fatal("wrong storage defaults")
	}
	clone := cfg.Clone()
	clone.Storage.DatabasePath = "/private/data/custom.db"
	clone.Secrets.KeyPath = "/private/key/secrets.key"
	if clone.Storage == cfg.Storage || clone.Secrets == cfg.Secrets {
		t.Fatal("storage settings were not independently copied")
	}
	wire, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	roundtrip, err := Parse(wire)
	if err != nil {
		t.Fatal(err)
	}
	if roundtrip.Storage != cfg.Storage || roundtrip.Secrets != cfg.Secrets {
		t.Fatal("storage roundtrip changed paths")
	}
}

func TestStorageRejectsSymlinkContainerExposure(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data, keys, workspace := filepath.Join(root, "data"), filepath.Join(root, "keys"), filepath.Join(root, "workspace")
	for _, path := range []string{data, keys, workspace} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	database, key := filepath.Join(data, "agentcomputer.db"), filepath.Join(keys, "secrets.key")
	for _, path := range []string{database, key} {
		if err := os.WriteFile(path, []byte("TEST_ONLY_STORAGE_FIXTURE"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ name, target, suffix string }{
		{"data-directory", data, ""},
		{"database-file", database, ""},
		{"data-child", data, "new-workspace"},
		{"key-file", key, ""},
		{"key-directory", keys, ""},
		{"common-ancestor", root, ""},
		{"broken-link", filepath.Join(root, "missing"), ""},
		{"broken-parent", filepath.Join(root, "missing"), "child"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			link := filepath.Join(workspace, tc.name)
			if err := os.Symlink(tc.target, link); err != nil {
				t.Fatal(err)
			}
			cfg := DefaultConfig()
			cfg.Storage.DatabasePath, cfg.Secrets.KeyPath = database, key
			cfg.DockerExecution.Volumes = []VolumeMountConfig{{HostPath: filepath.Join(link, tc.suffix), ContainerPath: "/workspace"}}
			if err := Validate(cfg); err == nil {
				t.Fatal("accepted symlink storage exposure")
			} else if strings.Contains(err.Error(), "TEST_ONLY") || strings.Contains(err.Error(), root) {
				t.Fatal("configuration rejection disclosed private content or paths")
			}
		})
	}
	if err := os.Symlink(workspace, filepath.Join(root, "safe-link")); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.Storage.DatabasePath = filepath.Join(root, "not-created", "data", "agentcomputer.db")
	cfg.Secrets.KeyPath = filepath.Join(root, "not-created", "keys", "secrets.key")
	cfg.DockerExecution.Volumes = []VolumeMountConfig{{HostPath: filepath.Join(root, "safe-link", "new-child"), ContainerPath: "/workspace"}}
	if err := Validate(cfg); err != nil {
		t.Fatalf("safe aliases or not-yet-initialized private paths rejected: %v", err)
	}
	if cfg.DockerExecution.Volumes[0].HostPath != filepath.Join(root, "safe-link", "new-child") {
		t.Fatal("validation changed the operator's configured path")
	}
}

func TestStorageProtectedPathsResolveExistingAncestors(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "private-alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	for _, mount := range []string{filepath.Join(root, "data"), filepath.Join(root, "keys")} {
		cfg := DefaultConfig()
		cfg.Storage.DatabasePath = filepath.Join(alias, "data", "agentcomputer.db")
		cfg.Secrets.KeyPath = filepath.Join(alias, "keys", "secrets.key")
		cfg.DockerExecution.Volumes = []VolumeMountConfig{{HostPath: mount, ContainerPath: "/workspace"}}
		if err := Validate(cfg); err == nil {
			t.Fatal("protected path aliases bypassed the mount boundary")
		}
	}
}

func TestStorageRejectsImplicitComputerCredentialExposure(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(root, "computer")
	if err := os.Mkdir(state, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "computer-alias")
	if err := os.Symlink(state, alias); err != nil {
		t.Fatal(err)
	}
	for _, statePath := range []string{state, alias} {
		for _, name := range []string{"api-token", "novnc-password"} {
			for _, existing := range []bool{false, true} {
				t.Run(filepath.Base(statePath)+"/"+name+"/"+fmt.Sprint(existing), func(t *testing.T) {
					path := filepath.Join(state, name)
					if existing {
						if err := os.WriteFile(path, []byte(strings.Repeat("x", 32)), 0600); err != nil {
							t.Fatal(err)
						}
						t.Cleanup(func() { os.Remove(path) })
					}
					cfg := DefaultConfig()
					cfg.Mode = ExecModeDocker
					cfg.Storage.DatabasePath = filepath.Join(root, "data", "agentcomputer.db")
					cfg.Secrets.KeyPath = path
					cfg.DockerExecution.StateDir = statePath
					cfg.DockerExecution.Volumes = nil
					if _, err := ResolvedDockerVolumes(cfg); err == nil {
						t.Fatal("runtime assembly accepted a master key as a Computer credential")
					}
					if err := Validate(cfg); err == nil {
						t.Fatal("configuration accepted implicit master-key exposure")
					}
				})
			}
		}
	}
	cfg := DefaultConfig()
	cfg.Mode = ExecModeDocker
	cfg.Storage.DatabasePath = filepath.Join(state, "agentcomputer.db")
	cfg.DockerExecution.StateDir = alias
	cfg.DockerExecution.Volumes = nil
	if err := Validate(cfg); err == nil {
		t.Fatal("Computer credentials inside the private database directory accepted")
	}
	cfg.Storage.DatabasePath = filepath.Join(root, "data", "agentcomputer.db")
	cfg.Secrets.KeyPath = filepath.Join(state, "master.key")
	if err := Validate(cfg); err != nil {
		t.Fatalf("unmounted sibling key rejected: %v", err)
	}
}

func TestStorageDoesNotResolveUnusedComputerCredentials(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "unused-computer")
	if err := os.Symlink(filepath.Join(root, "missing"), state); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.Mode = ExecModeLocal
	cfg.Storage.DatabasePath = filepath.Join(root, "data", "agentcomputer.db")
	cfg.Secrets.KeyPath = filepath.Join(root, "keys", "secrets.key")
	cfg.DockerExecution.StateDir = state
	cfg.DockerExecution.Volumes = nil
	if err := Validate(cfg); err != nil {
		t.Fatalf("local mode resolved unused Computer credentials: %v", err)
	}
}

func TestStorageRejectsAliasedCredentialPathsAndNonAbsoluteMounts(t *testing.T) {
	root := t.TempDir()
	key := filepath.Join(root, "secrets.key")
	if err := os.WriteFile(key, []byte("test fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	token := filepath.Join(root, "token")
	if err := os.Symlink(key, token); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.Secrets.KeyPath, cfg.Auth.TokenPath = key, token
	if err := Validate(cfg); err == nil {
		t.Fatal("accepted two configuration fields referencing the same file")
	}
	alias := filepath.Join(root, "hardlinked-key")
	if err := os.Link(key, alias); err != nil {
		t.Fatal(err)
	}
	cfg.DockerExecution.Volumes = []VolumeMountConfig{{HostPath: alias, ContainerPath: "/exposed"}}
	if _, err := ResolvedDockerVolumes(cfg); err == nil {
		t.Fatal("accepted mount containing a hard link to the master key")
	}
	for _, path := range []string{"", "relative/workspace"} {
		cfg := DefaultConfig()
		cfg.DockerExecution.Volumes = []VolumeMountConfig{{HostPath: path, ContainerPath: "/workspace"}}
		if _, err := ResolvedDockerVolumes(cfg); err == nil {
			t.Errorf("accepted non-absolute host path %q", path)
		}
	}
}

func TestStorageRejectsUnsafePathsAndContainerExposure(t *testing.T) {
	for _, path := range []string{"", "data/box.db", "/", "/box.db", "/data/../box.db"} {
		cfg := DefaultConfig()
		cfg.Storage.DatabasePath = path
		if err := Validate(cfg); err == nil {
			t.Errorf("accepted unsafe database path %q", path)
		}
		cfg = DefaultConfig()
		cfg.Secrets.KeyPath = path
		if err := Validate(cfg); err == nil {
			t.Errorf("accepted unsafe key path %q", path)
		}
	}
	for _, path := range []string{"/var/lib/agentcomputer", "/var/lib/agentcomputer/data", "/var/lib/agentcomputer/data/agentcomputer.db", "/etc/agentcomputer/secrets.key", "/etc", "/"} {
		cfg := DefaultConfig()
		cfg.DockerExecution.Volumes = []VolumeMountConfig{{HostPath: path, ContainerPath: "/exposed"}}
		if err := Validate(cfg); err == nil {
			t.Errorf("accepted storage exposure %q", path)
		}
	}
	cfg := DefaultConfig()
	cfg.Secrets.KeyPath = cfg.Auth.TokenPath
	if err := Validate(cfg); err == nil {
		t.Fatal("accepted auth token as master key")
	}
}

func TestFilesystemRejectsProtectedPathExposure(t *testing.T) {
	root := tokenPrivateDir(t)
	data, keys, workspace, computer := filepath.Join(root, "data"), filepath.Join(root, "keys"), filepath.Join(root, "workspace"), filepath.Join(root, "computer")
	for _, directory := range []string{data, keys, workspace, computer} {
		if err := os.Mkdir(directory, 0700); err != nil {
			t.Fatal(err)
		}
	}
	database, key := filepath.Join(data, "agentcomputer.db"), filepath.Join(keys, "secrets.key")
	for _, path := range []string{database, key} {
		if err := os.WriteFile(path, []byte("TEST_ONLY_PRIVATE_PATH_FIXTURE"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	base := DefaultConfig()
	base.Storage.DatabasePath, base.Secrets.KeyPath = database, key
	base.DockerExecution.Volumes = nil
	base.DockerExecution.StateDir = computer
	for _, enabled := range []bool{false, true} {
		for _, path := range []string{root, "/", data, database, filepath.Join(data, "missing-child"), keys, key, "", "relative"} {
			cfg := base.Clone()
			cfg.Filesystem.Enabled = enabled
			cfg.Filesystem.AllowedDirectories = []string{path}
			if err := Validate(cfg); err == nil {
				t.Errorf("accepted protected filesystem path %q (enabled=%v)", path, enabled)
			} else if strings.Contains(err.Error(), root) || strings.Contains(err.Error(), "TEST_ONLY") {
				t.Fatal("path validation disclosed private paths or contents")
			}
		}
	}
	for i, target := range []string{data, database, keys, key, root, filepath.Join(root, "missing")} {
		link := filepath.Join(workspace, fmt.Sprintf("alias-%d", i))
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		suffixes := []string{""}
		if target != keys && target != root {
			suffixes = append(suffixes, "missing-child")
		}
		for _, suffix := range suffixes {
			cfg := base.Clone()
			cfg.Filesystem.AllowedDirectories = []string{filepath.Join(link, suffix)}
			if err := Validate(cfg); err == nil {
				t.Fatalf("accepted symlink/ancestor alias exposing protected paths: target=%q suffix=%q", target, suffix)
			}
		}
	}
	alias := filepath.Join(root, "private-alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{data, keys} {
		cfg := base.Clone()
		cfg.Storage.DatabasePath, cfg.Secrets.KeyPath = filepath.Join(alias, "data", "agentcomputer.db"), filepath.Join(alias, "keys", "secrets.key")
		cfg.Filesystem.AllowedDirectories = []string{path}
		if err := Validate(cfg); err == nil {
			t.Fatal("protected startup aliases bypassed filesystem boundary")
		}
	}
}

func TestFilesystemRejectsCaseAliasOnCaseInsensitiveFilesystem(t *testing.T) {
	root := tokenPrivateDir(t)
	data := filepath.Join(root, "private-data")
	if err := os.Mkdir(data, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "PRIVATE-DATA")
	if _, err := os.Stat(alias); os.IsNotExist(err) {
		t.Skip("case-sensitive filesystem")
	} else if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.Storage.DatabasePath = filepath.Join(data, "agentcomputer.db")
	cfg.DockerExecution.Volumes = nil
	cfg.Filesystem.AllowedDirectories = []string{alias}
	if err := Validate(cfg); err == nil || !strings.Contains(err.Error(), "filesystem.allowed_directories") {
		t.Fatalf("case alias of private database directory not rejected: %v", err)
	}
}

func TestFilesystemRejectsResolvedDatabaseFileTarget(t *testing.T) {
	root := tokenPrivateDir(t)
	data, workspace := filepath.Join(root, "data"), filepath.Join(root, "workspace")
	for _, directory := range []string{data, workspace} {
		if err := os.Mkdir(directory, 0700); err != nil {
			t.Fatal(err)
		}
	}
	target := filepath.Join(workspace, "agentcomputer.db")
	if err := os.WriteFile(target, nil, 0600); err != nil {
		t.Fatal(err)
	}
	database := filepath.Join(data, "agentcomputer.db")
	if err := os.Symlink(target, database); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.Storage.DatabasePath = database
	cfg.DockerExecution.Volumes = nil
	cfg.Filesystem.AllowedDirectories = []string{workspace}
	if err := Validate(cfg); err == nil || !strings.Contains(err.Error(), "filesystem.allowed_directories") {
		t.Fatalf("resolved database leaf exposure was not rejected: %v", err)
	}
}

func TestFilesystemAllowsComputerSiblingAndSafeAliases(t *testing.T) {
	root := tokenPrivateDir(t)
	workspace, computer := filepath.Join(root, "workspace"), filepath.Join(root, "computer")
	for _, directory := range []string{workspace, computer} {
		if err := os.Mkdir(directory, 0700); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(root, "workspace-alias")
	if err := os.Symlink(workspace, alias); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.Mode = ExecModeDocker
	cfg.Storage.DatabasePath, cfg.Secrets.KeyPath = filepath.Join(root, "data", "agentcomputer.db"), filepath.Join(root, "keys", "secrets.key")
	cfg.DockerExecution.StateDir = computer
	cfg.DockerExecution.Volumes = []VolumeMountConfig{{HostPath: workspace, ContainerPath: "/workspace"}}
	configured := []string{computer, alias, filepath.Join(alias, "not-created"), filepath.Join(root, "data-sibling")}
	cfg.Filesystem.AllowedDirectories = configured
	if err := Validate(cfg); err != nil {
		t.Fatalf("safe Computer sibling/filesystem aliases rejected: %v", err)
	}
	resolved, err := ResolvedFilesystemDirectories(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if resolved[1] != workspace || resolved[2] != filepath.Join(workspace, "not-created") || cfg.Filesystem.AllowedDirectories[1] != alias {
		t.Fatal("real path resolution missing or mutated operator paths")
	}
	// A not-yet-created protected path below an existing alias remains protected.
	privateAlias := filepath.Join(root, "private-alias")
	if err := os.Symlink(root, privateAlias); err != nil {
		t.Fatal(err)
	}
	cfg.Storage.DatabasePath = filepath.Join(privateAlias, "new-private", "data", "agentcomputer.db")
	cfg.Secrets.KeyPath = filepath.Join(privateAlias, "new-private", "keys", "secrets.key")
	for _, path := range []string{filepath.Join(root, "new-private"), filepath.Join(root, "new-private", "data"), filepath.Join(root, "new-private", "keys")} {
		cfg.Filesystem.AllowedDirectories = []string{path}
		if err := Validate(cfg); err == nil {
			t.Fatal("missing private paths under aliases bypassed protection")
		}
	}
}
