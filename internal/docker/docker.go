package docker

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"agentcomputer/internal/docker/execsupervisor"
	"agentcomputer/internal/docker/reclaim"
	"agentcomputer/internal/execopts"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/jsonstream"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sys/unix"
)

type DockerRunner struct {
	cli          dockerAPI
	pool         *ContainerPool
	instanceLock *os.File
	fixedPolicy  bool
	shutdownOnce sync.Once
	shutdownErr  error
	readyHook    atomic.Pointer[func()]
	resourcesMu  sync.Mutex
	resources    map[string]*containerResourceSample
}

// newDockerClient creates a real docker client and verifies the daemon is
// reachable. It is a package-level var so tests can substitute a fake.
var newDockerClient = func(ctx context.Context) (dockerAPI, error) {
	raw, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, fmt.Errorf("failed to create docker client: %w", err)
	}
	cli := mobyClient{cli: raw}
	if err := validateLocalDockerHost(cli.DaemonHost()); err != nil {
		_ = cli.Close()
		return nil, err
	}
	if _, err := cli.Ping(ctx); err != nil {
		_ = cli.Close()
		return nil, fmt.Errorf("docker daemon not reachable: %w", err)
	}
	return cli, nil
}

func validateLocalDockerHost(host string) error {
	if !strings.HasPrefix(host, "unix://") || strings.TrimPrefix(host, "unix://") == "" {
		return fmt.Errorf("docker computer requires a local unix Docker socket; refusing daemon %q", host)
	}
	return nil
}

func acquireInstanceLock(stateDir string) (*os.File, error) {
	if strings.TrimSpace(stateDir) == "" {
		return nil, fmt.Errorf("docker state_dir is required")
	}
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return nil, fmt.Errorf("create docker state_dir: %w", err)
	}
	if err := os.Chmod(stateDir, 0700); err != nil {
		return nil, fmt.Errorf("secure docker state_dir: %w", err)
	}
	path := filepath.Join(stateDir, "computer.lock")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("open docker instance lock: %w", err)
	}
	if err := file.Chmod(0600); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("secure docker instance lock: %w", err)
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, fmt.Errorf("docker state_dir %q is already in use by another runner", stateDir)
		}
		return nil, fmt.Errorf("lock docker state_dir: %w", err)
	}
	return file, nil
}

func NewDockerRunner(ctx context.Context, poolCfg PoolConfig) (*DockerRunner, error) {
	return openDockerRunner(ctx, poolCfg, nil)
}

// NewDockerRunnerForSettings opens only the approved Computer (or verifies
// absence for an empty ID) under the instance lock. It never recovers another
// candidate or starts, wakes, or pulls for a retained Computer.
func NewDockerRunnerForSettings(ctx context.Context, poolCfg PoolConfig, expectedID string) (*DockerRunner, error) {
	if poolCfg.Owner == "" || poolCfg.ContainerName == "" || poolCfg.Image == "" || expectedID != "" && !fullContainerID(expectedID) {
		return nil, ErrComputerChanged
	}
	return openDockerRunner(ctx, poolCfg, &expectedID)
}

func openDockerRunner(ctx context.Context, poolCfg PoolConfig, expectedID *string) (*DockerRunner, error) {
	fixedPolicy := poolCfg.Image != ""
	if poolCfg.Owner == "" {
		poolCfg.Owner = rand.Text()
	}
	lock, err := acquireInstanceLock(poolCfg.StateDir)
	if err != nil {
		return nil, err
	}
	cli, err := newDockerClient(ctx)
	if err != nil {
		_ = unix.Flock(int(lock.Fd()), unix.LOCK_UN)
		_ = lock.Close()
		return nil, err
	}
	release := func() {
		_ = cli.Close()
		_ = unix.Flock(int(lock.Fd()), unix.LOCK_UN)
		_ = lock.Close()
	}
	var status ComputerStatus
	var info container.InspectResponse
	var hasComputer bool
	if expectedID == nil {
		hasComputer, err = computerExists(ctx, cli, poolCfg.Owner)
	} else {
		p := &ContainerPool{cli: cli, cfg: poolCfg}
		status, info, _, err = p.readComputerInventory(ctx)
		if err == nil && status.ID != *expectedID {
			err = ErrComputerChanged
		}
		hasComputer = status.Exists
	}
	if err != nil {
		release()
		return nil, err
	}
	var runReclaim, recoverPolicy func(context.Context, string, string) *reclaim.Job
	if hostClient, ok := cli.(interface{ DaemonHost() string }); ok {
		host := hostClient.DaemonHost()
		runReclaim, recoverPolicy = reclaim.New(host), reclaim.Recover(host)
		if hasComputer {
			p := &ContainerPool{cli: cli, cfg: poolCfg}
			if expectedID == nil {
				status, info, _, err = p.readComputerInventory(ctx)
			}
			if err == nil && (!status.Exists || status.ID == "" || info.Config == nil || !ownedContainer(info.Config.Labels, poolCfg.Owner)) {
				err = ErrComputerChanged
			}
			if err == nil {
				recoverCtx, cancel := context.WithTimeout(ctx, cleanupTimeout)
				err = waitReclaimRecovery(recoverCtx, recoverPolicy(recoverCtx, status.ID, poolCfg.Owner))
				cancel()
			}
			if err == nil {
				id := status.ID
				status, info, _, err = p.readComputerInventory(ctx)
				if err == nil && status.ID != id {
					err = ErrComputerChanged
				}
			}
			if err != nil {
				release()
				return nil, fmt.Errorf("recover docker reclaim policy: %w", err)
			}
		}
	}
	if expectedID != nil {
		poolCfg.Policy = cloneComputerPolicy(poolCfg.Policy)
	}
	if err := prepareComputerCredentials(&poolCfg, hasComputer); err != nil {
		release()
		return nil, err
	}
	if expectedID != nil && hasComputer {
		// Verify the installed policy, not where a mutable image tag points
		// today. Refreshing that tag must not invalidate an existing Computer.
		p := &ContainerPool{cli: cli, cfg: poolCfg}
		if err := verifyExistingComputerHealth(info, status.State); err != nil {
			release()
			return nil, err
		}
		if err := p.verifyStartupComputerJournal(status.ID); err != nil {
			release()
			return nil, err
		}
		if err := p.validatePolicy(ctx, info, info.Config.Labels[imageLabel], nil); err != nil {
			release()
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}

	dr := &DockerRunner{cli: cli, pool: NewContainerPool(cli, poolCfg), instanceLock: lock, fixedPolicy: fixedPolicy}
	dr.pool.reclaim, dr.pool.recoverReclaim = runReclaim, recoverPolicy
	if expectedID != nil {
		if hasComputer {
			created, _ := time.Parse(time.RFC3339Nano, info.Created)
			dr.pool.mu.Lock()
			dr.pool.containers[computerKey] = &ManagedContainer{
				ID: status.ID, Image: poolCfg.Image, Status: status.State, CreatedAt: created, LastUsed: time.Now(),
			}
			dr.pool.mu.Unlock()
		}
	} else if err := dr.pool.RecoverExisting(ctx); err != nil {
		_ = dr.Shutdown(context.Background())
		return nil, fmt.Errorf("recover docker computer: %w", err)
	}

	return dr, nil
}

func (d *DockerRunner) EnsureImage(ctx context.Context, img string) error {
	return pullComputerImage(ctx, d.cli, img)
}

type ImagePullLayer struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Current int64  `json:"current,omitempty"`
	Total   int64  `json:"total,omitempty"`
}

func imagePullLayer(message jsonstream.Message) (ImagePullLayer, bool) {
	id := strings.TrimPrefix(message.ID, "sha256:")
	if len(id) < 12 || len(id) > 64 || strings.IndexFunc(id, func(c rune) bool {
		return !(('0' <= c && c <= '9') || ('a' <= c && c <= 'f'))
	}) >= 0 {
		return ImagePullLayer{}, false
	}
	layer := ImagePullLayer{ID: id}
	switch message.Status {
	case "Pulling fs layer", "Waiting":
		layer.Status = "waiting"
	case "Downloading", "Verifying Checksum":
		layer.Status = "downloading"
	case "Download complete":
		layer.Status = "downloaded"
	case "Extracting":
		layer.Status = "extracting"
	case "Pull complete":
		layer.Status = "complete"
	case "Already exists":
		layer.Status = "cached"
	default:
		return ImagePullLayer{}, false
	}
	p := message.Progress
	if p != nil && !p.HideCounts && (p.Units == "" || p.Units == "bytes") && p.Current >= 0 && (layer.Status == "downloading" || layer.Status == "extracting") {
		layer.Current = p.Current
		if p.Total >= p.Current {
			layer.Total = p.Total
		}
	}
	return layer, true
}

func pullComputerImage(ctx context.Context, cli dockerAPI, img string) error {
	return pullComputerImageForPlatform(ctx, cli, img, nil, nil)
}

func pullComputerImageForPlatform(ctx context.Context, cli dockerAPI, img string, platforms []ocispec.Platform, report func(ImagePullLayer)) error {
	reader, err := cli.ImagePull(ctx, img, client.ImagePullOptions{Platforms: platforms})
	if err != nil {
		return fmt.Errorf("failed to pull image %s: %w", img, err)
	}
	defer reader.Close()
	decoder := json.NewDecoder(reader)
	for {
		// Docker may return HTTP 200 and report a registry failure in the stream.
		var message struct {
			jsonstream.Message
			LegacyError string `json:"error"`
		}
		if err := decoder.Decode(&message); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err == io.EOF {
				return nil
			}
			return fmt.Errorf("failed to read image pull stream for %s: %w", img, err)
		}
		if message.LegacyError != "" || message.Error != nil {
			reason := message.LegacyError
			if message.Error != nil && message.Error.Message != "" {
				reason = message.Error.Message
			}
			if reason == "" {
				reason = "daemon reported an image pull error"
			}
			return fmt.Errorf("failed to pull image %s: %s", img, reason)
		}
		if report != nil {
			if layer, ok := imagePullLayer(message.Message); ok {
				report(layer)
			}
		}
	}
}

func (d *DockerRunner) RunBashCommand(ctx context.Context, img, command string, volumes []VolumeMount, opts *RunOptions, execution execopts.Options) (stdout, stderr string, exitCode int, err error) {
	return d.runRequest(ctx, img, volumes, opts, withExecution(execsupervisor.Request{Args: []string{"bash", "-c", command}}, execution))
}

func (d *DockerRunner) RunCode(ctx context.Context, img, code, command, fileExt string, runArgs []string, volumes []VolumeMount, opts *RunOptions, execution execopts.Options) (stdout, stderr string, exitCode int, err error) {
	name := "script" + fileExt
	args := append([]string{command}, runArgs...)
	args = append(args, execsupervisor.FileArgument+name)
	// Staging belongs to the supervisor and survives the foreground response
	// until descendants finish. Source never enters argv.
	return d.runRequestWithInterpreter(ctx, img, volumes, opts, command, withExecution(execsupervisor.Request{
		Args: args, Files: map[string]string{name: code},
	}, execution))
}

// withExecution hands the options to the in-container supervisor, which
// applies them to the user command only. They never reach Docker's
// ExecOptions, so the supervisor itself keeps the container's environment and
// directory, and the same Computer serves requests with different options.
func withExecution(request execsupervisor.Request, execution execopts.Options) execsupervisor.Request {
	request.Env = execopts.EnvList(execution.Env)
	request.WorkingDir = execution.WorkingDir
	request.SecretSensitive = execution.SecretSensitive
	return request
}

func (d *DockerRunner) AcquireComputer(ctx context.Context) (string, func(), error) {
	mc, release, err := d.pool.acquireConfigured(ctx, false)
	if err != nil {
		return "", nil, err
	}
	d.notifyComputerReady()
	return mc.ID, release, nil
}

func (d *DockerRunner) WarmComputer(ctx context.Context) (bool, error) {
	mc, release, err := d.pool.acquireConfigured(ctx, true)
	if err != nil || mc == nil {
		return false, err
	}
	defer release()
	d.notifyComputerReady()
	return true, nil
}

// RegisterLanguageProbe installs the same product-wide probe for the lifetime
// of the runner, including settings generations that retain this Computer.
func (d *DockerRunner) RegisterLanguageProbe(probe LanguageProbe) {
	d.pool.mu.Lock()
	defer d.pool.mu.Unlock()
	if d.pool.languageProbe == nil {
		d.pool.languageProbe = probe
	}
}

// LanguageInventory only reads the registered Computer; it does not inspect,
// acquire, wake, or execute anything.
func (d *DockerRunner) LanguageInventory() LanguageInventory {
	d.pool.mu.RLock()
	defer d.pool.mu.RUnlock()
	return d.pool.languageInventoryLocked(d.pool.containers[computerKey]).Clone()
}

func (p *ContainerPool) languageInventoryLocked(mc *ManagedContainer) LanguageInventory {
	if p.closed || p.recoveryErr != nil || mc != nil && (mc.Status == "quarantined" || mc.Status == "running" && mc.languageReadyErr) {
		return LanguageInventory{Status: LanguagesFailed}
	}
	if mc != nil && mc.languages != nil {
		switch mc.Status {
		case "running":
			if mc.languagesCurrent {
				return *mc.languages
			}
		case "frozen", "freezing", "exited":
			last := *mc.languages
			last.LastDetected = true
			return last
		}
	}
	return LanguageInventory{Status: LanguagesPending}
}

// RefreshRunningLanguageInventory is for startup or mode restoration of a
// retained, already-running Computer. It never starts or unpauses a container.
// Normal create, start and wake paths refresh automatically at readiness.
func (d *DockerRunner) RefreshRunningLanguageInventory(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	p := d.pool
	release, err := p.lease(ctx, computerLifecycleLease)
	if err != nil {
		return
	}
	defer release()
	p.mu.RLock()
	mc := p.containers[computerKey]
	ready := mc != nil && mc.Status == "running" && p.languageProbe != nil
	p.mu.RUnlock()
	if !ready {
		return
	}
	ctx, done, err := p.beginOperation(ctx)
	if err != nil {
		return
	}
	defer done()
	_ = p.ensureComputerReady(ctx, mc)
}

// The caller holds the lifecycle lease. Use the same supervisor, inherited
// environment, and Docker execution identity as run_code, but no user options.
func (p *ContainerPool) detectComputerLanguages(ctx context.Context, mc *ManagedContainer, started string) {
	p.mu.Lock()
	probe := p.languageProbe
	if probe == nil || mc.Status != "running" || mc.languagesCurrent && mc.languagesStarted == started {
		p.mu.Unlock()
		return
	}
	mc.languagesCurrent, mc.languageReadyErr = false, false
	p.mu.Unlock()

	inventory := probe(ctx, mc.Image, func(ctx context.Context, args []string) (string, string, int, error) {
		release, err := p.pinAdmitted(mc.ID, true)
		if err != nil {
			return "", "", 1, err
		}
		return p.execPinned(ctx, mc.ID, execsupervisor.Request{Args: args}, release)
	})
	p.mu.Lock()
	defer p.mu.Unlock()
	if ctx.Err() == nil && p.registeredLocked(mc) && mc.Status == "running" {
		mc.languages, mc.languagesStarted, mc.languagesCurrent = &inventory, started, true
	}
}

func (d *DockerRunner) ComputerRunning() bool { return d.pool.running() }

func (d *DockerRunner) PinRunningComputer() (string, func(), error) {
	d.pool.mu.RLock()
	mc := d.pool.containers[computerKey]
	d.pool.mu.RUnlock()
	if mc == nil {
		return "", nil, fmt.Errorf("computer is not running")
	}
	release, err := d.pool.pin(mc.ID)
	if err != nil {
		return "", nil, err
	}
	return mc.ID, release, nil
}

func (d *DockerRunner) SetComputerReadyHook(hook func()) {
	d.readyHook.Store(&hook)
}

func (d *DockerRunner) notifyComputerReady() {
	if hook := d.readyHook.Load(); hook != nil && *hook != nil {
		(*hook)()
	}
}

func (d *DockerRunner) WakeComputer(ctx context.Context, id string) error {
	release, err := d.pool.acquireID(ctx, id)
	if err != nil {
		return err
	}
	d.notifyComputerReady()
	release()
	return nil
}

func (d *DockerRunner) PinComputer(id string) (func(), error) {
	return d.pool.pin(id)
}

func (d *DockerRunner) SetBeforeFreeze(hook func(context.Context) error) {
	d.pool.setBeforeFreeze(hook)
}

func (d *DockerRunner) SetFreezeRollback(hook func(context.Context) error) {
	d.pool.setFreezeRollback(hook)
}

func (d *DockerRunner) SetAfterDestroy(hook func(context.Context) error) {
	d.pool.setAfterDestroy(hook)
}

func (d *DockerRunner) runRequest(ctx context.Context, img string, volumes []VolumeMount, opts *RunOptions, request execsupervisor.Request) (string, string, int, error) {
	return d.runRequestWithInterpreter(ctx, img, volumes, opts, "", request)
}

func (d *DockerRunner) runRequestWithInterpreter(ctx context.Context, img string, volumes []VolumeMount, opts *RunOptions, interpreter string, request execsupervisor.Request) (stdout, stderr string, exitCode int, err error) {
	var mc *ManagedContainer
	var release func()
	if d.fixedPolicy {
		mc, release, err = d.pool.acquireConfigured(ctx, false)
	} else {
		mc, release, err = d.pool.acquire(ctx, img, volumes, opts)
	}
	if err != nil {
		return "", "", 1, fmt.Errorf("failed to get container: %w", err)
	}
	d.notifyComputerReady()
	if interpreter != "" {
		d.pool.mu.RLock()
		probing := d.pool.languageProbe != nil
		inventory := d.pool.languageInventoryLocked(mc)
		d.pool.mu.RUnlock()
		if probing {
			if err := inventory.Require(interpreter, "the current Docker Computer"); err != nil {
				release()
				return "", "", 1, err
			}
		}
	}
	return d.pool.execPinned(ctx, mc.ID, request, release)
}

func (d *DockerRunner) ListContainers(ctx context.Context) ([]ContainerInfo, error) {
	before := d.pool.List()
	d.resourcesMu.Lock()
	for id := range d.resources {
		present := false
		for _, info := range before {
			present = present || info.ID == id
		}
		if !present {
			delete(d.resources, id)
		}
	}
	d.resourcesMu.Unlock()
	for i := range before {
		before[i].Resources = d.containerResources(ctx, before[i].ID, before[i].Status)
	}
	after := d.pool.List()
	for i := range after {
		after[i].Resources = unavailableContainerResources("sampling")
		for _, info := range before {
			if after[i].ID == info.ID && after[i].Status == info.Status {
				after[i].Resources = info.Resources
			}
		}
	}
	return after, nil
}

func (d *DockerRunner) StopContainer(ctx context.Context, id string) error {
	return d.pool.Stop(ctx, id)
}

func (d *DockerRunner) RemoveContainer(ctx context.Context, id string) error {
	return d.pool.Stop(ctx, id)
}

func (d *DockerRunner) EngineInfo(ctx context.Context) (*EngineInfo, error) {
	info, err := d.cli.Info(ctx)
	if err != nil {
		return nil, fmt.Errorf("docker info failed: %w", err)
	}
	return &EngineInfo{
		Version:          info.ServerVersion,
		APIVersion:       d.cli.ClientVersion(),
		OS:               info.OSType,
		Arch:             info.Architecture,
		Containers:       info.Containers,
		Images:           info.Images,
		CPUCount:         info.NCPU,
		MemoryTotalBytes: info.MemTotal,
	}, nil
}

func (d *DockerRunner) Shutdown(ctx context.Context) error {
	d.shutdownOnce.Do(func() {
		d.pool.Shutdown(ctx)
		d.shutdownErr = d.cli.Close()
		if d.instanceLock != nil {
			d.shutdownErr = errors.Join(d.shutdownErr,
				unix.Flock(int(d.instanceLock.Fd()), unix.LOCK_UN),
				d.instanceLock.Close(),
			)
		}
	})
	return d.shutdownErr
}

func buildContainerConfig(image string, labels map[string]string, opts *RunOptions) *container.Config {
	cfg := &container.Config{Image: image, Labels: labels}
	if opts == nil {
		return cfg
	}
	cfg.WorkingDir = opts.WorkingDir
	keys := make([]string, 0, len(opts.Env))
	for key := range opts.Env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		cfg.Env = append(cfg.Env, key+"="+opts.Env[key])
	}
	cfg.ExposedPorts = make(network.PortSet, len(opts.Ports))
	for _, mapping := range opts.Ports {
		cfg.ExposedPorts[mappingPort(mapping.ContainerPort)] = struct{}{}
	}
	return cfg
}

func buildHostConfig(volumes []VolumeMount, opts *RunOptions) *container.HostConfig {
	hostCfg := &container.HostConfig{}
	if opts != nil {
		if opts.Memory != "" {
			if memBytes, err := parseMemory(opts.Memory); err == nil {
				hostCfg.Resources.Memory = memBytes
			}
		}
		if opts.CPUs != "" {
			if nanoCPUs, err := parseCPUs(opts.CPUs); err == nil {
				hostCfg.Resources.NanoCPUs = nanoCPUs
			}
		}
		if opts.Network != "" {
			hostCfg.NetworkMode = container.NetworkMode(opts.Network)
		}
		hostCfg.PortBindings = make(network.PortMap, len(opts.Ports))
		for _, mapping := range opts.Ports {
			port := mappingPort(mapping.ContainerPort)
			hostCfg.PortBindings[port] = append(hostCfg.PortBindings[port], network.PortBinding{
				HostIP: mappingHostIP(mapping.HostIP), HostPort: strconv.Itoa(int(mapping.HostPort)),
			})
		}
	}

	var binds []string
	for _, v := range volumes {
		bind := fmt.Sprintf("%s:%s", v.HostPath, v.ContainerPath)
		if v.ReadOnly {
			bind += ":ro"
		}
		binds = append(binds, bind)
	}
	hostCfg.Binds = binds

	return hostCfg
}
