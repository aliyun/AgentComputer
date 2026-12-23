package mcpclient

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"sync"
	"time"

	"agentcomputer/internal/config"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
)

// Variables permit deterministic short budgets in the existing test suite.
var (
	defaultInitTimeout    = 30 * time.Second
	defaultHealthInterval = 30 * time.Second
	healthTimeout         = 5 * time.Second
	unhealthyThreshold    = 2
	backoffMin            = time.Second
	backoffMax            = 60 * time.Second
	shutdownBudget        = 10 * time.Second
)

type supervisorCmd int

const cmdCheck supervisorCmd = 0

type controlRequest struct {
	ctx  context.Context
	done chan error
}

// One goroutine owns all connection attempts and timers. Application first
// closes admission/invalidate tickets under manager.mu, then takes a reliable
// barrier here before retiring resources. Attempts cannot race a replacement.
type supervisor struct {
	name          string
	m             *MCPClientManager
	ctx           context.Context
	stop          context.CancelFunc
	cmds          chan supervisorCmd
	controls      chan controlRequest
	kick, refresh chan struct{}
	prepare       chan prepareRequest
	prepareMu     sync.Mutex
	preparing     *prepareAttempt
}

type prepareRequest struct {
	done  chan error
	epoch uint64
	pin   bool
}

type prepareAttempt struct {
	done  chan struct{}
	err   error
	epoch uint64
	pin   bool
}

// pause acknowledges that prior work has stopped. The caller performs the
// destructive step, so a timed-out control cannot close anything later.
func (s *supervisor) pause(ctx context.Context) error {
	done := make(chan error, 1)
	select {
	case s.controls <- controlRequest{ctx: ctx, done: done}:
	case <-ctx.Done():
		return ctx.Err()
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
	select {
	case err := <-done:
		return err
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

func (s *supervisor) post(c supervisorCmd) {
	if c != cmdCheck {
		return
	}
	select {
	case s.cmds <- c:
	default:
	}
}

func (s *supervisor) prepareConnection(ctx context.Context, pin ...bool) error {
	epoch, allowed := s.ticket()
	if !allowed {
		return errAdmissionClosed
	}
	s.prepareMu.Lock()
	attempt := s.preparing
	if attempt == nil || attempt.epoch != epoch {
		attempt = &prepareAttempt{done: make(chan struct{}), epoch: epoch, pin: len(pin) != 0 && pin[0]}
		s.preparing = attempt
		go s.prepareShared(attempt)
	}
	s.prepareMu.Unlock()
	select {
	case <-attempt.done:
		return attempt.err
	case <-ctx.Done():
		return ctx.Err()
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

func (s *supervisor) prepareShared(attempt *prepareAttempt) {
	response := make(chan error, 1)
	select {
	case s.prepare <- prepareRequest{done: response, epoch: attempt.epoch, pin: attempt.pin}:
		select {
		case attempt.err = <-response:
		case <-s.ctx.Done():
			attempt.err = s.ctx.Err()
		}
	case <-s.ctx.Done():
		attempt.err = s.ctx.Err()
	}
	s.prepareMu.Lock()
	if s.preparing == attempt {
		s.preparing = nil
	}
	close(attempt.done)
	s.prepareMu.Unlock()
}

// These buffered signals are level-triggered: a queued wake always observes
// the latest committed policy, so concurrent updates do not need extra slots.
func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (s *supervisor) ticket() (uint64, bool) {
	s.m.mu.RLock()
	defer s.m.mu.RUnlock()
	life := s.m.lifetimes[s.name]
	if life == nil || !s.m.canAdmitLocked(s.name, life) || s.m.supervisors[s.name] != s {
		return 0, false
	}
	return life.epoch, true
}

func (s *supervisor) allowed() bool { _, ok := s.ticket(); return ok }

func (m *MCPClientManager) ComputerReady(computer ComputerLifecycle) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for name, binding := range m.computers {
		life, s := m.lifetimes[name], m.supervisors[name]
		if sameComputer(binding, computer) && life != nil && s != nil && m.canAdmitLocked(name, life) && !life.connecting && m.clients[name] == nil {
			life.suspended = false
			signal(s.kick)
		}
	}
}

func (s *supervisor) backgroundAllowed() bool {
	if !s.allowed() {
		return false
	}
	s.m.mu.RLock()
	life := s.m.lifetimes[s.name]
	suspended, wake := life.suspended, life.wakeForDial
	computer := s.m.computers[s.name]
	s.m.mu.RUnlock()
	return wake || !suspended && (computer == nil || computer.Running())
}

// tryDrop checks active references and application ownership atomically with
// detaching the client. An unhealthy upstream is not permission to cancel a
// different caller. A refused managed session retains tools for on-demand use.
func (s *supervisor) tryDrop(stale *client.Client) bool {
	s.m.mu.Lock()
	life := s.m.lifetimes[s.name]
	if life == nil || !s.m.canAdmitLocked(s.name, life) || life.active != 0 || s.m.supervisors[s.name] != s {
		s.m.mu.Unlock()
		return false
	}
	wrapper := s.m.clients[s.name]
	if wrapper != nil && stale != nil && wrapper.Client != stale {
		s.m.mu.Unlock()
		return true
	}
	delete(s.m.clients, s.name)
	life.retiring = wrapper != nil
	life.stale = nil
	if s.m.computers[s.name] == nil {
		s.m.unregisterLocked(s.name)
	}
	if st := s.m.states[s.name]; st != nil && st.state == StateConnected {
		st.state = StateDisconnected
	}
	s.m.mu.Unlock()
	if wrapper != nil {
		err := closeMCPClient(s.name, wrapper.Client, wrapper.cmd, wrapper.httpTransport, true)
		s.m.mu.Lock()
		life.retiring = false
		if err != nil {
			life.closeErr = err
		}
		s.m.mu.Unlock()
	}
	return true
}

func (s *supervisor) dial(ctx context.Context, epoch uint64, pin bool) error {
	s.m.mu.RLock()
	life := s.m.lifetimes[s.name]
	if life == nil || !s.m.canAdmitLocked(s.name, life) || s.m.supervisors[s.name] != s || (epoch != 0 && life.epoch != epoch) {
		s.m.mu.RUnlock()
		return errAdmissionClosed
	}
	ticket := life.epoch
	s.m.mu.RUnlock()
	return s.m.connectGeneration(ctx, s.name, ticket, pin)
}

func (s *supervisor) run(ctx context.Context) {
	var retry *time.Timer
	var retryC <-chan time.Time
	var health *time.Ticker
	var healthC <-chan time.Time
	var attempts, pingFails int
	stopRetry := func() {
		if retry != nil {
			retry.Stop()
		}
		retry, retryC = nil, nil
	}
	schedule := func(d time.Duration) { stopRetry(); retry = time.NewTimer(d); retryC = retry.C }
	stopHealth := func() {
		if health != nil {
			health.Stop()
		}
		health, healthC = nil, nil
	}
	startHealth := func() {
		stopHealth()
		pingFails = 0
		if s.m.computerFor(s.name) == nil && s.allowed() && s.m.clientFor(s.name) != nil {
			if d := s.healthInterval(); d > 0 {
				health = time.NewTicker(d)
				healthC = health.C
			}
		}
	}
	defer func() { stopRetry(); stopHealth() }()
	resume := func() {
		stopRetry()
		stopHealth()
		attempts = 0
		if !s.allowed() || s.unusable() != "" {
			return
		}
		s.m.retryCleared(s.name)
		s.m.mu.RLock()
		stale := s.m.lifetimes[s.name].stale
		s.m.mu.RUnlock()
		if stale != nil {
			s.tryDrop(stale)
			return
		}
		if s.m.clientFor(s.name) != nil {
			startHealth()
			return
		}
		if s.backgroundAllowed() {
			schedule(0)
		}
	}
	fail := func(reason string) {
		stopHealth()
		if !s.allowed() {
			return
		}
		if !s.tryDrop(nil) {
			schedule(backoffMin)
			return
		}
		if !s.allowed() {
			return
		}
		attempts++
		if s.m.computerFor(s.name) != nil {
			s.m.retryScheduled(s.name, reason, attempts, time.Time{})
			return
		}
		d := backoffFor(attempts)
		s.m.retryScheduled(s.name, reason, attempts, time.Now().Add(d))
		if shouldWarn(attempts) {
			log.Printf("[mcpclient] %q unavailable (attempt %d): %s; retrying in %s", s.name, attempts, reason, d)
		}
		schedule(d)
	}

	resume()
	for {
		select {
		case <-ctx.Done():
			return
		case request := <-s.controls:
			if err := request.ctx.Err(); err != nil {
				request.done <- err
				continue
			}
			stopRetry()
			stopHealth()
			request.done <- nil
		case <-s.kick:
			resume()
		case <-s.refresh:
			startHealth()
		case <-retryC:
			retryC = nil
			if !s.backgroundAllowed() {
				continue
			}
			if s.m.clientFor(s.name) != nil {
				if s.ping(ctx) {
					startHealth()
				} else {
					fail("upstream did not answer a health check")
				}
				continue
			}
			s.m.mu.Lock()
			life := s.m.lifetimes[s.name]
			wake, epoch := life.wakeForDial, life.epoch
			life.wakeForDial = false
			s.m.mu.Unlock()
			// Maintenance may observe an already running Computer, but cannot
			// call Acquire: it could freeze between Running and that call.
			err := s.dial(ctx, epoch, wake)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				fail(err.Error())
				continue
			}
			attempts = 0
			startHealth()
		case <-healthC:
			if !s.allowed() {
				stopHealth()
				continue
			}
			if s.ping(ctx) {
				pingFails = 0
				continue
			}
			if ctx.Err() != nil {
				return
			}
			pingFails++
			if pingFails >= unhealthyThreshold {
				fail(fmt.Sprintf("stopped answering (%d consecutive health checks failed)", pingFails))
			}
		case request := <-s.prepare:
			if epoch, ok := s.ticket(); !ok || request.epoch != epoch {
				request.done <- errAdmissionClosed
				continue
			}
			s.m.mu.RLock()
			stale := s.m.lifetimes[s.name].stale
			s.m.mu.RUnlock()
			if stale != nil {
				request.done <- fmt.Errorf("MCP server %q is retiring a lost session", s.name)
				continue
			}
			if s.m.clientFor(s.name) != nil {
				request.done <- nil
				continue
			}
			stopRetry()
			stopHealth()
			// A shared real-use handshake keeps a pin even if its first
			// waiter cancels. Freeze rollback already holds the lifecycle lease.
			err := s.dial(ctx, request.epoch, request.pin)
			if err == nil {
				attempts = 0
				startHealth()
			}
			request.done <- err
		case c := <-s.cmds:
			if c != cmdCheck || !s.allowed() {
				continue
			}
			s.m.mu.RLock()
			stale := s.m.lifetimes[s.name].stale
			s.m.mu.RUnlock()
			if stale != nil {
				s.tryDrop(stale)
				continue
			}
			// Managed Computer health is exclusively driven by real use. Never
			// wake it for ping, retry or an error notification.
			if s.m.computerFor(s.name) != nil {
				continue
			}
			if s.m.clientFor(s.name) == nil || s.ping(ctx) {
				continue
			}
			if ctx.Err() != nil {
				return
			}
			fail("a proxied call failed and the server did not answer a ping")
		}
	}
}

// A JSON-RPC error is an answer, including servers which do not implement ping.
func (s *supervisor) ping(ctx context.Context) bool {
	c := s.m.clientFor(s.name)
	if c == nil {
		return false
	}
	pingCtx, cancel := context.WithTimeout(ctx, healthTimeout)
	defer cancel()
	err := c.Ping(pingCtx)
	return err == nil || answered(err)
}

func answered(err error) bool {
	var te *transport.Error
	if errors.As(err, &te) {
		return false
	}
	return !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled)
}

func (s *supervisor) config() config.MCPServerCfg { cfg, _ := s.m.configFor(s.name); return cfg }
func (s *supervisor) unusable() string            { return unusableConfig(s.config()) }
func unusableConfig(cfg config.MCPServerCfg) string {
	switch cfg.Transport {
	case "stdio":
		if cfg.Command == "" {
			return "no command specified"
		}
	case "streamable-http":
		if cfg.URL == "" {
			return "no URL specified"
		}
	default:
		return fmt.Sprintf("unsupported transport %q", cfg.Transport)
	}
	return ""
}
func (s *supervisor) healthInterval() time.Duration {
	return resolveDuration(s.name, "health_interval", s.config().HealthInterval, defaultHealthInterval, true)
}
func resolveInitTimeout(serverName, raw string) time.Duration {
	return resolveDuration(serverName, "init_timeout", raw, defaultInitTimeout, false)
}

func backoffFor(n int) time.Duration {
	if n < 1 {
		n = 1
	}
	d := backoffMin
	for i := 1; i < n && d < backoffMax; i++ {
		d *= 2
	}
	if d > backoffMax {
		d = backoffMax
	}
	return time.Duration(float64(d) * (0.8 + rand.Float64()*0.4))
}
func shouldWarn(attempt int) bool { return attempt <= 3 || attempt%10 == 0 }
