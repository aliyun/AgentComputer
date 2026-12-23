package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"agentcomputer/internal/docker/execsupervisor"
	"agentcomputer/internal/execopts"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

func withFakeClient(t *testing.T, f dockerAPI) {
	t.Helper()
	orig := newDockerClient
	newDockerClient = func(ctx context.Context) (dockerAPI, error) { return f, nil }
	t.Cleanup(func() { newDockerClient = orig })
}

func TestNewDockerRunner(t *testing.T) {
	f := &fakeDocker{}
	withFakeClient(t, f)
	dr, err := NewDockerRunner(context.Background(), PoolConfig{StateDir: t.TempDir()})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer dr.Shutdown(context.Background())
	if dr.pool == nil {
		t.Fatal("expected configured persistent pool")
	}
	assertOwnerFilters(t, f.listOptions, dr.pool.cfg.Owner)
}

func TestNewDockerRunner_RecoverErrorFailsInitialization(t *testing.T) {
	f := &fakeDocker{listErr: errFake}
	withFakeClient(t, f)
	if runner, err := NewDockerRunner(context.Background(), PoolConfig{Owner: "owner-a", StateDir: t.TempDir()}); err == nil || runner != nil {
		t.Fatalf("unsafe recovery must fail runner initialization: runner=%v err=%v", runner, err)
	}
	if f.closeCalls != 1 {
		t.Fatal("failed initialization did not close Docker client")
	}
}

func TestNewDockerRunner_ClientError(t *testing.T) {
	orig := newDockerClient
	newDockerClient = func(ctx context.Context) (dockerAPI, error) { return nil, errFake }
	t.Cleanup(func() { newDockerClient = orig })

	if _, err := NewDockerRunner(context.Background(), PoolConfig{}); err == nil {
		t.Error("expected error when client creation fails")
	}
}

func TestDockerRunner_EnsureImage(t *testing.T) {
	dr := newTestDockerRunner(t, &fakeDocker{})
	if err := dr.EnsureImage(context.Background(), "img:latest"); err != nil {
		t.Errorf("unexpected error: %v", err)
	}

	drErr := newTestDockerRunner(t, &fakeDocker{pullErr: errFake})
	if err := drErr.EnsureImage(context.Background(), "img:latest"); err == nil {
		t.Error("expected pull error")
	}
}

func TestDockerRunnerEnsureImageHTTPStreamErrors(t *testing.T) {
	for _, tc := range []struct {
		name, body, wantError string
	}{
		{"success", "{\"status\":\"Pulling\"}\n{\"status\":\"Pull complete\"}\n", ""},
		{"registry error with HTTP 200", "{\"status\":\"Pulling\"}\n{\"errorDetail\":{\"message\":\"access denied\"},\"error\":\"denied\"}\n", "access denied"},
		{"legacy error", "{\"error\":\"manifest unknown\"}\n", "manifest unknown"},
		{"detail only error", "{\"errorDetail\":{\"message\":\"registry unavailable\"}}\n", "registry unavailable"},
		{"truncated JSON", "{\"status\":\"Pulling\"}\n{\"status\":", "unexpected EOF"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/images/create") {
					t.Errorf("unexpected pull request: %s %s", r.Method, r.URL)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			cli, err := client.NewClientWithOpts(client.WithHost(srv.URL), client.WithVersion("1.44"))
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()
			err = (&DockerRunner{cli: &mobyClient{cli: cli}}).EnsureImage(context.Background(), "img:latest")
			if tc.wantError == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("stream failure was lost: %v", err)
			}
		})
	}
}

func TestMobyClientSettingsInspections(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("failure=%t", fail), func(t *testing.T) {
			const imageBody = `{"Id":"sha256:test","Config":{"Healthcheck":{"Test":["CMD","healthcheck"]}}}`
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("inspection attempted a mutation: %s %s", r.Method, r.URL)
				}
				w.Header().Set("Content-Type", "application/json")
				if fail {
					w.WriteHeader(http.StatusNotFound)
					_, _ = io.WriteString(w, `{"message":"not found"}`)
					return
				}
				switch r.URL.Path {
				case "/v1.44/images/computer:tag/json":
					_, _ = io.WriteString(w, imageBody)
				case "/v1.44/networks/computer-net":
					if r.URL.Query().Get("scope") != "local" || r.URL.Query().Get("verbose") != "true" {
						t.Errorf("network inspection lost options: %s", r.URL)
					}
					_, _ = io.WriteString(w, `{"Name":"computer-net","Id":"network-id","Driver":"bridge","Scope":"local"}`)
				default:
					t.Errorf("unexpected inspection: %s", r.URL)
				}
			}))
			defer srv.Close()
			cli, err := client.NewClientWithOpts(client.WithHost(srv.URL), client.WithVersion("1.44"))
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()
			adapter := mobyClient{cli: cli}
			img, raw, err := adapter.ImageInspectWithRaw(t.Context(), "computer:tag")
			if fail {
				if !errdefs.IsNotFound(err) {
					t.Fatalf("image not-found classification was lost: %v", err)
				}
			} else if err != nil || img.ID != "sha256:test" || img.Config == nil || img.Config.Healthcheck == nil || !slices.Equal(img.Config.Healthcheck.Test, []string{"CMD", "healthcheck"}) || string(raw) != imageBody {
				t.Fatalf("image inspection lost identity, healthcheck or raw response: %+v %q %v", img, raw, err)
			}
			net, err := adapter.NetworkInspect(t.Context(), "computer-net", client.NetworkInspectOptions{Scope: "local", Verbose: true})
			if fail {
				if !errdefs.IsNotFound(err) {
					t.Fatalf("network not-found classification was lost: %v", err)
				}
			} else if err != nil || net.Name != "computer-net" || net.ID != "network-id" || net.Driver != "bridge" || net.Scope != "local" {
				t.Fatalf("network inspection lost metadata: %+v %v", net, err)
			}
		})
	}
}

type failingImagePullReader struct{ closed bool }

func (*failingImagePullReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
func (r *failingImagePullReader) Close() error           { r.closed = true; return nil }

type imagePullReaderClient struct {
	dockerAPI
	body io.ReadCloser
}

func (c imagePullReaderClient) ImagePull(context.Context, string, client.ImagePullOptions) (io.ReadCloser, error) {
	return c.body, nil
}

func TestDockerRunnerEnsureImagePreservesReadErrorAndClosesStream(t *testing.T) {
	body := &failingImagePullReader{}
	err := (&DockerRunner{cli: imagePullReaderClient{body: body}}).EnsureImage(context.Background(), "img:latest")
	if !errors.Is(err, io.ErrUnexpectedEOF) || !body.closed {
		t.Fatalf("read error or stream cleanup lost: err=%v closed=%v", err, body.closed)
	}
}

func TestDockerRunnerRejectsRemoteDaemon(t *testing.T) {
	for _, host := range []string{"tcp://127.0.0.1:2375", "ssh://docker.example", "http://localhost:2375"} {
		if err := validateLocalDockerHost(host); err == nil {
			t.Fatalf("accepted remote Docker daemon %q", host)
		}
	}
	if err := validateLocalDockerHost("unix:///var/run/docker.sock"); err != nil {
		t.Fatalf("rejected local unix socket: %v", err)
	}
}

func TestDockerRunnerStateDirLock(t *testing.T) {
	stateDir := t.TempDir()
	firstDocker := &fakeDocker{}
	withFakeClient(t, firstDocker)
	first, err := NewDockerRunner(context.Background(), PoolConfig{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewDockerRunner(context.Background(), PoolConfig{StateDir: stateDir}); err == nil {
		t.Fatal("second runner acquired the same state_dir lock")
	}
	if err := first.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "computer.lock")); err != nil {
		t.Fatalf("lock file must remain after shutdown: %v", err)
	}
	second, err := NewDockerRunner(context.Background(), PoolConfig{StateDir: stateDir})
	if err != nil {
		t.Fatalf("released lock was not reusable: %v", err)
	}
	defer second.Shutdown(context.Background())
	for path, want := range map[string]os.FileMode{stateDir: 0700, filepath.Join(stateDir, "computer.lock"): 0600} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != want {
			t.Fatalf("permissions for %s: info=%v err=%v", path, info, err)
		}
	}
}

func TestComputerCreationUsesStructuredConfig(t *testing.T) {
	f := &fakeDocker{}
	f.info.NCPU = 1
	policy := ContainerPolicy{
		Volumes: []VolumeMount{{HostPath: "/host", ContainerPath: "/work", ReadOnly: true}},
		Options: RunOptions{
			Memory: "64m", CPUs: "1", Network: "bridge", WorkingDir: "/work",
			Env:   map[string]string{"DISPLAY": ":1", "LANG": "C.UTF-8"},
			Ports: []PortMapping{{HostIP: "127.0.0.1", HostPort: 8931, ContainerPort: 8931}},
		},
	}
	p := NewContainerPool(f, PoolConfig{Image: "computer:1", Policy: policy, Owner: "owner", ContainerName: "agentcomputer-computer-owner"})
	defer p.Shutdown(context.Background())
	if _, err := p.GetOrCreate(context.Background(), "computer:1", policy.Volumes, &policy.Options); err != nil {
		t.Fatal(err)
	}
	if len(f.createConfig.Cmd) != 0 || len(f.createConfig.Entrypoint) != 0 || f.createConfig.WorkingDir != "/work" ||
		!slices.Equal(f.createConfig.Env, []string{"DISPLAY=:1", "LANG=C.UTF-8"}) || f.createName != "agentcomputer-computer-owner" {
		t.Fatalf("container config not structured correctly: cfg=%+v name=%q", f.createConfig, f.createName)
	}
	port := mappingPort(8931)
	if _, ok := f.createConfig.ExposedPorts[port]; !ok || len(f.createHostConfig.PortBindings[port]) != 1 ||
		f.createHostConfig.PortBindings[port][0].HostIP != mappingHostIP("127.0.0.1") || f.createHostConfig.PortBindings[port][0].HostPort != "8931" {
		t.Fatalf("port mapping not represented by Docker structures: %+v %+v", f.createConfig.ExposedPorts, f.createHostConfig.PortBindings)
	}
}

func TestDockerRunner_RunBash(t *testing.T) {
	for _, test := range []struct {
		name      string
		fake      *fakeDocker
		wantCode  int
		wantError bool
	}{
		{name: "success", fake: &fakeDocker{attachStdout: "hello", attachStderr: "warn"}},
		{name: "nonzero exit", fake: &fakeDocker{execInspectCode: 7}, wantCode: 7},
		{name: "create error", fake: &fakeDocker{createErr: errFake}, wantCode: 1, wantError: true},
		{name: "start error", fake: &fakeDocker{startErr: errFake}, wantCode: 1, wantError: true},
		{name: "inspect error", fake: &fakeDocker{execInspectErr: errFake}, wantCode: 1, wantError: true},
		{name: "empty output", fake: &fakeDocker{}},
		{name: "attach error", fake: &fakeDocker{attachErr: errFake}, wantCode: 1, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := test.fake
			f.info.NCPU = 1
			dr := newTestDockerRunner(t, f)
			out, errOut, code, err := dr.RunBashCommand(context.Background(), "img", "echo hi",
				[]VolumeMount{{HostPath: "/h", ContainerPath: "/c"}},
				&RunOptions{Memory: "64m", CPUs: "1", Network: "none"}, execopts.Options{})
			if (err != nil) != test.wantError || code != test.wantCode || out != f.attachStdout || errOut != f.attachStderr {
				t.Fatalf("unexpected result out=%q stderr=%q code=%d err=%v", out, errOut, code, err)
			}
			if len(f.createConfig.Cmd) != 0 || len(f.createConfig.Entrypoint) != 0 || !ownedContainer(f.createConfig.Labels, dr.pool.cfg.Owner) {
				t.Fatalf("computer creation overrode image startup or labels: %+v", f.createConfig)
			}
			if f.createErr != nil {
				if len(dr.pool.List()) != 0 {
					t.Fatal("failed create registered an unknown ID")
				}
				return
			}
			if f.startErr != nil {
				if infos := dr.pool.List(); len(infos) != 1 || infos[0].Status == "running" || len(f.snapshot().RemoveCalls) != 0 {
					t.Fatal("failed start did not retain the original ID")
				}
				return
			}
			infos := dr.pool.List()
			if len(infos) != 1 || len(f.snapshot().RemoveCalls) != 0 {
				t.Fatal("request removed the persistent environment")
			}
			wantStatus := "running"
			if f.execInspectErr != nil {
				wantStatus = "quarantined"
			}
			if infos[0].Status != wantStatus {
				t.Fatalf("unexpected environment state: %+v", infos)
			}
		})
	}
}

func TestDockerRunner_RunCode(t *testing.T) {
	for _, failure := range []string{"none", "create", "start", "inspect", "attach", "helper copy"} {
		t.Run(failure, func(t *testing.T) {
			f := &fakeDocker{attachStdout: "code-out", execInspectCode: 3}
			switch failure {
			case "create":
				f.createErr = errFake
			case "start":
				f.startErr = errFake
			case "inspect":
				f.execInspectErr = errFake
			case "attach":
				f.attachErr = errFake
			case "helper copy":
				f.copyErr = errFake
			}
			dr := newTestDockerRunner(t, f)
			// Supervisor staging does not depend on a host temporary directory
			// surviving the foreground response.
			t.Setenv("TMPDIR", "/no/such/dir/for/agentcomputer")
			out, _, code, err := dr.RunCode(context.Background(), "img", "print(1)", "python3", ".py", []string{"-u"}, nil, nil, execopts.Options{})
			if failure == "none" {
				if err != nil || code != 3 || out != "code-out" {
					t.Fatalf("result: %q %d %v", out, code, err)
				}
				for _, exec := range f.snapshot().Execs {
					if exec.Request.Files["script.py"] != "print(1)" || !slices.Equal(exec.Request.Args, []string{"python3", "-u", "@agentcomputer-file:script.py"}) {
						t.Fatalf("source not staged from request: %+v", exec.Request)
					}
				}
				if _, _, _, err := dr.RunCode(context.Background(), "img", "print(2)", "python3", ".py", nil, nil, nil, execopts.Options{}); err != nil {
					t.Fatal(err)
				}
				if f.snapshot().CopyCalls != 1 || f.snapshot().CreateCalls != 1 {
					t.Fatal("same-image requests must reuse the container and installed supervisor")
				}
			} else if !errors.Is(err, errFake) {
				t.Fatalf("lost %s failure: %v", failure, err)
			}
		})
	}
}

func TestDockerLanguageInventoryFollowsComputerReadiness(t *testing.T) {
	f := &fakeDocker{}
	f.onRequest = func(id string, request execsupervisor.Request) {
		if slices.Equal(request.Args, []string{"python3", "--version"}) {
			f.mu.Lock()
			containerID := f.execs[id].ContainerID
			f.mu.Unlock()
			switch containerID {
			case "created-container-0001":
				f.finishExec(id, "Python 3.12.1", "", 0, nil)
			default:
				f.finishExec(id, "", "", 1, nil)
			}
		} else if len(request.Files) != 0 {
			f.finishExec(id, "code-result", "", 0, nil)
		}
	}
	d := newTestDockerRunner(t, f)
	d.RegisterLanguageProbe(func(ctx context.Context, image string, run VersionCommand) LanguageInventory {
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		version, _, code, err := run(ctx, []string{"python3", "--version"})
		if err == nil && code == 0 {
			return LanguageInventory{Status: LanguagesReady, Languages: []LanguageInfo{{Name: "python", Command: "python3", Version: version, Image: image}}}
		}
		return LanguageInventory{Status: LanguagesUnavailable}
	})
	assertRead := func(status LanguageStatus, last bool) {
		t.Helper()
		before := f.snapshot()
		got := d.LanguageInventory()
		after := f.snapshot()
		if got.Status != status || got.LastDetected != last {
			t.Fatalf("inventory = %+v, want status=%s last=%t", got, status, last)
		}
		if !slices.Equal(before.StartCalls, after.StartCalls) || !slices.Equal(before.UnpauseCalls, after.UnpauseCalls) ||
			!slices.Equal(before.ContainerInspectCalls, after.ContainerInspectCalls) || before.CreateCalls != after.CreateCalls || len(before.Execs) != len(after.Execs) {
			t.Fatal("reading the inventory interacted with Docker")
		}
	}
	assertRead(LanguagesPending, false)
	d.RefreshRunningLanguageInventory(t.Context())
	if before := f.snapshot(); before.CreateCalls != 0 || len(before.Execs) != 0 {
		t.Fatal("startup refresh created a Computer")
	}
	options := execopts.Options{WorkingDir: "/request-only", Env: map[string]string{"PATH": "/request-only"}}
	if out, _, code, err := d.RunCode(t.Context(), "img", "print(1)", "python3", ".py", nil, nil, nil, options); err != nil || out != "code-result" || code != 0 {
		t.Fatalf("first run did not probe and then execute: %q %d %v", out, code, err)
	}
	assertRead(LanguagesReady, false)
	first := f.snapshot()
	if len(first.Execs) != 2 {
		t.Fatalf("expected one probe and one execution, got %+v", first.Execs)
	}
	for _, e := range first.Execs {
		if e.ContainerID != "created-container-0001" || e.Options.WorkingDir != "" || len(e.Options.Env) != 0 {
			t.Fatalf("wrong Computer or Docker options: %+v", e)
		}
		if len(e.Request.Files) == 0 && (len(e.Request.Env) != 0 || e.Request.WorkingDir != "") {
			t.Fatalf("user options reached the version check: %+v", e.Request)
		}
	}
	mc := d.pool.find("created-container-0001")
	if err := f.ContainerPause(t.Context(), mc.ID); err != nil {
		t.Fatal(err)
	}
	if state, err := d.pool.reconcile(mc); err != nil || state != "frozen" {
		t.Fatalf("reconcile pause: %s %v", state, err)
	}
	assertRead(LanguagesReady, true)
	d.RefreshRunningLanguageInventory(t.Context())
	if len(f.snapshot().UnpauseCalls) != 0 {
		t.Fatal("startup refresh woke a frozen Computer")
	}
	if err := d.WakeComputer(t.Context(), mc.ID); err != nil {
		t.Fatal(err)
	}
	assertRead(LanguagesReady, false)
	probes := 0
	for _, e := range f.snapshot().Execs {
		if slices.Equal(e.Request.Args, []string{"python3", "--version"}) {
			probes++
		}
	}
	if probes != 2 {
		t.Fatalf("wake did not refresh scan: %d probes", probes)
	}
	if err := d.StopContainer(t.Context(), mc.ID); err != nil {
		t.Fatal(err)
	}
	assertRead(LanguagesPending, false)
	if _, _, _, err := d.RunCode(t.Context(), "img", "print(2)", "python3", ".py", nil, nil, nil, execopts.Options{}); err == nil || !strings.Contains(err.Error(), "not available in the current Docker Computer") {
		t.Fatalf("replacement used another Computer's scan: %v", err)
	}
	assertRead(LanguagesUnavailable, false)
	if _, _, _, err := d.RunBashCommand(t.Context(), "img", "true", nil, nil, execopts.Options{}); err != nil {
		t.Fatalf("missing interpreter blocked shell execution: %v", err)
	}
	for _, e := range f.snapshot().Execs {
		if e.ContainerID == "created-container-0002" && len(e.Request.Files) != 0 {
			t.Fatal("staged code in a Computer where detection failed")
		}
	}
}

// Execution options configure the user command through the supervisor request
// only: Docker's exec keeps the container defaults, and requests with different
// options share the same Computer.
func TestDockerRunner_ExecutionOptionsReachOnlyTheSupervisorRequest(t *testing.T) {
	f := &fakeDocker{}
	dr := newTestDockerRunner(t, f)
	shellOpts := execopts.Options{WorkingDir: "/workspace/a", Env: map[string]string{"B": "2", "A": ""}}
	if _, _, _, err := dr.RunBashCommand(context.Background(), "img", "pwd", nil, nil, shellOpts); err != nil {
		t.Fatal(err)
	}
	codeOpts := execopts.Options{WorkingDir: "/workspace/b", Env: map[string]string{"C": "3"}}
	if _, _, _, err := dr.RunCode(context.Background(), "img", "print(1)", "python3", ".py", nil, nil, nil, codeOpts); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := dr.RunBashCommand(context.Background(), "img", "pwd", nil, nil, execopts.Options{}); err != nil {
		t.Fatal(err)
	}
	snapshot := f.snapshot()
	if snapshot.CreateCalls != 1 {
		t.Fatalf("CreateCalls = %d, want one shared Computer", snapshot.CreateCalls)
	}
	seen := map[string]bool{}
	for _, exec := range snapshot.Execs {
		if exec.Options.WorkingDir != "" || len(exec.Options.Env) != 0 {
			t.Fatalf("options leaked into Docker ExecOptions: %+v", exec.Options)
		}
		if exec.Request.EnvMode != "" {
			t.Fatalf("container requests inherit the supervisor env, got mode %q", exec.Request.EnvMode)
		}
		switch exec.Request.WorkingDir {
		case "/workspace/a":
			if !slices.Equal(exec.Request.Env, []string{"A=", "B=2"}) || exec.Request.Args[0] != "bash" {
				t.Fatalf("shell request = %+v", exec.Request)
			}
		case "/workspace/b":
			if !slices.Equal(exec.Request.Env, []string{"C=3"}) || exec.Request.Files["script.py"] != "print(1)" {
				t.Fatalf("code request = %+v", exec.Request)
			}
		case "":
			if exec.Request.Env != nil {
				t.Fatalf("default request carries env: %+v", exec.Request)
			}
		}
		seen[exec.Request.WorkingDir] = true
	}
	if !seen["/workspace/a"] || !seen["/workspace/b"] || !seen[""] {
		t.Fatalf("missing requests: %v", seen)
	}
}

func TestDockerRunner_ListContainers(t *testing.T) {
	f := &fakeDocker{listErr: errFake}
	dr := newTestDockerRunner(t, f)
	dr.pool.containers[computerKey] = &ManagedContainer{ID: "pooled-container-01", Image: "img", Status: "running"}
	got, err := dr.ListContainers(context.Background())
	if err != nil || len(got) != 1 || got[0].ID != "pooled-container-01" {
		t.Fatalf("expected registry contents independent of daemon listing: %+v, %v", got, err)
	}
}

func TestDockerRunner_StopRemoveContainer(t *testing.T) {
	for _, operation := range []string{"stop", "remove"} {
		t.Run(operation, func(t *testing.T) {
			f := &fakeDocker{}
			dr := newTestDockerRunner(t, f)
			dr.pool.containers[computerKey] = &ManagedContainer{ID: "pooled-container-99", Image: "img", Status: "running"}
			apply := dr.StopContainer
			if operation == "remove" {
				apply = dr.RemoveContainer
			}
			if err := apply(context.Background(), "pooled-container-99"); err != nil {
				t.Fatal(err)
			}
			if len(dr.pool.List()) != 0 || !slices.Equal(f.stopCalls, []string{"pooled-container-99"}) || !slices.Equal(f.removeCalls, []string{"pooled-container-99"}) {
				t.Fatal("operation did not stop and retire the registered container")
			}
			if err := apply(context.Background(), "missing-container-1"); err == nil {
				t.Fatal("expected error for unknown container")
			}
		})
	}
}

func TestDockerRunner_EngineInfo(t *testing.T) {
	f := &fakeDocker{}
	f.info.ServerVersion = "29.0"
	f.info.OSType = "linux"
	f.info.Architecture = "x86_64"
	f.info.Containers = 3
	f.info.Images = 4
	f.info.NCPU, f.info.MemTotal = 1, 8<<30
	dr := newTestDockerRunner(t, f)
	info, err := dr.EngineInfo(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if info.Version != "29.0" || info.OS != "linux" || info.Containers != 3 || info.Images != 4 || info.CPUCount != 1 || info.MemoryTotalBytes != 8<<30 {
		t.Errorf("unexpected engine info %+v", info)
	}
	if info.APIVersion != "1.99" {
		t.Errorf("unexpected api version %q", info.APIVersion)
	}

	drErr := newTestDockerRunner(t, &fakeDocker{infoErr: errFake})
	if _, err := drErr.EngineInfo(context.Background()); err == nil {
		t.Error("expected engine info error")
	}
}

func TestDockerRunner_Shutdown(t *testing.T) {
	f := &fakeDocker{}
	dr := newTestDockerRunner(t, f)
	dr.pool.containers[computerKey] = &ManagedContainer{ID: "pooled-container-77", Image: "img", Status: "running"}
	if err := dr.Shutdown(context.Background()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if f.closeCalls != 1 || len(dr.pool.List()) != 1 || dr.pool.List()[0].ID != "pooled-container-77" || len(f.removeCalls) != 0 {
		t.Fatal("shutdown must retain the environment and close the client")
	}
}

func ownedSummaryLabels(owner string) map[string]string {
	labels := containerLabels(owner)
	labels[imageLabel] = "img"
	labels[policyLabel], _ = (ContainerPolicy{}).digest()
	return labels
}

func ownershipSummaries() []container.Summary {
	return []container.Summary{
		{ID: "owner-a-container", Image: "img", State: "running", Labels: ownedSummaryLabels("owner-a")},
		{ID: "owner-b-container", Image: "img", State: "running", Labels: ownedSummaryLabels("owner-b")},
		{ID: "legacy-container", Image: "img", State: "running", Labels: map[string]string{"managed-by": "agentcomputer"}},
		{ID: "unlabeled-container", Image: "img", State: "running"},
		{ID: "empty-owner-container", Image: "img", State: "running", Labels: containerLabels("")},
		// Obsolete and unknown labels are negative fixtures, never creation options.
		{ID: "old-per-call-a", Image: "img", State: "running", Labels: map[string]string{"managed-by": "agentcomputer", ownerLabel: "owner-a", strategyLabel: "per_call"}},
		{ID: "old-per-call-b", Image: "img", State: "running", Labels: map[string]string{"managed-by": "agentcomputer", ownerLabel: "owner-b", strategyLabel: "per_call"}},
		{ID: "unknown-strategy-a", Image: "img", State: "running", Labels: map[string]string{"managed-by": "agentcomputer", ownerLabel: "owner-a", strategyLabel: "unknown"}},
		{ID: "unknown-strategy-b", Image: "img", State: "running", Labels: map[string]string{"managed-by": "agentcomputer", ownerLabel: "owner-b", strategyLabel: "unknown"}},
		{ID: "missing-strategy-a", Image: "img", State: "running", Labels: map[string]string{"managed-by": "agentcomputer", ownerLabel: "owner-a"}},
		{ID: "missing-strategy-b", Image: "img", State: "running", Labels: map[string]string{"managed-by": "agentcomputer", ownerLabel: "owner-b"}},
		{ID: "other-manager-container", Image: "img", State: "running", Labels: map[string]string{ownerLabel: "owner-a", strategyLabel: "persistent"}},
	}
}

func assertOwnerFilters(t *testing.T, opts client.ContainerListOptions, owner string) {
	t.Helper()
	if !opts.All || len(opts.Filters["label"]) != 4 {
		t.Fatalf("unexpected list options: %+v", opts)
	}
	for _, label := range []string{
		"managed-by=agentcomputer",
		ownerLabel + "=" + owner,
		strategyLabel + "=persistent",
		roleLabel + "=" + computerRole,
	} {
		if !opts.Filters["label"][label] {
			t.Fatalf("missing exact filter %s: %+v", label, opts)
		}
	}
}

func TestDockerRunner_RecoveryReusesOnlyOwnedPersistentContainers(t *testing.T) {
	ctx := context.Background()
	for _, owner := range []string{"owner-a", "owner-b"} {
		t.Run(owner, func(t *testing.T) {
			stateDir := t.TempDir()
			f := &fakeDocker{listResult: ownershipSummaries()}
			prepareOwnedRecoveryFixture(t, f, owner, stateDir)
			withFakeClient(t, f)
			d, err := NewDockerRunner(ctx, PoolConfig{Owner: owner, StateDir: stateDir, Image: "img"})
			if err != nil {
				t.Fatal(err)
			}
			defer d.Shutdown(ctx)
			assertOwnerFilters(t, f.listOptions, owner)
			got, err := d.ListContainers(ctx)
			if err != nil || len(got) != 1 || got[0].ID != owner+"-container" {
				t.Fatalf("recovered foreign containers: %+v, %v", got, err)
			}
			for _, c := range append(f.listResult, container.Summary{ID: owner}) {
				if c.ID == owner+"-container" {
					continue
				}
				if d.StopContainer(ctx, c.ID) == nil || d.RemoveContainer(ctx, c.ID) == nil {
					t.Fatalf("accepted foreign ID/prefix: %s", c.ID)
				}
			}
			for _, code := range []bool{false, true} {
				if result := executeTestRequest(ctx, d, code); result.err != nil {
					t.Fatal(result.err)
				}
			}
			if f.snapshot().CreateCalls != 0 || len(f.snapshot().RemoveCalls)+len(f.snapshot().StopCalls) != 0 {
				t.Fatal("recovery or execution removed containers or failed to reuse same-image environment")
			}
			for _, exec := range f.snapshot().Execs {
				if exec.ContainerID != owner+"-container" {
					t.Fatalf("executed foreign container: %+v", exec)
				}
			}
			if _, _, _, err := d.RunBashCommand(ctx, "ignored-call-image", "true", nil, nil, execopts.Options{}); err != nil {
				t.Fatalf("configured runner did not retain its fixed computer identity: %v", err)
			}
			if f.snapshot().CreateCalls != 0 {
				t.Fatal("call-time image created a second environment")
			}
			if err := d.Shutdown(ctx); err != nil {
				t.Fatal(err)
			}
			if len(f.snapshot().RemoveCalls) != 0 || len(d.pool.List()) != 1 || d.pool.List()[0].ID != owner+"-container" {
				t.Fatal("shutdown must retain all environments")
			}
		})
	}
}

func TestDockerRunner_OwnerCreation(t *testing.T) {
	ctx := context.Background()
	seen := make(map[string]bool)
	for _, owner := range []string{"", "", "stable-owner"} {
		f := &fakeDocker{copyFromFiles: map[string][]byte{
			computerCAContainerPath: testCACertificate(t, time.Now().Add(time.Hour), true),
		}}
		withFakeClient(t, f)
		d, err := NewDockerRunner(ctx, PoolConfig{Owner: owner, StateDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.Shutdown(ctx) })
		actualOwner := d.pool.cfg.Owner
		if actualOwner == "" || (owner == "" && seen[actualOwner]) || (owner != "" && actualOwner != owner) {
			t.Fatalf("invalid generated/supplied owner %q", actualOwner)
		}
		seen[actualOwner] = true
		for _, code := range []bool{false, true} {
			if result := executeTestRequest(ctx, d, code); result.err != nil {
				t.Fatal(result.err)
			}
			if !ownedContainer(f.createConfig.Labels, actualOwner) {
				t.Fatalf("missing owner labels: %v", f.createConfig.Labels)
			}
		}
		if f.snapshot().CreateCalls != 1 {
			t.Fatal("shell and code must share the same-image environment")
		}
	}
}

// helper: build a container summary list with a valid (>=12 char) id.
func summaryList(owner string) []container.Summary {
	return []container.Summary{{
		ID:      "summary-container-01",
		Image:   "img",
		State:   "running",
		Created: time.Now().Unix(),
		Labels:  containerLabels(owner),
	}}
}
