//go:build linux

package reclaim

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func temporaryPolicyLease(t *testing.T) *policyLease {
	t.Helper()
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	lock, err := os.CreateTemp(t.TempDir(), "lock")
	if err != nil {
		t.Fatal(err)
	}
	l := &policyLease{dir: dir, lock: lock, name: "policy.json"}
	t.Cleanup(l.Close)
	return l
}

func TestPolicyJournalAtomicAndStrict(t *testing.T) {
	l := temporaryPolicyLease(t)
	if record, err := l.read(); err != nil || record != nil {
		t.Fatalf("absent record: %+v %v", record, err)
	}
	original := policyRecord{Target: Target{testID, testOwner}, Control: "memory.high", Value: "max", Device: 1, Inode: 2}
	if err := l.save(original); err != nil {
		t.Fatal(err)
	}
	if record, err := l.read(); err != nil || *record != original {
		t.Fatalf("roundtrip: %+v %v", record, err)
	}
	for _, value := range []string{
		`{"target":{"ContainerID":"bad","Owner":"owner"},"control":"memory.high","value":"max","inode":2}`,
		`{"target":{"ContainerID":"` + testID + `","Owner":"owner"},"control":"memory.max","value":"1","inode":2}`,
		`{"target":{"ContainerID":"` + testID + `","Owner":"owner"},"control":"memory.limit_in_bytes","value":"max","inode":2}`,
		`{"target":{"ContainerID":"` + testID + `","Owner":"owner"},"control":"memory.high","value":"-1","inode":2}`,
		`{"target":{"ContainerID":"` + testID + `","Owner":"owner"},"control":"memory.high","value":"max","inode":2,"extra":true}`,
	} {
		if err := os.WriteFile(filepath.Join(l.dir.Name(), l.name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := l.read(); err == nil {
			t.Fatalf("accepted malformed journal: %s", value)
		}
	}
	if err := l.clear(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(l.dir.Name(), l.name)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("journal not removed: %v", err)
	}
}

func TestPolicyRestoreRequiresSameIdentityAndReadback(t *testing.T) {
	l := temporaryPolicyLease(t)
	path := t.TempDir()
	if err := os.WriteFile(filepath.Join(path, "memory.high"), []byte("max"), 0600); err != nil {
		t.Fatal(err)
	}
	dir, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	g := &cgroup{dir: dir, target: Target{testID, testOwner}}
	device, inode, err := policyIdentity(g)
	if err != nil {
		t.Fatal(err)
	}
	r := policyRecord{Target: g.target, Control: "memory.high", Value: "max", Device: device, Inode: inode}
	if err := l.save(r); err != nil {
		t.Fatal(err)
	}
	wrong := r
	wrong.Inode++
	if err := restorePolicy(g, l, &wrong); !errors.Is(err, errPolicyRestore) {
		t.Fatalf("accepted replacement inode: %v", err)
	}
	wrong = r
	wrong.Target.Owner = "other"
	if err := restorePolicy(g, l, &wrong); !errors.Is(err, errPolicyRestore) {
		t.Fatalf("accepted replacement owner: %v", err)
	}
	if err := restorePolicy(g, l, &r); err != nil {
		t.Fatal(err)
	}
	if record, err := l.read(); err != nil || record != nil {
		t.Fatalf("restored journal remains: %+v %v", record, err)
	}
}

func TestPolicyLockNotReleasedBeforeDescriptorClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "writer.lock")
	first, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := os.OpenFile(path, os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if err := unix.Flock(int(first.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(second.Fd()), unix.LOCK_EX|unix.LOCK_NB); !errors.Is(err, unix.EWOULDBLOCK) {
		t.Fatalf("concurrent restoration admitted: %v", err)
	}
	first.Close()
	if err := unix.Flock(int(second.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
}
