// Package runtimeview provides the effective built-in runtime shared by REST and MCP.
package runtimeview

import (
	"context"
	"errors"
	"sync"

	"agentcomputer/internal/executor"
	"agentcomputer/internal/fsops"
)

// A Scope identifies a resource lifetime, not a settings generation. Use the
// same scope for generations (or executors) that share a resource, and a fresh
// scope for independently replaceable resources.
type Scope string

const (
	ScopeExecution  Scope = "execution"
	ScopeFilesystem Scope = "filesystem"
)

// Spec describes a prepared runtime. Configure executor dependencies, including
// Secrets resolvers, before handing it to the registry; do not reconfigure or
// destroy a published resource while it can still be used.
type Spec struct {
	Mode            string
	Shell           *executor.ShellExecutor
	Code            *executor.CodeExecutor
	Filesystem      *fsops.Ops
	DisabledTools   []string
	ShellScope      Scope // defaults to ScopeExecution
	CodeScope       Scope // defaults to ScopeExecution
	FilesystemScope Scope // defaults to ScopeFilesystem
}

// Snapshot is returned by value and does not expose its policy collections.
// Languages come from the same Code executor that runs requests, without
// probing again or maintaining a separate mutable policy.
type Snapshot struct {
	Mode            string
	Shell           *executor.ShellExecutor
	Code            *executor.CodeExecutor
	Filesystem      *fsops.Ops
	Generation      uint64
	ShellScope      Scope
	CodeScope       Scope
	FilesystemScope Scope

	disabled  map[string]bool
	draining  map[Scope]int
	heldTools map[string]int
}

// LanguageInventory reads the current result for this snapshot's execution
// environment. It never schedules a probe or calls Docker.
func (s Snapshot) LanguageInventory() executor.LanguageInventory {
	return s.Code.LanguageInventory()
}

func (s Snapshot) Languages() []string           { return s.LanguageInventory().Names() }
func (s Snapshot) ToolDisabled(name string) bool { return s.disabled[name] || s.heldTools[name] != 0 }
func (s Snapshot) Draining(scope Scope) bool     { return s.draining[scope] != 0 }

func newSnapshot(spec Spec, generation uint64) Snapshot {
	s := Snapshot{Mode: spec.Mode, Shell: spec.Shell, Code: spec.Code, Filesystem: spec.Filesystem,
		Generation: generation, ShellScope: spec.ShellScope, CodeScope: spec.CodeScope, FilesystemScope: spec.FilesystemScope,
		disabled: nameSet(spec.DisabledTools)}
	if s.ShellScope == "" {
		s.ShellScope = ScopeExecution
	}
	if s.CodeScope == "" {
		s.CodeScope = ScopeExecution
	}
	if s.FilesystemScope == "" {
		s.FilesystemScope = ScopeFilesystem
	}
	return s
}

func nameSet(names []string) map[string]bool {
	set := make(map[string]bool, len(names))
	for _, name := range names {
		set[name] = true
	}
	return set
}

var (
	ErrDraining      = errors.New("runtime scope is draining")
	ErrDrainReleased = errors.New("runtime drain was released")
)

// Registry serializes publication and admission so a request can never select a
// resource using old defaults and acquire its reference under new policy.
// Main owns resource preparation, retirement, and serialization of apply steps.
type Registry struct {
	mu      sync.Mutex
	current Snapshot
	active  map[Scope]int
	changed chan struct{}
	hooks   []func()
}

func NewRegistry(initial Spec) *Registry {
	return &Registry{current: newSnapshot(initial, 1), active: make(map[Scope]int), changed: make(chan struct{})}
}

// Current reads metadata, without acquiring any resource lifetime reference.
func (r *Registry) Current() Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.current
}

func (r *Registry) Count(scope Scope) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active[scope]
}

// Publish atomically replaces the entire effective view. Quiesced scopes stay
// quiesced until their owner releases them. Existing references remain valid.
func (r *Registry) Publish(spec Spec) uint64 {
	generation, _ := r.PublishTogether(spec, nil)
	return generation
}

// PublishTogether excludes new admissions and metadata reads while committing a prepared peer policy.
func (r *Registry) PublishTogether(spec Spec, commit func() error) (uint64, error) {
	next := newSnapshot(spec, 0)
	var hooks []func()
	err := func() error {
		r.mu.Lock()
		defer r.mu.Unlock()
		if commit != nil {
			if err := commit(); err != nil {
				return err
			}
		}
		next.Generation = r.current.Generation + 1
		next.draining = r.current.draining
		next.heldTools = r.current.heldTools
		r.current = next
		hooks = r.hooks
		return nil
	}()
	if err != nil {
		return 0, err
	}
	notify(hooks)
	return next.Generation, nil
}

// OnChange registers a process-lifetime observer for publications and changes
// to open/closed admission. It runs synchronously outside the registry lock;
// concurrent updates may send redundant notifications. Use it for invalidation,
// not for copying settings into another authority.
func (r *Registry) OnChange(fn func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hooks = append(r.hooks, fn)
}

func notify(hooks []func()) {
	for _, fn := range hooks {
		fn()
	}
}

// Acquire selects a scope and pins it in the same critical section as reading
// the snapshot. selectScope must be pure and fast and must not call Registry
// methods. Return an empty scope for a metadata-only or disabled operation.
// When successful, release is idempotent and must be called after using the
// resource. A rejected acquisition returns the view used for the decision.
func (r *Registry) Acquire(selectScope func(Snapshot) Scope) (view Snapshot, release func(), err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	view = r.current
	scope := selectScope(view)
	if scope == "" {
		return view, func() {}, nil
	}
	if view.Draining(scope) {
		return view, nil, ErrDraining
	}
	r.active[scope]++
	return view, sync.OnceFunc(func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.active[scope]--
		if r.active[scope] == 0 {
			delete(r.active, scope)
			r.signalLocked()
		}
	}), nil
}

func (r *Registry) signalLocked() {
	close(r.changed)
	r.changed = make(chan struct{})
}

// Drain is a reversible closure of admission for a set of scopes. It covers
// only work that holds registry references. Computer background work and v2
// cleanup residues have their own owners; Main must use their lifecycle APIs
// before destroying resources, even after this drain succeeds.
type Drain struct {
	r        *Registry
	scopes   map[Scope]struct{}
	tools    map[string]struct{}
	released bool // guarded by r.mu
}

// Quiesce closes admission immediately without cancelling already admitted work.
// Overlapping drains each have to be released before a scope reopens.
func (r *Registry) Quiesce(scopes ...Scope) *Drain {
	d := &Drain{r: r, scopes: make(map[Scope]struct{}, len(scopes))}
	for _, scope := range scopes {
		if scope != "" {
			d.scopes[scope] = struct{}{}
		}
	}
	r.mu.Lock()
	hooks := d.adjustLocked(1)
	r.mu.Unlock()
	notify(hooks)
	return d
}

// QuiesceTools temporarily denies named MCP tools, including externally owned
// tools with no registry resource scope. Publication preserves these holds.
func (r *Registry) QuiesceTools(names ...string) *Drain {
	d := &Drain{r: r, tools: make(map[string]struct{}, len(names))}
	for _, name := range names {
		d.tools[name] = struct{}{}
	}
	r.mu.Lock()
	hooks := d.adjustLocked(1)
	r.mu.Unlock()
	notify(hooks)
	return d
}

func (d *Drain) adjustLocked(delta int) []func() {
	if len(d.scopes) == 0 && len(d.tools) == 0 {
		return nil
	}
	old := d.r.current.draining
	next := make(map[Scope]int, len(old)+len(d.scopes))
	for scope, n := range old {
		next[scope] = n
	}
	changed := false
	for scope := range d.scopes {
		next[scope] += delta
		if next[scope] == 0 {
			delete(next, scope)
		}
		changed = changed || ((old[scope] == 0) != (next[scope] == 0))
	}
	d.r.current.draining = next
	oldTools := d.r.current.heldTools
	nextTools := make(map[string]int, len(oldTools)+len(d.tools))
	for name, n := range oldTools {
		nextTools[name] = n
	}
	for name := range d.tools {
		nextTools[name] += delta
		if nextTools[name] == 0 {
			delete(nextTools, name)
		}
		changed = changed || ((oldTools[name] == 0) != (nextTools[name] == 0))
	}
	d.r.current.heldTools = nextTools
	if changed {
		return d.r.hooks
	}
	return nil
}

// Drain waits for all affected references, including older generations. The
// caller supplies the time budget. A timeout does not reopen admission.
func (d *Drain) Drain(ctx context.Context) error {
	r := d.r
	for {
		r.mu.Lock()
		if d.released {
			r.mu.Unlock()
			return ErrDrainReleased
		}
		if err := ctx.Err(); err != nil {
			r.mu.Unlock()
			return err
		}
		empty := true
		for scope := range d.scopes {
			if r.active[scope] != 0 {
				empty = false
				break
			}
		}
		if empty {
			r.mu.Unlock()
			return nil
		}
		changed := r.changed
		r.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Release restores admission under the currently published policy. Do not use
// it to reverse a permanent disable; publish the intended disabled view instead.
func (d *Drain) Release() {
	r := d.r
	r.mu.Lock()
	if d.released {
		r.mu.Unlock()
		return
	}
	d.released = true
	hooks := d.adjustLocked(-1)
	r.signalLocked()
	r.mu.Unlock()
	notify(hooks)
}
