//go:build linux

package runner

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/aliyun/AgentComputer/confine/managed"
	"github.com/aliyun/AgentComputer/confine/network/address"
	"github.com/aliyun/AgentComputer/confine/network/policy"
	"github.com/aliyun/AgentComputer/confine/network/proxy"
	"github.com/aliyun/AgentComputer/confine/seccomp"
)

// Unlike the ordinary CLI's burst-discard queue, managed output applies bounded
// backpressure. Thirty queued 32KiB chunks, one in flight and one producer chunk
// stay within 1MiB pending bytes; total observed output is not capped here.
func drainManagedOutput(q *outputQueue, file *os.File, done chan<- struct{}) {
	defer func() { done <- struct{}{} }()
	buffer := make([]byte, 32768)
	for {
		n, err := file.Read(buffer)
		if n > 0 && !q.discard.Load() {
			chunk := append([]byte(nil), buffer[:n]...)
			q.pending.Add(int64(n))
			sent := false
			select {
			case q.chunks <- chunk:
				sent = true
			default:
				timer := time.NewTimer(time.Second)
				select {
				case q.chunks <- chunk:
					sent = true
				case <-q.failed:
				case <-timer.C:
					q.fail()
				}
				timer.Stop()
			}
			if !sent {
				q.pending.Add(-int64(n))
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				q.fail()
			}
			return
		}
	}
}

func managedWorkloadFD(spec managed.Spec) (*os.File, error) {
	env := map[string]string{"PATH": "/usr/local/bin:/usr/bin:/bin", "LANG": "C.UTF-8", "HOME": "/workspace", "PWD": spec.Workload.Cwd, "TMPDIR": "/workspace", "GOTMPDIR": "/workspace", "GOCACHE": "/workspace/.gocache"}
	if spec.EffectiveSpec.Network.Mode == "restricted" {
		for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
			env[key] = "http://127.0.0.1:3128"
		}
		for _, key := range []string{"NO_PROXY", "no_proxy", "ALL_PROXY", "all_proxy"} {
			env[key] = ""
		}
	}
	for key, value := range spec.Workload.Env {
		env[key] = value
	}
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var data bytes.Buffer
	data.WriteString("CFMW0001")
	binary.Write(&data, binary.LittleEndian, uint32(len(spec.Workload.Argv)))
	binary.Write(&data, binary.LittleEndian, uint32(len(env)))
	data.WriteString(spec.Workload.Cwd)
	data.WriteByte(0)
	for _, arg := range spec.Workload.Argv {
		data.WriteString(arg)
		data.WriteByte(0)
	}
	for _, key := range keys {
		data.WriteString(key + "=" + env[key])
		data.WriteByte(0)
	}
	fd, err := unix.MemfdCreate("confine-workload", unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "confine-workload")
	if _, err = file.Write(data.Bytes()); err == nil {
		_, err = unix.FcntlInt(file.Fd(), unix.F_ADD_SEALS, unix.F_SEAL_SEAL|unix.F_SEAL_SHRINK|unix.F_SEAL_GROW|unix.F_SEAL_WRITE)
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

type managedControl struct {
	conn   net.Conn
	frames chan managed.Message
	failed chan string
	done   chan struct{}
}

func openManagedControl(fd int) (*managedControl, error) {
	if fd != 3 {
		return nil, errors.New("control_protocol_invalid")
	}
	if domain, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_DOMAIN); err != nil || domain != unix.AF_UNIX {
		return nil, errors.New("control_protocol_invalid")
	}
	if kind, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_TYPE); err != nil || kind != unix.SOCK_STREAM {
		return nil, errors.New("control_protocol_invalid")
	}
	file := os.NewFile(uintptr(fd), "managed-control")
	conn, err := net.FileConn(file)
	file.Close()
	if err != nil {
		return nil, err
	}
	c := &managedControl{conn: conn, frames: make(chan managed.Message, 16), failed: make(chan string, 1), done: make(chan struct{})}
	go func() {
		defer close(c.failed)
		reader := bufio.NewReaderSize(conn, managed.MaxFrameBytes+1)
		for {
			conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			line, err := reader.ReadSlice('\n')
			if len(line) > managed.MaxFrameBytes || errors.Is(err, bufio.ErrBufferFull) {
				c.failed <- "control_protocol_invalid"
				return
			}
			if err != nil {
				c.failed <- "control_lost"
				return
			}
			msg, err := managed.ParseMessage(line[:len(line)-1])
			if err != nil {
				c.failed <- "control_protocol_invalid"
				return
			}
			select {
			case c.frames <- msg:
			case <-c.done:
				return
			}
		}
	}()
	return c, nil
}

func (c *managedControl) send(msg managed.Message) bool {
	data, err := json.Marshal(msg)
	if err != nil || len(data)+1 > managed.MaxFrameBytes {
		return false
	}
	c.conn.SetWriteDeadline(time.Now().Add(time.Second))
	data = append(data, '\n')
	for len(data) > 0 {
		n, err := c.conn.Write(data)
		if err != nil || n == 0 {
			return false
		}
		data = data[n:]
	}
	return true
}

// RunManagedCLI is an independent one-shot owner. It never calls the legacy
// CLI runner, creates unregistered temporary directories, or exits the caller.
// The service still owns directory deletion, final stream drain, and Wait.
func RunManagedCLI(spec managed.Spec, controlFD int, stdout, stderr io.Writer) int {
	began := time.Now()
	control, err := openManagedControl(controlFD)
	if err != nil {
		return 1
	}
	defer func() { close(control.done); control.conn.Close() }()
	result := managed.NewMessage("finished", spec.ExecutionID)
	no := false
	result.Started = &no
	result.TerminationReason = "setup_failed"
	result.CleanupComplete = true
	finish := func(code string) int {
		if !result.CleanupComplete {
			code = "cleanup_incomplete"
		}
		if code != "" {
			result.ErrorCode = &code
		}
		if !control.send(result) {
			return 1
		}
		return 0
	}
	// Exported callers receive exactly the same strict validation as the CLI.
	data, err := json.Marshal(spec)
	if err != nil {
		return finish("managed_spec_invalid")
	}
	if spec, err = managed.ParseSpec(data); err != nil {
		return finish("managed_spec_invalid")
	}
	helper, err := restrictedHelperPath()
	if err != nil {
		return finish("helper_incompatible")
	}
	bwrap, err := FindBwrap(spec.BwrapPath)
	if err != nil {
		return finish("backend_unavailable")
	}
	files, err := pinManagedMounts(spec, helper, bwrap)
	if err != nil {
		return finish("invalid_filesystem")
	}
	defer files.close()
	inodes, err := strictNamespaceInodes()
	if err != nil {
		return finish("backend_unavailable")
	}
	var server *proxy.Server
	var listener net.Listener
	var proxyReady <-chan struct{}
	var proxyStopped <-chan error
	var checks *networkCheck
	if spec.EffectiveSpec.Network.Mode == "restricted" {
		value := newRestrictedCheck()
		checks = &value
		name, err := files.createRelay()
		if err != nil {
			return finish("network_unavailable")
		}
		listener, err = net.Listen("unix", name)
		if err != nil {
			result.CleanupComplete = files.removeRelay()
			return finish("network_unavailable")
		}
		listener.(*net.UnixListener).SetUnlinkOnClose(false)
		if err := os.Chmod(name, 0600); err != nil {
			listener.Close()
			result.CleanupComplete = files.removeRelay()
			return finish("network_unavailable")
		}
		p, _ := policy.Parse(spec.EffectiveSpec.Network.Policy)
		dialer := address.NewDialer([]*policy.Policy{p})
		server = proxy.New(dialer.DialContext)
		ready := &readinessListener{Listener: listener, ready: make(chan struct{})}
		proxyReady = ready.ready
		stopped := make(chan error, 1)
		proxyStopped = stopped
		go func() { stopped <- server.Serve(ready) }()
	}
	proxyCleanup := make(chan bool, 1)
	proxyClosing := false
	startProxyCleanup := func() {
		if proxyClosing {
			return
		}
		proxyClosing = true
		go func() {
			if listener != nil {
				listener.Close()
			}
			if server != nil {
				server.Close()
			}
			proxyCleanup <- true
		}()
	}
	closeProxy := func() bool {
		startProxyCleanup()
		timer := time.NewTimer(time.Second)
		defer timer.Stop()
		select {
		case <-proxyCleanup:
			return files.removeRelay()
		case <-timer.C:
			return false
		}
	}
	filter, err := seccomp.CreateSeccompFd()
	if err != nil {
		result.CleanupComplete = closeProxy()
		return finish("seccomp_failed")
	}
	defer filter.Close()
	payload, err := managedWorkloadFD(spec)
	if err != nil {
		result.CleanupComplete = closeProxy()
		return finish("workload_setup_failed")
	}
	defer payload.Close()
	var pipes []*os.File
	defer func() {
		for _, file := range pipes {
			file.Close()
		}
	}()
	pipe := func() (*os.File, *os.File) {
		r, w, err := os.Pipe()
		if err != nil {
			return nil, nil
		}
		pipes = append(pipes, r, w)
		return r, w
	}
	controlR, controlW := pipe()
	statusR, statusW := pipe()
	outR, outW := pipe()
	errR, errW := pipe()
	if controlR == nil || statusR == nil || outR == nil || errR == nil {
		result.CleanupComplete = closeProxy()
		return finish("backend_unavailable")
	}
	if unix.SetNonblock(int(controlW.Fd()), true) != nil {
		result.CleanupComplete = closeProxy()
		return finish("backend_unavailable")
	}
	sendHelper := func(text string) bool {
		n, err := unix.Write(int(controlW.Fd()), []byte(text))
		return err == nil && n == len(text)
	}
	null, err := os.OpenFile("/dev/null", os.O_RDWR, 0)
	if err != nil {
		result.CleanupComplete = closeProxy()
		return finish("backend_unavailable")
	}
	defer null.Close()
	command := exec.Command(bwrap, managedArgs(spec, inodes, files.mounts)...)
	command.Env = cleanIsolationEnv()
	command.Stdin, command.Stdout, command.Stderr = null, null, null
	command.ExtraFiles = []*os.File{filter, controlR, statusW, payload, outW, errW}
	for _, mount := range files.mounts {
		command.ExtraFiles = append(command.ExtraFiles, mount.File)
	}
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	// Linux ties Pdeathsig to the creating thread, not merely the Go process.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := command.Start(); err != nil {
		result.CleanupComplete = closeProxy()
		return finish("backend_unavailable")
	}
	result.TerminationReason = ""
	controlR.Close()
	statusW.Close()
	outW.Close()
	errW.Close()
	out, diag := newOutputQueueCapacity(stdout, 30), newOutputQueueCapacity(stderr, 30)
	drained := make(chan struct{}, 2)
	go drainManagedOutput(out, outR, drained)
	go drainManagedOutput(diag, errR, drained)
	waited := make(chan error, 1)
	go func() { waited <- command.Wait() }()
	messages := make(chan string, 16)
	readerDone := make(chan struct{})
	defer close(readerDone)
	go func() {
		defer close(messages)
		scanner := bufio.NewScanner(statusR)
		scanner.Buffer(make([]byte, 128), 128)
		for scanner.Scan() {
			select {
			case messages <- scanner.Text():
			case <-readerDone:
				return
			}
		}
		if scanner.Err() != nil {
			select {
			case messages <- "ERROR 1 control_protocol_invalid":
			case <-readerDone:
			}
		}
	}()
	executionTimer := time.NewTimer(maxManagedDuration(time.Duration(spec.ExecutionTimeoutMillis)*time.Millisecond - time.Since(began)))
	defer executionTimer.Stop()
	startupTimer := time.NewTimer(maxManagedDuration(15*time.Second - time.Since(began)))
	defer startupTimer.Stop()
	var execution, startup <-chan time.Time = executionTimer.C, startupTimer.C
	heartbeat := time.NewTicker(time.Second)
	defer heartbeat.Stop()
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer signal.Stop(signals)
	// Go otherwise exits on a broken stdout/stderr pipe before private finished
	// facts can be delivered. The queue's actual EPIPE chooses output_incomplete;
	// SIGPIPE from a helper control write must not masquerade as output failure.
	pipeSignals := make(chan os.Signal, 1)
	signal.Notify(pipeSignals, syscall.SIGPIPE)
	defer signal.Stop(pipeSignals)
	lastService, lastHelper := began, time.Now()
	serviceFailed := control.failed
	outFailed, diagFailed := out.failed, diag.failed
	readySeen, released, execSeen, cleanSeen, processDone := false, false, false, false, false
	var waitErr error
	var fault string
	var cleanupDeadline, killDeadline <-chan time.Time
	var cleanupTimer, killTimer *time.Timer
	var finalizingBegan time.Time
	defer func() {
		if cleanupTimer != nil {
			cleanupTimer.Stop()
			killTimer.Stop()
		}
	}()
	beginFinalizing := func(reason string) {
		if result.TerminationReason == "" && reason != "" {
			result.TerminationReason = reason
		}
		if cleanupTimer != nil {
			return
		}
		finalizingBegan = time.Now()
		startProxyCleanup()
		execution, startup = nil, nil
		cleanupTimer = time.NewTimer(8 * time.Second)
		killTimer = time.NewTimer(6 * time.Second)
		cleanupDeadline, killDeadline = cleanupTimer.C, killTimer.C
	}
	terminate := func(reason, code string) {
		if code != "" {
			fault = higherManagedFault(fault, code)
		}
		beginFinalizing(reason)
		if !cleanSeen && !processDone {
			sendHelper("STOP 1\n")
		}
	}
	markStarted := func() {
		value := true
		result.Started = &value
		execSeen = true
		startup = nil
		msg := managed.NewMessage("started", spec.ExecutionID)
		msg.Started = &value
		if !control.send(msg) {
			terminate("engine_failure", "control_lost")
		}
	}
	for !(processDone && messages == nil) {
		select {
		case msg := <-control.frames:
			if msg.ExecutionID != spec.ExecutionID {
				terminate("engine_failure", "control_protocol_invalid")
				continue
			}
			if time.Since(lastService) >= 5*time.Second {
				terminate("engine_failure", "control_lost")
				continue
			}
			lastService = time.Now()
			switch msg.Type {
			case "heartbeat":
			case "cancel":
				if cleanupTimer == nil {
					terminate(msg.TerminationReason, "")
				}
			case "start":
				if !managedReadinessPrepared(readySeen, checks) || released || cleanupTimer != nil {
					terminate("engine_failure", "control_protocol_invalid")
					continue
				}
				// Drain queued frames before releasing GO, matching helper gate behavior.
				cancelled := false
				for len(control.frames) > 0 {
					next := <-control.frames
					if next.ExecutionID != spec.ExecutionID || (next.Type != "cancel" && next.Type != "heartbeat") {
						terminate("engine_failure", "control_protocol_invalid")
						cancelled = true
						break
					}
					if next.Type == "cancel" {
						terminate(next.TerminationReason, "")
						cancelled = true
						break
					}
				}
				if cancelled {
					continue
				}
				select {
				case code := <-serviceFailed:
					serviceFailed = nil
					terminate("engine_failure", code)
					continue
				default:
				}
				if !time.Now().Before(began.Add(time.Duration(spec.ExecutionTimeoutMillis) * time.Millisecond)) {
					terminate("execution_timeout", "")
					continue
				}
				released = true
				result.Started = nil
				if !sendHelper("GO 1\n") {
					terminate("engine_failure", "helper_lost")
				}
			default:
				terminate("engine_failure", "control_protocol_invalid")
			}
		case code := <-serviceFailed:
			serviceFailed = nil
			if cleanupTimer == nil {
				terminate("engine_failure", code)
			}
		case <-proxyReady:
			proxyReady = nil
			if !checks.observeRelayReady() {
				terminate("engine_failure", "control_protocol_invalid")
				continue
			}
			if managedReadinessPrepared(readySeen, checks) && cleanupTimer == nil && !control.send(managed.NewMessage("ready", spec.ExecutionID)) {
				terminate("engine_failure", "control_lost")
			}
		case text, ok := <-messages:
			if !ok {
				messages = nil
				if !cleanSeen {
					terminate("engine_failure", "helper_lost")
				}
				continue
			}
			switch {
			case text == "READY 1":
				if readySeen || released || (checks != nil && !checks.observeHelperReady()) {
					terminate("engine_failure", "control_protocol_invalid")
					continue
				}
				readySeen = true
				if managedReadinessPrepared(readySeen, checks) && cleanupTimer == nil && !control.send(managed.NewMessage("ready", spec.ExecutionID)) {
					terminate("engine_failure", "control_lost")
				}
			case text == "PONG 1":
				lastHelper = time.Now()
			case text == "NOTSTARTED 1" && !execSeen:
				result.Started = &no
			case text == "EXEC 1" && released && !execSeen:
				markStarted()
			case strings.HasPrefix(text, "EXIT 1 ") && released && result.ExitCode == nil:
				code, err := strconv.Atoi(strings.TrimPrefix(text, "EXIT 1 "))
				if err != nil || code < 0 || code > 255 {
					terminate("engine_failure", "control_protocol_invalid")
					continue
				}
				if !execSeen {
					markStarted()
				}
				result.ExitCode = &code
				beginFinalizing("natural_exit")
				normalizeManagedSetupFailure(&result)
				msg := managed.NewMessage("exited", spec.ExecutionID)
				msg.Started, msg.ExitCode, msg.TerminationReason = result.Started, result.ExitCode, result.TerminationReason
				if !control.send(msg) {
					terminate("engine_failure", "control_lost")
				}
			case text == "CLEAN 1" && !cleanSeen:
				cleanSeen = true
				if cleanupTimer == nil {
					terminate("engine_failure", "control_protocol_invalid")
				}
			case strings.HasPrefix(text, "ERROR 1 "):
				code := strings.TrimPrefix(text, "ERROR 1 ")
				switch code {
				case "exec_failed", "script_invalid", "workload_probe_failed":
					if !execSeen {
						result.Started = &no
					}
					terminate("setup_failed", "workload_setup_failed")
				case "startup_timeout":
					if time.Since(began) >= time.Duration(spec.ExecutionTimeoutMillis)*time.Millisecond {
						terminate("execution_timeout", "")
					} else {
						terminate("setup_failed", "startup_timeout")
					}
				case "cleanup_incomplete":
					fault = "cleanup_incomplete"
					terminate("engine_failure", fault)
				case "exec_uncertain":
					result.Started = nil
					terminate("engine_failure", "exec_uncertain")
				default:
					terminate("engine_failure", "helper_failure")
				}
			default:
				terminate("engine_failure", "control_protocol_invalid")
			}
		case waitErr = <-waited:
			processDone = true
			waited = nil
			if cleanupTimer == nil {
				beginFinalizing("")
			}
			// Buffered helper facts remain authoritative even after Wait.
		case <-execution:
			terminate("execution_timeout", "")
		case <-startup:
			if time.Since(began) >= time.Duration(spec.ExecutionTimeoutMillis)*time.Millisecond {
				terminate("execution_timeout", "")
			} else {
				terminate("setup_failed", "startup_timeout")
			}
		case <-signals:
			terminate("server_shutdown", "")
		case <-outFailed:
			outFailed = nil
			terminate("engine_failure", "output_incomplete")
		case <-diagFailed:
			diagFailed = nil
			terminate("engine_failure", "output_incomplete")
		case <-proxyStopped:
			proxyStopped = nil
			if cleanupTimer == nil {
				terminate("engine_failure", "relay_lost")
			}
		case <-heartbeat.C:
			if cleanupTimer == nil && time.Since(lastService) >= 5*time.Second {
				terminate("engine_failure", "control_lost")
			}
			if !processDone && !cleanSeen {
				if time.Since(lastHelper) >= 5*time.Second || !sendHelper("PING 1\n") {
					terminate("engine_failure", "helper_lost")
				}
			}
			if !control.send(managed.NewMessage("heartbeat", spec.ExecutionID)) && cleanupTimer == nil {
				terminate("engine_failure", "control_lost")
			}
		case <-killDeadline:
			killDeadline = nil
			if !processDone {
				command.Process.Kill()
			}
		case <-cleanupDeadline:
			fault = "cleanup_incomplete"
			if !processDone {
				command.Process.Kill()
			}
			goto finalized
		}
	}
finalized:
	statusR.Close()
	controlW.Close()
	proxyClean := closeProxy()
	// Drain and flush share the last one-second phase, without the ordinary
	// CLI's os.Exit escape hatch. A blocked sink cannot block control delivery.
	flushBudget := time.Second
	if remaining := time.Until(finalizingBegan.Add(9 * time.Second)); remaining < flushBudget {
		flushBudget = maxManagedDuration(remaining)
	}
	flush := time.NewTimer(flushBudget)
	defer flush.Stop()
	flushManagedOutput := func() bool {
		for count := 0; count < 2; count++ {
			select {
			case <-drained:
			case <-flush.C:
				out.fail()
				diag.fail()
				outR.Close()
				errR.Close()
				// Do not close a queue while a drain may still be sending to it.
				return false
			}
		}
		close(out.chunks)
		close(diag.chunks)
		outDone, diagDone := out.done, diag.done
		for outDone != nil || diagDone != nil {
			select {
			case <-outDone:
				outDone = nil
			case <-diagDone:
				diagDone = nil
			case <-flush.C:
				return false
			}
		}
		return !out.discard.Load() && !diag.discard.Load()
	}
	if !flushManagedOutput() {
		fault = higherManagedFault(fault, "output_incomplete")
	}
	result.CleanupComplete = cleanSeen && processDone && waitErr == nil && proxyClean
	if !result.CleanupComplete {
		fault = "cleanup_incomplete"
	}
	if result.TerminationReason == "" {
		result.TerminationReason = "engine_failure"
		fault = higherManagedFault(fault, "helper_lost")
	}
	if result.Started == nil && fault == "" {
		fault = "exec_uncertain"
	}
	normalizeManagedSetupFailure(&result)
	return finish(fault)
}

func managedReadinessPrepared(readySeen bool, checks *networkCheck) bool {
	return readySeen && (checks == nil || checks.prepared())
}

func normalizeManagedSetupFailure(result *managed.Message) {
	// Late trusted facts can invalidate the startup timer's confirmed non-start.
	if result.TerminationReason == "setup_failed" && (result.Started == nil || *result.Started) {
		result.TerminationReason = "engine_failure"
	}
}

func maxManagedDuration(d time.Duration) time.Duration {
	if d <= 0 {
		return time.Nanosecond
	}
	return d
}

func higherManagedFault(current, next string) string {
	if current == "" || current == "output_incomplete" || next == "cleanup_incomplete" {
		return next
	}
	return current
}
