// Package inflight tracks the tool calls that are executing right now, so a
// restart can pick a moment when interrupting one is impossible.
//
// Nothing else in the codebase carries that signal: the container pool's
// LastUsed is stamped when a container is handed out, which cannot tell a
// nine-minute shell still running from a call that ended seconds ago.
package inflight

import (
	"sync"
	"sync/atomic"
	"time"
)

// Gate is an RWMutex rather than a counter on purpose. Reading a counter and
// then acting on it leaves a window in which a new call arrives, which is
// exactly the case the restart must never hit; TryLock decides and freezes in
// one atomic step.
type Gate struct {
	mu          sync.RWMutex
	lastDone    atomic.Int64 // UnixNano of the most recent completion
	maintenance Maintenance
}

// Maintenance returns the shared coordinator for settings resource changes and
// manual restarts. Acquire its lease before quiescing business work, and hold it
// until the maintenance operation has finished.
func (g *Gate) Maintenance() *Maintenance {
	if g == nil {
		return nil
	}
	return &g.maintenance
}

// Maintenance serializes resource changes without blocking business admission.
// A zero value is ready to use. Holders that must stop business work use the
// corresponding admission or drain mechanism separately.
type Maintenance struct {
	holder atomic.Pointer[Lease]
}

// TryAcquire takes exclusive maintenance ownership without waiting, returning
// nil if another operation already owns it or the coordinator is nil.
func (m *Maintenance) TryAcquire() *Lease {
	if m == nil || m.Busy() {
		return nil
	}
	lease := &Lease{maintenance: m}
	if !m.holder.CompareAndSwap(nil, lease) {
		return nil
	}
	return lease
}

// Busy reports current maintenance ownership for status display. Use TryAcquire
// rather than Busy to authorize an operation.
func (m *Maintenance) Busy() bool { return m != nil && m.holder.Load() != nil }

// Lease represents exclusive ownership of a maintenance operation.
type Lease struct {
	maintenance *Maintenance
}

// Release relinquishes ownership. Repeated and concurrent calls are safe and
// cannot affect a later lease. Release may run on a different goroutine.
func (l *Lease) Release() {
	if l != nil && l.maintenance != nil {
		l.maintenance.holder.CompareAndSwap(l, nil)
	}
}

// New stamps the current time as the last activity, which gives every process
// start a full quiet period of grace before work may be frozen again.
func New() *Gate {
	g := &Gate{}
	g.lastDone.Store(time.Now().UnixNano())
	return g
}

// Begin registers one unit of work and returns its release func. It blocks
// while a restart holds the gate frozen: making a caller wait a few seconds
// beats handing it a result that was severed mid-flight. A nil Gate is a no-op
// so tests and disabled paths can pass nil, matching how mcpserver.NewServer
// already tolerates a nil *ToolGate.
//
// The returned func may run on another goroutine — an RWMutex is not bound to
// the goroutine that locked it.
func (g *Gate) Begin() func() {
	if g == nil {
		return func() {}
	}
	g.mu.RLock()
	return func() {
		g.lastDone.Store(time.Now().UnixNano())
		g.mu.RUnlock()
	}
}

// Idle reports how long ago the last unit of work finished. It is meant for log
// lines only: a decision made on it would race with the very calls it measures,
// which is what Freeze exists to avoid.
func (g *Gate) Idle() time.Duration {
	if g == nil {
		return 0
	}
	return time.Since(time.Unix(0, g.lastDone.Load()))
}

// Freeze succeeds only when nothing is in flight and nothing has finished
// within quiet. On success no new work can start until Unfreeze — the caller is
// about to replace this process. A nil Gate never
// freezes: without the signal there is no moment known to be safe.
//
// TryLock does not queue, so a failed attempt leaves readers untouched; a
// blocking Lock would make every later RLock wait behind it.
func (g *Gate) Freeze(quiet time.Duration) bool {
	if g == nil || g.Idle() < quiet {
		return false
	}
	if !g.mu.TryLock() {
		return false
	}
	// Work may have both started and finished since the optimistic Idle check.
	// Recheck under the write lock, while no completion can change lastDone.
	if g.Idle() < quiet {
		g.mu.Unlock()
		return false
	}
	return true
}

func (g *Gate) Wait() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.mu.Unlock()
}

// Unfreeze releases the gate. It may run on a different goroutine than Freeze.
func (g *Gate) Unfreeze() { g.mu.Unlock() }
