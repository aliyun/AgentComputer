package execution

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"agentcomputer/internal/config"
)

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := config.DefaultConfig()
	root := t.TempDir()
	cfg.ExecutionSpecs.StateDir = filepath.Join(root, "state")
	cfg.ExecutionSpecs.RuntimeDir = filepath.Join(root, "runtime")
	cfg.RestrictedExecution.ReadonlyPaths = []string{root}
	cfg.RestrictedExecution.WritablePaths = []string{}
	cfg.RestrictedExecution.HiddenPaths = []string{}
	return cfg
}
func TestDefaultSnapshotReplacementAndLanguage(t *testing.T) {
	cfg := testConfig(t)
	data := t.TempDir()
	writable := t.TempDir()
	hidden := filepath.Join(t.TempDir(), "missing-hidden")
	missing := filepath.Join(t.TempDir(), "missing")
	cfg.Mode = config.ExecModeDocker
	cfg.RestrictedExecution.ReadonlyPaths = []string{data, missing}
	cfg.RestrictedExecution.WritablePaths = []string{writable}
	cfg.RestrictedExecution.HiddenPaths = []string{hidden}
	s := makeSnapshot(cfg)
	if len(s.missing) != 1 || s.missing[0] != missing || len(s.spec.Filesystem.ReadOnly) != 1 || s.spec.Filesystem.Hidden[0] != hidden {
		t.Fatal("default filtering changed")
	}
	req, e := Parse([]byte(`{"apiVersion":2,"command":"x","spec":{"type":"local-restricted","filesystem":{"readWrite":[]},"network":{"mode":"share"}}}`), "shell")
	if e != nil {
		t.Fatal(e)
	}
	r, e := s.resolve(req)
	if e != nil {
		t.Fatal(e)
	}
	if r.Timeout != 120 || len(r.EffectiveSpec.Filesystem.ReadWrite) != 0 || r.EffectiveSpec.Network.Mode != "share" || r.Argv[0] != "/bin/sh" {
		t.Fatal("resolution incorrect")
	}
	r.EffectiveSpec.Filesystem.ReadOnly[0] = "mutated"
	if s.spec.Filesystem.ReadOnly[0] != data {
		t.Fatal("snapshot mutated")
	}
	cfg.RestrictedExecution.ReadonlyPaths[0] = "mutated"
	if s.spec.Filesystem.ReadOnly[0] != data {
		t.Fatal("config alias leaked")
	}
	req.Filesystem["readOnly"] = []string{missing}
	if _, e = s.resolve(req); e == nil {
		t.Fatal("explicit missing path filtered")
	}
	delete(req.Filesystem, "readOnly")
	req.Filesystem["hidden"] = []string{hidden}
	if _, e = s.resolve(req); e == nil {
		t.Fatal("explicit missing hidden accepted")
	}
	delete(req.Filesystem, "hidden")
	if e := os.Remove(data); e != nil {
		t.Fatal(e)
	}
	if _, e = s.resolve(req); e == nil {
		t.Fatal("disappeared snapshot silently removed")
	}
	for name, lang := range s.languages {
		if !filepath.IsAbs(lang.argv[0]) || lang.extension == "" {
			t.Fatalf("language %s unresolved", name)
		}
	}
}
func TestFilesystemAliasesProtectedRootsAndConflicts(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "data")
	state := filepath.Join(root, "state")
	if e := os.Mkdir(data, 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.Mkdir(state, 0700); e != nil {
		t.Fatal(e)
	}
	alias := filepath.Join(root, "alias")
	if e := os.Symlink(data, alias); e != nil {
		t.Fatal(e)
	}
	for _, fs := range []Filesystem{{ReadOnly: []string{data, data}}, {ReadOnly: []string{data, alias}}, {ReadOnly: []string{data}, ReadWrite: []string{alias}}, {ReadOnly: []string{root}}, {ReadOnly: []string{"/"}}, {ReadOnly: []string{"/proc"}}, {ReadOnly: []string{"/workspace/nested"}}} {
		if validateFilesystem(&fs, []string{state}) == nil {
			t.Fatalf("unsafe filesystem accepted: %+v", fs)
		}
	}
	fs := Filesystem{ReadOnly: []string{data}, ReadWrite: []string{}, Hidden: []string{filepath.Join(data, "not-mounted")}}
	if e := validateFilesystem(&fs, []string{state}); e != nil {
		t.Fatal("hidden must not act as an ancestor deny", e)
	}
}
func TestExecutionSpecKeepsStorageOutOfMounts(t *testing.T) {
	cfg := testConfig(t)
	cfg.RestrictedExecution.ReadonlyPaths = nil
	root := t.TempDir()
	data := filepath.Join(root, "data")
	keys := filepath.Join(root, "keys")
	workspace := filepath.Join(root, "workspace")
	for _, dir := range []string{data, keys, workspace} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	cfg.Storage.DatabasePath = filepath.Join(data, "agentcomputer.db")
	cfg.Secrets.KeyPath = filepath.Join(keys, "secrets.key")
	for _, path := range []string{cfg.Storage.DatabasePath, cfg.Secrets.KeyPath} {
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(data, alias); err != nil {
		t.Fatal(err)
	}
	s := makeSnapshot(cfg)
	for _, mode := range []string{"readOnly", "readWrite"} {
		for _, path := range []string{root, data, alias, cfg.Storage.DatabasePath, keys, cfg.Secrets.KeyPath} {
			request := &Request{Kind: "shell", Filesystem: map[string][]string{mode: {path}}}
			if _, err := s.resolve(request); err == nil || err.Code != "invalid_filesystem" {
				t.Errorf("accepted %s mount of protected storage: %s (%v)", mode, path, err)
			}
		}
		request := &Request{Kind: "shell", Filesystem: map[string][]string{mode: {workspace}}}
		if _, err := s.resolve(request); err != nil {
			t.Errorf("rejected unrelated %s mount: %v", mode, err)
		}
	}
}

func TestValidateFilesystemExplainsRejectedMounts(t *testing.T) {
	root := t.TempDir()
	keys := filepath.Join(root, "keys")
	if err := os.Mkdir(keys, 0700); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(keys, "secrets.key")
	if err := os.WriteFile(key, nil, 0600); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(root, "other")
	if err := os.Mkdir(other, 0700); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(root, "missing")
	for _, tc := range []struct {
		name, rule, path, conflicts string
		paths                       []string
	}{
		{"parent of protected key", "protected_path", root, key, []string{root}},
		{"reserved tmp", "reserved_path", "/tmp", "/tmp", []string{"/tmp"}},
		{"reserved dev", "reserved_path", "/dev", "/dev", []string{"/dev"}},
		{"duplicate", "duplicate", other, other, []string{other, other}},
		{"missing", "missing_path", missing, "", []string{missing}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := Filesystem{ReadOnly: tc.paths}
			err := validateFilesystem(&fs, []string{key})
			var rejected *MountRejected
			if !errors.As(err, &rejected) {
				t.Fatalf("want *MountRejected, got %v", err)
			}
			if rejected.Path != tc.path || rejected.Rule != tc.rule || rejected.Conflicts != tc.conflicts {
				t.Errorf("got path=%q rule=%q conflicts=%q, want %q %q %q", rejected.Path, rejected.Rule, rejected.Conflicts, tc.path, tc.rule, tc.conflicts)
			}
			if !strings.Contains(err.Error(), tc.path) {
				t.Errorf("message lacks the rejected path: %v", err)
			}
			if tc.conflicts != "" && !strings.Contains(err.Error(), tc.conflicts) {
				t.Errorf("message lacks the conflicting path: %v", err)
			}
		})
	}
}

func TestSnapshotSkipsDefaultPathsThatResolveIntoReservedSpace(t *testing.T) {
	cfg := testConfig(t)
	// systemd-resolved hosts point /etc/resolv.conf into /run; such a default is
	// unusable as a mount and must be skipped like a missing one, not invalidate
	// the whole default policy. /dev/null stands in for the reserved target.
	alias := filepath.Join(t.TempDir(), "resolv.conf")
	if err := os.Symlink("/dev/null", alias); err != nil {
		t.Fatal(err)
	}
	cfg.RestrictedExecution.ReadonlyPaths = []string{"/usr", alias}
	s := makeSnapshot(cfg)
	if !slices.Equal(s.spec.Filesystem.ReadOnly, []string{"/usr"}) || !slices.Equal(s.missing, []string{alias}) {
		t.Fatalf("reserved-escaping default was not skipped: readonly=%v missing=%v", s.spec.Filesystem.ReadOnly, s.missing)
	}
	// A path that is itself reserved stays a hard rejection.
	for _, explicit := range []string{"/tmp", "/dev/null", alias} {
		fs := Filesystem{ReadOnly: []string{explicit}}
		if validateFilesystem(&fs, s.protected) == nil {
			t.Errorf("explicit reserved mount %q accepted", explicit)
		}
	}
}

func TestCancellationStartSerialization(t *testing.T) {
	for i := 0; i < 100; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		shutdown := make(chan struct{})
		l := &lifecycle{request: ctx, shutdown: shutdown, deadline: time.Now().Add(time.Minute)}
		cancel()
		sent := false
		if l.start(func() error { sent = true; return nil }) == nil || sent {
			t.Fatal("cancelled request released start")
		}
		ctx = context.Background()
		l = &lifecycle{request: ctx, shutdown: shutdown, deadline: time.Now().Add(time.Minute)}
		l.cancel("server_shutdown")
		if l.start(func() error { t.Fatal("cancel-first start"); return nil }) == nil {
			t.Fatal("cancel-first accepted")
		}
	}
	l := &lifecycle{request: context.Background(), shutdown: make(chan struct{}), deadline: time.Now().Add(time.Minute)}
	l.finish(message{TerminationReason: "natural_exit"})
	if l.cancel("client_disconnected") {
		t.Fatal("late cancellation rewrote finalizing")
	}
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _ = l.cancel("execution_timeout"); _, _ = l.facts() }()
	}
	wg.Wait()
	_, reason := l.facts()
	if reason != "natural_exit" {
		t.Fatal(reason)
	}
}
func TestCapabilitiesAreIndependentAndDeepCopied(t *testing.T) {
	cfg := testConfig(t)
	cfg.Mode = config.ExecModeDocker
	d := NewDispatcher(context.Background(), cfg, nil)
	defer d.Close()
	cap := d.Capabilities()
	b := cap.SpecTypes[Backend]
	if !b.Supported || b.Enabled || b.Available || b.Operations["shell"].Interpreter != "/bin/sh" || b.Limits["cleanupTimeoutSeconds"] != 10 {
		t.Fatal("invalid disabled capabilities")
	}
	b.Defaults.Filesystem.ReadOnly[0] = "mutated"
	if d.Capabilities().SpecTypes[Backend].Defaults.Filesystem.ReadOnly[0] == "mutated" {
		t.Fatal("capability alias")
	}
	wire, e := json.Marshal(cap)
	if e != nil || len(wire) == 0 {
		t.Fatal(e)
	}
}
