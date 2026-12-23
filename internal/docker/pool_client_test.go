package docker

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agentcomputer/internal/docker/reclaim"

	"github.com/moby/moby/api/types/container"
)

func TestPool_OwnerIsolation(t *testing.T) {
	ctx := context.Background()
	for _, owner := range []string{"owner-a", "owner-b"} {
		for _, cleanup := range []string{"stop", "idle", "shutdown"} {
			t.Run(owner+"/"+cleanup, func(t *testing.T) {
				f := &fakeDocker{listResult: ownershipSummaries()}
				p := NewContainerPool(f, PoolConfig{Owner: owner, IdleTimeout: time.Nanosecond})
				defer p.Shutdown(ctx)
				if err := p.RecoverExisting(ctx); err != nil {
					t.Fatal(err)
				}
				assertOwnerFilters(t, f.listOptions, owner)
				got := p.List()
				if len(got) != 1 || got[0].ID != owner+"-container" {
					t.Fatalf("recovered foreign containers: %+v", got)
				}
				mc, err := p.GetOrCreate(ctx, "img", nil, nil)
				if err != nil || mc.ID != owner+"-container" || f.createCalls != 0 {
					t.Fatalf("same-owner recovery not reused: %+v, %v", mc, err)
				}
				for _, c := range f.listResult {
					if c.ID == mc.ID {
						continue
					}
					if _, _, _, err := p.Exec(ctx, c.ID, []string{"true"}); err == nil {
						t.Fatalf("executed foreign container %s", c.ID)
					}
					if err := p.CopyFile(ctx, c.ID, nil, "/tmp/test"); err == nil {
						t.Fatalf("copied into foreign container %s", c.ID)
					}
					if err := p.Stop(ctx, c.ID); err == nil {
						t.Fatalf("stopped foreign container %s", c.ID)
					}
					if err := p.retire(c.ID); err == nil {
						t.Fatalf("retired foreign container %s", c.ID)
					}
				}
				if len(f.execIDs)+f.copyCalls+len(f.stopCalls)+len(f.removeCalls) != 0 {
					t.Fatal("foreign operation reached Docker")
				}
				if _, _, _, err := p.Exec(ctx, mc.ID, []string{"true"}); err != nil {
					t.Fatal(err)
				}
				switch cleanup {
				case "stop":
					if err := p.Stop(ctx, mc.ID); err != nil {
						t.Fatal(err)
					}
				case "idle":
					p.cleanup()
				case "shutdown":
					p.Shutdown(ctx)
				}
				if cleanup == "stop" {
					if len(f.removeCalls) != 1 || f.removeCalls[0] != mc.ID || len(p.List()) != 0 {
						t.Fatalf("stop crossed owner boundary: %v", f.removeCalls)
					}
				} else {
					wantStatus := "running"
					if cleanup == "idle" {
						wantStatus = "frozen"
					}
					if len(f.removeCalls) != 0 || len(p.List()) != 1 || p.List()[0].ID != mc.ID || p.List()[0].Status != wantStatus {
						t.Fatalf("environment not retained: %+v", p.List())
					}
					for _, id := range f.snapshot().PauseCalls {
						if id != mc.ID {
							t.Fatal("paused foreign container")
						}
					}
				}
			})
		}
	}
}

func TestPool_EmptyOwnerIsUnique(t *testing.T) {
	f := &fakeDocker{}
	first := NewContainerPool(f, PoolConfig{})
	defer first.Shutdown(context.Background())
	second := NewContainerPool(f, PoolConfig{})
	defer second.Shutdown(context.Background())
	if first.cfg.Owner == "" || second.cfg.Owner == "" || first.cfg.Owner == second.cfg.Owner {
		t.Fatal("empty owner must generate independent identities")
	}
	mc, err := first.GetOrCreate(context.Background(), "img", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !ownedContainer(f.createConfig.Labels, first.cfg.Owner) {
		t.Fatalf("missing creation labels: %v", f.createConfig.Labels)
	}
	f.listResult = summaryList(first.cfg.Owner)
	f.listResult[0].ID = mc.ID
	if err := second.RecoverExisting(context.Background()); err != nil || len(second.List()) != 0 {
		t.Fatalf("fresh owner recovered another pool: %v", err)
	}
}

func TestPool_RecoveryRequiresComputerRole(t *testing.T) {
	oldLabels := map[string]string{
		"managed-by": "agentcomputer", ownerLabel: "test-owner", strategyLabel: "persistent",
	}
	f := &fakeDocker{listResult: []container.Summary{{ID: "legacy", Image: "computer:1", State: "running", Labels: oldLabels}}}
	policy := ContainerPolicy{Options: RunOptions{Network: "bridge"}}
	p := NewContainerPool(f, PoolConfig{Owner: "test-owner", Image: "computer:1", Policy: policy})
	defer p.Shutdown(context.Background())
	if err := p.RecoverExisting(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(p.List()) != 0 {
		t.Fatal("legacy persistent container without role was adopted")
	}
	if _, err := p.GetOrCreate(context.Background(), "computer:1", nil, &policy.Options); err != nil {
		t.Fatal(err)
	}
	if f.snapshot().CreateCalls != 1 || len(f.snapshot().RemoveCalls)+len(f.snapshot().StopCalls) != 0 {
		t.Fatal("legacy container was cleaned or prevented isolated creation")
	}
}

func TestPool_MultipleComputerCandidatesAreAllQuarantined(t *testing.T) {
	policy := ContainerPolicy{Options: RunOptions{Network: "bridge"}}
	digest, err := policy.digest()
	if err != nil {
		t.Fatal(err)
	}
	labels := containerLabels("test-owner")
	labels[imageLabel], labels[policyLabel] = "computer:1", digest
	f := &fakeDocker{listResult: []container.Summary{
		{ID: "candidate-a", Image: "computer:1", State: "running", Labels: maps.Clone(labels)},
		{ID: "candidate-b", Image: "computer:1", State: "running", Labels: maps.Clone(labels)},
	}}
	p := NewContainerPool(f, PoolConfig{Owner: "test-owner", Image: "computer:1", Policy: policy})
	defer p.Shutdown(context.Background())
	if err := p.RecoverExisting(context.Background()); err == nil {
		t.Fatal("multiple candidates did not block recovery")
	}
	infos := p.List()
	if len(infos) != 2 || infos[0].Status != "quarantined" || infos[1].Status != "quarantined" {
		t.Fatalf("candidates were not all isolated: %+v", infos)
	}
	if _, err := p.GetOrCreate(context.Background(), "computer:1", nil, &policy.Options); err == nil || f.snapshot().CreateCalls != 0 {
		t.Fatal("conflict created a replacement computer")
	}
	if len(f.snapshot().RemoveCalls)+len(f.snapshot().StopCalls) != 0 {
		t.Fatal("conflict deleted a candidate")
	}
}

func TestPool_RecoverExisting(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		f := &fakeDocker{listResult: summaryList("test-owner")}
		p := NewContainerPool(f, PoolConfig{Owner: "test-owner"})
		defer p.Shutdown(context.Background())
		if err := p.RecoverExisting(context.Background()); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(p.List()) != 1 {
			t.Errorf("expected 1 recovered container, got %d", len(p.List()))
		}
	})

	t.Run("error", func(t *testing.T) {
		f := &fakeDocker{listErr: errFake}
		p := NewContainerPool(f, PoolConfig{Owner: "test-owner"})
		defer p.Shutdown(context.Background())
		if err := p.RecoverExisting(context.Background()); err == nil {
			t.Error("expected error")
		}
	})
}

func TestPool_PolicyChangeRetainsComputer(t *testing.T) {
	f := &fakeDocker{}
	oldPolicy := ContainerPolicy{Options: RunOptions{Memory: "64m", Network: "bridge"}}
	old := NewContainerPool(f, PoolConfig{Owner: "test-owner", Image: "computer:1", Policy: oldPolicy})
	mc, err := old.GetOrCreate(context.Background(), "computer:1", nil, &oldPolicy.Options)
	if err != nil {
		t.Fatal(err)
	}
	old.Shutdown(context.Background())
	f.mu.Lock()
	labels := maps.Clone(f.physicalLocked(mc.ID).Config.Labels)
	f.listResult = []container.Summary{{ID: mc.ID, Image: "computer:1", State: "running", Labels: labels}}
	f.mu.Unlock()

	newPolicy := ContainerPolicy{Options: RunOptions{Memory: "128m", Network: "bridge"}}
	p := NewContainerPool(f, PoolConfig{Owner: "test-owner", Image: "computer:1", Policy: newPolicy})
	defer p.Shutdown(context.Background())
	if err := p.RecoverExisting(context.Background()); err != nil {
		t.Fatal(err)
	}
	if infos := p.List(); len(infos) != 1 || infos[0].ID != mc.ID || infos[0].Status != "quarantined" {
		t.Fatalf("changed policy did not retain and reject computer: %+v", infos)
	}
	if _, err := p.GetOrCreate(context.Background(), "computer:1", nil, &newPolicy.Options); err == nil {
		t.Fatal("policy mismatch reused retained environment")
	}
	if f.snapshot().CreateCalls != 1 || len(f.snapshot().RemoveCalls) != 0 {
		t.Fatal("policy mismatch rebuilt or removed environment")
	}
}

func TestPool_GetOrCreate(t *testing.T) {
	t.Run("new container with opts and volumes", func(t *testing.T) {
		f := &fakeDocker{}
		f.info.NCPU = 1
		p := NewContainerPool(f, PoolConfig{Owner: "test-owner"})
		defer p.Shutdown(context.Background())
		mc, err := p.GetOrCreate(context.Background(), "img",
			[]VolumeMount{{HostPath: "/h", ContainerPath: "/c", ReadOnly: true}},
			&RunOptions{Memory: "64m", CPUs: "1", Network: "bridge"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if mc.Status != "running" {
			t.Errorf("expected running status, got %q", mc.Status)
		}
	})

	t.Run("existing running returned", func(t *testing.T) {
		f := &fakeDocker{}
		policy := ContainerPolicy{}
		digest, _ := policy.digest()
		p := NewContainerPool(f, PoolConfig{Owner: "test-owner", Image: "img", Policy: policy})
		defer p.Shutdown(context.Background())
		existing := &ManagedContainer{ID: "existing-container-1", Image: "img", Status: "running"}
		p.containers[computerKey] = existing
		info := f.physicalLocked(existing.ID)
		info.Config.Labels[imageLabel], info.Config.Labels[policyLabel] = "img", digest
		mc, err := p.GetOrCreate(context.Background(), "img", nil, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if mc.ID != "existing-container-1" {
			t.Errorf("expected existing container reused, got %q", mc.ID)
		}
		if f.createCalls != 0 {
			t.Error("should not create when running container exists")
		}
	})

	t.Run("existing exited restarted with same ID", func(t *testing.T) {
		f := &fakeDocker{}
		policy := ContainerPolicy{}
		digest, _ := policy.digest()
		p := NewContainerPool(f, PoolConfig{Owner: "test-owner", Image: "img", Policy: policy})
		defer p.Shutdown(context.Background())
		p.containers[computerKey] = &ManagedContainer{ID: "stopped-container-1", Image: "img", Status: "exited"}
		info := f.physicalLocked("stopped-container-1")
		info.Config.Labels[imageLabel], info.Config.Labels[policyLabel] = "img", digest
		f.setState("stopped-container-1", "exited")
		mc, err := p.GetOrCreate(context.Background(), "img", nil, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if mc.ID != "stopped-container-1" || mc.Status != "running" {
			t.Error("expected same environment restarted")
		}
		if f.createCalls != 0 || len(f.snapshot().StartCalls) != 1 || len(f.snapshot().RemoveCalls) != 0 {
			t.Fatalf("expected only same-ID start: %+v", f.snapshot())
		}
	})

	t.Run("existing computer blocks replacement", func(t *testing.T) {
		f := &fakeDocker{}
		p := NewContainerPool(f, PoolConfig{Image: "img"})
		defer p.Shutdown(context.Background())
		p.containers["conflict"] = &ManagedContainer{ID: "other-container-01", Image: "other", Status: "quarantined"}
		if _, err := p.GetOrCreate(context.Background(), "img", nil, nil); err == nil {
			t.Error("expected existing computer conflict")
		}
		if f.snapshot().CreateCalls != 0 {
			t.Error("conflicting environment must not be replaced")
		}
	})

	t.Run("create error", func(t *testing.T) {
		f := &fakeDocker{createErr: errFake}
		p := NewContainerPool(f, PoolConfig{Owner: "test-owner"})
		defer p.Shutdown(context.Background())
		if _, err := p.GetOrCreate(context.Background(), "img", nil, nil); err == nil {
			t.Error("expected create error")
		}
	})

	t.Run("start error", func(t *testing.T) {
		f := &fakeDocker{startErr: errFake}
		p := NewContainerPool(f, PoolConfig{Owner: "test-owner"})
		defer p.Shutdown(context.Background())
		if _, err := p.GetOrCreate(context.Background(), "img", nil, nil); err == nil {
			t.Error("expected start error")
		}
		if len(f.removeCalls) != 0 || len(p.List()) != 1 {
			t.Error("failed computer must be retained for same-ID recovery")
		}
	})
}

func TestPool_Exec(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		f := &fakeDocker{attachStdout: "out", attachStderr: "err", execInspectCode: 5}
		p := NewContainerPool(f, PoolConfig{Owner: "test-owner"})
		defer p.Shutdown(context.Background())
		p.containers[computerKey] = &ManagedContainer{ID: "cid", Image: "img", Status: "running"}
		out, errOut, code, err := p.Exec(context.Background(), "cid", []string{"echo", "hi"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out != "out" || errOut != "err" || code != 5 {
			t.Errorf("unexpected out=%q err=%q code=%d", out, errOut, code)
		}
	})

	t.Run("exec create error", func(t *testing.T) {
		f := &fakeDocker{execCreateErr: errFake}
		p := NewContainerPool(f, PoolConfig{Owner: "test-owner"})
		defer p.Shutdown(context.Background())
		p.containers[computerKey] = &ManagedContainer{ID: "cid", Image: "img", Status: "running"}
		if _, _, _, err := p.Exec(context.Background(), "cid", []string{"x"}); err == nil {
			t.Error("expected exec create error")
		}
	})

	t.Run("attach error", func(t *testing.T) {
		f := &fakeDocker{attachErr: errFake}
		p := NewContainerPool(f, PoolConfig{Owner: "test-owner"})
		defer p.Shutdown(context.Background())
		p.containers[computerKey] = &ManagedContainer{ID: "cid", Image: "img", Status: "running"}
		if _, _, _, err := p.Exec(context.Background(), "cid", []string{"x"}); err == nil {
			t.Error("expected attach error")
		}
	})

	t.Run("inspect error", func(t *testing.T) {
		f := &fakeDocker{attachStdout: "o", execInspectErr: errFake}
		p := NewContainerPool(f, PoolConfig{Owner: "test-owner"})
		defer p.Shutdown(context.Background())
		p.containers[computerKey] = &ManagedContainer{ID: "cid", Image: "img", Status: "running"}
		if _, _, _, err := p.Exec(context.Background(), "cid", []string{"x"}); err == nil {
			t.Error("expected inspect error")
		}
	})

	t.Run("timeout via cancelled context", func(t *testing.T) {
		f := &fakeDocker{attachBlocking: true}
		p := NewContainerPool(f, PoolConfig{Owner: "test-owner"})
		defer p.Shutdown(context.Background())
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, _, code, err := p.Exec(ctx, "cid", []string{"sleep"})
		if err == nil {
			t.Error("expected timeout error")
		}
		if code != 137 {
			t.Errorf("expected exit 137 on timeout, got %d", code)
		}
	})
}

func TestPool_CopyFile(t *testing.T) {
	f := &fakeDocker{}
	p := NewContainerPool(f, PoolConfig{Owner: "test-owner"})
	defer p.Shutdown(context.Background())
	p.containers[computerKey] = &ManagedContainer{ID: "cid", Image: "img", Status: "running"}
	if err := p.CopyFile(context.Background(), "cid", []byte("data"), "/tmp/script.py"); err != nil {
		t.Errorf("unexpected error: %v", err)
	}

	fErr := &fakeDocker{copyErr: errFake}
	pErr := NewContainerPool(fErr, PoolConfig{Owner: "test-owner"})
	defer pErr.Shutdown(context.Background())
	pErr.containers[computerKey] = &ManagedContainer{ID: "cid", Image: "img", Status: "running"}
	if err := pErr.CopyFile(context.Background(), "cid", []byte("data"), "/tmp/script.py"); err == nil {
		t.Error("expected copy error")
	}
}

func TestPool_Stop(t *testing.T) {
	t.Run("active references retain container and journal", func(t *testing.T) {
		ctx := context.Background()
		f := &fakeDocker{copyFromFiles: map[string][]byte{
			computerCAContainerPath: testCACertificate(t, time.Now().Add(time.Hour), true),
		}}
		p := NewContainerPool(f, PoolConfig{Owner: "test-owner", StateDir: t.TempDir()})
		defer p.Shutdown(ctx)
		mc, releaseFirst, err := p.acquire(ctx, "img", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer releaseFirst()
		peer, releaseSecond, err := p.acquire(ctx, "img", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer releaseSecond()
		if peer.ID != mc.ID {
			t.Fatal("active requests did not share the computer")
		}
		if _, err := p.beginRequest(mc.ID, "pending-request"); err != nil {
			t.Fatal(err)
		}
		journalDir := p.journalDir(mc.ID)
		hookCalls := 0
		p.setAfterDestroy(func(context.Context) error {
			hookCalls++
			return nil
		})
		reclaimCtx, cancelReclaim := context.WithCancel(ctx)
		defer cancelReclaim()
		p.mu.Lock()
		mc.reclaimCancel = cancelReclaim
		p.mu.Unlock()

		assertBusy := func(active int) {
			t.Helper()
			if err := p.Stop(ctx, mc.ID); !errors.Is(err, ErrContainerBusy) {
				t.Fatalf("Stop with %d active references: %v", active, err)
			}
			infos, snapshot := p.List(), f.snapshot()
			if len(infos) != 1 || infos[0].ID != mc.ID || infos[0].Status != "running" || infos[0].Active != active {
				t.Fatalf("busy Stop changed registry: %+v", infos)
			}
			state := snapshot.States[mc.ID]
			if state == nil || !state.Running || state.Paused || len(snapshot.StopCalls)+len(snapshot.RemoveCalls) != 0 {
				t.Fatalf("busy Stop reached Docker destruction: %+v", snapshot)
			}
			if pending, err := p.pendingRequests(mc.ID); !pending || err != nil {
				t.Fatalf("busy Stop deleted journal: pending=%v err=%v", pending, err)
			}
			if hookCalls != 0 {
				t.Fatalf("busy Stop called afterDestroy %d times", hookCalls)
			}
			select {
			case <-reclaimCtx.Done():
				t.Fatal("busy Stop cancelled reclaim")
			default:
			}
		}
		assertBusy(2)
		releaseFirst()
		assertBusy(1)
		releaseSecond()
		if err := p.Stop(ctx, mc.ID); err != nil {
			t.Fatalf("Stop after all references released: %v", err)
		}
		snapshot := f.snapshot()
		if len(p.List()) != 0 || len(snapshot.StopCalls) != 1 || snapshot.StopCalls[0] != mc.ID ||
			len(snapshot.RemoveCalls) != 1 || snapshot.RemoveCalls[0] != mc.ID || hookCalls != 1 {
			t.Fatalf("drained Stop did not destroy exactly once: hook calls=%d snapshot=%+v", hookCalls, snapshot)
		}
		if _, err := os.Stat(journalDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("successful Stop retained journal directory: %v", err)
		}
	})

	t.Run("reference acquired while waiting for lifecycle lease", func(t *testing.T) {
		ctx := context.Background()
		f := &fakeDocker{}
		p := NewContainerPool(f, PoolConfig{Owner: "test-owner"})
		defer p.Shutdown(ctx)
		mc, err := p.GetOrCreate(ctx, "img", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		releaseLease, err := p.lease(ctx, computerLifecycleLease)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if releaseLease != nil {
				releaseLease()
			}
		}()
		stopCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		waitCtx := &leaseWaitContext{Context: stopCtx, selecting: make(chan struct{})}
		stopped := make(chan error, 1)
		go func() { stopped <- p.Stop(waitCtx, mc.ID) }()
		awaitDocker(t, waitCtx.selecting)
		select {
		case err := <-stopped:
			t.Fatalf("Stop bypassed lifecycle lease: %v", err)
		default:
		}
		if snapshot := f.snapshot(); len(snapshot.StopCalls)+len(snapshot.RemoveCalls) != 0 {
			t.Fatalf("queued Stop reached Docker destruction: %+v", snapshot)
		}
		// The lifecycle holder pins its task before releasing the lease to Stop.
		releaseTask, err := p.pin(mc.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer releaseTask()
		releaseLease()
		releaseLease = nil
		if err := awaitDocker(t, stopped); !errors.Is(err, ErrContainerBusy) {
			t.Fatalf("Stop did not recheck active references after acquiring lease: %v", err)
		}
		infos, snapshot := p.List(), f.snapshot()
		if len(infos) != 1 || infos[0].ID != mc.ID || infos[0].Status != "running" || infos[0].Active != 1 ||
			len(snapshot.StopCalls)+len(snapshot.RemoveCalls) != 0 || snapshot.States[mc.ID] == nil || !snapshot.States[mc.ID].Running {
			t.Fatalf("queued busy Stop did not retain active computer: %+v; %+v", infos, snapshot)
		}
		releaseTask()
		if err := p.Stop(ctx, mc.ID); err != nil {
			t.Fatalf("drained computer could not be destroyed: %v", err)
		}
		if snapshot := f.snapshot(); len(p.List()) != 0 || len(snapshot.StopCalls) != 1 || len(snapshot.RemoveCalls) != 1 {
			t.Fatalf("drained Stop did not destroy exactly once: %+v", snapshot)
		}
	})

	t.Run("found", func(t *testing.T) {
		f := &fakeDocker{}
		p := NewContainerPool(f, PoolConfig{Owner: "test-owner"})
		defer p.Shutdown(context.Background())
		p.containers[computerKey] = &ManagedContainer{ID: "stop-container-0001", Image: "img", Status: "running"}
		if err := p.Stop(context.Background(), "stop-container-0001"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(p.List()) != 0 {
			t.Error("expected container removed from pool")
		}
	})

	t.Run("not found", func(t *testing.T) {
		f := &fakeDocker{}
		p := NewContainerPool(f, PoolConfig{Owner: "test-owner"})
		defer p.Shutdown(context.Background())
		if err := p.Stop(context.Background(), "missing-container-9"); err == nil {
			t.Error("expected not found error")
		}
	})

	t.Run("after destroy hook", func(t *testing.T) {
		for _, removeErr := range []error{nil, errFake} {
			f := &fakeDocker{removeErr: removeErr}
			p := NewContainerPool(f, PoolConfig{Owner: "test-owner"})
			calls := 0
			p.setAfterDestroy(func(context.Context) error {
				if p.contains("stop-container-0003") {
					t.Error("hook ran before the computer was unregistered")
				}
				calls++
				return errFake
			})
			p.containers[computerKey] = &ManagedContainer{ID: "stop-container-0003", Image: "img", Status: "running"}
			err := p.Stop(context.Background(), "stop-container-0003")
			p.Shutdown(context.Background())
			if removeErr == nil && (err != nil || calls != 1) {
				t.Fatalf("successful destroy: err=%v hook calls=%d", err, calls)
			}
			if removeErr != nil && (err == nil || calls != 0) {
				t.Fatalf("failed destroy: err=%v hook calls=%d", err, calls)
			}
		}
	})

	for _, tc := range []struct {
		name               string
		stopErr, removeErr error
	}{
		{"stop timeout but removed", context.DeadlineExceeded, nil},
		{"remove failed", nil, errFake},
		{"stop and remove failed", context.DeadlineExceeded, errFake},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeDocker{stopErr: tc.stopErr, removeErr: tc.removeErr}
			p := NewContainerPool(f, PoolConfig{Owner: "test-owner"})
			defer p.Shutdown(context.Background())
			p.containers[computerKey] = &ManagedContainer{ID: "stop-container-0002", Image: "img", Status: "running"}
			err := p.Stop(context.Background(), "stop-container-0002")
			if len(f.snapshot().RemoveCalls) != 1 {
				t.Fatal("expected explicit removal attempt")
			}
			if tc.removeErr == nil {
				if err != nil || len(p.List()) != 0 {
					t.Fatalf("successful removal must succeed and clear registry: %v", err)
				}
			} else {
				if !errors.Is(err, tc.removeErr) || (tc.stopErr != nil && !errors.Is(err, tc.stopErr)) {
					t.Fatalf("removal failure lost underlying errors: %v", err)
				}
				if infos := p.List(); len(infos) != 1 || infos[0].Status != "quarantined" {
					t.Fatalf("failed removal must retain quarantined environment: %+v", infos)
				}
			}
		})
	}
}

func TestPool_IdleZeroDisablesFreeze(t *testing.T) {
	f := &fakeDocker{}
	p := NewContainerPool(f, PoolConfig{Owner: "test-owner", IdleTimeout: 0})
	defer p.Shutdown(context.Background())
	p.containers[computerKey] = &ManagedContainer{
		ID: "idle-zero", Image: "img", Status: "running", LastUsed: time.Now().Add(-24 * time.Hour),
	}
	p.cleanup()
	if len(f.snapshot().PauseCalls) != 0 || p.List()[0].Status != "running" {
		t.Fatal("idle_timeout=0 froze the computer")
	}
}

func TestPool_Cleanup(t *testing.T) {
	f := &fakeDocker{}
	p := NewContainerPool(f, PoolConfig{Owner: "test-owner", IdleTimeout: time.Nanosecond})
	defer p.Shutdown(context.Background())
	p.containers[computerKey] = &ManagedContainer{
		ID:       "idle-container-0001",
		Image:    "img",
		Status:   "running",
		LastUsed: time.Now().Add(-time.Hour),
	}
	p.cleanup()
	if len(p.List()) != 1 || p.List()[0].Status != "frozen" || len(f.snapshot().PauseCalls) != 1 || len(f.snapshot().RemoveCalls) != 0 {
		t.Error("expected idle container to be frozen and retained")
	}
}

func TestPool_CleanupLoopStops(t *testing.T) {
	f := &fakeDocker{}
	p := NewContainerPool(f, PoolConfig{Owner: "test-owner"})
	p.Shutdown(context.Background()) // closes stopCh

	select {
	case <-p.scannerDone:
	default:
		t.Fatal("shutdown returned before scanner stopped")
	}
	p.cleanup()
	if len(f.snapshot().PauseCalls) != 0 {
		t.Fatal("closed scanner issued pause")
	}
}

func heldReclaimJob(result reclaim.Result, done <-chan struct{}) *reclaim.Job {
	results := make(chan reclaim.Result, 1)
	results <- result
	close(results)
	return &reclaim.Job{Result: results, Done: done}
}

func awaitReclaimCount(t *testing.T, p *ContainerPool, want int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		p.mu.RLock()
		n, changed := p.reclaims, p.changed
		p.mu.RUnlock()
		if n == want {
			return
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("reclaim references = %d, want %d", n, want)
		}
	}
}

func TestPool_ReclaimTimeoutRetainsReferenceUntilDone(t *testing.T) {
	f, p, mc := newFreezePool(t)
	done := make(chan struct{})
	var once sync.Once
	finish := func() { once.Do(func() { close(done) }) }
	defer finish()
	started := make(chan context.Context, 1)
	job := heldReclaimJob(reclaim.Result{Status: "timeout", Error: "deadline_exceeded"}, done)
	p.mu.Lock()
	p.reclaim = func(ctx context.Context, _, _ string) *reclaim.Job {
		started <- ctx
		return job
	}
	p.mu.Unlock()
	makeIdle(p, mc)
	if err := p.freeze(mc); err != nil {
		t.Fatal(err)
	}
	ctx := awaitDocker(t, started)
	awaitReclaimResult(t, p, "timeout")
	p.mu.Lock()
	if p.reclaims != 1 || mc.reclaimJob != job || mc.reclaimCancel == nil {
		p.mu.Unlock()
		t.Fatal("request timeout released the live helper")
	}
	p.cancelReclaimLocked(mc)
	p.mu.Unlock()
	awaitDocker(t, ctx.Done())
	d := &DockerRunner{cli: f, pool: p}
	m, err := d.BeginComputerMaintenance()
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := m.Drain(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Drain did not wait for helper exit: %v", err)
	}
	finish()
	awaitReclaimCount(t, p, 0)
	p.mu.RLock()
	cleared := mc.reclaimJob == nil && mc.reclaimCancel == nil
	p.mu.RUnlock()
	if !cleared {
		t.Fatal("completed helper retained its job or cancellation")
	}
	m2, err := d.BeginComputerMaintenance()
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Close()
	if err := m2.Drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertRetained(t, f, p, mc.ID, "frozen")
}

func TestPool_SupersededReclaimDoneCannotClearNewJob(t *testing.T) {
	_, p, mc := newFreezePool(t)
	oldDone, newDone := make(chan struct{}), make(chan struct{})
	var oldOnce, newOnce sync.Once
	finishOld := func() { oldOnce.Do(func() { close(oldDone) }) }
	finishNew := func() { newOnce.Do(func() { close(newDone) }) }
	defer finishOld()
	defer finishNew()
	oldJob := heldReclaimJob(reclaim.Result{Status: "timeout"}, oldDone)
	newJob := heldReclaimJob(reclaim.Result{Status: "ok"}, newDone)
	var calls atomic.Int32
	started := make(chan context.Context, 2)
	p.mu.Lock()
	p.reclaim = func(ctx context.Context, _, _ string) *reclaim.Job {
		started <- ctx
		if calls.Add(1) == 1 {
			return oldJob
		}
		return newJob
	}
	mc.Status = "frozen"
	p.startReclaimLocked(mc)
	p.mu.Unlock()
	oldCtx := awaitDocker(t, started)
	awaitReclaimResult(t, p, "timeout")
	p.mu.Lock()
	p.startReclaimLocked(mc)
	p.mu.Unlock()
	awaitDocker(t, oldCtx.Done())
	newCtx := awaitDocker(t, started)
	awaitReclaimResult(t, p, "ok")
	finishOld()
	awaitReclaimCount(t, p, 1)
	p.mu.RLock()
	correct := mc.reclaimJob == newJob && mc.reclaimCancel != nil && mc.reclaimEpoch == 2 && mc.reclaimResult.Status == "ok"
	p.mu.RUnlock()
	if !correct || newCtx.Err() != nil {
		t.Fatal("old helper exit cleared or canceled the new epoch")
	}
	finishNew()
	awaitReclaimCount(t, p, 0)
}

func TestPool_RecoveryFailurePrecedesInspectAndPolicy(t *testing.T) {
	for _, result := range []reclaim.Result{
		{Status: "failed", Error: "policy_recovery_failed"},
		{Status: "busy", PolicyRestored: true},
		{Status: "unsupported", Error: "platform_unsupported"},
		{Status: "ok", PolicyRestored: false},
		{Status: "skipped", PolicyRestored: true, Error: "policy_recovery_failed"},
	} {
		t.Run(result.Status+"/"+result.Error, func(t *testing.T) {
			f, p, mc := newFreezePool(t)
			makeIdle(p, mc)
			if err := p.freeze(mc); err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			f.physicalLocked(mc.ID).HostConfig.Memory++
			f.mu.Unlock()
			before := f.snapshot()
			p.mu.Lock()
			p.recoverReclaim = mockReclaim(func(context.Context, string, string) reclaim.Result { return result })
			p.mu.Unlock()
			if err := p.ensureRunning(t.Context(), mc, mc.policy); err == nil {
				t.Fatal("unresolved recovery permitted execution")
			}
			after := f.snapshot()
			if len(after.ContainerInspectCalls) != len(before.ContainerInspectCalls) || len(after.UnpauseCalls) != 0 || len(after.StartCalls) != len(before.StartCalls) {
				t.Fatal("failed recovery reached inspection or thaw")
			}
			p.mu.RLock()
			policyErr := mc.policyErr
			p.mu.RUnlock()
			if policyErr != nil {
				t.Fatal("pending temporary policy was validated")
			}
			awaitReclaimCount(t, p, 0)
			assertRetained(t, f, p, mc.ID, "frozen")
		})
	}
}

func TestPool_RecoveryWaitsForCanceledWriterBeforeAdmittingWake(t *testing.T) {
	f, p, mc := newFreezePool(t)
	logs := captureFreezeLogs(t, p)
	oldDone, results := make(chan struct{}), make(chan reclaim.Result, 1)
	var once sync.Once
	finish := func() { once.Do(func() { close(oldDone) }) }
	defer finish()
	started := make(chan context.Context, 1)
	p.mu.Lock()
	p.reclaim = func(ctx context.Context, _, _ string) *reclaim.Job {
		started <- ctx
		return &reclaim.Job{Result: results, Done: oldDone}
	}
	p.mu.Unlock()
	makeIdle(p, mc)
	if err := p.freeze(mc); err != nil {
		t.Fatal(err)
	}
	oldCtx := awaitDocker(t, started)
	var recoveries atomic.Int32
	p.mu.Lock()
	p.recoverReclaim = mockReclaim(func(ctx context.Context, id, owner string) reclaim.Result {
		if oldCtx.Err() == nil || ctx.Err() != nil || id != mc.ID || owner != p.cfg.Owner {
			t.Error("recovery ran before cancellation or inherited the reclaim context")
		}
		recoveries.Add(1)
		_ = p.List()
		return reclaim.Result{Status: "skipped", Method: "recovery", PolicyRestored: true}
	})
	p.mu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := p.acquireID(ctx, mc.ID); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("unresolved writer permitted wake: %v", err)
	}
	if recoveries.Load() != 0 || len(f.snapshot().UnpauseCalls) != 0 {
		t.Fatal("recovery passed before the writer exited")
	}
	results <- reclaim.Result{Status: "ok", Method: "memory.reclaim", CountersValid: true, ReclaimedBytes: 60}
	close(results)
	logs.wait(t, "event=reclaim", "phase=finish", "published=false", "canceled=true", "superseded=false")
	awaitReclaimCount(t, p, 1)
	if p.List()[0].Reclaim != nil {
		t.Fatal("canceled reclaim result was published")
	}
	finish()
	awaitReclaimCount(t, p, 0)
	release, err := p.acquireID(t.Context(), mc.ID)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if recoveries.Load() != 1 || len(f.snapshot().UnpauseCalls) != 1 {
		t.Fatal("completed writer recovery did not wake the same ID")
	}
	assertRetained(t, f, p, mc.ID, "running")
}

func TestPool_RecoveryWaitsForResultAndDoneWithinCallerBudget(t *testing.T) {
	for _, doneFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("done_first=%t", doneFirst), func(t *testing.T) {
			f, p, mc := newFreezePool(t)
			makeIdle(p, mc)
			if err := p.freeze(mc); err != nil {
				t.Fatal(err)
			}
			results, done := make(chan reclaim.Result, 1), make(chan struct{})
			var once sync.Once
			finish := func() { once.Do(func() { close(done) }) }
			defer finish()
			if doneFirst {
				finish()
			} else {
				results <- reclaim.Result{Status: "ok", PolicyRestored: true}
			}
			p.mu.Lock()
			p.recoverReclaim = func(context.Context, string, string) *reclaim.Job {
				return &reclaim.Job{Result: results, Done: done}
			}
			p.mu.Unlock()
			before := f.snapshot()
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
			defer cancel()
			if err := p.ensureRunning(ctx, mc, mc.policy); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("recovery did not respect caller budget: %v", err)
			}
			if after := f.snapshot(); len(after.ContainerInspectCalls) != len(before.ContainerInspectCalls) || len(after.UnpauseCalls) != 0 {
				t.Fatal("recovery bypassed missing completion or result")
			}
			if !doneFirst {
				awaitReclaimCount(t, p, 1)
				finish()
			}
			awaitReclaimCount(t, p, 0)
		})
	}
}

func TestPool_RestartRestoresPendingPolicyBeforeValidationWithoutWaking(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("failure=%t", fail), func(t *testing.T) {
			f, old, mc := newFreezePool(t)
			makeIdle(old, mc)
			if err := old.freeze(mc); err != nil {
				t.Fatal(err)
			}
			old.Shutdown(t.Context())
			f.mu.Lock()
			info := f.physicalLocked(mc.ID)
			info.HostConfig.Memory = 1
			f.listResult = []container.Summary{{ID: mc.ID, Image: mc.Image, State: "paused", Labels: maps.Clone(info.Config.Labels)}}
			f.mu.Unlock()
			p := NewContainerPool(f, old.cfg)
			defer p.Shutdown(t.Context())
			var recoveries atomic.Int32
			p.mu.Lock()
			p.recoverReclaim = mockReclaim(func(ctx context.Context, id, owner string) reclaim.Result {
				if ctx.Err() != nil || id != mc.ID || owner != old.cfg.Owner {
					t.Error("restart recovery used an untrusted target")
				}
				_ = p.List()
				recoveries.Add(1)
				if fail {
					return reclaim.Result{Status: "busy", Error: "policy_recovery_pending"}
				}
				f.mu.Lock()
				f.physicalLocked(id).HostConfig.Memory = 0
				f.mu.Unlock()
				return reclaim.Result{Status: "ok", Method: "recovery", PolicyRestored: true}
			})
			p.mu.Unlock()
			before := f.snapshot()
			if err := p.RecoverExisting(t.Context()); (err != nil) != fail {
				t.Fatalf("restart recovery error = %v, want failure=%t", err, fail)
			}
			awaitReclaimCount(t, p, 0)
			if recoveries.Load() != 1 || len(f.snapshot().UnpauseCalls) != 0 || len(f.snapshot().StartCalls) != len(before.StartCalls) {
				t.Fatal("restart bypassed recovery or woke the computer")
			}
			if fail {
				assertRetained(t, f, p, mc.ID, "quarantined")
				if len(f.snapshot().ContainerInspectCalls) != len(before.ContainerInspectCalls) {
					t.Fatal("pending restart policy was inspected for execution")
				}
			} else {
				assertRetained(t, f, p, mc.ID, "frozen")
				release, err := p.acquireID(t.Context(), mc.ID)
				if err != nil {
					t.Fatal(err)
				}
				release()
				if recoveries.Load() != 2 {
					t.Fatal("wake did not recheck the recovery transaction after restart")
				}
			}
		})
	}
}

type unavailableStartupReclaimDocker struct{ *startupRecoveryDocker }

func (*unavailableStartupReclaimDocker) DaemonHost() string { return "tcp://invalid" }

func TestDockerStartupUnavailableRecoveryBlocksPolicyValidation(t *testing.T) {
	for _, settings := range []bool{false, true} {
		t.Run(fmt.Sprintf("settings=%t", settings), func(t *testing.T) {
			f, cfg, id, _ := newStartupRecoveryFixture(t)
			info := f.addComputer(t, cfg, id)
			info.State = fakeState("paused")
			info.HostConfig.Memory = 1
			newDockerClient = func(context.Context) (dockerAPI, error) {
				return &unavailableStartupReclaimDocker{f}, nil
			}
			var d *DockerRunner
			var err error
			if settings {
				d, err = NewDockerRunnerForSettings(t.Context(), cfg, id)
			} else {
				d, err = NewDockerRunner(t.Context(), cfg)
			}
			if d != nil {
				_ = d.Shutdown(t.Context())
			}
			if d != nil || err == nil || !strings.Contains(err.Error(), "recover docker reclaim policy") {
				t.Fatalf("startup bypassed recovery or validated temporary policy: %v", err)
			}
			if after := f.fake.snapshot(); len(after.ContainerInspectCalls) != 1 || len(after.StartCalls)+len(after.UnpauseCalls)+len(after.RemoveCalls)+len(after.StopCalls) != 0 {
				t.Fatal("unavailable startup recovery allowed lifecycle I/O")
			}
			lock, err := acquireInstanceLock(cfg.StateDir)
			if err != nil {
				t.Fatalf("failed startup retained instance lock: %v", err)
			}
			if err := lock.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
