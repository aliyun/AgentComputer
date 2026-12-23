package docker

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

const (
	computerSecretDir         = "/run/agentcomputer-secrets"
	computerAPITokenName      = "api-token"
	computerNoVNCPasswordName = "novnc-password"
)

var computerAPITokenPattern = regexp.MustCompile(`^[A-Za-z0-9._~+/=-]{43,256}$`)

// computerUID is the image's agentcomputer account. The gateway entrypoint refuses
// credentials it does not own, so any other owner yields a computer that exits
// at boot; reject that here, where the cause can still be named.
var computerUID = uint32(2000)

func prepareComputerCredentials(cfg *PoolConfig, hasComputer bool) error {
	apiTokenPath := filepath.Join(cfg.StateDir, computerAPITokenName)
	noVNCPasswordPath := filepath.Join(cfg.StateDir, computerNoVNCPasswordName)
	apiExists, err := credentialExists(apiTokenPath)
	if err != nil {
		return err
	}
	passwordExists, err := credentialExists(noVNCPasswordPath)
	if err != nil {
		return err
	}
	if apiExists != passwordExists {
		return fmt.Errorf("computer credential set is incomplete; refusing to replace or regenerate it")
	}
	if hasComputer && !apiExists {
		return fmt.Errorf("existing computer is missing its persisted credentials; refusing to generate replacements")
	}
	if !apiExists {
		if euid := uint32(os.Geteuid()); euid != computerUID {
			return fmt.Errorf("computer credentials must be owned by uid %d (the image's agentcomputer account), but this service runs as uid %d: run it as uid %d, or provision %s and %s owned by uid %d with mode 0600",
				computerUID, euid, computerUID, apiTokenPath, noVNCPasswordPath, computerUID)
		}
		if err := createCredentialFile(apiTokenPath, 32); err != nil {
			return fmt.Errorf("create computer API token: %w", err)
		}
		if err := createCredentialFile(noVNCPasswordPath, 24); err != nil {
			_ = os.Remove(apiTokenPath)
			return fmt.Errorf("create computer noVNC password: %w", err)
		}
	}
	if err := validateCredentialFile(apiTokenPath, true); err != nil {
		return err
	}
	if err := validateCredentialFile(noVNCPasswordPath, false); err != nil {
		return err
	}
	return addComputerSecretMounts(cfg, apiTokenPath, noVNCPasswordPath)
}

func credentialExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, fmt.Errorf("inspect computer credential %q: %w", path, err)
}

func createCredentialFile(path string, randomBytes int) error {
	value := make([]byte, randomBytes)
	if _, err := rand.Read(value); err != nil {
		return err
	}
	encoded := base64.RawURLEncoding.EncodeToString(value)
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".credential-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(encoded); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Link(tmpPath, path); err != nil {
		return err
	}
	directory, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}

func validateCredentialFile(path string, apiToken bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("read computer credential %q: %w", path, err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("computer credential %q must be a regular file", path)
	}
	if info.Mode().Perm() != 0600 {
		return fmt.Errorf("computer credential %q must have mode 0600", path)
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || stat.Uid != computerUID {
		return fmt.Errorf("computer credential %q must be owned by uid %d (the image's agentcomputer account)", path, computerUID)
	}
	if info.Size() <= 0 || info.Size() > 4096 {
		return fmt.Errorf("computer credential %q has an invalid size", path)
	}
	value, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read computer credential %q: %w", path, err)
	}
	text := string(value)
	if strings.ContainsAny(text, "\r\n") {
		return fmt.Errorf("computer credential %q must contain one line without a trailing newline", path)
	}
	if apiToken && !computerAPITokenPattern.MatchString(text) {
		return fmt.Errorf("computer credential %q has an invalid API token format", path)
	}
	if !apiToken && (len(text) < 8 || len(text) > 256) {
		return fmt.Errorf("computer credential %q must contain 8-256 characters", path)
	}
	return nil
}

func addComputerSecretMounts(cfg *PoolConfig, apiTokenPath, noVNCPasswordPath string) error {
	stateDir := filepath.Clean(cfg.StateDir)
	for _, volume := range cfg.Policy.Volumes {
		source := filepath.Clean(volume.HostPath)
		destination := filepath.Clean(volume.ContainerPath)
		if pathsOverlap(source, stateDir) {
			return fmt.Errorf("docker volume %q must not expose state_dir %q", volume.HostPath, cfg.StateDir)
		}
		if pathsOverlap(destination, computerSecretDir) {
			return fmt.Errorf("docker volume %q conflicts with reserved credential directory %q", volume.ContainerPath, computerSecretDir)
		}
	}
	cfg.Policy.Volumes = append(cfg.Policy.Volumes,
		VolumeMount{HostPath: apiTokenPath, ContainerPath: computerSecretDir + "/" + computerAPITokenName, ReadOnly: true},
		VolumeMount{HostPath: noVNCPasswordPath, ContainerPath: computerSecretDir + "/" + computerNoVNCPasswordName, ReadOnly: true},
	)
	return nil
}

func pathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+string(filepath.Separator)) || strings.HasPrefix(b, a+string(filepath.Separator))
}
