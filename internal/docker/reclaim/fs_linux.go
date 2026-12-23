//go:build linux

package reclaim

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const readLimit = 1 << 20

func openDirectory(absolute string, trusted bool) (*os.File, error) {
	if !cleanAbsolute(absolute) {
		return nil, fs.ErrInvalid
	}
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	for _, component := range strings.Split(strings.TrimPrefix(absolute, "/"), "/") {
		if trusted {
			if err = checkTrusted(fd, true); err != nil {
				unix.Close(fd)
				return nil, err
			}
		}
		if component == "" {
			continue
		}
		next, openErr := unix.Openat(fd, component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		unix.Close(fd)
		if openErr != nil {
			return nil, openErr
		}
		fd = next
	}
	if trusted {
		if err = checkTrusted(fd, true); err != nil {
			unix.Close(fd)
			return nil, err
		}
	}
	return os.NewFile(uintptr(fd), absolute), nil
}

func checkTrusted(fd int, directory bool) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if !trustedMode(st.Uid, st.Mode, directory) {
		return fs.ErrPermission
	}
	return nil
}

func trustedMode(uid, mode uint32, directory bool) bool {
	if uid != 0 {
		return false
	}
	if directory {
		return mode&unix.S_IFMT == unix.S_IFDIR && (mode&0022 == 0 || mode&unix.S_ISVTX != 0)
	}
	return mode&unix.S_IFMT == unix.S_IFREG && mode&0022 == 0 && mode&0111 != 0
}

func trustedExecutable(name string) (string, error) {
	if !filepath.IsAbs(name) {
		return "", fs.ErrPermission
	}
	canonical, err := filepath.EvalSymlinks(name)
	if err != nil {
		return "", err
	}
	d, err := openDirectory(filepath.Dir(canonical), true)
	if err != nil {
		return "", err
	}
	defer d.Close()
	// Some distributions install sudo as execute-only; trust needs metadata, not reads.
	f, err := openFileAt(d, filepath.Base(canonical), unix.O_PATH)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if err = checkTrusted(int(f.Fd()), false); err != nil {
		return "", err
	}
	return canonical, nil
}

type fdLocation struct {
	device uint64
	mount  uint64
}

// Older kernels expose mount identity through fdinfo rather than statx.
func location(fd int) (fdLocation, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fdLocation{}, err
	}
	var sx unix.Statx_t
	if unix.Statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID, &sx) == nil && sx.Mask&unix.STATX_MNT_ID != 0 {
		return fdLocation{device: uint64(st.Dev), mount: sx.Mnt_id}, nil
	}
	d, err := openDirectory("/proc/"+strconv.Itoa(os.Getpid())+"/fdinfo", false)
	if err != nil {
		return fdLocation{}, err
	}
	defer d.Close()
	var sf unix.Statfs_t
	if err = unix.Fstatfs(int(d.Fd()), &sf); err != nil {
		return fdLocation{}, err
	}
	if sf.Type != unix.PROC_SUPER_MAGIC {
		return fdLocation{}, fs.ErrInvalid
	}
	n, err := unix.Openat(int(d.Fd()), strconv.Itoa(fd), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return fdLocation{}, err
	}
	f := os.NewFile(uintptr(n), "fdinfo")
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil || len(b) > 4096 {
		return fdLocation{}, fs.ErrInvalid
	}
	for _, line := range strings.Split(string(b), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "mnt_id:" {
			id, err := counter([]byte(fields[1]))
			if err == nil && id != 0 {
				return fdLocation{device: uint64(st.Dev), mount: id}, nil
			}
		}
	}
	return fdLocation{}, fs.ErrInvalid
}

type openat2Func func(int, string, *unix.OpenHow) (int, error)

func openBeneath(root *os.File, relative string, flags int) (int, error) {
	return openResolved(root, relative, flags, unix.Openat2)
}

func openResolved(root *os.File, relative string, flags int, open2 openat2Func) (int, error) {
	if !validRelative(relative) {
		return -1, fs.ErrInvalid
	}
	flags |= unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := open2(int(root.Fd()), relative, &unix.OpenHow{
		Flags: uint64(flags), Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	})
	if !errors.Is(err, unix.ENOSYS) {
		return fd, err // In particular never turn EPERM/EINVAL into a fallback.
	}
	where, err := location(int(root.Fd()))
	if err != nil {
		return -1, err
	}
	current, err := unix.Dup(int(root.Fd()))
	if err != nil {
		return -1, err
	}
	unix.CloseOnExec(current)
	parts := strings.Split(relative, "/")
	for i, component := range parts {
		openFlags := unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
		if i == len(parts)-1 {
			openFlags = flags
		}
		next, openErr := unix.Openat(current, component, openFlags, 0)
		unix.Close(current)
		if openErr != nil {
			return -1, openErr
		}
		at, identityErr := location(next)
		if identityErr != nil || at != where {
			unix.Close(next)
			if identityErr != nil {
				return -1, identityErr
			}
			return -1, unix.EXDEV
		}
		current = next
	}
	return current, nil
}

func openFileAt(d *os.File, name string, flags int) (*os.File, error) {
	if name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
		return nil, fs.ErrInvalid
	}
	openFlags := flags
	if flags&unix.O_ACCMODE != unix.O_RDONLY {
		openFlags &^= unix.O_NONBLOCK
	} else if flags&unix.O_PATH == 0 {
		openFlags |= unix.O_NONBLOCK
	}
	// Check metadata first to reject FIFOs without blocking on their open.
	var expected *unix.Stat_t
	if flags&unix.O_ACCMODE != unix.O_RDONLY && flags&unix.O_PATH == 0 {
		meta, err := openFileAt(d, name, unix.O_PATH)
		if err != nil {
			return nil, err
		}
		st := new(unix.Stat_t)
		err = unix.Fstat(int(meta.Fd()), st)
		meta.Close()
		if err != nil {
			return nil, err
		}
		expected = st
	}
	fd, err := openBeneath(d, name, openFlags)
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	if err = unix.Fstat(fd, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || expected != nil && (st.Dev != expected.Dev || st.Ino != expected.Ino) {
		unix.Close(fd)
		if err != nil {
			return nil, err
		}
		return nil, fs.ErrInvalid
	}
	return os.NewFile(uintptr(fd), name), nil
}

func readAt(d *os.File, name string) ([]byte, error) {
	f, err := openFileAt(d, name, unix.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, readLimit+1))
	if len(b) > readLimit {
		return nil, fs.ErrInvalid
	}
	return b, err
}

func actualPath(pid int, id string) (string, error) {
	if pid <= 0 {
		return "", fs.ErrInvalid
	}
	d, err := openDirectory("/proc/"+strconv.Itoa(pid), false)
	if err != nil {
		return "", err
	}
	membership, err := readAt(d, "cgroup")
	d.Close()
	if err != nil {
		return "", err
	}
	d, err = openDirectory("/proc/"+strconv.Itoa(os.Getpid()), false)
	if err != nil {
		return "", err
	}
	mountinfo, err := readAt(d, "mountinfo")
	d.Close()
	if err != nil {
		return "", err
	}
	p, err := discoverGroup(membership, mountinfo, id)
	if err != nil {
		return "", err
	}
	return encodeGroupPath(p)
}

type cgroup struct {
	dir         *os.File
	info        os.FileInfo
	target      Target
	freezer     *os.File
	freezerInfo os.FileInfo
	version     int
	reclaim     *os.File
	method      string
	memoryAt    fdLocation
	freezerAt   fdLocation
	memoryPath  controllerPath
}

func openController(p controllerPath, version int) (*os.File, os.FileInfo, fdLocation, error) {
	root, err := openDirectory(p.Mount, true)
	if err != nil {
		return nil, nil, fdLocation{}, err
	}
	defer root.Close()
	where, err := location(int(root.Fd()))
	if err != nil {
		return nil, nil, fdLocation{}, err
	}
	device := strconv.FormatUint(uint64(unix.Major(where.device)), 10) + ":" + strconv.FormatUint(uint64(unix.Minor(where.device)), 10)
	if where.mount != p.MountID || device != p.Device {
		return nil, nil, fdLocation{}, fs.ErrInvalid
	}
	magic := int64(unix.CGROUP2_SUPER_MAGIC)
	if version == 1 {
		magic = unix.CGROUP_SUPER_MAGIC
	}
	checkFS := func(fd int) error {
		var st unix.Statfs_t
		if err := unix.Fstatfs(fd, &st); err != nil {
			return err
		}
		if int64(st.Type) != magic {
			return fs.ErrInvalid
		}
		return nil
	}
	if err = checkFS(int(root.Fd())); err != nil {
		return nil, nil, fdLocation{}, err
	}
	fd, err := openBeneath(root, p.Relative, unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return nil, nil, fdLocation{}, err
	}
	d := os.NewFile(uintptr(fd), p.Relative)
	at, err := location(fd)
	if err == nil && at != where {
		err = fs.ErrInvalid
	}
	if err == nil {
		err = checkFS(fd)
	}
	if err != nil {
		d.Close()
		return nil, nil, fdLocation{}, err
	}
	info, err := d.Stat()
	if err != nil {
		d.Close()
		return nil, nil, fdLocation{}, err
	}
	return d, info, at, nil
}

func openGroup(descriptor string) (*cgroup, error) {
	p, err := decodeGroupPath(descriptor)
	if err != nil {
		return nil, err
	}
	g := &cgroup{version: p.Version, memoryPath: p.Memory}
	g.dir, g.info, g.memoryAt, err = openController(p.Memory, p.Version)
	if err != nil {
		return nil, err
	}
	if p.Version == 1 {
		g.freezer, g.freezerInfo, g.freezerAt, err = openController(p.Freezer, 1)
		if err != nil {
			g.Close()
			return nil, err
		}
	}
	g.method = "memory.reclaim"
	if p.Version == 1 {
		g.method = "memory.force_empty"
	}
	g.reclaim, err = openFileAt(g.dir, g.method, unix.O_WRONLY)
	if errors.Is(err, fs.ErrNotExist) {
		g.method = "memory.high"
		if p.Version == 1 {
			g.method = "memory.limit_in_bytes"
		}
		// Only absence permits fallback; never bypass denials or malformed files.
		f, controlErr := openFileAt(g.dir, g.method, unix.O_PATH)
		if controlErr == nil {
			f.Close()
		}
		err = controlErr
	}
	if err != nil {
		g.Close()
		return nil, err
	}
	return g, nil
}

func (g *cgroup) Read(name string) ([]byte, error) { return readAt(g.dir, name) }
func (g *cgroup) Method() string                   { return g.method }

func (g *cgroup) Frozen() (bool, error) {
	if g.version != 1 {
		return frozen(g)
	}
	if g.freezer == nil {
		return false, fs.ErrInvalid
	}
	b, err := readAt(g.freezer, "freezer.state")
	return strings.TrimSpace(string(b)) == "FROZEN", err
}

func (g *cgroup) Counters() (uint64, uint64, bool, error) {
	if g.version != 1 {
		return counters(g)
	}
	b, memoryErr := g.Read("memory.usage_in_bytes")
	var memory uint64
	if memoryErr == nil {
		memory, memoryErr = counter(b)
	}
	b, err := g.Read("memory.stat")
	if errors.Is(err, fs.ErrNotExist) {
		return memory, 0, false, memoryErr
	}
	if err != nil {
		return memory, 0, false, errors.Join(memoryErr, err)
	}
	stat, err := memoryStats(b)
	swap, known := stat["total_swap"]
	return memory, swap, known && err == nil, errors.Join(memoryErr, err)
}

func writeControl(f *os.File, value uint64) error {
	if f == nil {
		return fs.ErrInvalid
	}
	b := []byte(strconv.FormatUint(value, 10))
	// One syscall, with no implicit EINTR retry and no short-write retry.
	n, err := unix.Write(int(f.Fd()), b)
	if err == nil && n != len(b) {
		return io.ErrShortWrite
	}
	return err
}

// Kept for focused single-write tests; the engine calls the semantic Reclaim.
func (g *cgroup) WriteReclaim(bytes uint64) error { return writeControl(g.reclaim, bytes) }

func (g *cgroup) Reclaim(ctx context.Context, bytes uint64) error {
	return g.reclaimWith(ctx, bytes, writeControl, policyReclaim)
}

func (g *cgroup) reclaimWith(ctx context.Context, bytes uint64, native func(*os.File, uint64) error, policy func(*cgroup, string, uint64) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	switch g.method {
	case "memory.reclaim":
		return native(g.reclaim, bytes)
	case "memory.force_empty":
		err := native(g.reclaim, 1)
		if !errors.Is(err, unix.EBUSY) {
			return err
		}
		isFrozen, frozenErr := g.Frozen()
		if frozenErr != nil {
			return frozenErr
		}
		if !isFrozen {
			return fs.ErrInvalid
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	control := g.method
	if control == "memory.force_empty" {
		control = "memory.limit_in_bytes"
	}
	if control != "memory.high" && control != "memory.limit_in_bytes" {
		return fs.ErrInvalid
	}
	target, err := g.policyTarget(bytes, control)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	g.method = control
	err = policy(g, control, target)
	switch {
	case errors.Is(err, errPolicyRestore):
		return backendPolicyError{err: err, code: "policy_restore_failed", status: "failed", restored: false}
	case errors.Is(err, errPolicyJournal):
		return backendPolicyError{err: err, code: "policy_journal_failed", status: "failed", restored: true}
	case errors.Is(err, errPolicyPending):
		return backendPolicyError{err: err, code: "policy_pending", status: "busy", restored: false}
	}
	return err
}

type backendPolicyError struct {
	err      error
	code     string
	status   string
	restored bool
}

func (e backendPolicyError) Error() string          { return e.err.Error() }
func (e backendPolicyError) Unwrap() error          { return e.err }
func (e backendPolicyError) PolicyRestored() bool   { return e.restored }
func (e backendPolicyError) ReclaimFailure() Result { return fail(e.status, e.code) }

func (g *cgroup) Same(other group) bool {
	h, ok := other.(*cgroup)
	if !ok || g.version != h.version || g.memoryAt != h.memoryAt || g.info == nil || h.info == nil || !os.SameFile(g.info, h.info) {
		return false
	}
	return g.version != 1 || g.freezerAt == h.freezerAt && g.freezerInfo != nil && h.freezerInfo != nil && os.SameFile(g.freezerInfo, h.freezerInfo)
}

func (g *cgroup) Close() {
	for _, f := range []*os.File{g.reclaim, g.freezer, g.dir} {
		if f != nil {
			f.Close()
		}
	}
}

func memoryStats(b []byte) (map[string]uint64, error) {
	stat := make(map[string]uint64)
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if len(f) != 2 {
			return nil, fs.ErrInvalid
		}
		if _, exists := stat[f[0]]; exists {
			return nil, fs.ErrInvalid
		}
		n, err := counter([]byte(f[1]))
		if err != nil {
			return nil, err
		}
		stat[f[0]] = n
	}
	return stat, nil
}

func subtract(a, b uint64) uint64 {
	if b >= a {
		return 0
	}
	return a - b
}

func add(a, b uint64) uint64 {
	if ^uint64(0)-a < b {
		return ^uint64(0)
	}
	return a + b
}

func (g *cgroup) readCounter(name string) (uint64, error) {
	b, err := g.Read(name)
	if err != nil {
		return 0, err
	}
	return counter(b)
}

func (g *cgroup) readPolicy(name string) (uint64, error) {
	b, err := g.Read(name)
	if err != nil {
		return 0, err
	}
	if strings.TrimSpace(string(b)) == "max" && g.version == 2 {
		return ^uint64(0), nil
	}
	return counter(b)
}

// Host swap alone never authorizes temporary-policy anonymous reclaim.
func (g *cgroup) swapAllowance() (uint64, error) {
	d, err := openDirectory("/proc", false)
	if err != nil {
		return 0, err
	}
	b, err := readAt(d, "swaps")
	d.Close()
	if err != nil {
		return 0, err
	}
	var host uint64
	for i, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if i == 0 || len(f) == 0 {
			continue
		}
		if len(f) != 5 {
			return 0, fs.ErrInvalid
		}
		size, err := counter([]byte(f[2]))
		if err != nil {
			return 0, err
		}
		used, err := counter([]byte(f[3]))
		if err != nil || size > ^uint64(0)/1024 || used > size {
			return 0, fs.ErrInvalid
		}
		host = add(host, (size-used)*1024)
	}
	if host <= minBytes {
		return 0, nil
	}
	allowance, err := g.swapHeadroom(true)
	if err != nil {
		return 0, err
	}
	allowance, err = g.ancestorSwapAllowance(allowance)
	if err != nil {
		return 0, err
	}
	return min(allowance, subtract(host, minBytes)), nil
}

func (g *cgroup) swapHeadroom(own bool) (uint64, error) {
	var allowance uint64
	if g.version == 1 {
		swappiness, err := g.readCounter("memory.swappiness")
		if errors.Is(err, fs.ErrNotExist) || err == nil && swappiness == 0 {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		if swappiness > 100 {
			return 0, fs.ErrInvalid
		}
		limit, err := g.readPolicy("memory.memsw.limit_in_bytes")
		if errors.Is(err, fs.ErrNotExist) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		memoryLimit, err := g.readPolicy("memory.limit_in_bytes")
		if err != nil {
			return 0, err
		}
		used, err := g.readCounter("memory.memsw.usage_in_bytes")
		if err != nil {
			return 0, err
		}
		allowance = subtract(limit, used)
		if own && limit < 1<<60 {
			// Use only extra configured memsw capacity; LONG_MAX denotes unlimited.
			allowance = min(allowance, subtract(limit, memoryLimit))
		}
	} else {
		limit, err := g.readPolicy("memory.swap.max")
		if errors.Is(err, fs.ErrNotExist) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		used, err := g.readCounter("memory.swap.current")
		if err != nil {
			return 0, err
		}
		allowance = subtract(limit, used)
	}
	return allowance, nil
}

func (g *cgroup) ancestorSwapAllowance(allowance uint64) (uint64, error) {
	if allowance == 0 {
		return 0, nil
	}
	if g.memoryPath.Mount == "" {
		return allowance, nil
	}
	root, err := openDirectory(g.memoryPath.Mount, true)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	at, err := location(int(root.Fd()))
	if err != nil {
		return 0, err
	}
	if at != g.memoryAt {
		return 0, fs.ErrInvalid
	}
	parts := strings.Split(g.memoryPath.Relative, "/")
	for i := len(parts) - 1; i >= 0; i-- {
		var d *os.File
		if i == 0 {
			d = root
		} else {
			relative := strings.Join(parts[:i], "/")
			fd, err := openBeneath(root, relative, unix.O_RDONLY|unix.O_DIRECTORY)
			if err != nil {
				return 0, err
			}
			d = os.NewFile(uintptr(fd), relative)
		}
		parent := &cgroup{dir: d, version: g.version}
		limitName := "memory.swap.max"
		if g.version == 1 {
			limitName = "memory.memsw.limit_in_bytes"
		}
		_, limitErr := parent.Read(limitName)
		// Unified roots do not expose memory/swap policy files.
		if i == 0 && errors.Is(limitErr, fs.ErrNotExist) {
			continue
		}
		remaining, err := parent.swapHeadroom(false)
		if i != 0 {
			d.Close()
		}
		if err != nil {
			return 0, err
		}
		allowance = min(allowance, remaining)
		if allowance == 0 {
			return 0, nil
		}
	}
	return allowance, nil
}

// Overlapping dirty/writeback estimates deliberately under-estimate reclaim.
func estimatePolicyTarget(version int, usage, request, policy, maximum, swap uint64, stat map[string]uint64) (uint64, error) {
	prefix, fileKey, anonKey := "", "file", "anon"
	if version == 1 {
		prefix, fileKey, anonKey = "total_", "cache", "rss"
	}
	get := func(key string) (uint64, error) {
		n, ok := stat[prefix+key]
		if !ok {
			return 0, fs.ErrInvalid
		}
		return n, nil
	}
	file, e1 := get(fileKey)
	anon, e2 := get(anonKey)
	shmem, e3 := get("shmem")
	dirtyKey, writebackKey := "file_dirty", "file_writeback"
	if version == 1 {
		dirtyKey, writebackKey = "dirty", "writeback"
	}
	dirty, e4 := get(dirtyKey)
	writeback, e5 := get(writebackKey)
	if version == 1 && (e3 != nil || e4 != nil || e5 != nil) {
		// Legacy v1 lacks shmem/dirty counters; file LRU excludes swap-backed tmpfs.
		active, activeErr := get("active_file")
		inactive, inactiveErr := get("inactive_file")
		if err := errors.Join(activeErr, inactiveErr); err != nil {
			return 0, err
		}
		shmem = max(shmem, subtract(file, min(file, add(active, inactive))))
		e3, e4, e5 = nil, nil, nil
	}
	if err := errors.Join(e1, e2, e3, e4, e5); err != nil {
		return 0, err
	}
	clean := subtract(subtract(subtract(file, shmem), dirty), writeback)
	allowedAnon := min(anon, swap)
	reclaimable := add(clean, allowedAnon)
	reduction := min(request, usage/2, subtract(reclaimable, minBytes))
	floor := add(add(subtract(anon, allowedAnon), shmem), minBytes)
	target := max(subtract(usage, reduction), floor)
	if target >= usage || target >= policy || target >= maximum {
		return 0, unix.EAGAIN
	}
	return target, nil
}

func (g *cgroup) policyTarget(request uint64, control string) (uint64, error) {
	usage, _, _, err := g.Counters()
	if err != nil {
		return 0, err
	}
	b, err := g.Read("memory.stat")
	if err != nil {
		return 0, err
	}
	stat, err := memoryStats(b)
	if err != nil {
		return 0, err
	}
	policy, err := g.readPolicy(control)
	if err != nil {
		return 0, err
	}
	maximum := policy
	if g.version == 2 {
		maximum, err = g.readPolicy("memory.max")
		if err != nil {
			return 0, err
		}
	}
	swap, err := g.swapAllowance()
	if err != nil {
		return 0, err
	}
	return estimatePolicyTarget(g.version, usage, request, policy, maximum, swap, stat)
}
