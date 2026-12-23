package runtimeview

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestRegistryScopedDrainSpansGenerationsAndRestoresCurrentPolicy(t *testing.T) {
	initial := Spec{Mode: "old", DisabledTools: []string{"hidden"}}
	r := NewRegistry(initial)
	initial.DisabledTools[0] = "allowed"
	selectShell := func(s Snapshot) Scope { return s.ShellScope }
	old, finishOld, err := r.Acquire(selectShell)
	if err != nil || !old.ToolDisabled("hidden") {
		t.Fatalf("initial view changed with its input: %+v, %v", old, err)
	}
	defer finishOld()
	r.Publish(Spec{Mode: "next"})
	d := r.Quiesce(ScopeExecution)
	defer d.Release()
	overlap := r.Quiesce(ScopeExecution)
	defer overlap.Release()
	if got, _, err := r.Acquire(selectShell); !errors.Is(err, ErrDraining) || got.Mode != "next" || got.Generation != old.Generation+1 {
		t.Fatalf("wrong rejection view: %+v, %v", got, err)
	}
	_, finishFile, err := r.Acquire(func(s Snapshot) Scope { return s.FilesystemScope })
	if err != nil {
		t.Fatal("unrelated filesystem was blocked", err)
	}
	defer finishFile()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := d.Drain(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("drain ignored older active generation: %v", err)
	}
	waitCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	drained := make(chan error, 1)
	go func() { drained <- d.Drain(waitCtx) }()
	finishOld()
	finishOld()
	if err := <-drained; err != nil {
		t.Fatal("drain waited for unrelated filesystem", err)
	}
	if old.Draining(ScopeExecution) || old.Mode != "old" {
		t.Fatal("published changes mutated a retained view")
	}
	r.Publish(Spec{Mode: "latest", DisabledTools: []string{"permanent"}})
	d.Release()
	if _, _, err := r.Acquire(selectShell); !errors.Is(err, ErrDraining) {
		t.Fatal("overlap incorrectly reopened", err)
	}
	overlap.Release()
	got, finish, err := r.Acquire(selectShell)
	if err != nil {
		t.Fatal(err)
	}
	defer finish()
	if got.Mode != "latest" || !got.ToolDisabled("permanent") {
		t.Fatalf("release rolled back the published policy: %+v", got)
	}
}

func TestRegistryPublishesPeerPolicyInsideAdmissionBoundary(t *testing.T) {
	r := NewRegistry(Spec{Mode: "old"})
	selectShell := func(s Snapshot) Scope { return s.ShellScope }
	old, finish, err := r.Acquire(selectShell)
	if err != nil {
		t.Fatal(err)
	}
	defer finish()
	var notifications []string
	r.OnChange(func() { notifications = append(notifications, r.Current().Mode) })
	commitErr := errors.New("peer did not commit")
	if _, err := r.PublishTogether(Spec{Mode: "new"}, func() error { return commitErr }); !errors.Is(err, commitErr) {
		t.Fatal(err)
	}
	if view := r.Current(); view.Mode != old.Mode || view.Generation != old.Generation || len(notifications) != 0 {
		t.Fatal("failed peer commit published a snapshot", view, notifications)
	}
	if _, err := r.PublishTogether(Spec{Mode: "new"}, func() error {
		if r.mu.TryLock() {
			r.mu.Unlock()
			return errors.New("admission was open during peer commit")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	current, release, err := r.Acquire(selectShell)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if old.Mode != "old" || current.Mode != "new" || current.Generation != old.Generation+1 || r.Count(ScopeExecution) != 2 || len(notifications) != 1 || notifications[0] != "new" {
		t.Fatal("publication did not preserve the old request and admit the new one", old, current, notifications)
	}
}

func TestRegistryToolHoldsSpanPublicationAndOverlap(t *testing.T) {
	r := NewRegistry(Spec{DisabledTools: []string{"external"}})
	old := r.Current()
	hold := r.QuiesceTools("external")
	overlap := r.QuiesceTools("external")
	r.Publish(Spec{}) // Target would enable the tool without the holds.
	if !r.Current().ToolDisabled("external") || r.Current().ToolDisabled("unaffected") {
		t.Fatal("publication lost scoped tool admission")
	}
	hold.Release()
	hold.Release()
	if !r.Current().ToolDisabled("external") {
		t.Fatal("release ignored overlapping tool admission")
	}
	retained := r.Current()
	overlap.Release()
	if r.Current().ToolDisabled("external") || !retained.ToolDisabled("external") || !old.ToolDisabled("external") {
		t.Fatal("tool hold release rolled back policy or mutated a retained snapshot")
	}
	// Scope and tool holds are independent; releasing one cannot reopen another.
	drain := r.Quiesce(ScopeFilesystem)
	defer drain.Release()
	hold = r.QuiesceTools("external")
	hold.Release()
	if !r.Current().Draining(ScopeFilesystem) {
		t.Fatal("tool release reopened a resource hold")
	}
}

func TestRegistryConcurrentPublicationAndAdmission(t *testing.T) {
	old := Spec{Mode: "old", DisabledTools: []string{"old"}, ShellScope: "old"}
	next := Spec{Mode: "new", DisabledTools: []string{"new"}, ShellScope: "new"}
	r := NewRegistry(old)
	var workers sync.WaitGroup
	workers.Go(func() {
		for range 500 {
			r.Publish(next)
			r.Publish(old)
		}
	})
	workers.Go(func() {
		for range 500 {
			d := r.Quiesce(old.ShellScope)
			d.Release()
		}
	})
	for range 4 {
		workers.Go(func() {
			for range 500 {
				view, done, err := r.Acquire(func(s Snapshot) Scope { return s.ShellScope })
				if err == nil {
					done()
				}
				if view.Mode != string(view.ShellScope) || !view.ToolDisabled(view.Mode) || (view.Generation%2 == 1) != (view.Mode == "old") || (err != nil) != view.Draining(view.ShellScope) {
					t.Errorf("mixed view: %+v, %v", view, err)
					return
				}
			}
		})
	}
	workers.Wait()
}
