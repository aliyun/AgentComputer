package docker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
)

func TestPrepareComputerCredentialsCreatesAndReusesSecureFiles(t *testing.T) {
	stateDir := t.TempDir()
	baseVolumes := []VolumeMount{{HostPath: "/workspace", ContainerPath: "/home/agentcomputer/workspace"}}
	cfg := PoolConfig{Owner: "owner", StateDir: stateDir, Policy: ContainerPolicy{Volumes: baseVolumes}}
	if err := prepareComputerCredentials(&cfg, false); err != nil {
		t.Fatal(err)
	}

	values := make(map[string]string)
	for _, name := range []string{computerAPITokenName, computerNoVNCPasswordName} {
		path := filepath.Join(stateDir, name)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0600 {
			t.Fatalf("credential %s mode is %o", name, info.Mode().Perm())
		}
		value, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		values[name] = string(value)
		if len(value) < 32 || strings.ContainsAny(string(value), "\r\n") {
			t.Fatalf("credential %s has unsafe content", name)
		}
	}
	if !computerAPITokenPattern.MatchString(values[computerAPITokenName]) {
		t.Fatal("generated API token does not meet the gateway contract")
	}
	if len(cfg.Policy.Volumes) != len(baseVolumes)+2 {
		t.Fatalf("secret mounts missing: %+v", cfg.Policy.Volumes)
	}
	for _, volume := range cfg.Policy.Volumes[len(baseVolumes):] {
		if !volume.ReadOnly || !strings.HasPrefix(volume.ContainerPath, computerSecretDir+"/") {
			t.Fatalf("unsafe secret mount: %+v", volume)
		}
	}

	restarted := PoolConfig{Owner: "owner", StateDir: stateDir, Policy: ContainerPolicy{Volumes: baseVolumes}}
	if err := prepareComputerCredentials(&restarted, true); err != nil {
		t.Fatal(err)
	}
	for name, before := range values {
		after, err := os.ReadFile(filepath.Join(stateDir, name))
		if err != nil || string(after) != before {
			t.Fatalf("credential %s changed across restart: err=%v", name, err)
		}
	}
}

func TestPrepareComputerCredentialsRejectsIncompleteOrMissingExistingSet(t *testing.T) {
	t.Run("partial files", func(t *testing.T) {
		stateDir := t.TempDir()
		path := filepath.Join(stateDir, computerAPITokenName)
		if err := os.WriteFile(path, []byte(strings.Repeat("a", 43)), 0600); err != nil {
			t.Fatal(err)
		}
		cfg := PoolConfig{Owner: "owner", StateDir: stateDir}
		if err := prepareComputerCredentials(&cfg, false); err == nil || !strings.Contains(err.Error(), "incomplete") {
			t.Fatalf("expected incomplete-set error, got %v", err)
		}
		if _, err := os.Stat(filepath.Join(stateDir, computerNoVNCPasswordName)); !os.IsNotExist(err) {
			t.Fatalf("missing credential was silently generated: %v", err)
		}
	})

	t.Run("existing computer", func(t *testing.T) {
		stateDir := t.TempDir()
		owner := "owner"
		cfg := PoolConfig{Owner: owner, StateDir: stateDir}
		if err := prepareComputerCredentials(&cfg, true); err == nil || !strings.Contains(err.Error(), "existing computer") {
			t.Fatalf("expected missing persisted credential error, got %v", err)
		}
	})
}

func TestPrepareComputerCredentialsRequiresImageUID(t *testing.T) {
	original := computerUID
	t.Cleanup(func() { computerUID = original })

	stateDir := t.TempDir()
	computerUID = uint32(os.Geteuid()) + 1
	cfg := PoolConfig{Owner: "owner", StateDir: stateDir}
	if err := prepareComputerCredentials(&cfg, false); err == nil || !strings.Contains(err.Error(), "must be owned by uid") {
		t.Fatalf("expected refusal to generate credentials the image cannot read, got %v", err)
	}
	if entries, _ := os.ReadDir(stateDir); len(entries) != 0 {
		t.Fatalf("unusable credentials were written: %v", entries)
	}

	computerUID = original
	if err := prepareComputerCredentials(&cfg, false); err != nil {
		t.Fatal(err)
	}
	computerUID = uint32(os.Geteuid()) + 1
	restarted := PoolConfig{Owner: "owner", StateDir: stateDir}
	if err := prepareComputerCredentials(&restarted, true); err == nil || !strings.Contains(err.Error(), "must be owned by uid") {
		t.Fatalf("expected existing credentials with the wrong owner to be rejected, got %v", err)
	}
}

func TestPrepareComputerCredentialsRejectsStateDirectoryMounts(t *testing.T) {
	stateDir := t.TempDir()
	cfg := PoolConfig{
		Owner:    "owner",
		StateDir: stateDir,
		Policy: ContainerPolicy{Volumes: []VolumeMount{{
			HostPath: stateDir, ContainerPath: "/leaked-state",
		}}},
	}
	if err := prepareComputerCredentials(&cfg, false); err == nil || !strings.Contains(err.Error(), "must not expose state_dir") {
		t.Fatalf("expected state directory mount rejection, got %v", err)
	}
}

func prepareOwnedRecoveryFixture(t *testing.T, f *fakeDocker, owner, stateDir string) {
	t.Helper()
	apiTokenPath := filepath.Join(stateDir, computerAPITokenName)
	passwordPath := filepath.Join(stateDir, computerNoVNCPasswordName)
	if err := createCredentialFile(apiTokenPath, 32); err != nil {
		t.Fatal(err)
	}
	if err := createCredentialFile(passwordPath, 24); err != nil {
		t.Fatal(err)
	}
	policy := ContainerPolicy{Volumes: []VolumeMount{
		{HostPath: apiTokenPath, ContainerPath: computerSecretDir + "/" + computerAPITokenName, ReadOnly: true},
		{HostPath: passwordPath, ContainerPath: computerSecretDir + "/" + computerNoVNCPasswordName, ReadOnly: true},
	}}
	digest, err := policy.digest()
	if err != nil {
		t.Fatal(err)
	}
	id := owner + "-container"
	var labels map[string]string
	for index := range f.listResult {
		if f.listResult[index].ID == id {
			f.listResult[index].Labels[policyLabel] = digest
			labels = f.listResult[index].Labels
			break
		}
	}
	if labels == nil {
		t.Fatalf("owned recovery fixture %s not found", id)
	}

	certificate := testCACertificate(t, time.Now().Add(time.Hour), true)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.copyFromFiles == nil {
		f.copyFromFiles = map[string][]byte{computerCAContainerPath: certificate}
	}
	info := f.physicalLocked(id)
	info.Config = buildContainerConfig("img", labels, &policy.Options)
	info.HostConfig = buildHostConfig(policy.Volumes, &policy.Options)
	info.Mounts = []container.MountPoint{
		{Type: mount.TypeBind, Source: apiTokenPath, Destination: computerSecretDir + "/" + computerAPITokenName, RW: false},
		{Type: mount.TypeBind, Source: passwordPath, Destination: computerSecretDir + "/" + computerNoVNCPasswordName, RW: false},
	}
}
