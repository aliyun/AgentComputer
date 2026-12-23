package inflight

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestFreezeFailsWhileWorkIsInFlight(t *testing.T) {
	g := New()
	g.lastDone.Store(time.Now().Add(-time.Hour).UnixNano())

	done := g.Begin()
	if g.Freeze(time.Minute) {
		t.Fatal("froze the gate while a call was in flight")
	}

	done()
	// The release above stamps lastDone, so a quiet period longer than the test
	// has run must still refuse.
	if g.Freeze(time.Minute) {
		t.Fatal("froze the gate although the call had only just finished")
	}
}

func TestFreezeSucceedsAfterQuietPeriod(t *testing.T) {
	g := New()
	g.Begin()()

	// A zero quiet period keeps the assertion about TryLock alone: with any
	// positive value two clock reads can land in the same tick and the idleness
	// check would fail for reasons that have nothing to do with the gate.
	if !g.Freeze(0) {
		t.Fatal("expected to freeze an idle gate")
	}
	g.Unfreeze()
}

// The point of the whole package: once frozen, work cannot start. A blocked
// caller waiting a few seconds is the intended behaviour, not a bug.
func TestFrozenGateBlocksNewWorkUntilUnfrozen(t *testing.T) {
	g := New()
	if !g.Freeze(0) {
		t.Fatal("expected to freeze an idle gate")
	}

	started := make(chan struct{})
	go func() {
		done := g.Begin()
		close(started)
		done()
	}()

	select {
	case <-started:
		t.Fatal("work started while the gate was frozen")
	case <-time.After(50 * time.Millisecond):
	}

	g.Unfreeze()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("work stayed blocked after Unfreeze")
	}
}

// A fresh process must serve its own quiet period before work may be frozen,
// which gives a freshly started service time to settle first.
func TestNewGateWithholdsFreezeForTheQuietPeriod(t *testing.T) {
	if New().Freeze(time.Minute) {
		t.Fatal("a brand new gate must not be freezable")
	}
}

func TestIdleTracksCompletion(t *testing.T) {
	g := New()
	g.lastDone.Store(time.Now().Add(-time.Hour).UnixNano())

	if idle := g.Idle(); idle < time.Hour {
		t.Fatalf("expected roughly an hour of idleness, got %s", idle)
	}

	g.Begin()()
	if idle := g.Idle(); idle > time.Minute {
		t.Fatalf("a completed call should have reset idleness, got %s", idle)
	}
}

// Callers that do not care about freezes (tests, disabled paths) pass nil.
func TestWaitDrainsActiveWork(t *testing.T) {
	g := New()
	done := g.Begin()
	finished := make(chan struct{})
	go func() { g.Wait(); close(finished) }()
	select {
	case <-finished:
		t.Fatal("wait returned before active work finished")
	case <-time.After(20 * time.Millisecond):
	}
	done()
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("wait did not return after draining")
	}
	g.Begin()()
}

func TestNilGate(t *testing.T) {
	var g *Gate
	g.Wait()

	g.Begin()() // must not panic

	if g.Freeze(0) {
		t.Fatal("a nil gate must never report itself frozen: without the signal no moment is known to be safe")
	}
	if idle := g.Idle(); idle != 0 {
		t.Fatalf("expected zero idleness from a nil gate, got %s", idle)
	}
}

func TestFreezeRechecksQuietPeriodAfterConcurrentCompletion(t *testing.T) {
	// Exercise the old Idle -> TryLock window without adding a production hook.
	// Each reader simulates a long-running call whose previous completion was
	// old enough, then records a real completion through Begin's release func.
	g := New()
	old := time.Now().Add(-time.Hour).UnixNano()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for i := 0; i < 200000; i++ {
			done := g.Begin()
			g.lastDone.Store(old) // held read lock: Freeze cannot succeed here
			done()
		}
	}()

	violated := false
	for running := true; running; {
		if g.Freeze(time.Minute) {
			// No reader can update lastDone while we hold the write lock. Thus
			// a recent stamp proves Freeze skipped the required quiet period.
			violated = violated || g.Idle() < time.Minute
			g.Unfreeze()
		}
		select {
		case <-finished:
			running = false
		default:
		}
	}
	if violated {
		t.Fatal("Freeze succeeded immediately after a concurrent completion")
	}
	// A failed locked recheck must not leave the gate locked.
	if !g.Freeze(0) {
		t.Fatal("failed quiet-period check left the gate frozen")
	}
	g.Unfreeze()
}

func TestMaintenanceIsIndependentOfBusinessAdmission(t *testing.T) {
	g := New()
	maintenance := g.Maintenance()
	done := g.Begin()
	lease := maintenance.TryAcquire()
	if lease == nil || !maintenance.Busy() {
		t.Fatal("business work should not block settings maintenance acquisition")
	}
	if duplicate := maintenance.TryAcquire(); duplicate != nil {
		duplicate.Release()
		t.Fatal("a second maintenance operation acquired the lease")
	}
	done()
	g.Begin()() // a maintenance lease alone must not freeze business work
	lease.Release()
	if maintenance.Busy() {
		t.Fatal("released maintenance still reported as busy")
	}
	if g.Freeze(time.Hour) {
		g.Unfreeze()
		t.Fatal("the lease changed the gate's quiet-window semantics")
	}
}

func TestMaintenanceConcurrentAcquisitionAndStaleRelease(t *testing.T) {
	var m Maintenance
	var wg sync.WaitGroup
	start := make(chan struct{})
	leases := make(chan *Lease, 32)
	for i := 0; i < cap(leases); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if lease := m.TryAcquire(); lease != nil {
				leases <- lease
			}
		}()
	}
	close(start)
	wg.Wait()
	if len(leases) != 1 {
		t.Fatalf("got %d maintenance leases; want exactly one", len(leases))
	}
	first := <-leases
	first.Release()
	next := m.TryAcquire()
	if next == nil {
		t.Fatal("could not acquire maintenance after release")
	}
	first.Release()
	if unexpected := m.TryAcquire(); unexpected != nil {
		unexpected.Release()
		t.Fatal("a stale release cleared a later lease")
	}
	next.Release()
}

func TestConcurrentBeginAndFreezeAreMutuallyExclusive(t *testing.T) {
	g := New()
	var active, frozen, violations atomic.Int64
	var workers sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 8; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			for j := 0; j < 1000; j++ {
				done := g.Begin()
				active.Add(1)
				if frozen.Load() != 0 {
					violations.Add(1)
				}
				runtime.Gosched()
				active.Add(-1)
				done()
				runtime.Gosched()
			}
		}()
	}
	close(start)
	freezes := 0
	for i := 0; i < 10000; i++ {
		if g.Freeze(0) {
			freezes++
			frozen.Store(1)
			if active.Load() != 0 {
				violations.Add(1)
			}
			runtime.Gosched()
			if active.Load() != 0 {
				violations.Add(1)
			}
			frozen.Store(0)
			g.Unfreeze()
		}
		runtime.Gosched()
	}
	workers.Wait()
	if freezes == 0 {
		t.Fatal("test did not exercise a successful freeze")
	}
	if n := violations.Load(); n != 0 {
		t.Fatalf("work and freeze overlapped %d times", n)
	}
}
