package docker

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
)

func TestRecoveryRejectsUnfinishedJournal(t *testing.T) {
	for _, completed := range []bool{false, true} {
		name := "unfinished"
		if completed {
			name = "completed"
		}
		t.Run(name, func(t *testing.T) {
			cfg := PoolConfig{Owner: "stable-owner", StateDir: t.TempDir(), Image: "configured:tag"}
			first := NewContainerPool(&fakeDocker{}, cfg)
			defer first.Shutdown(context.Background())
			first.containers[computerKey] = &ManagedContainer{ID: "old-container", Status: "running"}
			finish, err := first.beginRequest("old-container", "request")
			if err != nil {
				t.Fatal(err)
			}
			if completed {
				if err := finish(); err != nil {
					t.Fatal(err)
				}
			}
			labels := containerLabels(cfg.Owner)
			labels[imageLabel] = "configured:tag"
			labels[policyLabel], _ = cfg.Policy.digest()
			f := &fakeDocker{
				listResult: []container.Summary{{ID: "old-container", Image: "sha256:previous-image", State: "running", Labels: labels}},
				copyFromFiles: map[string][]byte{
					computerCAContainerPath: testCACertificate(t, time.Now().Add(time.Hour), true),
				},
			}
			second := NewContainerPool(f, cfg)
			defer second.Shutdown(context.Background())
			if err := second.RecoverExisting(context.Background()); err != nil {
				t.Fatal(err)
			}
			wantStatus := "quarantined"
			if completed {
				wantStatus = "running"
			}
			if got := second.List(); len(got) != 1 || got[0].Image != "configured:tag" || got[0].Status != wantStatus {
				t.Fatalf("incorrect recovery: %+v", got)
			}
			mc, err := second.GetOrCreate(context.Background(), "configured:tag", nil, nil)
			if completed && (err != nil || mc.ID != "old-container" || f.snapshot().CreateCalls != 0) {
				t.Fatal("safe environment not reused by configured image string")
			}
			if !completed && (err == nil || len(second.List()) != 1 || len(f.snapshot().RemoveCalls) != 0 || f.snapshot().CreateCalls != 0) {
				t.Fatal("uncertain environment must refuse work and remain registered")
			}
			second.cleanup()
			second.Shutdown(context.Background())
			if pending, err := second.pendingRequests("old-container"); pending == completed || err != nil {
				t.Fatalf("shutdown lost journal: %v %v", pending, err)
			}
		})
	}
}

func TestExecJournalRequiresConfirmedCleanup(t *testing.T) {
	for _, inspectFails := range []bool{false, true} {
		f := &fakeDocker{copyFromFiles: map[string][]byte{
			computerCAContainerPath: testCACertificate(t, time.Now().Add(time.Hour), true),
		}}
		if inspectFails {
			f.execInspectErr = errFake
		}
		p := NewContainerPool(f, PoolConfig{StateDir: t.TempDir()})
		mc, err := p.GetOrCreate(context.Background(), "img", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, _, _, execErr := p.Exec(context.Background(), mc.ID, []string{"true"})
		if (execErr != nil) != inspectFails {
			t.Fatalf("unexpected execution error: %v", execErr)
		}
		pending, err := p.pendingRequests(mc.ID)
		if err != nil || pending != inspectFails {
			t.Fatalf("journal did not reflect inspection: pending=%v err=%v", pending, err)
		}
		p.Shutdown(context.Background())
		if pending, err := p.pendingRequests(mc.ID); pending != inspectFails || err != nil || len(p.List()) != 1 || len(f.snapshot().RemoveCalls) != 0 {
			t.Fatalf("shutdown changed environment/journal: %v %v", pending, err)
		}
	}
}

func TestExecFailsClosedWhenJournalCannotBeWritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	f := &fakeDocker{copyFromFiles: map[string][]byte{
		computerCAContainerPath: testCACertificate(t, time.Now().Add(time.Hour), true),
	}}
	p := NewContainerPool(f, PoolConfig{StateDir: path})
	defer p.Shutdown(context.Background())
	mc, err := p.GetOrCreate(context.Background(), "img", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Fail journal writes only after readiness has published the CA.
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := p.Exec(context.Background(), mc.ID, []string{"true"}); err == nil {
		t.Fatal("executed without a writable journal")
	}
	if len(f.snapshot().Execs) != 0 {
		t.Fatal("journal failure reached Docker exec")
	}
}

func TestRecoveryKeepsDuplicateIDsQuarantined(t *testing.T) {
	labels := containerLabels("owner")
	labels[imageLabel] = "configured:tag"
	f := &fakeDocker{listResult: []container.Summary{
		{ID: "first", Image: "digest", State: "running", Labels: labels},
		{ID: "duplicate", Image: "digest", State: "running", Labels: labels},
	}}
	p := NewContainerPool(f, PoolConfig{Owner: "owner", Image: "configured:tag", IdleTimeout: time.Hour})
	defer p.Shutdown(context.Background())
	if err := p.RecoverExisting(context.Background()); err == nil {
		t.Fatal("duplicate computers were silently selected")
	}
	if mc, err := p.GetOrCreate(context.Background(), "configured:tag", nil, nil); err == nil || mc != nil {
		t.Fatalf("duplicate environments require explicit resolution: %+v, %v", mc, err)
	}
	p.cleanup()
	got := p.List()
	if len(got) != 2 || len(f.snapshot().RemoveCalls) != 0 || f.snapshot().CreateCalls != 0 {
		t.Fatalf("duplicate quarantine was not retained: %+v, %+v", got, f.snapshot())
	}
	for _, info := range got {
		if info.Status != "quarantined" {
			t.Fatalf("conflicting environment not quarantined: %+v", info)
		}
	}
}

func TestShutdownDoesNotRemoveOrRetryQuarantine(t *testing.T) {
	f := &fakeDocker{removeErr: errFake}
	p := NewContainerPool(f, PoolConfig{})
	mc, err := p.GetOrCreate(context.Background(), "img", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Stop(context.Background(), mc.ID); err == nil {
		t.Fatal("expected removal error")
	}
	p.Shutdown(context.Background())
	if len(p.List()) != 1 || p.List()[0].Status != "quarantined" {
		t.Fatal("failed removal was forgotten")
	}
	f.mu.Lock()
	f.removeErr = nil
	f.mu.Unlock()
	p.Shutdown(context.Background())
	if len(p.List()) != 1 || p.List()[0].Status != "quarantined" || len(f.snapshot().RemoveCalls) != 1 {
		t.Fatal("shutdown must not retry explicit destruction")
	}
}
