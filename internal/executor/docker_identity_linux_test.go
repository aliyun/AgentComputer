//go:build linux

package executor

import (
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/docker"
	"agentcomputer/internal/restricted"
)

// Must match SERVICE_USER/SERVICE_UID/SERVICE_GID in install.sh and the
// agentcomputer user baked into docker images.
const (
	dockerUser    = "agentcomputer"
	dockerUID     = 2000
	dockerGID     = 2000
	dockerHome    = "/home/agentcomputer"
	dockerWorkDir = "/home/agentcomputer/workspace"
)

// Opt-in: build with CGO_ENABLED=0 so the test binary can serve as the static
// in-container supervisor, then run with AGENT_COMPUTER_TEST_DOCKER_IMAGE=<image>.
func newDockerShell(t *testing.T, workspace string) *ShellExecutor {
	t.Helper()
	image := os.Getenv("AGENT_COMPUTER_TEST_DOCKER_IMAGE")
	if image == "" {
		t.Skip("set AGENT_COMPUTER_TEST_DOCKER_IMAGE to run against a real docker image")
	}
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	cfg.DockerExecution.Image = image
	cfg.DockerExecution.AutoPull = false
	cfg.DockerExecution.Network = "none"
	cfg.DockerExecution.Volumes = nil
	if workspace != "" {
		cfg.DockerExecution.Volumes = []config.VolumeMountConfig{{HostPath: workspace, ContainerPath: workspace}}
	}
	ports, err := docker.ParsePortMappings(cfg.DockerExecution.Ports)
	if err != nil {
		t.Fatal(err)
	}
	policy := docker.ContainerPolicy{Options: docker.RunOptions{
		Memory: cfg.DockerExecution.Memory, CPUs: cfg.DockerExecution.CPUs,
		Network: cfg.DockerExecution.Network, WorkingDir: cfg.DockerExecution.WorkingDir,
		Env: cfg.DockerExecution.Env, Ports: ports,
	}}
	for _, volume := range cfg.DockerExecution.Volumes {
		policy.Volumes = append(policy.Volumes, docker.VolumeMount{
			HostPath: volume.HostPath, ContainerPath: volume.ContainerPath, ReadOnly: volume.ReadOnly,
		})
	}
	ctx := context.Background()
	runner, err := docker.NewDockerRunner(ctx, docker.PoolConfig{
		Image: image, Owner: "itest-" + rand.Text(), StateDir: t.TempDir(), Policy: policy,
	})
	if err != nil {
		t.Fatalf("docker runner: %v", err)
	}
	t.Cleanup(func() {
		containers, _ := runner.ListContainers(ctx)
		for _, c := range containers {
			if err := runner.RemoveContainer(ctx, c.ID); err != nil {
				t.Errorf("remove docker %s: %v", c.ID, err)
			}
		}
		_ = runner.Shutdown(ctx)
	})

	e, err := NewShellExecutor(cfg, runner, nil)
	if err != nil || !e.IsDocker() {
		t.Fatalf("docker shell executor: %v", err)
	}
	return e
}

func newLocalShell(t *testing.T) *ShellExecutor {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	e, err := NewShellExecutor(cfg, nil, nil)
	if err != nil || e.IsDocker() || e.IsRestricted() {
		t.Fatalf("local shell executor: %v", err)
	}
	return e
}

func mustRun(t *testing.T, e *ShellExecutor, where, command string) string {
	t.Helper()
	res, err := e.Run(context.Background(), command, time.Minute)
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("%s command failed (exit %v, err %v)\ncommand: %s\nstdout: %s\nstderr: %s",
			where, res.ExitCode, err, command, res.Stdout, res.Stderr)
	}
	return res.Stdout
}

func TestDockerRunsAsAgentcomputerUser(t *testing.T) {
	e := newDockerShell(t, "")
	out := mustRun(t, e, "docker", `id -un; id -u; id -g; id -gn; whoami; pwd; echo "$HOME"; test -w "$HOME" && echo home-writable`)
	got := strings.Split(strings.TrimSpace(out), "\n")
	want := []string{dockerUser, strconv.Itoa(dockerUID), strconv.Itoa(dockerGID), dockerUser, dockerUser, dockerWorkDir, dockerHome, "home-writable"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("docker identity mismatch\n got: %q\nwant: %q", got, want)
	}
}

// Before images ran as agentcomputer, docker files were root-owned and the local
// service user could neither append to them nor delete entries in their dirs.
func TestDockerWorkspaceFilesEditableInLocalMode(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permissions; run as the host agentcomputer UID:GID 2000:2000")
	}
	workspace := t.TempDir()
	if err := os.Chmod(workspace, 0750); err != nil {
		t.Fatal(err)
	}
	dockerShell := newDockerShell(t, workspace)
	local := newLocalShell(t)
	q := shellQuote(workspace)

	if uid, gid := os.Getuid(), os.Getgid(); uid != dockerUID || gid != dockerGID {
		t.Logf("host test process runs as %d:%d, docker expects %d:%d; expect permission failures", uid, gid, dockerUID, dockerGID)
	}

	mustRun(t, dockerShell, "docker", "cd "+q+` && mkdir -p nested/deep && echo docker > nested/deep/file.txt && echo top > top.txt && python3 -c "open('py.txt','w').write('py\n')"`)
	for _, name := range []string{"nested", "nested/deep", "nested/deep/file.txt", "top.txt", "py.txt"} {
		info, err := os.Lstat(filepath.Join(workspace, name))
		if err != nil {
			t.Fatal(err)
		}
		st := info.Sys().(*syscall.Stat_t)
		if st.Uid != uint32(os.Getuid()) || st.Gid != uint32(os.Getgid()) {
			t.Errorf("%s created in docker is owned by %d:%d, local user is %d:%d", name, st.Uid, st.Gid, os.Getuid(), os.Getgid())
		}
	}

	mustRun(t, local, "local", "cd "+q+` && echo local >> nested/deep/file.txt && sed -i s/top/TOP/ top.txt && echo more >> py.txt && mv nested/deep/file.txt nested/moved.txt`)
	for name, want := range map[string]string{"nested/moved.txt": "docker\nlocal\n", "top.txt": "TOP\n", "py.txt": "py\nmore\n"} {
		if data, err := os.ReadFile(filepath.Join(workspace, name)); err != nil || string(data) != want {
			t.Errorf("%s = %q, %v; want %q", name, data, err, want)
		}
	}
	mustRun(t, local, "local", "cd "+q+" && rm -r nested py.txt && touch local.txt")
	if _, err := os.Stat(filepath.Join(workspace, "nested")); !os.IsNotExist(err) {
		t.Errorf("local mode could not delete the docker-created tree: %v", err)
	}

	mustRun(t, dockerShell, "docker", "cd "+q+" && echo docker >> local.txt && rm top.txt")
	if data, err := os.ReadFile(filepath.Join(workspace, "local.txt")); err != nil || string(data) != "docker\n" {
		t.Errorf("local.txt = %q, %v; want docker append", data, err)
	}
}

func TestRestrictedResolvedSecretMutationBeforeProcessStart(t *testing.T) {
	binary := os.Getenv("AGENT_COMPUTER_TEST_CONFINE_BIN")
	if binary == "" {
		t.Skip("set AGENT_COMPUTER_TEST_CONFINE_BIN for actual restricted execution")
	}
	testResolvedSecretMutationBeforeStart(t, func(t *testing.T, workspace string) (*ShellExecutor, *CodeExecutor) {
		cfg := config.DefaultConfig()
		cfg.Mode = config.ExecModeLocalRestricted
		cfg.RestrictedExecution.BinaryPath = binary
		cfg.RestrictedExecution.WritablePaths = []string{workspace}
		runner, err := restricted.NewRunner(cfg.RestrictedExecution)
		if err != nil {
			t.Fatal(err)
		}
		shell, err := NewShellExecutor(cfg, nil, runner)
		if err != nil {
			t.Fatal(err)
		}
		code, err := NewCodeExecutor(cfg, nil, runner)
		if err != nil {
			t.Fatal(err)
		}
		return shell, code
	})
}

func TestDockerResolvedSecretMutationBeforeProcessStart(t *testing.T) {
	image := os.Getenv("AGENT_COMPUTER_TEST_DOCKER_IMAGE")
	if image == "" {
		t.Skip("set AGENT_COMPUTER_TEST_DOCKER_IMAGE for actual Docker execution")
	}
	testResolvedSecretMutationBeforeStart(t, func(t *testing.T, workspace string) (*ShellExecutor, *CodeExecutor) {
		if os.Geteuid() != dockerUID || os.Getegid() != dockerGID {
			t.Fatal("run the real docker test as host agentcomputer UID:GID 2000:2000")
		}
		cfg := config.DefaultConfig()
		cfg.Mode = config.ExecModeDocker
		cfg.DockerExecution.Image = image
		cfg.DockerExecution.AutoPull = false
		cfg.DockerExecution.Network = "none"
		cfg.DockerExecution.Ports = nil
		cfg.DockerExecution.Volumes = []config.VolumeMountConfig{{HostPath: workspace, ContainerPath: workspace}}
		policy := docker.ContainerPolicy{
			Volumes: []docker.VolumeMount{{HostPath: workspace, ContainerPath: workspace}},
			Options: docker.RunOptions{
				Memory: cfg.DockerExecution.Memory, CPUs: cfg.DockerExecution.CPUs,
				Network: cfg.DockerExecution.Network, WorkingDir: cfg.DockerExecution.WorkingDir,
				Env: cfg.DockerExecution.Env,
			},
		}
		ctx := context.Background()
		runner, err := docker.NewDockerRunner(ctx, docker.PoolConfig{
			Image: image, Owner: "prestart-" + rand.Text(), StateDir: t.TempDir(), Policy: policy,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			containers, err := runner.ListContainers(cleanupCtx)
			if err != nil {
				t.Error(err)
			}
			for _, c := range containers {
				if err := runner.RemoveContainer(cleanupCtx, c.ID); err != nil {
					t.Error(err)
				}
			}
			if err := runner.Shutdown(cleanupCtx); err != nil {
				t.Error(err)
			}
		})
		shell, err := NewShellExecutor(cfg, runner, nil)
		if err != nil {
			t.Fatal(err)
		}
		code, err := NewCodeExecutor(cfg, runner, nil)
		if err != nil {
			t.Fatal(err)
		}
		return shell, code
	})
}
