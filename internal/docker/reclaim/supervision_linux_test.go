//go:build linux

package reclaim

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func supervisionSockets(t *testing.T) (int, int) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Close(fds[0]); unix.Close(fds[1]) })
	return fds[0], fds[1]
}

func TestLegacyHandshakeAndCompletion(t *testing.T) {
	parent, child := supervisionSockets(t)
	if _, err := unix.SendmsgN(child, []byte{'L'}, nil, nil, unix.MSG_NOSIGNAL); err != nil {
		t.Fatal(err)
	}
	if fd := receiveHandshake(parent); fd != legacyHandshake {
		t.Fatalf("handshake=%d", fd)
	}
	if err := awaitAck(child, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	finished := make(chan bool, 1)
	go func() { finished <- receiveCompletion(parent) }()
	select {
	case <-finished:
		t.Fatal("readiness/ACK was mistaken for completion")
	case <-time.After(20 * time.Millisecond):
	}
	unix.SendmsgN(child, []byte{'D'}, nil, nil, unix.MSG_NOSIGNAL)
	select {
	case verified := <-finished:
		if !verified {
			t.Fatal("completion rejected")
		}
	case <-time.After(time.Second):
		t.Fatal("completion blocked")
	}
}

func TestCompletionRejectsMalformedPackets(t *testing.T) {
	for _, packet := range []string{"R", "L", "DD", "", "oversized-completion"} {
		t.Run(packet, func(t *testing.T) {
			parent, child := supervisionSockets(t)
			unix.SendmsgN(child, []byte(packet), nil, nil, unix.MSG_NOSIGNAL)
			if receiveCompletion(parent) {
				t.Fatal("invalid completion accepted")
			}
		})
	}
	parent, child := supervisionSockets(t)
	unix.SendmsgN(child, []byte{'D'}, unix.UnixRights(child), nil, unix.MSG_NOSIGNAL)
	if receiveCompletion(parent) {
		t.Fatal("completion with descriptors accepted")
	}
}

func TestHandshakeRejectsDescriptorsOnLegacyReadiness(t *testing.T) {
	parent, child := supervisionSockets(t)
	unix.SendmsgN(child, []byte{'L'}, unix.UnixRights(child), nil, unix.MSG_NOSIGNAL)
	if got := receiveHandshake(parent); got != invalidHandshake {
		t.Fatalf("handshake=%d", got)
	}
	if readableUntil(child, time.Now().Add(20*time.Millisecond)) == nil {
		t.Fatal("invalid readiness acknowledged")
	}
}

func TestLegacyMissingCompletionRetainsDoneAndSlot(t *testing.T) {
	const childArg = "legacy-missing-runner"
	if os.Args[len(os.Args)-1] != childArg {
		self, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, self, "-test.run=^TestLegacyMissingCompletionRetainsDoneAndSlot$", "--", childArg)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("missing-completion subprocess: %v\n%s", err, output)
		}
		return
	}
	// Only subprocess exit can clean up a runner that intentionally waits forever.
	p := fixtureProcess(t, fixtureArgument, "legacy-missing")
	p.sudo = true // a wrapper's normal exit is not worker exit evidence
	slots := make(chan struct{}, 1)
	start := func(string, string, string) (process, Result) { return p, Result{} }
	runner := newJobRunner(testHost, true, start, slots, 100*time.Millisecond)
	job := runner(context.Background(), testID, testOwner)
	select {
	case r := <-job.Result:
		if r.Status != "timeout" {
			t.Fatalf("result=%+v", r)
		}
	case <-time.After(time.Second):
		t.Fatal("timeout result not published")
	}
	select {
	case <-job.Done:
		t.Fatal("missing D released Done")
	default:
	}
	if len(slots) != 1 {
		t.Fatal("missing D released slot")
	}
	if r := <-runner(context.Background(), testID, testOwner).Result; r.Status != "busy" {
		t.Fatalf("retained slot result=%+v", r)
	}
}

func TestCanceledDirectExitWithoutReadinessClosesDone(t *testing.T) {
	p := fixtureProcess(t, fixtureArgument, "invalid-main")
	defer p.Close()
	p.Kill()
	slots := make(chan struct{}, 1)
	runner := newJobRunner(testHost, true, func(string, string, string) (process, Result) { return p, Result{} }, slots, 100*time.Millisecond)
	job := runner(context.Background(), testID, testOwner)
	select {
	case <-job.Done:
	case <-time.After(time.Second):
		t.Fatal("proven direct-helper exit did not close Done")
	}
	if len(slots) != 0 {
		t.Fatal("proven direct-helper exit retained the slot")
	}
}

func TestLegacyCompletedWrapperAccepted(t *testing.T) {
	p := fixtureProcess(t, fixtureArgument, "legacy-complete")
	defer p.Close()
	p.sudo = true
	if r := p.Wait(); r.Status != "ok" {
		t.Fatalf("result=%+v", r)
	}
}

func TestInheritedOutputPipesDoNotBlockWait(t *testing.T) {
	p := fixtureProcess(t, fixtureArgument, "legacy-pipe-holder")
	defer p.Close()
	began := time.Now()
	r := p.Wait()
	if time.Since(began) >= time.Second || r.Error != "helper_failed" {
		t.Fatalf("result=%+v elapsed=%s", r, time.Since(began))
	}
}

func TestInternalWorkerRequiresRootParentSocket(t *testing.T) {
	parent, child := supervisionSockets(t)
	if workerControlIsRoot(parent) || workerControlIsRoot(child) {
		t.Fatal("socket created by the worker itself accepted")
	}
	if r := helperMain([]string{testHost, testID, testOwner, supervisedWorkerArgument}); r.Status == "ok" {
		t.Fatal("unguarded internal entrypoint accepted")
	}
}

func TestENOSYSSupervisorReexecAndBoundedOutput(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root-owned test executable; never invokes sudo")
	}
	for _, owner := range []string{"legacy", "legacy-stderr", "legacy-oversize", "legacy-descendant", "legacy-recover"} {
		t.Run(owner, func(t *testing.T) {
			args := []string{Argument, testHost, testID, owner}
			if owner == "legacy-recover" {
				args = append(args, "--recover")
			}
			p := fixtureProcess(t, args...)
			defer p.Close()
			r := p.Wait()
			if owner == "legacy-oversize" {
				if r.Error != "invalid_helper_result" {
					t.Fatalf("result=%+v", r)
				}
			} else if r.Status != "ok" || r.BeforeBytes != 64<<20 {
				t.Fatalf("result=%+v", r)
			}
		})
	}
}

func TestENOSYSSupervisorDoesNotSpawnBeforeAck(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root-owned test executable")
	}
	p := fixtureProcess(t, Argument, testHost, testID, "legacy")
	defer p.Close()
	packet, descriptors, valid := receiveControlPacket(int(p.control.Fd()), 0)
	if !valid || packet != 'L' || len(descriptors) != 0 {
		t.Fatal("missing legacy readiness")
	}
	children, err := os.ReadFile("/proc/" + strconv.Itoa(p.cmd.Process.Pid) + "/task/" + strconv.Itoa(p.cmd.Process.Pid) + "/children")
	if err != nil || strings.TrimSpace(string(children)) != "" {
		t.Fatalf("pre-ACK children=%q err=%v", children, err)
	}
	// Refuse ACK. No worker existed, so the supervisor can prove completion.
	p.Kill()
	if !receiveCompletion(int(p.control.Fd())) {
		t.Fatal("no-worker completion missing")
	}
	p.cmd.Wait()
}

func TestENOSYSSupervisorSurvivesWrapperExitAndCancellation(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root-owned test executable")
	}
	p := fixtureProcess(t, fixtureArgument, "legacy-wrapper")
	defer p.Close()
	fd := int(p.control.Fd())
	if receiveHandshake(fd) != legacyHandshake {
		t.Fatal("legacy supervisor readiness missing")
	}
	if err := unix.Kill(p.cmd.Process.Pid, syscall.SIGUSR1); err != nil {
		t.Fatal(err)
	}
	if !observeChildExit(p.cmd.Process.Pid) {
		t.Fatal("wrapper exit not observed")
	}
	if readableUntil(fd, time.Now().Add(100*time.Millisecond)) == nil {
		t.Fatal("wrapper exit terminated the live supervisor")
	}
	p.Kill()
	if !receiveCompletion(fd) {
		t.Fatal("supervisor did not reap worker and send D")
	}
	p.cmd.Wait()
}

func TestENOSYSSupervisorSignalCancellation(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root-owned test executable")
	}
	p := fixtureProcess(t, Argument, testHost, testID, "legacy-block")
	defer p.Close()
	if receiveHandshake(int(p.control.Fd())) != legacyHandshake {
		t.Fatal("missing legacy readiness")
	}
	if err := unix.Kill(p.cmd.Process.Pid, unix.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if !receiveCompletion(int(p.control.Fd())) {
		t.Fatal("signal killed supervisor without completion")
	}
	p.cmd.Wait()
	if r := decodeResult(&p.stdout); r.Status != "canceled" {
		t.Fatalf("result=%+v", r)
	}
}

func TestENOSYSSupervisorRootWatchdog(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root-owned test executable")
	}
	p := fixtureProcess(t, Argument, testHost, testID, "legacy-deadline")
	defer p.Close()
	began := time.Now()
	if r := p.Wait(); r.Status != "timeout" || time.Since(began) > maxDuration+2*time.Second {
		t.Fatalf("watchdog result=%+v elapsed=%s", r, time.Since(began))
	}
}
