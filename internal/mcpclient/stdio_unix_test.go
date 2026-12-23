//go:build unix

package mcpclient

import (
	"context"
	"errors"
	"os/exec"
	"runtime"
	"syscall"
	"testing"
	"time"

	"agentcomputer/internal/config"

	"github.com/mark3labs/mcp-go/mcp"
)

// A server wedged inside a tool call must not be able to hold shutdown open.
// transport.Stdio.Close() closes stdin and then waits on the child with no
// deadline, and a child stuck in a tool handler cannot finish its own shutdown:
// it waits for its tool-call workers, one of which is the stuck handler. So
// without a kill, Close never returns and neither does the caller.
func TestCloseStdioClient_KillsWedgedServer(t *testing.T) {
	c, cmd, err := newStdioClient(helperCfg().Command, []string{"MCPCLIENT_HELPER=1"}, nil)
	if err != nil {
		t.Fatalf("start helper: %v", err)
	}

	initCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := c.Initialize(initCtx, mcp.InitializeRequest{}); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	// Wedge it. The call never comes back, so it runs on its own goroutine and
	// is simply abandoned.
	callCtx, cancelCall := context.WithCancel(context.Background())
	defer cancelCall()
	started := make(chan struct{})
	go func() {
		close(started)
		req := mcp.CallToolRequest{}
		req.Params.Name = "hang"
		_, _ = c.CallTool(callCtx, req)
	}()
	<-started
	// Give the helper time to actually enter the handler; closing before it
	// does would test the ordinary path instead of the stuck one.
	time.Sleep(300 * time.Millisecond)

	pid := cmd.Process.Pid

	done := make(chan bool, 1)
	go func() { done <- closeStdioClient("helper", c, cmd) }()

	select {
	case killed := <-done:
		if !killed {
			t.Error("the wedged server was reported as shutting down politely, which it cannot have")
		}
	case <-time.After(closeTimeout + 5*time.Second):
		t.Fatal("closeStdioClient did not return; a wedged server can still block shutdown")
	}

	// And the child is actually gone, not merely abandoned. Polled because the
	// reaping Wait() runs on the transport's own goroutine.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := syscall.Kill(pid, 0); err == syscall.ESRCH {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("helper process %d is still around after close", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Closing a healthy server must not reach the kill path: it exits on the EOF,
// and the kill is only for the ones that do not.
//
// This test gets the production timeout back rather than the shortened one the
// suite runs with. The claim is about which branch was taken, not about how
// fast the child is — and under -race a perfectly healthy child can take half a
// second to go, which is the whole of the suite's budget.
func TestCloseStdioClient_HealthyServerExitsPromptly(t *testing.T) {
	withCloseTimeout(t, 30*time.Second)

	c, cmd, err := newStdioClient(helperCfg().Command, []string{"MCPCLIENT_HELPER=1"}, nil)
	if err != nil {
		t.Fatalf("start helper: %v", err)
	}
	initCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := c.Initialize(initCtx, mcp.InitializeRequest{}); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	start := time.Now()
	killed := closeStdioClient("helper", c, cmd)
	elapsed := time.Since(start)

	if killed {
		t.Errorf("a healthy server was killed after %s instead of being asked to leave", elapsed)
	}
}

func TestVerifiedStdioCloseRejectsSurvivingGroupMember(t *testing.T) {
	withCloseTimeout(t, 10*time.Second)
	c, leader, err := newStdioClient(helperCfg().Command, []string{"MCPCLIENT_HELPER=1"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	member := exec.Command("sleep", "30")
	member.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: leader.Process.Pid}
	if err := member.Start(); err != nil {
		_ = c.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = member.Process.Kill(); _ = member.Wait() })
	killed, err := shutdownStdioClient("helper", c, leader, true)
	if killed || !errors.Is(err, errStdioExitUnverified) || leader.ProcessState == nil {
		t.Fatalf("verified close accepted the live process group: killed=%t, err=%v", killed, err)
	}
}

func TestStdioDenialJournalsBeforeImmediateOrDeferredRetirement(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("durable process scope is Linux-only")
	}
	for _, deferred := range []bool{false, true} {
		name := "immediate"
		if deferred {
			name = "deferred"
		}
		t.Run(name, func(t *testing.T) {
			withCloseTimeout(t, 10*time.Second)
			m := NewManager()
			t.Cleanup(m.Close)
			evidence := make(chan StdioRetirementEvidence, 1)
			confirmed := make(chan RuntimeStatus, 1)
			m.StartWithCleanupJournal(t.Context(), map[string]config.MCPServerCfg{"x": helperCfg()}, config.ExecModeLocal, func(name string) CleanupJournal {
				return CleanupJournal{
					RecordStdio: func(_ context.Context, e StdioRetirementEvidence) error {
						if status := m.mustRuntime(name); status.AdmissionOpen || status.Connecting || status.Active != 0 || syscall.Kill(-e.PGID, 0) != nil {
							t.Errorf("captured outside the settled pre-retirement boundary: %+v", status)
						}
						evidence <- e
						return nil
					},
					ConfirmDeferred: func(_ context.Context, status RuntimeStatus) { confirmed <- status },
				}
			})
			awaitState(t, m, "x", StateConnected)
			applyCtx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var release func()
			if deferred {
				var err error
				_, release, err = m.admitCall("x", 0)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			}
			result, err := m.ApplyServerWithComputer(applyCtx, "x", nil, nil, func() error {
				if deferred {
					cancel()
				}
				return nil
			})
			if deferred {
				if !errors.Is(err, context.Canceled) || !result.ReclaimPending || len(evidence) != 0 {
					t.Fatalf("expected a still-draining denial without evidence: %+v (%v)", result, err)
				}
				release()
				select {
				case status := <-confirmed:
					if !status.Reclaimed || len(evidence) != 1 {
						t.Fatal("deferred confirmation did not follow evidence and retirement", status)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("deferred cleanup was not confirmed")
				}
			} else if err != nil || !result.Reclaimed || len(evidence) != 1 {
				t.Fatalf("immediate cleanup did not record evidence and retire: %+v (%v)", result, err)
			}
			if e := <-evidence; !e.Valid() || !startupStdioGroupAbsent(e) {
				t.Fatal("captured group did not verify absent after retirement")
			}
		})
	}
}

// Every child gets its own process group, so that "npx …" and "docker run …"
// can be killed along with the server they actually launched.
func TestNewStdioClient_ChildLeadsItsOwnProcessGroup(t *testing.T) {
	c, cmd, err := newStdioClient(helperCfg().Command, []string{"MCPCLIENT_HELPER=1"}, nil)
	if err != nil {
		t.Fatalf("start helper: %v", err)
	}
	defer closeStdioClient("helper", c, cmd)

	pgid, err := syscall.Getpgid(cmd.Process.Pid)
	if err != nil {
		t.Fatalf("getpgid: %v", err)
	}
	if pgid != cmd.Process.Pid {
		t.Errorf("child is in group %d, not one of its own (%d)", pgid, cmd.Process.Pid)
	}
}
