package docker

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
)

func testCACertificate(t *testing.T, notAfter time.Time, isCA bool) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "agentcomputer test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              notAfter,
		IsCA:                  isCA,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

type computerAcquisitionResult struct {
	mc  *ManagedContainer
	err error
}

func getTestComputerAsync(ctx context.Context, p *ContainerPool) <-chan computerAcquisitionResult {
	done := make(chan computerAcquisitionResult, 1)
	go func() {
		mc, err := p.GetOrCreate(ctx, "img", nil, nil)
		done <- computerAcquisitionResult{mc: mc, err: err}
	}()
	return done
}

func testComputerInspect(f *fakeDocker, id string) container.InspectResponse {
	f.mu.Lock()
	defer f.mu.Unlock()
	info := *f.physicalLocked(id)
	info.State = cloneFakeState(info.State)
	return info
}

func setTestComputerHealth(f *fakeDocker, id string, health *container.Health) {
	f.mu.Lock()
	defer f.mu.Unlock()
	state := f.physicalLocked(id).State
	state.Health = cloneFakeState(&container.State{Health: health}).Health
}

// Docker reports running before the entrypoint finishes initializing.
func startingTestComputer() (*fakeDocker, <-chan string, <-chan struct{}) {
	started := make(chan string, 1)
	inspected := make(chan struct{}, 16)
	f := &fakeDocker{copyFromFiles: map[string][]byte{}}
	f.startHook = func(ctx context.Context, id string) error {
		f.setState(id, "running")
		setTestComputerHealth(f, id, &container.Health{Status: "starting"})
		started <- id
		return ctx.Err()
	}
	f.containerInspectHook = func(ctx context.Context, id string) (container.InspectResponse, error) {
		info := testComputerInspect(f, id)
		select {
		case inspected <- struct{}{}:
		default:
		}
		return info, ctx.Err()
	}
	return f, started, inspected
}

func awaitTestComputerReadiness(t *testing.T, inspected <-chan struct{}, done <-chan computerAcquisitionResult) {
	t.Helper()
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	// Reconciliation and policy inspections precede readiness.
	for range 3 {
		select {
		case <-inspected:
		case result := <-done:
			t.Fatalf("acquisition finished before inspecting readiness: %+v", result)
		case <-deadline.C:
			t.Fatal("readiness inspection did not begin")
		}
	}
	select {
	case result := <-done:
		t.Fatalf("acquisition finished while health was starting: %+v", result)
	default:
	}
}

func assertComputerReadinessReleased(t *testing.T, p *ContainerPool) {
	t.Helper()
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.lifecycle != 0 || p.active != 0 || p.creating != 0 || len(p.leases) != 0 {
		t.Fatalf("readiness leaked lifecycle references: lifecycle=%d active=%d creating=%d leases=%d",
			p.lifecycle, p.active, p.creating, len(p.leases))
	}
}

func assertPublishedComputerCA(t *testing.T, stateDir string, certificate []byte) {
	t.Helper()
	path := filepath.Join(stateDir, computerCAName)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0644 {
		t.Fatalf("exported CA mode is %o", info.Mode().Perm())
	}
	exported, err := os.ReadFile(path)
	if err != nil || string(exported) != string(certificate) {
		t.Fatalf("exported CA does not match the computer: err=%v", err)
	}
}

func TestPool_ExportComputerCA(t *testing.T) {
	t.Run("entrypoint must become healthy before CA is read or acquisition returns", func(t *testing.T) {
		stateDir := t.TempDir()
		certificate := testCACertificate(t, time.Now().Add(time.Hour), true)
		f, started, inspected := startingTestComputer()
		p := NewContainerPool(f, PoolConfig{Owner: "test-owner", StateDir: stateDir, IdleTimeout: time.Hour})
		defer p.Shutdown(context.Background())
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := getTestComputerAsync(ctx, p)
		id := awaitDocker(t, started)
		awaitTestComputerReadiness(t, inspected, done)
		if calls := f.snapshot().CopyFromCalls; calls != 0 {
			t.Fatalf("CA was read before health became healthy: %d", calls)
		}
		if _, err := os.Stat(filepath.Join(stateDir, computerCAName)); !os.IsNotExist(err) {
			t.Fatalf("CA was published before health became healthy: %v", err)
		}
		p.mu.Lock()
		mc := p.containers[computerKey]
		mc.LastUsed = time.Now().Add(-2 * time.Hour)
		lease := p.leases[computerLifecycleLease]
		protected := p.lifecycle > 0 && lease != nil && lease.refs > 0
		p.mu.Unlock()
		if !protected {
			t.Fatal("readiness wait lost its lifecycle lease or in-flight reference")
		}
		p.cleanup()
		if len(f.snapshot().PauseCalls) != 0 {
			t.Fatal("idle cleanup froze a computer during readiness")
		}

		// Publish the CA before advertising healthy, as the entrypoint does.
		f.mu.Lock()
		f.copyFromFiles[computerCAContainerPath] = certificate
		f.physicalLocked(id).State.Health.Status = "healthy"
		f.mu.Unlock()
		result := awaitDocker(t, done)
		if result.err != nil || result.mc == nil || result.mc.ID != id {
			t.Fatalf("healthy computer was not acquired: %+v", result)
		}
		if f.snapshot().CopyFromCalls != 1 {
			t.Fatal("healthy computer did not export its CA exactly once")
		}
		assertPublishedComputerCA(t, stateDir, certificate)
		assertComputerReadinessReleased(t, p)
	})

	t.Run("already healthy succeeds promptly and never repeats a successful export", func(t *testing.T) {
		stateDir := t.TempDir()
		certificate := testCACertificate(t, time.Now().Add(time.Hour), true)
		f := &fakeDocker{copyFromFiles: map[string][]byte{computerCAContainerPath: certificate}}
		p := NewContainerPool(f, PoolConfig{Owner: "test-owner", StateDir: stateDir})
		defer p.Shutdown(context.Background())
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		result := awaitDocker(t, getTestComputerAsync(ctx, p))
		if result.err != nil || result.mc == nil {
			t.Fatalf("healthy computer was not acquired promptly: %+v", result)
		}
		assertPublishedComputerCA(t, stateDir, certificate)
		before := f.snapshot()
		if before.CopyFromCalls != 1 {
			t.Fatalf("expected one CA export, got %d", before.CopyFromCalls)
		}
		f.mu.Lock()
		f.copyFromErr = errFake // A cached success must not try reading again.
		f.mu.Unlock()
		mc, err := p.GetOrCreate(ctx, "img", nil, nil)
		if err != nil || mc == nil || mc.ID != result.mc.ID {
			t.Fatalf("published CA was not reused: mc=%+v err=%v", mc, err)
		}
		if after := f.snapshot(); after.CopyFromCalls != before.CopyFromCalls || len(after.ContainerInspectCalls) <= len(before.ContainerInspectCalls) {
			t.Fatal("later acquisition must inspect health but not re-export the CA")
		}
		// Successful export must never turn into a cached readiness result.
		setTestComputerHealth(f, mc.ID, &container.Health{Status: "unhealthy"})
		if got, err := p.GetOrCreate(ctx, "img", nil, nil); err == nil || got != nil {
			t.Fatalf("published CA bypassed an unhealthy computer: mc=%+v err=%v", got, err)
		}
		assertRetained(t, f, p, mc.ID, "running")
		setTestComputerHealth(f, mc.ID, &container.Health{Status: "healthy"})
		if _, err := p.GetOrCreate(ctx, "img", nil, nil); err != nil {
			t.Fatalf("health recovery could not reuse the computer: %v", err)
		}
		if f.snapshot().CopyFromCalls != 1 {
			t.Fatal("health recovery repeated CA export")
		}
	})

	t.Run("destroying the computer removes the published copy", func(t *testing.T) {
		stateDir := t.TempDir()
		f := &fakeDocker{copyFromFiles: map[string][]byte{
			computerCAContainerPath: testCACertificate(t, time.Now().Add(time.Hour), true),
		}}
		p := NewContainerPool(f, PoolConfig{Owner: "test-owner", StateDir: stateDir})
		defer p.Shutdown(context.Background())
		mc, err := p.GetOrCreate(context.Background(), "img", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Stop(context.Background(), mc.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(stateDir, computerCAName)); !os.IsNotExist(err) {
			t.Fatalf("CA of a destroyed computer is still published: %v", err)
		}
	})

	t.Run("unusable certificates fail acquisition and permit same-ID retry", func(t *testing.T) {
		for name, content := range map[string][]byte{
			"not pem": []byte("this is not a certificate"),
			"leaf":    testCACertificate(t, time.Now().Add(time.Hour), false),
			"expired": testCACertificate(t, time.Now().Add(-time.Minute), true),
			"concatenated": append(testCACertificate(t, time.Now().Add(time.Hour), true),
				testCACertificate(t, time.Now().Add(time.Hour), true)...),
		} {
			t.Run(name, func(t *testing.T) {
				stateDir := t.TempDir()
				f := &fakeDocker{copyFromFiles: map[string][]byte{computerCAContainerPath: content}}
				p := NewContainerPool(f, PoolConfig{Owner: "test-owner", StateDir: stateDir})
				defer p.Shutdown(context.Background())
				if mc, err := p.GetOrCreate(context.Background(), "img", nil, nil); err == nil || mc != nil {
					t.Fatalf("unusable CA did not fail acquisition: mc=%+v err=%v", mc, err)
				}
				id := p.List()[0].ID
				assertRetained(t, f, p, id, "running")
				assertComputerReadinessReleased(t, p)
				if _, err := os.Stat(filepath.Join(stateDir, computerCAName)); !os.IsNotExist(err) {
					t.Fatalf("unusable CA was published: %v", err)
				}
				certificate := testCACertificate(t, time.Now().Add(time.Hour), true)
				f.mu.Lock()
				f.copyFromFiles[computerCAContainerPath] = certificate
				f.mu.Unlock()
				mc, err := p.GetOrCreate(context.Background(), "img", nil, nil)
				if err != nil || mc == nil || mc.ID != id || f.snapshot().CopyFromCalls != 2 {
					t.Fatalf("valid CA could not retry the retained computer: mc=%+v err=%v", mc, err)
				}
				assertRetained(t, f, p, id, "running")
				assertPublishedComputerCA(t, stateDir, certificate)
			})
		}
	})

	t.Run("a missing CA remains retryable beyond the old attempt limit", func(t *testing.T) {
		stateDir := t.TempDir()
		f := &fakeDocker{copyFromFiles: map[string][]byte{}}
		p := NewContainerPool(f, PoolConfig{Owner: "test-owner", StateDir: stateDir})
		defer p.Shutdown(context.Background())
		const attempts = 15
		for range attempts {
			if mc, err := p.GetOrCreate(context.Background(), "img", nil, nil); err == nil || mc != nil {
				t.Fatalf("missing CA was accepted: mc=%+v err=%v", mc, err)
			}
		}
		id := p.List()[0].ID
		assertRetained(t, f, p, id, "running")
		if calls := f.snapshot().CopyFromCalls; calls != attempts {
			t.Fatalf("CA retries stopped early: got %d, want %d", calls, attempts)
		}
		certificate := testCACertificate(t, time.Now().Add(time.Hour), true)
		f.mu.Lock()
		f.copyFromFiles[computerCAContainerPath] = certificate
		f.mu.Unlock()
		mc, err := p.GetOrCreate(context.Background(), "img", nil, nil)
		if err != nil || mc == nil || mc.ID != id || f.snapshot().CopyFromCalls != attempts+1 {
			t.Fatalf("CA was not retried after earlier failures: mc=%+v err=%v", mc, err)
		}
		assertPublishedComputerCA(t, stateDir, certificate)
		assertComputerReadinessReleased(t, p)
	})

	t.Run("Docker copy error fails acquisition and acquireID can retry export", func(t *testing.T) {
		stateDir := t.TempDir()
		certificate := testCACertificate(t, time.Now().Add(time.Hour), true)
		f := &fakeDocker{copyFromErr: errFake, copyFromFiles: map[string][]byte{computerCAContainerPath: certificate}}
		p := NewContainerPool(f, PoolConfig{Owner: "test-owner", StateDir: stateDir})
		defer p.Shutdown(context.Background())
		if mc, err := p.GetOrCreate(context.Background(), "img", nil, nil); !errors.Is(err, errFake) || mc != nil {
			t.Fatalf("Docker CA copy error was lost: mc=%+v err=%v", mc, err)
		}
		id := p.List()[0].ID
		assertRetained(t, f, p, id, "running")
		if release, err := p.acquireID(context.Background(), id); !errors.Is(err, errFake) || release != nil {
			if release != nil {
				release()
			}
			t.Fatalf("acquireID bypassed failed CA export: %v", err)
		}
		assertComputerReadinessReleased(t, p)
		f.mu.Lock()
		f.copyFromErr = nil
		f.mu.Unlock()
		release, err := p.acquireID(context.Background(), id)
		if err != nil {
			t.Fatalf("acquireID did not retry CA export: %v", err)
		}
		release()
		assertRetained(t, f, p, id, "running")
		assertPublishedComputerCA(t, stateDir, certificate)
		if f.snapshot().CopyFromCalls != 3 {
			t.Fatal("acquireID did not retry each failed CA export")
		}
		assertComputerReadinessReleased(t, p)
	})

	t.Run("host write failure fails acquisition and leaves a retryable computer", func(t *testing.T) {
		stateDir := filepath.Join(t.TempDir(), "state")
		if err := os.WriteFile(stateDir, []byte("not a directory"), 0600); err != nil {
			t.Fatal(err)
		}
		certificate := testCACertificate(t, time.Now().Add(time.Hour), true)
		f := &fakeDocker{copyFromFiles: map[string][]byte{computerCAContainerPath: certificate}}
		p := NewContainerPool(f, PoolConfig{Owner: "test-owner", StateDir: stateDir})
		defer p.Shutdown(context.Background())
		if mc, err := p.GetOrCreate(context.Background(), "img", nil, nil); err == nil || mc != nil {
			t.Fatalf("CA write failure was ignored: mc=%+v err=%v", mc, err)
		}
		id := p.List()[0].ID
		assertRetained(t, f, p, id, "running")
		assertComputerReadinessReleased(t, p)
		if f.snapshot().CopyFromCalls != 1 {
			t.Fatal("write failure did not follow a successful CA read")
		}
		if err := os.Remove(stateDir); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(stateDir, 0700); err != nil {
			t.Fatal(err)
		}
		mc, err := p.GetOrCreate(context.Background(), "img", nil, nil)
		if err != nil || mc == nil || mc.ID != id || f.snapshot().CopyFromCalls != 2 {
			t.Fatalf("write failure left no retry opportunity: mc=%+v err=%v", mc, err)
		}
		assertRetained(t, f, p, id, "running")
		assertPublishedComputerCA(t, stateDir, certificate)
	})

	t.Run("administrator certificate mounts skip CA reads but still check health", func(t *testing.T) {
		for _, destination := range []string{"/etc/desktop/tls", "/etc/desktop/tls/tls.crt", "/etc/desktop/tls/tls.key"} {
			t.Run(destination, func(t *testing.T) {
				stateDir := t.TempDir()
				volumes := []VolumeMount{{HostPath: "/administrator/tls", ContainerPath: destination, ReadOnly: true}}
				f := &fakeDocker{copyFromFiles: map[string][]byte{
					computerCustomTLSPath: testCACertificate(t, time.Now().Add(time.Hour), false),
				}}
				p := NewContainerPool(f, PoolConfig{Owner: "test-owner", StateDir: stateDir, Image: "img", Policy: ContainerPolicy{Volumes: volumes}})
				defer p.Shutdown(context.Background())
				mc, err := p.GetOrCreate(context.Background(), "img", volumes, nil)
				if err != nil {
					t.Fatalf("administrator certificate incorrectly required a local CA: %v", err)
				}
				if _, err := p.GetOrCreate(context.Background(), "img", volumes, nil); err != nil {
					t.Fatal(err)
				}
				setTestComputerHealth(f, mc.ID, &container.Health{Status: "unhealthy"})
				if got, err := p.GetOrCreate(context.Background(), "img", volumes, nil); err == nil || got != nil {
					t.Fatalf("administrator certificate bypassed health: mc=%+v err=%v", got, err)
				}
				if f.snapshot().CopyFromCalls != 2 {
					t.Fatal("administrator certificate was not checked on each healthy acquisition")
				}
				for _, path := range f.copyFromPaths {
					if path != computerCustomTLSPath {
						t.Fatalf("administrator certificate copied CA or private key: %s", path)
					}
				}
				if _, err := os.Stat(filepath.Join(stateDir, computerCAName)); !os.IsNotExist(err) {
					t.Fatalf("administrator certificate published a generated CA: %v", err)
				}
				assertRetained(t, f, p, mc.ID, "running")
			})
		}
	})

	t.Run("an empty TLS mount still exports the generated CA", func(t *testing.T) {
		stateDir := t.TempDir()
		certificate := testCACertificate(t, time.Now().Add(time.Hour), true)
		volumes := []VolumeMount{{HostPath: "/administrator/tls", ContainerPath: "/etc/desktop/tls"}}
		f := &fakeDocker{copyFromFiles: map[string][]byte{computerCAContainerPath: certificate}}
		p := NewContainerPool(f, PoolConfig{Owner: "test-owner", StateDir: stateDir, Image: "img", Policy: ContainerPolicy{Volumes: volumes}})
		defer p.Shutdown(context.Background())
		if _, err := p.GetOrCreate(context.Background(), "img", volumes, nil); err != nil {
			t.Fatal(err)
		}
		assertPublishedComputerCA(t, stateDir, certificate)
		if len(f.copyFromPaths) != 2 || f.copyFromPaths[0] != computerCustomTLSPath || f.copyFromPaths[1] != computerCAContainerPath {
			t.Fatalf("empty TLS mount did not fall through to generated CA: %v", f.copyFromPaths)
		}
		if _, err := p.GetOrCreate(context.Background(), "img", volumes, nil); err != nil {
			t.Fatal(err)
		}
		if f.snapshot().CopyFromCalls != 2 {
			t.Fatal("generated CA was exported twice")
		}
	})
}

func TestPool_ComputerReadinessRejectsFailedHealthAndReusesID(t *testing.T) {
	for _, withStateDir := range []bool{false, true} {
		name := "without state directory"
		if withStateDir {
			name = "with state directory"
		}
		t.Run(name, func(t *testing.T) {
			for _, test := range []struct {
				name   string
				health *container.Health
			}{
				{name: "missing health"},
				{name: "unhealthy", health: &container.Health{Status: "unhealthy"}},
				{name: "empty status", health: &container.Health{}},
				{name: "unknown status", health: &container.Health{Status: "unknown"}},
			} {
				t.Run(test.name, func(t *testing.T) {
					stateDir := ""
					f := &fakeDocker{}
					if withStateDir {
						stateDir = t.TempDir()
						f.copyFromFiles = map[string][]byte{
							computerCAContainerPath: testCACertificate(t, time.Now().Add(time.Hour), true),
						}
					}
					f.startHook = func(ctx context.Context, id string) error {
						f.setState(id, "running")
						setTestComputerHealth(f, id, test.health)
						return ctx.Err()
					}
					p := NewContainerPool(f, PoolConfig{Owner: "test-owner", StateDir: stateDir})
					defer p.Shutdown(context.Background())
					ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
					defer cancel()
					mc, err := p.GetOrCreate(ctx, "img", nil, nil)
					if err == nil || mc != nil || errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("failed health was not rejected immediately: mc=%+v err=%v", mc, err)
					}
					id := p.List()[0].ID
					assertRetained(t, f, p, id, "running")
					assertComputerReadinessReleased(t, p)
					if f.snapshot().CopyFromCalls != 0 {
						t.Fatal("CA was read despite failed health")
					}
					if release, err := p.acquireID(ctx, id); err == nil || release != nil || errors.Is(err, context.DeadlineExceeded) {
						if release != nil {
							release()
						}
						t.Fatalf("acquireID accepted failed health: %v", err)
					}
					setTestComputerHealth(f, id, &container.Health{Status: "healthy"})
					mc, err = p.GetOrCreate(context.Background(), "img", nil, nil)
					if err != nil || mc == nil || mc.ID != id {
						t.Fatalf("healthy computer did not reuse the retained ID: mc=%+v err=%v", mc, err)
					}
					assertRetained(t, f, p, id, "running")
					wantCopies := 0
					if withStateDir {
						wantCopies = 1
					}
					if f.snapshot().CopyFromCalls != wantCopies {
						t.Fatalf("StateDir must only control CA export: got %d copies, want %d", f.snapshot().CopyFromCalls, wantCopies)
					}
					assertComputerReadinessReleased(t, p)
				})
			}
		})
	}
}

func TestPool_ComputerReadinessCancellationRetainsContainer(t *testing.T) {
	for _, mode := range []string{"caller cancel", "caller deadline", "shutdown"} {
		t.Run(mode, func(t *testing.T) {
			f, started, inspected := startingTestComputer()
			p := NewContainerPool(f, PoolConfig{Owner: "test-owner", StateDir: t.TempDir()})
			defer p.Shutdown(context.Background())
			ctx, cancel := context.WithCancel(context.Background())
			if mode == "caller deadline" {
				cancel()
				ctx, cancel = context.WithTimeout(context.Background(), 50*time.Millisecond)
			}
			defer cancel()
			done := getTestComputerAsync(ctx, p)
			id := awaitDocker(t, started)
			awaitTestComputerReadiness(t, inspected, done)
			shutdown := make(chan struct{})
			switch mode {
			case "caller cancel":
				cancel()
			case "shutdown":
				go func() { p.Shutdown(context.Background()); close(shutdown) }()
			}
			var result computerAcquisitionResult
			select {
			case result = <-done:
			case <-time.After(time.Second):
				t.Fatal("starting readiness ignored cancellation")
			}
			wantErr := context.Canceled
			if mode == "caller deadline" {
				wantErr = context.DeadlineExceeded
			}
			if !errors.Is(result.err, wantErr) || result.mc != nil {
				t.Fatalf("readiness lost cancellation: %+v", result)
			}
			if mode == "shutdown" {
				select {
				case <-shutdown:
				case <-time.After(time.Second):
					t.Fatal("shutdown did not drain readiness promptly")
				}
			}
			assertRetained(t, f, p, id, "running")
			assertComputerReadinessReleased(t, p)
			if f.snapshot().CopyFromCalls != 0 {
				t.Fatal("cancelled starting computer attempted CA export")
			}
			if mode != "shutdown" {
				certificate := testCACertificate(t, time.Now().Add(time.Hour), true)
				f.mu.Lock()
				f.copyFromFiles[computerCAContainerPath] = certificate
				f.physicalLocked(id).State.Health.Status = "healthy"
				f.mu.Unlock()
				mc, err := p.GetOrCreate(context.Background(), "img", nil, nil)
				if err != nil || mc == nil || mc.ID != id {
					t.Fatalf("cancelled readiness was not retryable: mc=%+v err=%v", mc, err)
				}
				assertRetained(t, f, p, id, "running")
			}
		})
	}
}

func TestPool_AcquireIDRestartWaitsForComputerHealth(t *testing.T) {
	for _, state := range []string{"exited"} {
		t.Run(state, func(t *testing.T) {
			stateDir := t.TempDir()
			certificate := testCACertificate(t, time.Now().Add(time.Hour), true)
			f := &fakeDocker{copyFromFiles: map[string][]byte{computerCAContainerPath: certificate}}
			p := NewContainerPool(f, PoolConfig{Owner: "test-owner", StateDir: stateDir})
			defer p.Shutdown(context.Background())
			mc, err := p.GetOrCreate(context.Background(), "img", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			f.setState(mc.ID, state)
			p.mu.Lock()
			mc.Status = state
			if state == "paused" {
				mc.Status = "frozen"
			}
			p.mu.Unlock()
			started := make(chan string, 1)
			inspected := make(chan struct{}, 16)
			wake := func(ctx context.Context, id string) error {
				f.setState(id, "running")
				setTestComputerHealth(f, id, &container.Health{Status: "starting"})
				started <- id
				return ctx.Err()
			}
			f.mu.Lock()
			f.startHook, f.unpauseHook = wake, wake
			f.containerInspectHook = func(ctx context.Context, id string) (container.InspectResponse, error) {
				info := testComputerInspect(f, id)
				select {
				case inspected <- struct{}{}:
				default:
				}
				return info, ctx.Err()
			}
			f.mu.Unlock()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan computerAcquisitionResult, 1)
			releases := make(chan func(), 1)
			defer func() {
				cancel()
				select {
				case release := <-releases:
					if release != nil {
						release()
					}
				default:
				}
			}()
			go func() {
				release, err := p.acquireID(ctx, mc.ID)
				releases <- release
				done <- computerAcquisitionResult{mc: mc, err: err}
			}()
			if id := awaitDocker(t, started); id != mc.ID {
				t.Fatalf("wake switched computer ID: %s", id)
			}
			awaitTestComputerReadiness(t, inspected, done)
			p.mu.RLock()
			active, lifecycle := mc.Active, p.lifecycle
			p.mu.RUnlock()
			if active != 0 || lifecycle == 0 {
				t.Fatalf("acquireID pinned early or lost lifecycle accounting: active=%d lifecycle=%d", active, lifecycle)
			}
			if f.snapshot().CopyFromCalls != 1 {
				t.Fatal("wake re-read CA before readiness")
			}
			if state == "exited" {
				if _, err := os.Stat(filepath.Join(stateDir, computerCAName)); !os.IsNotExist(err) {
					t.Fatalf("old CA was retained during same-ID restart: %v", err)
				}
				certificate = testCACertificate(t, time.Now().Add(time.Hour), true)
				f.mu.Lock()
				f.copyFromFiles[computerCAContainerPath] = certificate
				f.mu.Unlock()
			}
			setTestComputerHealth(f, mc.ID, &container.Health{Status: "healthy"})
			result := awaitDocker(t, done)
			release := awaitDocker(t, releases)
			if release != nil {
				defer release()
			}
			if result.err != nil || release == nil {
				t.Fatalf("healthy wake was not pinned: %+v", result)
			}
			if got := p.List(); len(got) != 1 || got[0].Active != 1 {
				t.Fatalf("acquireID did not pin after readiness: %+v", got)
			}
			release()
			assertRetained(t, f, p, mc.ID, "running")
			assertComputerReadinessReleased(t, p)
			wantCopies := 1
			if state == "exited" {
				wantCopies = 2
			}
			if f.snapshot().CopyFromCalls != wantCopies {
				t.Fatalf("wake exported CA %d times, want %d", f.snapshot().CopyFromCalls, wantCopies)
			}
			assertPublishedComputerCA(t, stateDir, certificate)
		})
	}
}

func TestPool_EnsureComputerReadyCancelsBlockedInspect(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		name := "caller cancellation"
		if shutdown {
			name = "pool shutdown"
		}
		t.Run(name, func(t *testing.T) {
			f := &fakeDocker{}
			p := NewContainerPool(f, PoolConfig{Owner: "test-owner"})
			defer p.Shutdown(context.Background())
			mc, err := p.GetOrCreate(context.Background(), "img", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			setTestComputerHealth(f, mc.ID, &container.Health{Status: "starting"})
			entered := make(chan time.Time, 1)
			f.mu.Lock()
			f.containerInspectHook = func(ctx context.Context, _ string) (container.InspectResponse, error) {
				deadline, _ := ctx.Deadline()
				entered <- deadline
				<-ctx.Done()
				return container.InspectResponse{}, ctx.Err()
			}
			f.mu.Unlock()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- p.ensureComputerReady(ctx, mc) }()
			deadline := awaitDocker(t, entered)
			if deadline.IsZero() || time.Until(deadline) > cleanupTimeout {
				t.Fatalf("readiness inspect lacks its bounded Docker budget: %v", deadline)
			}
			stopped := make(chan struct{})
			if shutdown {
				go func() { p.Shutdown(context.Background()); close(stopped) }()
			} else {
				cancel()
			}
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("readiness inspect lost cancellation: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("blocked Docker inspect did not inherit cancellation")
			}
			if shutdown {
				awaitDocker(t, stopped)
			}
			assertRetained(t, f, p, mc.ID, "running")
			if f.snapshot().CopyFromCalls != 0 {
				t.Fatal("cancelled inspect reached CA export")
			}
		})
	}
}

func TestPool_ComputerReadinessUsesFreshInspectBudgets(t *testing.T) {
	f := &fakeDocker{}
	var createDeadline time.Time
	f.createHook = func(ctx context.Context, _ *container.Config) error {
		var ok bool
		createDeadline, ok = ctx.Deadline()
		if !ok {
			return errors.New("create operation has no deadline")
		}
		return nil
	}
	var inspectDeadlines []time.Time
	f.containerInspectHook = func(ctx context.Context, id string) (container.InspectResponse, error) {
		info := testComputerInspect(f, id)
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > cleanupTimeout {
			return info, errors.New("Docker inspect is not bounded to its own cleanup budget")
		}
		inspectDeadlines = append(inspectDeadlines, deadline)
		// The first readiness inspect sees starting; the next poll sees healthy.
		if len(inspectDeadlines) == 3 {
			info.State.Health.Status = "starting"
		}
		return info, ctx.Err()
	}
	p := NewContainerPool(f, PoolConfig{Owner: "test-owner"})
	defer p.Shutdown(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 2*cleanupTimeout)
	defer cancel()
	result := awaitDocker(t, getTestComputerAsync(ctx, p))
	if result.err != nil || result.mc == nil {
		t.Fatalf("readiness acquisition failed: %+v", result)
	}
	if len(inspectDeadlines) < 4 {
		t.Fatalf("starting did not trigger a readiness poll: %d inspections", len(inspectDeadlines))
	}
	first, next := inspectDeadlines[2], inspectDeadlines[3]
	// A fresh deadline on the next poll proves readiness outlives creation's budget.
	if !next.After(createDeadline.Add(100*time.Millisecond)) || !next.After(first.Add(100*time.Millisecond)) {
		t.Fatalf("readiness was truncated by the create/operation budget: create=%v first=%v next=%v", createDeadline, first, next)
	}
	assertComputerReadinessReleased(t, p)
}
