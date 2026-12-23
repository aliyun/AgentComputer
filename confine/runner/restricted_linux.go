//go:build linux

package runner

import (
	"bufio"
	"context"
	"crypto/rand"
	"debug/elf"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/aliyun/AgentComputer/confine/internal/isolationerr"
	"github.com/aliyun/AgentComputer/confine/model"
	"github.com/aliyun/AgentComputer/confine/network/address"
	"github.com/aliyun/AgentComputer/confine/network/policy"
	"github.com/aliyun/AgentComputer/confine/network/proxy"
	"github.com/aliyun/AgentComputer/confine/seccomp"
	"github.com/aliyun/AgentComputer/confine/workdir"
	"golang.org/x/sys/unix"
)

const restrictedRoot = "/.confine"

var namespaceNames = [...]string{"user", "mnt", "pid", "net", "ipc", "uts"}

type networkCheck struct {
	Version   int             `json:"version"`
	Mode      string          `json:"mode"`
	Available bool            `json:"available"`
	Checks    map[string]bool `json:"checks"`
	ErrorCode string          `json:"errorCode,omitempty"`
}

type outputQueue struct {
	chunks  chan []byte
	done    chan struct{}
	failed  chan struct{}
	pending atomic.Int64
	discard atomic.Bool
	once    sync.Once
}

func newOutputQueue(sink io.Writer) *outputQueue {
	return newOutputQueueCapacity(sink, 256)
}

func newOutputQueueCapacity(sink io.Writer, capacity int) *outputQueue {
	q := &outputQueue{chunks: make(chan []byte, capacity), done: make(chan struct{}), failed: make(chan struct{})}
	go func() {
		defer close(q.done)
		for chunk := range q.chunks {
			if !q.discard.Load() {
				n, err := sink.Write(chunk)
				if err != nil || n != len(chunk) {
					q.fail()
				}
			}
			q.pending.Add(-int64(len(chunk)))
		}
	}()
	return q
}

func (q *outputQueue) fail() {
	q.discard.Store(true)
	q.once.Do(func() { close(q.failed) })
}

func (q *outputQueue) put(data []byte) {
	if q.discard.Load() {
		return
	}
	if q.pending.Add(int64(len(data))) > 1<<20 {
		q.pending.Add(-int64(len(data)))
		q.fail()
		return
	}
	chunk := append([]byte(nil), data...)
	select {
	case q.chunks <- chunk:
	default:
		q.pending.Add(-int64(len(chunk)))
		q.fail()
	}
}

func (q *outputQueue) drain(file *os.File, done chan<- struct{}) {
	defer func() { done <- struct{}{} }()
	buffer := make([]byte, 32768)
	for {
		n, err := file.Read(buffer)
		if n > 0 {
			q.put(buffer[:n])
		}
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrClosed) {
				q.fail()
			}
			return
		}
	}
}

// A blocked writer is isolated by the one-shot CLI process, never a shared caller FD.
func finishRestrictedOutput(out, diag *outputQueue, code int) int {
	close(out.chunks)
	close(diag.chunks)
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	outDone, diagDone := out.done, diag.done
	for outDone != nil || diagDone != nil {
		select {
		case <-outDone:
			outDone = nil
		case <-diagDone:
			diagDone = nil
		case <-timer.C:
			os.Exit(125)
		}
	}
	if out.discard.Load() || diag.discard.Load() {
		return 125
	}
	return code
}

func restrictedHelperPath() (string, error) {
	dir, err := executableDir()
	if err != nil {
		return "", err
	}
	candidate := filepath.Join(dir, "confine-helper")
	info, err := os.Lstat(candidate)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 || info.Mode().Perm()&0022 != 0 {
		return "", errors.New("helper_incompatible")
	}
	parent, err := os.Stat(dir)
	if err != nil || parent.Mode().Perm()&0022 != 0 {
		return "", errors.New("helper_incompatible")
	}
	binary, err := elf.Open(candidate)
	if err != nil {
		return "", errors.New("helper_incompatible")
	}
	defer binary.Close()
	for _, segment := range binary.Progs {
		if segment.Type == elf.PT_INTERP {
			return "", errors.New("helper_incompatible")
		}
	}
	return candidate, nil
}

func pathWithin(p, root string) bool {
	return p == root || strings.HasPrefix(p, root+"/") || root == "/"
}

func validateRestrictedMounts(req Request, helper, control string) error {
	if req.Isolation.Networks != model.NetworkModeRestricted || req.NetworkPolicy == nil || req.Timeout <= 0 {
		return errors.New("policy_invalid")
	}
	if _, err := req.Isolation.Validate(); err != nil {
		return errors.New("policy_invalid")
	}
	paths := append(append([]string(nil), req.Isolation.ReadonlyPaths...), req.Isolation.WritablePaths...)
	if req.WorkingDirectory != "" {
		paths = append(paths, req.WorkingDirectory)
	}
	for _, name := range paths {
		if !filepath.IsAbs(name) {
			return errors.New("policy_invalid")
		}
		p := filepath.Clean(name)
		real, err := filepath.EvalSymlinks(name)
		if err != nil {
			return errors.New("policy_invalid")
		}
		for _, candidate := range []string{p, real} {
			for _, reserved := range []string{"/proc", "/dev", "/run", restrictedRoot, "/workspace"} {
				if pathWithin(candidate, reserved) || pathWithin(reserved, candidate) {
					return errors.New("policy_invalid")
				}
			}
			if candidate == "/tmp" || (control != "" && (pathWithin(candidate, control) || pathWithin(control, candidate))) {
				return errors.New("policy_invalid")
			}
		}
	}
	writable := append([]string(nil), req.Isolation.WritablePaths...)
	if req.WorkingDirectory != "" {
		writable = append(writable, req.WorkingDirectory)
	}
	for _, name := range writable {
		real, err := filepath.EvalSymlinks(name)
		if err != nil || pathWithin(helper, real) {
			return errors.New("policy_invalid")
		}
	}
	return nil
}

func strictNamespaceInodes() ([]string, error) {
	values := make([]string, 0, len(namespaceNames))
	for _, name := range namespaceNames {
		var stat syscall.Stat_t
		if err := syscall.Stat("/proc/self/ns/"+name, &stat); err != nil {
			return nil, err
		}
		values = append(values, strconv.FormatUint(stat.Ino, 10))
	}
	return values, nil
}

func restrictedArgs(req Request, wd *workdir.WorkDir, helper, control string, namespaces []string, mounts []restrictedMount) []string {
	args := []string{"--new-session", "--die-with-parent", "--unshare-user", "--disable-userns", "--unshare-pid", "--as-pid-1", "--unshare-net", "--unshare-ipc", "--unshare-uts", "--hostname", "confine", "--cap-drop", "ALL", "--clearenv", "--tmpfs", "/tmp"}
	appendMount := func(index int) {
		mount := mounts[index]
		flag := "--ro-bind-fd"
		if mount.Writable {
			flag = "--bind-fd"
		}
		args = append(args, flag, strconv.Itoa(6+index), mount.Target)
	}
	if mounts == nil {
		for _, p := range req.Isolation.ReadonlyPaths {
			args = append(args, "--ro-bind", p, p)
		}
		for _, p := range req.Isolation.WritablePaths {
			args = append(args, "--bind", p, p)
		}
		args = append(args, wd.BindArgs()...)
	} else {
		for i := 0; i < len(mounts)-2; i++ {
			appendMount(i)
		}
	}
	args = append(args, "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/run", "--dir", restrictedRoot)
	if mounts == nil {
		args = append(args, "--ro-bind", helper, restrictedRoot+"/helper", "--ro-bind", control, restrictedRoot+"/control")
	} else {
		appendMount(len(mounts) - 2)
		appendMount(len(mounts) - 1)
	}
	args = append(args, "--setenv", "PATH", "/usr/local/bin:/usr/bin:/bin", "--setenv", "LANG", "C.UTF-8")
	args = append(args, wd.SetenvArgs()...)
	args = append(args, wd.ChdirArgs()...)
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy"} {
		args = append(args, "--setenv", name, "http://127.0.0.1:3128")
	}
	for _, name := range []string{"NO_PROXY", "no_proxy", "ALL_PROXY", "all_proxy"} {
		args = append(args, "--setenv", name, "")
	}
	args = append(args, "--remount-ro", "/", "--seccomp", "3", "--", restrictedRoot+"/helper", "init", "4", "5", restrictedRoot+"/control/proxy.sock")
	args = append(args, namespaces...)
	args = append(args, filepath.Join(wd.IsolationPath(), scriptFileName))
	return args
}

func buildRestrictedPlan(req Request) (string, []string, *isolationerr.Error) {
	helper, err := restrictedHelperPath()
	if err != nil {
		return "", nil, isolationerr.NewSetupFailed("helper_incompatible")
	}
	if err := validateRestrictedMounts(req, helper, ""); err != nil {
		return "", nil, isolationerr.NewSetupFailed("policy_invalid")
	}
	bwrap, err := FindBwrap(req.BwrapPath)
	if err != nil {
		return "", nil, isolationerr.NewUnavailable("network_unavailable")
	}
	return bwrap, restrictedArgs(req, workdir.Describe(req.ID, req.WorkingDirectory), helper, "/tmp/<private-control>", []string{"<user>", "<mnt>", "<pid>", "<net>", "<ipc>", "<uts>"}, nil), nil
}

type readinessListener struct {
	net.Listener
	ready chan struct{}
	first bool
}

func (l *readinessListener) Accept() (net.Conn, error) {
	if !l.first {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		buffer := make([]byte, len("CONFINE-READY 1\n"))
		_, err = io.ReadFull(conn, buffer)
		if err == nil && string(buffer) == "CONFINE-READY 1\n" {
			_, err = io.WriteString(conn, "CONFINE-READY 1\n")
		} else {
			err = errors.New("relay_lost")
		}
		conn.Close()
		if err != nil {
			return nil, err
		}
		l.first = true
		close(l.ready)
	}
	return l.Listener.Accept()
}

func restrictedStdioAllowed(fds []int) bool {
	for _, fd := range fds {
		var info unix.Stat_t
		if unix.Fstat(fd, &info) != nil {
			return false
		}
		switch info.Mode & unix.S_IFMT {
		case unix.S_IFREG, unix.S_IFIFO:
		case unix.S_IFCHR:
			if info.Rdev == unix.Mkdev(1, 3) {
				continue
			}
			if _, err := unix.IoctlGetTermios(fd, unix.TCGETS); err != nil {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func cleanIsolationEnv() []string {
	return []string{"PATH=/usr/local/bin:/usr/bin:/bin", "LANG=C.UTF-8"}
}

func writeRestrictedScript(directory *os.File, script string) error {
	dirfd := int(directory.Fd())
	fd, err := unix.Openat(dirfd, scriptFileName, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err == nil {
		var stat unix.Stat_t
		err = unix.Fstat(fd, &stat)
		unix.Close(fd)
		if err != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Nlink != 1 || stat.Uid != uint32(os.Geteuid()) {
			return errors.New("policy_invalid")
		}
	} else if !errors.Is(err, unix.ENOENT) {
		return err
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	name := ".confine-script-" + hex.EncodeToString(random[:])
	fd, err = unix.Openat(dirfd, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	defer unix.Unlinkat(dirfd, name, 0)
	file := os.NewFile(uintptr(fd), name)
	_, err = io.WriteString(file, script)
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return unix.Renameat(dirfd, name, dirfd, scriptFileName)
}

func boundedRestrictedCleanup(cleanup func() bool, budget time.Duration) bool {
	done := make(chan bool, 1)
	go func() { done <- cleanup() }()
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case result := <-done:
		return result
	case <-timer.C:
		return false
	}
}

type restrictedFileOps struct {
	validate       func(Request, string, string) error
	prepareWorkdir func(string, string) (*workdir.WorkDir, *isolationerr.Error)
	pin            func(Request, *workdir.WorkDir, string, string) ([]restrictedMount, error)
	cleanWorkdir   func(*workdir.WorkDir) error
	removeControl  func(string) error
}

type restrictedFiles struct {
	control string
	wd      *workdir.WorkDir
	mounts  []restrictedMount
	ops     restrictedFileOps
}

func (files *restrictedFiles) prepare(req Request, helper string) (int, string) {
	if err := files.ops.validate(req, helper, files.control); err != nil {
		return files.afterCleanup(2, "policy_invalid")
	}
	wd, setupErr := files.ops.prepareWorkdir("network", req.WorkingDirectory)
	files.wd = wd
	if setupErr != nil {
		return files.afterCleanup(125, "network_unavailable")
	}
	mounts, err := files.ops.pin(req, files.wd, helper, files.control)
	if err != nil {
		return files.afterCleanup(2, "policy_invalid")
	}
	files.mounts = mounts
	return 0, ""
}

func (files *restrictedFiles) cleanup() bool {
	// All file removals share one deadline, even before workdir preparation.
	return boundedRestrictedCleanup(func() bool {
		a, b := files.ops.cleanWorkdir(files.wd), files.ops.removeControl(files.control)
		return a == nil && b == nil
	}, 3*time.Second)
}

func (files *restrictedFiles) afterCleanup(code int, failure string) (int, string) {
	if !files.cleanup() {
		return 125, "cleanup_incomplete"
	}
	return code, failure
}

func newRestrictedCheck() networkCheck {
	return networkCheck{Version: 1, Mode: "restricted", Checks: map[string]bool{"namespaces": false, "workloadFilter": false, "helperProtocol": false, "relay": false, "controlIsolation": false}}
}

// Trusted READY follows successful namespace, isolation, and workload-filter checks.
func (check *networkCheck) observeHelperReady() bool {
	if check == nil || check.Checks == nil {
		return false
	}
	for _, name := range []string{"namespaces", "workloadFilter", "helperProtocol", "controlIsolation"} {
		if check.Checks[name] {
			return false
		}
	}
	for _, name := range []string{"namespaces", "workloadFilter", "helperProtocol", "controlIsolation"} {
		check.Checks[name] = true
	}
	return true
}

// The readinessListener signals only after the relay challenge response succeeds.
func (check *networkCheck) observeRelayReady() bool {
	if check == nil || check.Checks == nil || check.Checks["relay"] {
		return false
	}
	check.Checks["relay"] = true
	return true
}

func (check *networkCheck) prepared() bool {
	return check != nil && check.Checks["namespaces"] && check.Checks["workloadFilter"] &&
		check.Checks["helperProtocol"] && check.Checks["relay"] && check.Checks["controlIsolation"]
}

func finishRestrictedCheck(out, diag *outputQueue, check *networkCheck, code int, failure string) int {
	if check != nil {
		check.Available = check.prepared() && failure == "" && code == 0
		check.ErrorCode = failure
		data, _ := json.Marshal(check)
		out.put(append(data, '\n'))
	}
	if failure != "" {
		diag.put([]byte("confine: " + failure + "\n"))
	}
	return finishRestrictedOutput(out, diag, code)
}

func RestrictedInputError(stdout, stderr io.Writer, checkOnly bool) int {
	out, diag := newOutputQueue(stdout), newOutputQueue(stderr)
	var check *networkCheck
	if checkOnly {
		value := newRestrictedCheck()
		check = &value
	}
	return finishRestrictedCheck(out, diag, check, 2, "policy_invalid")
}

func RunRestrictedCLI(req Request, checkOnly bool) int {
	return runRestrictedCLI(req, checkOnly, net.Listen)
}

func runRestrictedCLI(req Request, checkOnly bool, listen func(string, string) (net.Listener, error)) int {
	if req.Stdout != os.Stdout || req.Stderr != os.Stderr {
		return 125
	}
	out, diag := newOutputQueue(os.Stdout), newOutputQueue(os.Stderr)
	checks := newRestrictedCheck()
	var check *networkCheck
	if checkOnly {
		check = &checks
	}
	finish := func(code int, failure string) int {
		return finishRestrictedCheck(out, diag, check, code, failure)
	}
	if !restrictedStdioAllowed([]int{0, 1, 2}) {
		return finish(125, "network_unavailable")
	}
	helper, err := restrictedHelperPath()
	if err != nil {
		return finish(125, "helper_incompatible")
	}
	if err := validateRestrictedMounts(req, helper, ""); err != nil {
		return finish(2, "policy_invalid")
	}
	startup, cancelStartup := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelStartup()
	versionCommand := exec.CommandContext(startup, helper, "--version")
	versionCommand.Env = cleanIsolationEnv()
	versionOutput, err := versionCommand.Output()
	if err != nil || string(versionOutput) != "confine-helper 1\n" {
		return finish(125, "helper_incompatible")
	}
	bwrap, err := FindBwrap(req.BwrapPath)
	if err != nil {
		return finish(125, "network_unavailable")
	}
	inodes, err := strictNamespaceInodes()
	if err != nil {
		return finish(125, "network_unavailable")
	}
	control, err := os.MkdirTemp("/tmp", "confine-network-")
	if err != nil {
		return finish(125, "network_unavailable")
	}
	resources := restrictedFiles{control: control, ops: restrictedFileOps{
		validate:       validateRestrictedMounts,
		prepareWorkdir: workdir.Prepare,
		pin:            pinRestrictedMounts,
		cleanWorkdir:   (*workdir.WorkDir).Cleanup,
		removeControl:  os.RemoveAll,
	}}
	if code, failure := resources.prepare(req, helper); code != 0 {
		return finish(code, failure)
	}
	wd, mounts := resources.wd, resources.mounts
	finishAfterCleanup := func(code int, failure string) int {
		return finish(resources.afterCleanup(code, failure))
	}
	closeMounts := func() {
		for _, mount := range mounts {
			mount.File.Close()
		}
	}
	defer closeMounts()
	if !checkOnly {
		if err := writeRestrictedScript(mounts[len(mounts)-3].File, req.Script); err != nil {
			return finishAfterCleanup(125, "policy_invalid")
		}
	}
	listener, err := listen("unix", filepath.Join(control, "proxy.sock"))
	if err != nil {
		return finishAfterCleanup(125, "network_unavailable")
	}
	if err := os.Chmod(filepath.Join(control, "proxy.sock"), 0600); err != nil {
		listener.Close()
		return finishAfterCleanup(125, "network_unavailable")
	}
	readyListener := &readinessListener{Listener: listener, ready: make(chan struct{})}
	dialer := address.NewDialer([]*policy.Policy{req.NetworkPolicy})
	server := proxy.New(dialer.DialContext)
	proxyStopped := make(chan error, 1)
	go func() { proxyStopped <- server.Serve(readyListener) }()
	filter, err := seccomp.CreateSeccompFd()
	if err != nil {
		server.Close()
		return finishAfterCleanup(125, "network_unavailable")
	}
	defer filter.Close()
	var files []*os.File
	pipe := func() (*os.File, *os.File, error) {
		r, w, err := os.Pipe()
		if err == nil {
			files = append(files, r, w)
		}
		return r, w, err
	}
	controlR, controlW, err := pipe()
	if err != nil {
		server.Close()
		return finishAfterCleanup(125, "network_unavailable")
	}
	statusR, statusW, err := pipe()
	if err != nil {
		for _, f := range files {
			f.Close()
		}
		server.Close()
		return finishAfterCleanup(125, "network_unavailable")
	}
	stdoutR, stdoutW, err := pipe()
	if err != nil {
		for _, f := range files {
			f.Close()
		}
		server.Close()
		return finishAfterCleanup(125, "network_unavailable")
	}
	stderrR, stderrW, err := pipe()
	if err != nil {
		for _, f := range files {
			f.Close()
		}
		server.Close()
		return finishAfterCleanup(125, "network_unavailable")
	}
	defer func() {
		for _, f := range files {
			f.Close()
		}
	}()
	command := exec.Command(bwrap, restrictedArgs(req, wd, helper, control, inodes, mounts)...)
	command.Env = cleanIsolationEnv()
	command.Stdin = os.Stdin
	command.Stdout, command.Stderr = stdoutW, stderrW
	command.ExtraFiles = []*os.File{filter, controlR, statusW}
	for _, mount := range mounts {
		command.ExtraFiles = append(command.ExtraFiles, mount.File)
	}
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	// Linux parent-death signals follow the creating thread's lifetime.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := command.Start(); err != nil {
		server.Close()
		return finishAfterCleanup(125, "network_unavailable")
	}
	closeMounts()
	controlR.Close()
	statusW.Close()
	stdoutW.Close()
	stderrW.Close()
	drained := make(chan struct{}, 2)
	go out.drain(stdoutR, drained)
	go diag.drain(stderrR, drained)
	waited := make(chan error, 1)
	go func() { waited <- command.Wait() }()
	messages := make(chan string, 16)
	readContext, cancelRead := context.WithCancel(context.Background())
	defer cancelRead()
	go func() {
		defer close(messages)
		scanner := bufio.NewScanner(statusR)
		scanner.Buffer(make([]byte, 128), 128)
		for scanner.Scan() {
			select {
			case messages <- scanner.Text():
			case <-readContext.Done():
				return
			}
		}
		if scanner.Err() != nil {
			select {
			case messages <- "ERROR 1 helper_incompatible":
			case <-readContext.Done():
			}
		}
	}()
	writes := make(chan string, 8)
	writeFailure := make(chan struct{}, 1)
	go func() {
		for text := range writes {
			if _, err := io.WriteString(controlW, text); err != nil {
				select {
				case writeFailure <- struct{}{}:
				default:
				}
				return
			}
		}
	}()
	send := func(text string) bool {
		select {
		case writes <- text:
			return true
		default:
			return false
		}
	}
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)
	heartbeat := time.NewTicker(time.Second)
	defer heartbeat.Stop()
	lastPong := time.Now()
	var execution, cleanupDeadline <-chan time.Time
	var executionTimer, cleanupTimer *time.Timer
	defer func() {
		if cleanupTimer != nil {
			cleanupTimer.Stop()
		}
	}()
	beginCleanupDeadline := func() {
		if cleanupTimer == nil {
			cleanupTimer = time.NewTimer(5 * time.Second)
			cleanupDeadline = cleanupTimer.C
		}
	}
	var failure, terminalFailure string
	code, execSeen, readySeen, cleanSeen, exitSeen, processDone := 0, false, false, false, false, false
	var waitErr error
	startupDone := startup.Done()
	proxyReady := readyListener.ready
	released := false
	release := func() {
		if startup.Err() != nil {
			failure = "startup_timeout"
			return
		}
		if checks.prepared() && !released {
			released = true
			if checkOnly {
				if !send("CHECK 1\n") {
					failure = "owner_lost"
				}
			} else {
				if !send("GO 1\n") {
					failure = "owner_lost"
				}
			}
		}
	}
	for failure == "" && !(cleanSeen && processDone && messages == nil) {
		select {
		case <-proxyReady:
			proxyReady = nil
			if !checks.observeRelayReady() {
				failure = "control_protocol_invalid"
				continue
			}
			release()
		case message, ok := <-messages:
			if !ok {
				messages = nil
				if !cleanSeen {
					failure = terminalFailure
					if failure == "" {
						failure = "relay_lost"
					}
				} else if waitErr != nil {
					failure = "relay_lost"
				}
				continue
			}
			switch {
			case strings.HasPrefix(message, "READY"):
				if message != "READY 1" || readySeen || released || !checks.observeHelperReady() {
					failure = "control_protocol_invalid"
					continue
				}
				readySeen = true
				release()
			case message == "PONG 1":
				lastPong = time.Now()
			case message == "EXEC 1" && checks.prepared() && released && !execSeen && !checkOnly:
				if startup.Err() != nil {
					failure = "startup_timeout"
					continue
				}
				execSeen = true
				cancelStartup()
				startupDone = nil
				executionTimer = time.NewTimer(time.Duration(req.Timeout) * time.Second)
				defer executionTimer.Stop()
				execution = executionTimer.C
			case strings.HasPrefix(message, "EXIT 1 ") && execSeen && !exitSeen:
				n, err := strconv.Atoi(strings.TrimPrefix(message, "EXIT 1 "))
				if err != nil || n < 0 || n > 255 {
					failure = "helper_incompatible"
					continue
				}
				code, exitSeen = n, true
				execution = nil
				beginCleanupDeadline()
			case message == "CLEAN 1" && checks.prepared() && released && (checkOnly || exitSeen):
				if checkOnly && startup.Err() != nil {
					failure = "startup_timeout"
					continue
				}
				cleanSeen = true
				cancelStartup()
				startupDone = nil
				beginCleanupDeadline()
			case strings.HasPrefix(message, "ERROR 1 "):
				failure = helperErrorCode(strings.TrimPrefix(message, "ERROR 1 "))
			default:
				failure = "helper_incompatible"
			}
		case waitErr = <-waited:
			processDone = true
			waited = nil
			beginCleanupDeadline()
			if waitErr != nil {
				if terminalFailure == "" {
					terminalFailure = "relay_lost"
				}
				if messages == nil {
					failure = terminalFailure
				}
			}
		case <-startupDone:
			failure = "startup_timeout"
		case <-execution:
			failure, code = "execution_timeout", 124
		case <-cleanupDeadline:
			failure, code = terminalFailure, 125
			if failure == "" {
				failure = "cleanup_incomplete"
			}
		case <-heartbeat.C:
			if terminalFailure == "" && !processDone && !cleanSeen && (time.Since(lastPong) > 5*time.Second || !send("PING 1\n")) {
				failure = "owner_lost"
			}
		case <-signals:
			failure = "interrupted"
		case <-out.failed:
			failure = "output_backpressure"
		case <-diag.failed:
			failure = "output_backpressure"
		case <-writeFailure:
			writeFailure = nil
			if !processDone && !cleanSeen {
				terminalFailure = "owner_lost"
				beginCleanupDeadline()
			}
		case <-proxyStopped:
			failure = "relay_lost"
		}
	}
	listener.Close()
	if failure != "" && !processDone {
		send("STOP 1\n")
		grace := time.NewTimer(2 * time.Second)
		select {
		case waitErr = <-waited:
			processDone = true
		case <-grace.C:
			syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
			command.Process.Kill()
		}
		grace.Stop()
	}
	server.Close()
	controlW.Close()
	close(writes)
	if !processDone {
		timer := time.NewTimer(3 * time.Second)
		select {
		case waitErr = <-waited:
			processDone = true
		case <-timer.C:
		}
		timer.Stop()
	}
	cancelRead()
	statusR.Close()
	if !processDone {
		failure = "cleanup_incomplete"
	} else if !resources.cleanup() {
		failure = "cleanup_incomplete"
	}
	drainTimer := time.NewTimer(time.Second)
	for count := 0; count < 2; count++ {
		select {
		case <-drained:
		case <-drainTimer.C:
			stdoutR.Close()
			stderrR.Close()
			for ; count < 2; count++ {
				<-drained
			}
			if failure == "" {
				failure = "output_backpressure"
			}
		}
	}
	drainTimer.Stop()
	if failure != "" && failure != "execution_timeout" {
		code = 125
	}
	if failure == "" && (!cleanSeen || waitErr != nil) {
		failure, code = "cleanup_incomplete", 125
	}
	return finish(code, failure)
}

func helperErrorCode(code string) string {
	switch code {
	case "network_unavailable", "helper_incompatible", "startup_timeout", "relay_lost", "owner_lost", "cleanup_incomplete":
		return code
	default:
		return "helper_incompatible"
	}
}
