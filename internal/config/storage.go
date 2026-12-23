package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func validateStoragePaths(cfg *Config) error {
	paths := []struct{ field, path string }{
		{"storage.database_path", cfg.Storage.DatabasePath},
		{"secrets.key_path", cfg.Secrets.KeyPath},
	}
	for _, item := range paths {
		if !filepath.IsAbs(item.path) || filepath.Clean(item.path) != item.path || filepath.Dir(item.path) == "/" {
			return invalid(item.field, "Must be a clean absolute file path in a private directory.")
		}
	}
	resolved := make(map[string]bool, len(paths)+1)
	paths = append(paths, struct{ field, path string }{"auth.token_path", cfg.Auth.TokenPath})
	for _, item := range paths {
		if item.path == "" {
			continue
		}
		real, err := filepath.EvalSymlinks(item.path)
		if os.IsNotExist(err) && filepath.Clean(item.path) == item.path {
			real, err = resolveStoragePath(item.path)
		} else if err == nil {
			real, err = filepath.Abs(real)
		}
		if err != nil {
			return invalid(item.field, "Storage or auth token path cannot be resolved.")
		}
		if resolved[real] {
			return invalid(item.field, "Storage database, secrets key and auth token paths must be distinct.")
		}
		resolved[real] = true
	}
	return nil
}

func validateStorage(cfg *Config) error {
	if err := validateStoragePaths(cfg); err != nil {
		return err
	}
	if _, err := ResolvedDockerVolumes(cfg); err != nil {
		return err
	}
	if _, err := ResolvedFilesystemDirectories(cfg); err != nil {
		return err
	}
	protected, err := resolveProtectedStoragePaths(cfg)
	if err != nil {
		return err
	}
	if cfg.Auth.TokenPath != "" {
		token, err := resolveStoragePath(cfg.Auth.TokenPath)
		if err != nil {
			return invalid("auth.token_path", "Auth token path cannot be resolved.")
		}
		protected = append(protected, token)
	}
	check := func(field, path string) error {
		if path == "" {
			return nil
		}
		real, err := resolveStoragePath(path)
		if err != nil || overlapsProtectedStorage(real, protected) || overlapsStorageIdentity(real, protected) {
			return invalid(field, "Must not reference shared storage or the authentication token.")
		}
		return nil
	}
	if err := check("log_file", cfg.LogFile); err != nil {
		return err
	}
	if err := check("audit_log_file", cfg.AuditLogFile); err != nil {
		return err
	}
	for name, server := range cfg.MCPServers {
		if err := check("mcpServers."+name+".bearer_token_file", server.BearerTokenFile); err != nil {
			return err
		}
	}
	return nil
}

// ResolvedFilesystemDirectories validates the file-service boundary using the
// same real-path resolution as docker volumes, including existing aliases and
// not-yet-created children. The database directory also protects WAL/SHM/lock
// files. Computer state is a separate sibling and is not inherently forbidden.
// Validate even disabled configurations: enabling the service must not revive
// an unsafe saved directory list. The caller's configured paths are not changed.
func ResolvedFilesystemDirectories(cfg *Config) ([]string, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config must not be nil")
	}
	var directories []string
	if cfg.Filesystem.AllowedDirectories != nil {
		directories = make([]string, 0, len(cfg.Filesystem.AllowedDirectories))
	}
	for _, directory := range cfg.Filesystem.AllowedDirectories {
		if !filepath.IsAbs(directory) {
			return nil, invalid("filesystem.allowed_directories", "Must contain absolute paths.")
		}
		real, err := resolveStoragePath(directory)
		if err != nil {
			return nil, invalid("filesystem.allowed_directories", "Directory path cannot be resolved.")
		}
		directories = append(directories, real)
	}
	if err := ValidateResolvedFilesystemDirectories(cfg, directories); err != nil {
		return nil, err
	}
	return directories, nil
}

// ValidateResolvedFilesystemDirectories checks the exact absolute, symlink-
// resolved roots captured by the filesystem service. It does not re-resolve
// configured aliases, whose targets may have changed since capture.
func ValidateResolvedFilesystemDirectories(cfg *Config, directories []string) error {
	protected, err := resolveProtectedStoragePaths(cfg)
	if err != nil {
		return err
	}
	for _, directory := range directories {
		if overlapsProtectedStorage(directory, protected) || overlapsStorageIdentity(directory, protected) {
			return invalid("filesystem.allowed_directories", "Must not expose the database directory or secrets key.")
		}
	}
	return nil
}

func resolveProtectedStoragePaths(cfg *Config) ([]string, error) {
	if !filepath.IsAbs(cfg.Storage.DatabasePath) {
		return nil, invalid("storage.database_path", "Database startup path must be absolute.")
	}
	if !filepath.IsAbs(cfg.Secrets.KeyPath) {
		return nil, invalid("secrets.key_path", "Secrets key startup path must be absolute.")
	}
	dataDir, err := resolveStoragePath(filepath.Dir(cfg.Storage.DatabasePath))
	if err != nil {
		return nil, invalid("storage.database_path", "Storage database directory cannot be resolved.")
	}
	databasePath, err := resolveStoragePath(cfg.Storage.DatabasePath)
	if err != nil {
		return nil, invalid("storage.database_path", "Storage database path cannot be resolved.")
	}
	keyPath, err := resolveStoragePath(cfg.Secrets.KeyPath)
	if err != nil {
		return nil, invalid("secrets.key_path", "Secrets key path cannot be resolved.")
	}
	return []string{dataDir, databasePath, keyPath}, nil
}

func overlapsProtectedStorage(path string, protected []string) bool {
	for _, private := range protected {
		if storagePathsOverlap(path, private) {
			return true
		}
	}
	return false
}

// EvalSymlinks does not normalize paths on case-insensitive filesystems.
// Compare existing endpoint/ancestor identities as well as the resolved names.
func overlapsStorageIdentity(path string, protected []string) bool {
	info, _ := os.Stat(path)
	for _, private := range protected {
		privateInfo, _ := os.Stat(private)
		if hasStorageAncestor(private, info) || hasStorageAncestor(path, privateInfo) {
			return true
		}
	}
	return false
}

func hasStorageAncestor(path string, target os.FileInfo) bool {
	if target == nil {
		return false
	}
	for {
		if info, err := os.Stat(path); err == nil && os.SameFile(info, target) {
			return true
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false
		}
		path = parent
	}
}

func ResolvedDockerVolumes(cfg *Config) ([]VolumeMountConfig, error) {
	protected, err := resolveProtectedStoragePaths(cfg)
	if err != nil {
		return nil, err
	}
	if cfg.IsDockerMode() {
		for _, name := range []string{"api-token", "novnc-password"} {
			credentialPath, err := resolveStoragePath(filepath.Join(cfg.DockerExecution.StateDir, name))
			if err != nil {
				return nil, invalid("docker_execution.state_dir", "Docker credential path cannot be resolved.")
			}
			if overlapsProtectedStorage(credentialPath, protected) || overlapsStorageIdentity(credentialPath, protected) {
				return nil, invalid("docker_execution.state_dir", "Docker credentials must not expose the database directory or secrets key.")
			}
		}
	}
	volumes := make([]VolumeMountConfig, 0, len(cfg.DockerExecution.Volumes))
	for _, volume := range cfg.DockerExecution.Volumes {
		if !validComputerMountPath(volume.HostPath) {
			return nil, invalid("docker_execution.volumes", "Volume host paths must be absolute and contain neither NUL nor colon characters.")
		}
		hostPath, err := resolveStoragePath(volume.HostPath)
		if err != nil {
			return nil, invalid("docker_execution.volumes", "Docker volume host path cannot be resolved.")
		}
		if !validComputerMountPath(hostPath) {
			return nil, invalid("docker_execution.volumes", "Volume host paths must resolve to absolute paths without NUL or colon characters.")
		}
		if overlapsProtectedStorage(hostPath, protected) || overlapsStorageIdentity(hostPath, protected) {
			return nil, invalid("docker_execution.volumes", "Docker volumes must not expose the database directory or secrets key.")
		}
		volume.HostPath = hostPath
		volumes = append(volumes, volume)
	}
	return volumes, nil
}

// Initialization may create the leaf paths after configuration is validated.
func resolveStoragePath(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	var missing []string
	for {
		if _, err := os.Lstat(path); err == nil {
			resolved, err := filepath.EvalSymlinks(path)
			if err != nil {
				return "", err
			}
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}
			return resolved, nil
		} else if !os.IsNotExist(err) {
			return "", err
		}
		missing = append(missing, filepath.Base(path))
		path = filepath.Dir(path)
	}
}

func storagePathsOverlap(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	return a == b || strings.HasPrefix(a, b+string(filepath.Separator)) || strings.HasPrefix(b, a+string(filepath.Separator)) || a == "/" || b == "/"
}
