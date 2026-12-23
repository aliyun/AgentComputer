package docker

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"agentcomputer/internal/docker/execsupervisor"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestMain(m *testing.M) {
	// Linux integration tests can execute this binary as the real supervisor.
	if len(os.Args) > 1 && os.Args[1] == execsupervisor.Argument {
		os.Exit(execsupervisor.Main())
	}
	// Fake Docker only consumes the archive; it never executes the host binary.
	// In particular, Darwin unit tests must not require an ELF executable.
	supervisorExecutable = func() (*os.File, error) {
		path, err := os.Executable()
		if err != nil {
			return nil, err
		}
		return os.Open(path)
	}
	computerUID = uint32(os.Geteuid())
	os.Exit(m.Run())
}

func newTestDockerRunner(t *testing.T, cli dockerAPI) *DockerRunner {
	t.Helper()
	if f, ok := cli.(*fakeDocker); ok {
		certificate := testCACertificate(t, time.Now().Add(time.Hour), true)
		f.mu.Lock()
		if f.copyFromFiles == nil {
			f.copyFromFiles = map[string][]byte{computerCAContainerPath: certificate}
		}
		f.mu.Unlock()
	}
	pool := NewContainerPool(cli, PoolConfig{Owner: "test-owner", StateDir: t.TempDir()})
	t.Cleanup(func() { pool.Shutdown(context.Background()) })
	return &DockerRunner{cli: cli, pool: pool}
}

// muxLogs encodes stdout/stderr into the multiplexed stream format that the
// docker client emits and that stdcopy.StdCopy consumes. The moby api module
// only ships the reader side, so frames are written here.
func muxLogs(stdout, stderr string) io.ReadCloser {
	var buf bytes.Buffer
	frame := func(kind stdcopy.StdType, text string) {
		if text == "" {
			return
		}
		var header [8]byte
		header[0] = byte(kind)
		binary.BigEndian.PutUint32(header[4:], uint32(len(text)))
		_, _ = buf.Write(header[:])
		_, _ = buf.WriteString(text)
	}
	frame(stdcopy.Stdout, stdout)
	frame(stdcopy.Stderr, stderr)
	return io.NopCloser(&buf)
}

type fakeAddr struct{}

func (fakeAddr) Network() string { return "fake" }
func (fakeAddr) String() string  { return "fake" }

// blockingConn also models the supervisor's control EOF: CloseWrite finishes
// the task while leaving the output side readable.
type blockingConn struct {
	closed chan struct{}
	once   sync.Once
}

func newBlockingConn() *blockingConn { return &blockingConn{closed: make(chan struct{})} }

func (c *blockingConn) Read(b []byte) (int, error) {
	<-c.closed
	return 0, io.EOF
}
func (c *blockingConn) Write(b []byte) (int, error)        { return len(b), nil }
func (c *blockingConn) Close() error                       { c.once.Do(func() { close(c.closed) }); return nil }
func (c *blockingConn) CloseWrite() error                  { return c.Close() }
func (c *blockingConn) LocalAddr() net.Addr                { return fakeAddr{} }
func (c *blockingConn) RemoteAddr() net.Addr               { return fakeAddr{} }
func (c *blockingConn) SetDeadline(t time.Time) error      { return nil }
func (c *blockingConn) SetReadDeadline(t time.Time) error  { return nil }
func (c *blockingConn) SetWriteDeadline(t time.Time) error { return nil }

// fakeExecConn accepts one newline-terminated request and streams main-exit
// and cleanup frames independently. A full Close detaches; CloseWrite cancels.
type fakeExecConn struct {
	mu          sync.Mutex
	input       bytes.Buffer
	output      bytes.Buffer
	changed     chan struct{}
	drained     chan struct{}
	drainOnce   sync.Once
	emitted     bool
	finished    bool
	readErr     error
	closed      bool
	writeClosed bool
	requestSent bool
	onRequest   func([]byte) error
	onCancel    func()
}

func (c *fakeExecConn) Read(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		if c.output.Len() != 0 {
			return c.output.Read(b)
		}
		if c.emitted {
			c.drainOnce.Do(func() { close(c.drained) })
		}
		if c.finished || c.closed {
			if c.readErr != nil {
				return 0, c.readErr
			}
			return 0, io.EOF
		}
		changed := c.changed
		c.mu.Unlock()
		<-changed
		c.mu.Lock()
	}
}

func (c *fakeExecConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	if c.closed || c.writeClosed {
		c.mu.Unlock()
		return 0, net.ErrClosed
	}
	_, _ = c.input.Write(b)
	var payload []byte
	if !c.requestSent && bytes.Contains(c.input.Bytes(), []byte{'\n'}) {
		payload = slices.Clone(c.input.Bytes())
		c.requestSent = true
	}
	c.mu.Unlock()
	if payload != nil {
		if err := c.onRequest(payload); err != nil {
			return 0, err
		}
	}
	return len(b), nil
}

func (c *fakeExecConn) emit(reader io.Reader, final bool) {
	data, err := io.ReadAll(reader)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.finished || c.closed {
		return
	}
	_, _ = c.output.Write(data)
	c.emitted = true
	c.finished, c.readErr = final, err
	close(c.changed)
	c.changed = make(chan struct{})
}

func (c *fakeExecConn) CloseWrite() error {
	c.mu.Lock()
	first := !c.writeClosed
	c.writeClosed = true
	c.mu.Unlock()
	if first {
		c.onCancel()
	}
	return nil
}

func (c *fakeExecConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	close(c.changed)
	c.changed = make(chan struct{})
	return nil
}
func (c *fakeExecConn) LocalAddr() net.Addr                { return fakeAddr{} }
func (c *fakeExecConn) RemoteAddr() net.Addr               { return fakeAddr{} }
func (c *fakeExecConn) SetDeadline(t time.Time) error      { return nil }
func (c *fakeExecConn) SetReadDeadline(t time.Time) error  { return nil }
func (c *fakeExecConn) SetWriteDeadline(t time.Time) error { return nil }

type fakeExecRecord struct {
	ID, ContainerID string
	Options         client.ExecCreateOptions
	Payload         []byte
	Request         execsupervisor.Request
	Attached        bool
	Running         bool
	ExitCode        int
	InspectCalls    int
	CloseWriteCalls int
}

type fakeExec struct {
	fakeExecRecord
	conn *fakeExecConn
}

type fakeDockerSnapshot struct {
	CreateCalls, CopyCalls, CopyFromCalls                       int
	StopCalls, RemoveCalls                                      []string
	PauseCalls, UnpauseCalls, StartCalls, ContainerInspectCalls []string
	States                                                      map[string]*container.State
	Execs                                                       map[string]fakeExecRecord
}

// fakeDocker is a configurable in-memory implementation of dockerAPI. Configure
// it before starting goroutines, or hold mu when changing injected failures.
// Hooks run outside mu so one blocked image/exec cannot serialize its peers.
type fakeDocker struct {
	mu sync.Mutex

	pingErr    error
	pullErr    error
	pulls      []string
	imageID    string
	imageErr   error
	networkErr error

	createID         string
	createErr        error
	createCalls      int
	createConfig     *container.Config
	createHostConfig *container.HostConfig
	createName       string
	createHook       func(context.Context, *container.Config) error

	startErr                                        error
	startCalls                                      []string
	startHook                                       func(context.Context, string) error
	pauseErr, unpauseErr, containerInspectErr       error
	pauseCalls, unpauseCalls, containerInspectCalls []string
	pauseHook, unpauseHook                          func(context.Context, string) error
	containerInspectHook                            func(context.Context, string) (container.InspectResponse, error)
	physical                                        map[string]*container.InspectResponse // nil means explicitly missing

	stopErr   error
	stopCalls []string
	stopHook  func(context.Context, string) error

	removeErr     error
	removeCalls   []string
	removeOptions []client.ContainerRemoveOptions

	waitStatus int64
	waitErr    error // non-nil -> delivered on errCh
	waitNilErr bool  // deliver a nil value on errCh instead of a status

	logsStdout string
	logsStderr string
	logsErr    error

	listResult  []container.Summary
	listErr     error
	listOptions client.ContainerListOptions

	execCreateErr error
	execIDs       []string // container IDs, retained for existing ownership assertions
	execs         map[string]*fakeExec

	attachStdout   string
	attachStderr   string
	attachErr      error
	attachBlocking bool
	cancelReadErr  error
	onRequest      func(string, execsupervisor.Request)
	healthProbe    func(ctx context.Context, containerID string, cmd []string) (string, int)

	execInspectCode int
	execInspectErr  error
	inspectHook     func(context.Context, string) (client.ExecInspectResult, error)

	copyErr   error
	copyCalls int
	copyHook  func(context.Context, string) error

	copyFromFiles map[string][]byte // container path -> file content
	copyFromErr   error
	copyFromCalls int
	copyFromPaths []string

	info    system.Info
	infoErr error

	closeErr   error
	closeCalls int
}

func (f *fakeDocker) snapshot() fakeDockerSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := fakeDockerSnapshot{
		CreateCalls: f.createCalls, CopyCalls: f.copyCalls, CopyFromCalls: f.copyFromCalls,
		StopCalls: slices.Clone(f.stopCalls), RemoveCalls: slices.Clone(f.removeCalls),
		PauseCalls: slices.Clone(f.pauseCalls), UnpauseCalls: slices.Clone(f.unpauseCalls), StartCalls: slices.Clone(f.startCalls), ContainerInspectCalls: slices.Clone(f.containerInspectCalls),
		States: make(map[string]*container.State),
		Execs:  make(map[string]fakeExecRecord, len(f.execs)),
	}
	for id, info := range f.physical {
		if info != nil {
			s.States[id] = cloneFakeState(info.State)
		} else {
			s.States[id] = nil
		}
	}
	for id, exec := range f.execs {
		record := exec.fakeExecRecord
		record.Options.Cmd = slices.Clone(record.Options.Cmd)
		record.Payload = slices.Clone(record.Payload)
		record.Request.Args = slices.Clone(record.Request.Args)
		record.Request.Files = maps.Clone(record.Request.Files)
		record.Request.Env = slices.Clone(record.Request.Env)
		s.Execs[id] = record
	}
	return s
}

func (f *fakeDocker) Ping(ctx context.Context) (client.PingResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return client.PingResult{APIVersion: "1.99"}, f.pingErr
}

func (f *fakeDocker) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closeCalls++
	return f.closeErr
}

func (f *fakeDocker) ClientVersion() string { return "1.99" }

func (f *fakeDocker) ImagePull(ctx context.Context, ref string, options client.ImagePullOptions) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pulls = append(f.pulls, ref)
	if f.pullErr != nil {
		return nil, f.pullErr
	}
	return io.NopCloser(strings.NewReader("{\"status\":\"Pull complete\"}\n")), nil
}

func (f *fakeDocker) ImageInspectWithRaw(ctx context.Context, ref string, _ ...client.ImageInspectOption) (image.InspectResponse, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := f.imageID
	if id == "" {
		id = "test-image:" + ref
	}
	response := image.InspectResponse{ID: id, Os: "linux", Architecture: "amd64"}
	raw := []byte(`{"Config":{"Healthcheck":{"Test":["CMD","healthcheck"]}}}`)
	err := json.Unmarshal(raw, &response)
	return response, raw, errors.Join(err, ctx.Err(), f.imageErr)
}

func (f *fakeDocker) NetworkInspect(ctx context.Context, ref string, _ client.NetworkInspectOptions) (network.Inspect, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return network.Inspect{Network: network.Network{Name: ref}}, errors.Join(ctx.Err(), f.networkErr)
}

func (f *fakeDocker) ContainerCreate(ctx context.Context, config *container.Config, hostConfig *container.HostConfig, networkingConfig *network.NetworkingConfig, platform *ocispec.Platform, containerName string) (container.CreateResponse, error) {
	f.mu.Lock()
	f.createCalls++
	f.createConfig = config
	f.createHostConfig = hostConfig
	f.createName = containerName
	err, hook := f.createErr, f.createHook
	id := f.createID
	if id == "" {
		id = fmt.Sprintf("created-container-%04d", f.createCalls)
	}
	f.mu.Unlock()
	if err != nil {
		return container.CreateResponse{}, err
	}
	if hook != nil {
		if err := hook(ctx, config); err != nil {
			return container.CreateResponse{}, err
		}
	}
	f.mu.Lock()
	info := f.physicalLocked(id)
	if containerName != "" {
		info.Name = "/" + containerName
	}
	configCopy := *config
	configCopy.Labels = maps.Clone(config.Labels)
	configCopy.Env = slices.Clone(config.Env)
	configCopy.ExposedPorts = maps.Clone(config.ExposedPorts)
	configCopy.Cmd = slices.Clone(config.Cmd)
	configCopy.Entrypoint = slices.Clone(config.Entrypoint)
	if configCopy.Healthcheck == nil {
		configCopy.Healthcheck = fakeImageHealthcheck()
	}
	info.Config = &configCopy
	info.Image = f.imageID
	host := *hostConfig
	host.Binds = slices.Clone(hostConfig.Binds)
	info.HostConfig = &host
	info.NetworkSettings = &container.NetworkSettings{}
	if !host.NetworkMode.IsContainer() {
		name := string(host.NetworkMode)
		if name == "" || name == "default" {
			name = "bridge"
		}
		info.NetworkSettings.Networks = map[string]*network.EndpointSettings{name: {NetworkID: strings.Repeat("d", 64)}}
	}
	info.Mounts = nil
	for _, bind := range host.Binds {
		parts := strings.Split(bind, ":")
		info.Mounts = append(info.Mounts, container.MountPoint{
			Type: mount.TypeBind, Source: parts[0], Destination: parts[1], RW: len(parts) == 2 || parts[2] != "ro",
		})
	}
	info.State = fakeState("created")
	f.mu.Unlock()
	return container.CreateResponse{ID: id}, nil
}

// Docker merges the image HEALTHCHECK into the container configuration.
func fakeImageHealthcheck() *container.HealthConfig {
	return &container.HealthConfig{Test: []string{"CMD", "/usr/local/bin/desktop-healthcheck"}, Timeout: 10 * time.Second}
}

func fakeState(status string) *container.State {
	return &container.State{
		Status: container.ContainerState(status), Running: status == "running" || status == "paused", Paused: status == "paused",
		Dead: status == "dead", Restarting: status == "restarting",
		Health: &container.Health{Status: "healthy"},
	}
}

func cloneFakeState(state *container.State) *container.State {
	if state == nil {
		return nil
	}
	cloned := *state
	if state.Health != nil {
		health := *state.Health
		health.Log = slices.Clone(state.Health.Log)
		for i, entry := range health.Log {
			if entry != nil {
				result := *entry
				health.Log[i] = &result
			}
		}
		cloned.Health = &health
	}
	return &cloned
}

// Old tests manually register IDs: absent fake records default to a running
// test-owner container. Explicit nil records model a genuinely missing ID.
func (f *fakeDocker) physicalLocked(id string) *container.InspectResponse {
	if f.physical == nil {
		f.physical = make(map[string]*container.InspectResponse)
	}
	if info, ok := f.physical[id]; ok {
		return info
	}
	labels, status, imageName := containerLabels("test-owner"), "running", "img"
	for _, summary := range f.listResult {
		if summary.ID == id {
			labels, status, imageName = maps.Clone(summary.Labels), string(summary.State), summary.Image
			if labels[imageLabel] != "" {
				imageName = labels[imageLabel]
			}
			break
		}
	}
	info := &container.InspectResponse{
		ID:         id,
		State:      fakeState(status),
		HostConfig: &container.HostConfig{},
		Config:     &container.Config{Image: imageName, Labels: labels, Healthcheck: fakeImageHealthcheck()},
		NetworkSettings: &container.NetworkSettings{Networks: map[string]*network.EndpointSettings{
			"bridge": {NetworkID: strings.Repeat("d", 64)},
		}},
	}
	f.physical[id] = info
	return info
}

func (f *fakeDocker) setState(id, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	info := f.physicalLocked(id)
	if status == "missing" {
		f.physical[id] = nil
	} else {
		info.State = fakeState(status)
	}
}

func (f *fakeDocker) ContainerInspect(ctx context.Context, id string) (container.InspectResponse, error) {
	f.mu.Lock()
	f.containerInspectCalls = append(f.containerInspectCalls, id)
	hook, err := f.containerInspectHook, f.containerInspectErr
	info := f.physicalLocked(id)
	var result container.InspectResponse
	if info != nil {
		result = *info
		result.State = cloneFakeState(info.State)
		cfg := *info.Config
		cfg.Labels = maps.Clone(info.Config.Labels)
		result.Config = &cfg
	}
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, id)
	}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if info == nil {
		return result, fmt.Errorf("missing container: %w", errdefs.ErrNotFound)
	}
	return result, err
}

func (f *fakeDocker) ContainerStats(ctx context.Context, id string, options client.ContainerStatsOptions) (container.StatsResponse, error) {
	return container.StatsResponse{}, errors.New("container stats unavailable")
}

func (f *fakeDocker) ContainerPause(ctx context.Context, id string) error {
	f.mu.Lock()
	f.pauseCalls = append(f.pauseCalls, id)
	err, hook := f.pauseErr, f.pauseHook
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, id)
	}
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		f.setState(id, "paused")
	}
	return err
}

func (f *fakeDocker) ContainerUnpause(ctx context.Context, id string) error {
	f.mu.Lock()
	f.unpauseCalls = append(f.unpauseCalls, id)
	err, hook := f.unpauseErr, f.unpauseHook
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, id)
	}
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		f.setState(id, "running")
	}
	return err
}

func (f *fakeDocker) ContainerStart(ctx context.Context, containerID string, options client.ContainerStartOptions) error {
	f.mu.Lock()
	f.startCalls = append(f.startCalls, containerID)
	err, hook := f.startErr, f.startHook
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, containerID)
	}
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		f.setState(containerID, "running")
	}
	return err
}

func (f *fakeDocker) ContainerStop(ctx context.Context, containerID string, options client.ContainerStopOptions) error {
	f.mu.Lock()
	f.stopCalls = append(f.stopCalls, containerID)
	err, hook := f.stopErr, f.stopHook
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, containerID)
	}
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		f.setState(containerID, "exited")
		f.stopContainerExecs(containerID)
	}
	return err
}

func (f *fakeDocker) ContainerRemove(ctx context.Context, containerID string, options client.ContainerRemoveOptions) error {
	f.mu.Lock()
	f.removeCalls = append(f.removeCalls, containerID)
	f.removeOptions = append(f.removeOptions, options)
	err := f.removeErr
	f.mu.Unlock()
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		f.setState(containerID, "missing")
		f.stopContainerExecs(containerID)
	}
	return err
}

func (f *fakeDocker) stopContainerExecs(containerID string) {
	f.mu.Lock()
	var ids []string
	for id, exec := range f.execs {
		if exec.ContainerID == containerID && exec.Running {
			exec.Request.Token = "" // Container stop cannot attest supervisor cleanup.
			ids = append(ids, id)
		}
	}
	f.mu.Unlock()
	for _, id := range ids {
		f.finishExec(id, "", "", 137, nil)
	}
}

func (f *fakeDocker) ContainerWait(ctx context.Context, containerID string, condition container.WaitCondition) (<-chan container.WaitResponse, <-chan error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	statusCh := make(chan container.WaitResponse, 1)
	errCh := make(chan error, 1)
	switch {
	case f.waitErr != nil:
		errCh <- f.waitErr
	case f.waitNilErr:
		errCh <- nil
	default:
		statusCh <- container.WaitResponse{StatusCode: f.waitStatus}
	}
	return statusCh, errCh
}

func (f *fakeDocker) ContainerLogs(ctx context.Context, containerID string, options client.ContainerLogsOptions) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.logsErr != nil {
		return nil, f.logsErr
	}
	return muxLogs(f.logsStdout, f.logsStderr), nil
}

func (f *fakeDocker) ContainerList(ctx context.Context, options client.ContainerListOptions) ([]container.Summary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listOptions = options
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return slices.Clone(f.listResult), f.listErr
}

func (f *fakeDocker) ContainerExecCreate(ctx context.Context, containerID string, options client.ExecCreateOptions) (container.ExecCreateResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.execIDs = append(f.execIDs, containerID)
	info := f.physicalLocked(containerID)
	if info == nil || !info.State.Running || info.State.Paused {
		return container.ExecCreateResponse{}, errors.New("exec requires a running container")
	}
	if f.execCreateErr != nil {
		return container.ExecCreateResponse{}, f.execCreateErr
	}
	if f.execs == nil {
		f.execs = make(map[string]*fakeExec)
	}
	id := fmt.Sprintf("exec-%04d", len(f.execIDs))
	options.Cmd = slices.Clone(options.Cmd)
	f.execs[id] = &fakeExec{fakeExecRecord: fakeExecRecord{
		ID: id, ContainerID: containerID, Options: options, ExitCode: f.execInspectCode,
	}}
	return container.ExecCreateResponse{ID: id}, nil
}

func (f *fakeDocker) ContainerExecAttach(ctx context.Context, execID string, options client.ExecAttachOptions) (client.HijackedResponse, error) {
	f.mu.Lock()
	if f.attachErr != nil {
		err := f.attachErr
		f.mu.Unlock()
		return client.HijackedResponse{}, err
	}
	exec := f.execs[execID]
	if exec == nil {
		f.mu.Unlock()
		return client.HijackedResponse{}, fmt.Errorf("unknown exec %s", execID)
	}
	conn := &fakeExecConn{
		changed:   make(chan struct{}),
		drained:   make(chan struct{}),
		onRequest: func(body []byte) error { return f.recordRequest(execID, body) },
		onCancel: func() {
			f.mu.Lock()
			exec.CloseWriteCalls++
			stdout, stderr, readErr := f.attachStdout, f.attachStderr, f.cancelReadErr
			f.mu.Unlock()
			f.finishExec(execID, stdout, stderr, 137, readErr)
		},
	}
	exec.conn, exec.Attached = conn, true
	// Without stdin this is a health probe, not a supervisor request.
	probe, hook := !exec.Options.AttachStdin, f.healthProbe
	if probe {
		exec.Running = true
	}
	containerID, cmd := exec.ContainerID, slices.Clone(exec.Options.Cmd)
	f.mu.Unlock()
	if probe {
		output, code := "", 0
		if hook != nil {
			output, code = hook(ctx, containerID, cmd)
		}
		f.finishExec(execID, output, "", code, nil)
	}
	return client.HijackedResponse{Conn: conn, Reader: bufio.NewReader(conn)}, nil
}

func (f *fakeDocker) recordRequest(id string, body []byte) error {
	if !bytes.HasSuffix(body, []byte{'\n'}) || bytes.Count(body, []byte{'\n'}) != 1 {
		return errors.New("expected exactly one newline-terminated JSON request")
	}
	var request execsupervisor.Request
	if err := json.Unmarshal(body, &request); err != nil {
		return err
	}
	f.mu.Lock()
	exec := f.execs[id]
	exec.Payload, exec.Request, exec.Running = slices.Clone(body), request, true
	blocked, hook := f.attachBlocking, f.onRequest
	stdout, stderr, code := f.attachStdout, f.attachStderr, f.execInspectCode
	f.mu.Unlock()
	if hook != nil {
		hook(id, request)
	}
	if !blocked {
		f.finishExec(id, stdout, stderr, code, nil)
	}
	return nil
}

func (f *fakeDocker) backgroundExec(id, stdout, stderr string, code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	exec := f.execs[id]
	if exec.Running {
		frame := execsupervisor.Background(exec.Request.Token, code)
		exec.conn.emit(muxLogs(stdout+frame, stderr+frame), false)
	}
}

func (f *fakeDocker) finishExec(id, stdout, stderr string, code int, readErr error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	exec := f.execs[id]
	if !exec.Running {
		return
	}
	exec.Running, exec.ExitCode = false, code
	if exec.Request.Token != "" {
		stderr += execsupervisor.Completion(exec.Request.Token, code)
	}
	var output io.Reader = muxLogs(stdout, stderr)
	if readErr != nil {
		output = io.MultiReader(output, fakeErrorReader{readErr})
	}
	exec.conn.emit(output, true)
}

type fakeErrorReader struct{ err error }

func (r fakeErrorReader) Read([]byte) (int, error) { return 0, r.err }

func (f *fakeDocker) ContainerExecInspect(ctx context.Context, execID string) (client.ExecInspectResult, error) {
	f.mu.Lock()
	exec := f.execs[execID]
	if exec == nil {
		f.mu.Unlock()
		return client.ExecInspectResult{}, fmt.Errorf("unknown exec %s", execID)
	}
	exec.InspectCalls++
	status := client.ExecInspectResult{ExitCode: exec.ExitCode, Running: exec.Running}
	err, hook := f.execInspectErr, f.inspectHook
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, execID)
	}
	return status, err
}

func (f *fakeDocker) CopyToContainer(ctx context.Context, containerID, dstPath string, content io.Reader, options client.CopyToContainerOptions) error {
	f.mu.Lock()
	f.copyCalls++
	err, hook := f.copyErr, f.copyHook
	info := f.physicalLocked(containerID)
	if info == nil || !info.State.Running || info.State.Paused {
		err = errors.New("copy requires a running container")
	}
	f.mu.Unlock()
	if hook != nil {
		err = hook(ctx, containerID)
	}
	// ensureSupervisor streams a tar through io.Pipe: not consuming it would
	// fabricate a broken-pipe error, or leave its writer blocked forever.
	_, readErr := io.Copy(io.Discard, content)
	return errors.Join(err, readErr)
}

func (f *fakeDocker) CopyFromContainer(ctx context.Context, containerID, srcPath string) (io.ReadCloser, container.PathStat, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.copyFromCalls++
	f.copyFromPaths = append(f.copyFromPaths, srcPath)
	if f.copyFromErr != nil {
		return nil, container.PathStat{}, f.copyFromErr
	}
	content, ok := f.copyFromFiles[srcPath]
	if !ok {
		return nil, container.PathStat{}, fmt.Errorf("no such file %s: %w", srcPath, errdefs.ErrNotFound)
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{
		Typeflag: tar.TypeReg, Name: filepath.Base(srcPath), Mode: 0644, Size: int64(len(content)),
	}); err != nil {
		return nil, container.PathStat{}, err
	}
	if _, err := tw.Write(content); err != nil {
		return nil, container.PathStat{}, err
	}
	if err := tw.Close(); err != nil {
		return nil, container.PathStat{}, err
	}
	return io.NopCloser(&buf), container.PathStat{Name: filepath.Base(srcPath), Size: int64(len(content))}, nil
}

func (f *fakeDocker) Info(ctx context.Context) (system.Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.info, f.infoErr
}

func TestFakeDockerHealthSnapshotsAreIndependent(t *testing.T) {
	f := &fakeDocker{}
	f.mu.Lock()
	state := f.physicalLocked("computer").State
	if state.Health == nil || state.Health.Status != "healthy" {
		f.mu.Unlock()
		t.Fatal("fake containers must default to healthy")
	}
	state.Health.Status = "starting"
	state.Health.Log = []*container.HealthcheckResult{{Output: "initial probe"}, nil}
	f.mu.Unlock()

	inspected, err := f.ContainerInspect(context.Background(), "computer")
	if err != nil {
		t.Fatal(err)
	}
	snapshot := f.snapshot()
	f.mu.Lock()
	state.Health.Status = "healthy"
	state.Health.Log[0].Output = "completed probe"
	f.mu.Unlock()
	for name, copy := range map[string]*container.State{"inspect": inspected.State, "snapshot": snapshot.States["computer"]} {
		if copy.Health.Status != "starting" || copy.Health.Log[0].Output != "initial probe" || copy.Health.Log[1] != nil {
			t.Fatalf("%s shares mutable health with the Docker fixture: %+v", name, copy.Health)
		}
		copy.Health.Status = "unhealthy"
		copy.Health.Log[0].Output = "mutated snapshot"
	}
	current := f.snapshot().States["computer"]
	if current.Health.Status != "healthy" || current.Health.Log[0].Output != "completed probe" {
		t.Fatal("mutating inspect/snapshot health changed the physical container")
	}

	f.mu.Lock()
	state.Health = nil // Explicitly injected missing health must remain missing.
	f.mu.Unlock()
	inspected, err = f.ContainerInspect(context.Background(), "computer")
	if err != nil || inspected.State.Health != nil || f.snapshot().States["computer"].Health != nil {
		t.Fatalf("inspect/snapshot fabricated health for an explicit missing-health fixture: %v", err)
	}
}

func TestNewTestDockerRunnerPreservesExplicitCAFixtures(t *testing.T) {
	t.Run("nil files get a valid CA", func(t *testing.T) {
		f := &fakeDocker{}
		newTestDockerRunner(t, f)
		if _, err := validateComputerCA(f.copyFromFiles[computerCAContainerPath]); err != nil {
			t.Fatalf("runner fixture has no usable default CA: %v", err)
		}
	})
	t.Run("explicit missing CA is not filled", func(t *testing.T) {
		f := &fakeDocker{copyFromFiles: map[string][]byte{}}
		newTestDockerRunner(t, f)
		if len(f.copyFromFiles) != 0 {
			t.Fatal("runner fixture replaced explicitly missing CA")
		}
	})
	t.Run("explicit invalid CA is not replaced", func(t *testing.T) {
		f := &fakeDocker{copyFromFiles: map[string][]byte{computerCAContainerPath: []byte("invalid CA")}}
		newTestDockerRunner(t, f)
		if string(f.copyFromFiles[computerCAContainerPath]) != "invalid CA" {
			t.Fatal("runner fixture replaced explicitly invalid CA")
		}
	})
}

var errFake = errors.New("fake docker error")
