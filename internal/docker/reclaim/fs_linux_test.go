//go:build linux

package reclaim

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestNoFollowAndNoEscape(t *testing.T) {
	base := t.TempDir()
	for _, dir := range []string{"real", "other"} {
		if err := os.Mkdir(filepath.Join(base, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(base, "real"), filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{base + "/link", base + "/real/../other", base + "/real//", base + "/real\x00"} {
		if f, err := openDirectory(name, false); err == nil {
			f.Close()
			t.Fatalf("accepted directory %q", name)
		}
	}
	if err := os.WriteFile(filepath.Join(base, "real", "memory.current"), []byte("123\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "real", "memory.current"), filepath.Join(base, "real", "memory.swap.current")); err != nil {
		t.Fatal(err)
	}
	d, err := openDirectory(filepath.Join(base, "real"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if b, err := readAt(d, "memory.current"); err != nil || string(b) != "123\n" {
		t.Fatalf("read=%q err=%v", b, err)
	}
	for _, name := range []string{"memory.swap.current", "../other", "/etc/passwd", ".", ".."} {
		if _, err := readAt(d, name); err == nil {
			t.Fatalf("accepted file %q", name)
		}
		if f, err := openFileAt(d, name, unix.O_PATH); err == nil {
			f.Close()
			t.Fatalf("accepted metadata path %q", name)
		}
	}
	if err := unix.Mkfifo(filepath.Join(base, "real", "fifo"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readAt(d, "fifo"); err == nil {
		t.Fatal("accepted FIFO")
	}
	if err := os.WriteFile(filepath.Join(base, "real", "oversize"), []byte(strings.Repeat("x", readLimit+1)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readAt(d, "oversize"); err == nil {
		t.Fatal("accepted unbounded input")
	}
}

func TestSingleBytesWriteOnTemporaryFile(t *testing.T) {
	name := filepath.Join(t.TempDir(), "mock-memory.reclaim")
	f, err := os.OpenFile(name, os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	g := &cgroup{reclaim: f}
	if err := g.WriteReclaim(67108864); err != nil {
		t.Fatal(err)
	}
	f.Close()
	b, err := os.ReadFile(name)
	if err != nil || string(b) != "67108864" {
		t.Fatalf("write=%q err=%v", b, err)
	}
}

func TestOpenat2ENOSYSFallbackOnly(t *testing.T) {
	base := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, "child"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "child", "counter"), []byte("42"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("child", filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	d, err := openDirectory(base, false)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, errno := range []error{unix.ENOSYS, unix.EPERM, unix.EINVAL, unix.EACCES} {
		calls := 0
		open2 := func(int, string, *unix.OpenHow) (int, error) { calls++; return -1, errno }
		fd, err := openResolved(d, "child/counter", unix.O_RDONLY, open2)
		if errno == unix.ENOSYS {
			if err != nil {
				t.Fatal(err)
			}
			f := os.NewFile(uintptr(fd), "counter")
			b := make([]byte, 2)
			_, err = f.Read(b)
			f.Close()
			if err != nil || string(b) != "42" {
				t.Fatalf("read=%q error=%v", b, err)
			}
		} else if !errors.Is(err, errno) {
			t.Fatalf("fallback on denied/invalid open: %v", err)
		}
		if calls != 1 {
			t.Fatalf("openat2 calls=%d", calls)
		}
	}
	noOpenat2 := func(int, string, *unix.OpenHow) (int, error) { return -1, unix.ENOSYS }
	for _, path := range []string{"../child", "child/../child", "child//counter", "/child", "link/counter", "child/.", "child/"} {
		if fd, err := openResolved(d, path, unix.O_RDONLY, noOpenat2); err == nil {
			unix.Close(fd)
			t.Fatalf("fallback accepted %q", path)
		}
	}
	root, err := openDirectory("/", false)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if fd, err := openResolved(root, "proc", unix.O_RDONLY|unix.O_DIRECTORY, noOpenat2); err == nil {
		unix.Close(fd)
		t.Fatal("fallback crossed into procfs")
	} else if !errors.Is(err, unix.EXDEV) {
		t.Fatal(err)
	}
}

func TestPolicyControlsAreBlocking(t *testing.T) {
	base := t.TempDir()
	if err := os.WriteFile(filepath.Join(base, "memory.high"), []byte("max"), 0600); err != nil {
		t.Fatal(err)
	}
	d, err := openDirectory(base, false)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, access := range []int{unix.O_RDONLY, unix.O_WRONLY, unix.O_WRONLY | unix.O_NONBLOCK} {
		f, err := openFileAt(d, "memory.high", access)
		if err != nil {
			t.Fatal(err)
		}
		flags, err := unix.FcntlInt(f.Fd(), unix.F_GETFL, 0)
		f.Close()
		if err != nil || (flags&unix.O_NONBLOCK != 0) != (access&unix.O_ACCMODE == unix.O_RDONLY) {
			t.Fatalf("access=%d flags=%d error=%v", access, flags, err)
		}
	}
	if err := unix.Mkfifo(filepath.Join(base, "fifo"), 0600); err != nil {
		t.Fatal(err)
	}
	if f, err := openFileAt(d, "fifo", unix.O_WRONLY); err == nil {
		f.Close()
		t.Fatal("opened blocking FIFO")
	}
}

func backendFixture(t *testing.T, version int, files map[string]string) *cgroup {
	t.Helper()
	base := t.TempDir()
	for name, value := range files {
		if err := os.WriteFile(filepath.Join(base, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	d, err := openDirectory(base, false)
	if err != nil {
		t.Fatal(err)
	}
	info, err := d.Stat()
	if err != nil {
		t.Fatal(err)
	}
	at, err := location(int(d.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	g := &cgroup{dir: d, info: info, memoryAt: at, version: version, method: "memory.reclaim", target: Target{ContainerID: testID, Owner: testOwner}}
	if version == 1 {
		g.method = "memory.force_empty"
		freezer, err := openDirectory(base, false)
		if err != nil {
			t.Fatal(err)
		}
		g.freezer, g.freezerInfo, g.freezerAt = freezer, info, at
	}
	t.Cleanup(g.Close)
	return g
}

func TestV1CountersAndOwnFreezer(t *testing.T) {
	for _, tc := range []struct {
		stat  string
		known bool
		swap  uint64
		bad   bool
	}{
		{"total_cache 100\ntotal_swap 123\n", true, 123, false},
		{"total_cache 100\n", false, 0, false},
		{"total_swap broken\n", false, 0, true},
		{"total_swap 1\ntotal_swap 2\n", false, 0, true},
	} {
		g := backendFixture(t, 1, map[string]string{"memory.usage_in_bytes": "456", "memory.stat": tc.stat, "freezer.state": "FROZEN\n", "cgroup.events": "frozen 0\n"})
		memory, swap, known, err := g.Counters()
		if memory != 456 || swap != tc.swap || known != tc.known || (err != nil) != tc.bad {
			t.Fatalf("memory=%d swap=%d known=%v error=%v", memory, swap, known, err)
		}
		if frozen, err := g.Frozen(); err != nil || !frozen {
			t.Fatalf("frozen=%v error=%v", frozen, err)
		}
		if err := os.WriteFile(filepath.Join(g.dir.Name(), "freezer.state"), []byte("FREEZING\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if frozen, err := g.Frozen(); err != nil || frozen {
			t.Fatalf("freezing accepted: %v %v", frozen, err)
		}
	}
	g := backendFixture(t, 1, map[string]string{"memory.usage_in_bytes": "456"})
	memory, swap, known, err := g.Counters()
	if memory != 456 || swap != 0 || known || err != nil {
		t.Fatalf("unknown swap: %d %d %v %v", memory, swap, known, err)
	}
}

func TestSameChecksBothControllerDirectories(t *testing.T) {
	g := backendFixture(t, 1, nil)
	h := backendFixture(t, 1, nil)
	if g.Same(h) {
		t.Fatal("accepted replacement memory controller")
	}
	h.dir.Close()
	h.dir, h.info, h.memoryAt = g.dir, g.info, g.memoryAt
	if g.Same(h) {
		t.Fatal("accepted replacement freezer controller")
	}
	h.freezerInfo, h.freezerAt = g.freezerInfo, g.freezerAt
	if !g.Same(h) {
		t.Fatal("same controllers rejected")
	}
	h.freezerAt.mount++
	if g.Same(h) {
		t.Fatal("accepted different mount identity")
	}
	(&cgroup{}).Close()
}

func TestV1SwapRequiresConfiguredPermission(t *testing.T) {
	for _, tc := range []struct {
		memory, memsw, used, swappiness string
		want                            uint64
	}{
		{"67108864", "67108864", "33554432", "60", 0},
		{"67108864", "134217728", "33554432", "60", 67108864},
		{"67108864", "134217728", "125829120", "60", 8388608},
		{"67108864", "134217728", "33554432", "0", 0},
		{"9223372036854771712", "9223372036854771712", "33554432", "60", 9223372036821217280},
	} {
		g := backendFixture(t, 1, map[string]string{"memory.limit_in_bytes": tc.memory, "memory.memsw.limit_in_bytes": tc.memsw, "memory.memsw.usage_in_bytes": tc.used, "memory.swappiness": tc.swappiness})
		allowance, err := g.swapHeadroom(true)
		if err != nil || allowance != tc.want {
			t.Fatalf("case=%+v allowance=%d error=%v", tc, allowance, err)
		}
	}
	g := backendFixture(t, 1, map[string]string{"memory.swappiness": "60"})
	if allowance, err := g.swapHeadroom(true); err != nil || allowance != 0 {
		t.Fatalf("unknown memsw permission=%d %v", allowance, err)
	}
}

func TestControllerMountFilesystemAndIdentity(t *testing.T) {
	base := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, testID), 0700); err != nil {
		t.Fatal(err)
	}
	root, err := openDirectory(base, false)
	if err != nil {
		t.Fatal(err)
	}
	at, err := location(int(root.Fd()))
	root.Close()
	if err != nil {
		t.Fatal(err)
	}
	p := controllerPath{Mount: base, Relative: testID, MountID: at.mount, Device: strconv.FormatUint(uint64(unix.Major(at.device)), 10) + ":" + strconv.FormatUint(uint64(unix.Minor(at.device)), 10)}
	for _, version := range []int{1, 2} {
		if d, _, _, err := openController(p, version); err == nil {
			d.Close()
			t.Fatal("accepted non-cgroup filesystem")
		}
	}
	p.MountID++
	if d, _, _, err := openController(p, 2); err == nil {
		d.Close()
		t.Fatal("accepted stale mount identity")
	}
}

func TestConservativePolicyTarget(t *testing.T) {
	const mib = uint64(1 << 20)
	for _, version := range []int{1, 2} {
		prefix, fileKey, anonKey, dirtyKey, writebackKey := "", "file", "anon", "file_dirty", "file_writeback"
		if version == 1 {
			prefix, fileKey, anonKey, dirtyKey, writebackKey = "total_", "cache", "rss", "dirty", "writeback"
		}
		stat := map[string]uint64{prefix + fileKey: 160 * mib, prefix + anonKey: 80 * mib, prefix + "shmem": 16 * mib, prefix + dirtyKey: 16 * mib, prefix + writebackKey: 16 * mib}
		target, err := estimatePolicyTarget(version, 256*mib, 256*mib, ^uint64(0), ^uint64(0), 0, stat)
		// 112MiB clean cache less 16MiB margin => 96MiB reduction.
		if err != nil || target != 160*mib {
			t.Fatalf("version=%d target=%d error=%v", version, target, err)
		}
		if target < stat[prefix+anonKey]+stat[prefix+"shmem"]+16*mib {
			t.Fatal("rss/shmem safety violated")
		}
		swapTarget, err := estimatePolicyTarget(version, 256*mib, 256*mib, ^uint64(0), ^uint64(0), 80*mib, stat)
		if err != nil || swapTarget != 128*mib {
			t.Fatalf("swap target=%d error=%v", swapTarget, err)
		}
		for _, policy := range []uint64{100 * mib, 160 * mib} {
			if _, err := estimatePolicyTarget(version, 256*mib, 256*mib, policy, ^uint64(0), 0, stat); !errors.Is(err, unix.EAGAIN) {
				t.Fatalf("raised policy %d: %v", policy, err)
			}
		}
		if _, err := estimatePolicyTarget(version, 256*mib, 256*mib, ^uint64(0), 100*mib, 0, stat); !errors.Is(err, unix.EAGAIN) {
			t.Fatalf("ignored max: %v", err)
		}
		stat[prefix+fileKey] = stat[prefix+"shmem"]
		if _, err := estimatePolicyTarget(version, 256*mib, 256*mib, ^uint64(0), ^uint64(0), 0, stat); !errors.Is(err, unix.EAGAIN) {
			t.Fatalf("reclaimed shared/dirty memory: %v", err)
		}
		delete(stat, prefix+"shmem")
		if _, err := estimatePolicyTarget(version, 256*mib, 256*mib, ^uint64(0), ^uint64(0), 80*mib, stat); !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("invented missing stat: %v", err)
		}
	}
	if subtract(1, 2) != 0 || add(^uint64(0), 1) != ^uint64(0) {
		t.Fatal("arithmetic overflow")
	}
}

func TestLegacyV1PolicyTargetUsesFileLRU(t *testing.T) {
	const mib = uint64(1 << 20)
	stat := map[string]uint64{"total_cache": 96 * mib, "total_rss": 64 * mib, "total_active_file": 0, "total_inactive_file": 64 * mib}
	target, err := estimatePolicyTarget(1, 170*mib, 170*mib, 256*mib, 256*mib, 0, stat)
	if err != nil || target != 122*mib || target < 64*mib+32*mib+16*mib {
		t.Fatalf("legacy cache/shmem floor: target=%d error=%v", target, err)
	}
	stat["total_inactive_file"] = 0
	if _, err := estimatePolicyTarget(1, 170*mib, 170*mib, 256*mib, 256*mib, 0, stat); !errors.Is(err, unix.EAGAIN) {
		t.Fatalf("treated tmpfs as disk cache: %v", err)
	}
}

func TestForceEmptyOneWriteAndFrozenBusyFallback(t *testing.T) {
	for _, tc := range []struct {
		nativeErr  error
		frozen     string
		wantPolicy bool
	}{
		{nil, "FROZEN", false}, {unix.EBUSY, "FROZEN", true}, {unix.EBUSY, "FREEZING", false},
		{unix.EAGAIN, "FROZEN", false}, {unix.EPERM, "FROZEN", false}, {fs.ErrInvalid, "FROZEN", false},
	} {
		g := backendFixture(t, 1, map[string]string{
			"memory.usage_in_bytes": "268435456", "memory.limit_in_bytes": "536870912", "memory.stat": "total_cache 201326592\ntotal_rss 33554432\ntotal_shmem 0\ntotal_dirty 0\ntotal_writeback 0\n", "freezer.state": tc.frozen,
			"memory.swappiness": "0", "memory.memsw.limit_in_bytes": "536870912", "memory.memsw.usage_in_bytes": "268435456",
		})
		writes, policies := 0, 0
		err := g.reclaimWith(context.Background(), 256<<20, func(_ *os.File, value uint64) error {
			writes++
			if value != 1 {
				t.Fatalf("force_empty value=%d", value)
			}
			return tc.nativeErr
		}, func(_ *cgroup, control string, target uint64) error {
			policies++
			if control != "memory.limit_in_bytes" || target != 128<<20 {
				t.Fatalf("control=%s target=%d", control, target)
			}
			return nil
		})
		if writes != 1 || (policies == 1) != tc.wantPolicy {
			t.Fatalf("err=%v frozen=%s writes=%d policies=%d", tc.nativeErr, tc.frozen, writes, policies)
		}
		if tc.wantPolicy && (err != nil || g.Method() != "memory.limit_in_bytes") {
			t.Fatalf("fallback error=%v method=%s", err, g.Method())
		}
		if !tc.wantPolicy && tc.nativeErr != nil && err == nil {
			t.Fatal("hidden native failure")
		}
	}
}

func TestPolicyRestoreErrorContract(t *testing.T) {
	g := backendFixture(t, 2, map[string]string{"memory.current": "268435456", "memory.stat": "file 201326592\nanon 33554432\nshmem 0\nfile_dirty 0\nfile_writeback 0\n", "memory.high": "max", "memory.max": "max", "memory.swap.max": "0", "memory.swap.current": "0"})
	g.method = "memory.high"
	err := g.reclaimWith(context.Background(), 256<<20, func(*os.File, uint64) error { t.Fatal("native write on policy backend"); return nil }, func(*cgroup, string, uint64) error { return errPolicyRestore })
	var restoration interface{ PolicyRestored() bool }
	if !errors.As(err, &restoration) || restoration.PolicyRestored() || !errors.Is(err, errPolicyRestore) || ioFailure(err, "failed", "reclaim_failed").Error != "policy_restore_failed" {
		t.Fatalf("restore error=%v", err)
	}
}

func TestTrustedModesAndExecutable(t *testing.T) {
	for _, tc := range []struct {
		uid, mode uint32
		directory bool
		want      bool
	}{
		{0, unix.S_IFREG | 0755, false, true},
		{0, unix.S_IFREG | 0775, false, false},
		{0, unix.S_IFREG | 0644, false, false},
		{1000, unix.S_IFREG | 0555, false, false},
		{0, unix.S_IFDIR | 0755, true, true},
		{0, unix.S_IFDIR | 0777, true, false},
		{0, unix.S_IFDIR | unix.S_ISVTX | 0777, true, true},
		{1000, unix.S_IFDIR | unix.S_ISVTX | 0777, true, false},
		{0, unix.S_IFLNK | 0777, false, false},
	} {
		if got := trustedMode(tc.uid, tc.mode, tc.directory); got != tc.want {
			t.Fatalf("trustedMode(%+v)=%v", tc, got)
		}
	}
	if _, err := trustedExecutable("relative-binary"); err == nil {
		t.Fatal("accepted relative executable")
	}
	name := filepath.Join(t.TempDir(), "untrusted")
	if err := os.WriteFile(name, []byte("not executable code"), 0777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(name, 0777); err != nil {
		t.Fatal(err)
	}
	if _, err := trustedExecutable(name); err == nil {
		t.Fatal("accepted writable executable")
	}
	if os.Geteuid() == 0 {
		self, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := trustedExecutable(self); err != nil {
			t.Fatalf("root-owned test binary rejected: %v", err)
		}
	}
}

func TestTrustedExecuteOnlyBinary(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root to create a trusted execute-only fixture")
	}
	base := t.TempDir()
	for _, dir := range []string{filepath.Dir(base), base} {
		if err := os.Chmod(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	probe := filepath.Join(base, "probe")
	if err := os.WriteFile(probe, binary, 0755); err != nil {
		t.Fatal(err)
	}
	candidate := filepath.Join(base, "execute-only")
	if err := os.WriteFile(candidate, []byte("fixture"), 0111); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(probe, fixtureArgument, "trusted-execute-only", candidate)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("execute-only trust check: %v: %s", err, output)
	}
}

func TestCommandOrderAndNoSudoFallback(t *testing.T) {
	for _, uid := range []int{0, 1000} {
		name, args, r := commandArgs(testHost, testID, "owner with spaces;$(false)", "/usr/local/bin/agentcomputer", uid, "/usr/bin/sudo")
		if r.Status != "" {
			t.Fatal(r)
		}
		if uid == 0 {
			if name != "/usr/local/bin/agentcomputer" || len(args) != 4 || args[0] != Argument {
				t.Fatalf("root command=%s %v", name, args)
			}
		} else {
			if name != "/usr/bin/sudo" || len(args) != 7 || args[0] != "-n" || args[1] != "--" || args[2] != "/usr/local/bin/agentcomputer" || args[3] != Argument {
				t.Fatalf("sudo command=%s %v", name, args)
			}
		}
		if args[len(args)-3] != testHost || args[len(args)-2] != testID || args[len(args)-1] != "owner with spaces;$(false)" {
			t.Fatalf("incorrect argument order: %v", args)
		}
	}
	if _, _, r := commandArgs(testHost, testID, testOwner, "/usr/local/bin/agentcomputer", 1000, ""); r.Status != "permission_denied" {
		t.Fatalf("sudo fallback: %+v", r)
	}
}
