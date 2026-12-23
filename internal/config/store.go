package config

import (
	"sync"
	"sync/atomic"
)

// Store holds the process's configuration and enforces one rule: a published
// *Config is immutable.
//
// Readers take a snapshot with Current and may hold it for as long as they
// like. Writers go through Update, which copies, mutates the copy, and swaps
// the pointer. Nothing ever writes into a struct another goroutine might be
// reading.
//
// Store does not apply settings or notify consumers; Settings coordinates runtime publication.
type Store struct {
	mu  sync.Mutex // serializes writers, so read-copy-swap is atomic between them
	ptr atomic.Pointer[Config]
}

func NewStore(cfg *Config) *Store {
	s := &Store{}
	s.ptr.Store(cfg)
	return s
}

// Current returns the configuration as it stands. The result is shared and must
// be treated as read-only; to change something, use Update.
//
// Callers should take one snapshot at the start of an operation and use it
// throughout, rather than calling Current at each point they need a field. Two
// calls can straddle an update and disagree — which for, say, run_code would
// mean deciding "docker" on one line and executing locally on the next.
func (s *Store) Current() *Config { return s.ptr.Load() }

// Update applies mutate to a deep copy of the current configuration and
// publishes the result, which it also returns. mutate may write freely,
// including into maps and slices: it is handed a copy nobody else can see yet.
func (s *Store) Update(mutate func(*Config)) *Config {
	s.mu.Lock()
	defer s.mu.Unlock()

	next := s.ptr.Load().Clone()
	mutate(next)
	s.ptr.Store(next)
	return next
}

// Clone returns a deep copy. Mutating the result — including through its maps
// and slices — cannot be observed through the original.
//
// Every reference-typed field has to be handled here. When you add one to
// Config, add it below; TestCloneCoversEveryField fails until you do.
func (c *Config) Clone() *Config {
	if c == nil {
		return nil
	}
	out := *c

	out.DisabledTools = cloneSlice(c.DisabledTools)
	out.Filesystem.AllowedDirectories = cloneSlice(c.Filesystem.AllowedDirectories)
	out.DockerExecution.Volumes = cloneSlice(c.DockerExecution.Volumes)
	out.DockerExecution.Ports = cloneSlice(c.DockerExecution.Ports)
	out.DockerExecution.Env = cloneStringMap(c.DockerExecution.Env)
	out.RestrictedExecution.ReadonlyPaths = cloneSlice(c.RestrictedExecution.ReadonlyPaths)
	out.RestrictedExecution.WritablePaths = cloneSlice(c.RestrictedExecution.WritablePaths)
	out.RestrictedExecution.HiddenPaths = cloneSlice(c.RestrictedExecution.HiddenPaths)

	if c.DockerExecution.LanguageRuntimes != nil {
		runtimes := make(map[string]LanguageRuntime, len(c.DockerExecution.LanguageRuntimes))
		for name, rt := range c.DockerExecution.LanguageRuntimes {
			rt.RunArgs = cloneSlice(rt.RunArgs)
			runtimes[name] = rt
		}
		out.DockerExecution.LanguageRuntimes = runtimes
	}

	if c.MCPServers != nil {
		servers := make(map[string]MCPServerCfg, len(c.MCPServers))
		for name, srv := range c.MCPServers {
			servers[name] = srv.clone()
		}
		out.MCPServers = servers
	}

	return &out
}

func (c MCPServerCfg) clone() MCPServerCfg {
	c.Modes = MCPModes(cloneSlice([]string(c.Modes)))
	c.Args = cloneSlice(c.Args)
	c.Env = cloneStringMap(c.Env)
	if c.Enabled != nil {
		enabled := *c.Enabled
		c.Enabled = &enabled
	}
	return c
}

func cloneStringMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

// cloneSlice preserves nil because Settings distinguishes absent and empty lists.
func cloneSlice[T any](in []T) []T {
	if in == nil {
		return nil
	}
	return append(make([]T, 0, len(in)), in...)
}
