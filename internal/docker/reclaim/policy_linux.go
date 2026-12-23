//go:build linux

package reclaim

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

type policyRecord struct {
	Target  Target `json:"target"`
	Control string `json:"control"`
	Value   string `json:"value"`
	Device  uint64 `json:"device"`
	Inode   uint64 `json:"inode"`
}

type policyLease struct {
	dir  *os.File
	lock *os.File
	name string
}

func policyDirectory() (*os.File, error) {
	base, err := openDirectory("/var/lib", true)
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"agentcomputer", "reclaim"} {
		err = unix.Mkdirat(int(base.Fd()), name, 0700)
		if err != nil && !errors.Is(err, unix.EEXIST) {
			base.Close()
			return nil, err
		}
		fd, openErr := unix.Openat(int(base.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		base.Close()
		if openErr != nil {
			return nil, openErr
		}
		base = os.NewFile(uintptr(fd), name)
		if err = checkTrusted(fd, true); err != nil {
			base.Close()
			return nil, err
		}
		if name == "reclaim" {
			var st unix.Stat_t
			if err = unix.Fstat(fd, &st); err != nil || st.Mode&0077 != 0 {
				base.Close()
				return nil, fs.ErrPermission
			}
		}
	}
	return base, nil
}

func lockPolicy(target Target) (*policyLease, error) {
	dir, err := policyDirectory()
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(target.Owner + "\x00" + target.ContainerID))
	name := hex.EncodeToString(digest[:])
	fd, err := unix.Openat(int(dir.Fd()), name+".lock", unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0600)
	if err != nil {
		dir.Close()
		return nil, err
	}
	lock := os.NewFile(uintptr(fd), name)
	var st unix.Stat_t
	if err = unix.Fstat(fd, &st); err == nil && (st.Uid != 0 || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0077 != 0 || st.Nlink != 1) {
		err = fs.ErrPermission
	}
	if err == nil {
		err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
	}
	if err != nil {
		lock.Close()
		dir.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, errPolicyPending
		}
		return nil, err
	}
	return &policyLease{dir: dir, lock: lock, name: name + ".json"}, nil
}

func (l *policyLease) Close() {
	l.lock.Close()
	l.dir.Close()
}

func (l *policyLease) read() (*policyRecord, error) {
	b, err := readAt(l.dir, l.name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r policyRecord
	d := json.NewDecoder(strings.NewReader(string(b)))
	d.DisallowUnknownFields()
	if d.Decode(&r) != nil || d.Decode(new(any)) != io.EOF || !validID(r.Target.ContainerID) || r.Target.Owner == "" || r.Inode == 0 {
		return nil, fs.ErrInvalid
	}
	if r.Control != "memory.high" && r.Control != "memory.limit_in_bytes" {
		return nil, fs.ErrInvalid
	}
	if r.Value != "max" || r.Control != "memory.high" {
		if _, err := counter([]byte(r.Value)); err != nil {
			return nil, err
		}
	}
	return &r, nil
}

func (l *policyLease) save(r policyRecord) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	name := l.name + "." + hex.EncodeToString(nonce[:])
	fd, err := unix.Openat(int(l.dir.Fd()), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer unix.Unlinkat(int(l.dir.Fd()), name, 0)
	f := os.NewFile(uintptr(fd), name)
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err == nil {
		err = unix.Renameat(int(l.dir.Fd()), name, int(l.dir.Fd()), l.name)
	}
	if err == nil {
		err = l.dir.Sync()
	}
	return err
}

func (l *policyLease) clear() error {
	if err := unix.Unlinkat(int(l.dir.Fd()), l.name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}
	return l.dir.Sync()
}

func policyIdentity(g *cgroup) (uint64, uint64, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(g.dir.Fd()), &st); err != nil {
		return 0, 0, err
	}
	return uint64(st.Dev), st.Ino, nil
}

func writePolicy(g *cgroup, control, value string) error {
	f, err := openFileAt(g.dir, control, unix.O_WRONLY)
	if err != nil {
		return err
	}
	defer f.Close()
	flags, err := unix.FcntlInt(f.Fd(), unix.F_GETFL, 0)
	if err != nil {
		return err
	}
	if _, err := unix.FcntlInt(f.Fd(), unix.F_SETFL, flags&^unix.O_NONBLOCK); err != nil {
		return err
	}
	n, err := unix.Write(int(f.Fd()), []byte(value))
	if err == nil && n != len(value) {
		return io.ErrShortWrite
	}
	return err
}

func restorePolicy(g *cgroup, l *policyLease, r *policyRecord) error {
	device, inode, err := policyIdentity(g)
	if err != nil || device != r.Device || inode != r.Inode || g.target != r.Target {
		return errPolicyRestore
	}
	if err := writePolicy(g, r.Control, r.Value); err != nil {
		return errPolicyRestore
	}
	value, err := readAt(g.dir, r.Control)
	if err != nil || strings.TrimSpace(string(value)) != r.Value {
		return errPolicyRestore
	}
	if err := l.clear(); err != nil {
		return errPolicyRestore
	}
	return nil
}

func policyReclaim(g *cgroup, control string, target uint64) error {
	if control != "memory.high" && control != "memory.limit_in_bytes" {
		return fs.ErrInvalid
	}
	if !validID(g.target.ContainerID) || g.target.Owner == "" {
		return fs.ErrInvalid
	}
	l, err := lockPolicy(g.target)
	if err != nil {
		if errors.Is(err, errPolicyPending) {
			return err
		}
		return errPolicyJournal
	}
	defer l.Close()
	pending, err := l.read()
	if err != nil {
		return errPolicyJournal
	}
	if pending != nil {
		return errPolicyPending
	}
	value, err := readAt(g.dir, control)
	if err != nil {
		return err
	}
	original := strings.TrimSpace(string(value))
	if original != "max" {
		limit, err := counter([]byte(original))
		if err != nil {
			return err
		}
		if target >= limit {
			return nil
		}
	} else if control != "memory.high" {
		return fs.ErrInvalid
	}
	device, inode, err := policyIdentity(g)
	if err != nil {
		return err
	}
	r := policyRecord{Target: g.target, Control: control, Value: original, Device: device, Inode: inode}
	if err := l.save(r); err != nil {
		return errPolicyJournal
	}
	frozen, err := g.Frozen()
	if err != nil || !frozen {
		if err := l.clear(); err != nil {
			return errPolicyRestore
		}
		return fs.ErrInvalid
	}
	writeErr := writePolicy(g, control, strconv.FormatUint(target, 10))
	// SIGKILL leaves the durable record and the writer's lock until actual exit.
	if err := restorePolicy(g, l, &r); err != nil {
		return err
	}
	return writeErr
}

func recoverTarget(ctx context.Context, target Target, e environment) Result {
	r := Result{Status: "skipped", Method: "recovery", PolicyRestored: true}
	l, err := lockPolicy(target)
	if err != nil {
		if errors.Is(err, errPolicyPending) {
			return fail("busy", "policy_pending")
		}
		return ioFailure(err, "failed", "policy_recovery_failed")
	}
	defer l.Close()
	record, err := l.read()
	if err != nil {
		return fail("failed", "policy_recovery_failed")
	}
	if record == nil {
		return r
	}
	if record.Target != target {
		return fail("failed", "policy_identity_changed")
	}
	s, err := e.inspect(ctx, target.ContainerID)
	if err != nil {
		return ioFailure(err, "failed", "inspect_failed")
	}
	if check := inspectResult(s, target.ContainerID, target.Owner); check.Status != "" {
		return check
	}
	p, err := e.path(s.pid, target.ContainerID)
	if err != nil {
		return fail("failed", "policy_identity_changed")
	}
	group, err := e.open(p)
	if err != nil {
		return ioFailure(err, "failed", "policy_recovery_failed")
	}
	defer group.Close()
	g, ok := group.(*cgroup)
	if !ok {
		return fail("failed", "policy_identity_changed")
	}
	frozen, err := g.Frozen()
	if err != nil || !frozen {
		return fail("not_paused", "cgroup_not_frozen")
	}
	s2, err := e.inspect(ctx, target.ContainerID)
	if err != nil {
		return ioFailure(err, "failed", "inspect_failed")
	}
	if check := inspectResult(s2, target.ContainerID, target.Owner); check.Status != "" {
		return check
	}
	p2, err := e.path(s2.pid, target.ContainerID)
	if err != nil || s2.pid != s.pid || p2 != p {
		return fail("failed", "policy_identity_changed")
	}
	if err := ctx.Err(); err != nil {
		return interrupted(err)
	}
	if err := restorePolicy(g, l, record); err != nil {
		return fail("failed", "policy_restore_failed")
	}
	r.Status = "ok"
	return r
}
