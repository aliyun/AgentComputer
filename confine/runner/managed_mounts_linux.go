//go:build linux

package runner

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"

	"github.com/aliyun/AgentComputer/confine/managed"
)

type managedFiles struct {
	mounts                    []restrictedMount
	objects                   []restrictedMountObject
	workdir, staging, control restrictedMountObject
	relay                     restrictedMountObject
	relayCreated              bool
}

func (f *managedFiles) close() {
	for _, object := range f.objects {
		object.file.Close()
	}
}

func (f *managedFiles) removeRelay() bool {
	if !f.relayCreated {
		return true
	}
	fd := int(f.relay.file.Fd())
	err := unix.Unlinkat(fd, "proxy.sock", 0)
	if err != nil && !errors.Is(err, unix.ENOENT) {
		return false
	}
	// Never follow a renamed/replaced leaf during cleanup.
	var current unix.Stat_t
	if unix.Fstatat(int(f.control.file.Fd()), "relay", &current, unix.AT_SYMLINK_NOFOLLOW) != nil || current.Dev != f.relay.stat.Dev || current.Ino != f.relay.stat.Ino {
		return false
	}
	if unix.Unlinkat(int(f.control.file.Fd()), "relay", unix.AT_REMOVEDIR) != nil {
		return false
	}
	f.relayCreated = false
	return true
}

func pinManagedMounts(spec managed.Spec, helper, bwrap string) (*managedFiles, error) {
	f := &managedFiles{}
	ok := false
	defer func() {
		if !ok {
			f.close()
		}
	}()
	invalid := errors.New("invalid_filesystem")
	table, err := readRestrictedMountInfo()
	if err != nil {
		return nil, invalid
	}
	pin := func(name string) (restrictedMountObject, error) {
		object, err := pinRestrictedMountObject(name, table)
		if err == nil {
			f.objects = append(f.objects, object)
		}
		return object, err
	}
	private := func(name string, inherited int) (restrictedMountObject, error) {
		object, err := pin(name)
		if err != nil || object.stat.Mode&unix.S_IFMT != unix.S_IFDIR || object.stat.Mode&0777 != 0700 || object.stat.Uid != uint32(os.Geteuid()) || object.name != object.path {
			return object, invalid
		}
		if inherited != 0 {
			var st unix.Stat_t
			if unix.Fstat(inherited, &st) != nil || st.Dev != object.stat.Dev || st.Ino != object.stat.Ino {
				return object, invalid
			}
			// The inherited identity must agree with the path; retain our CLOEXEC pin.
		}
		return object, nil
	}
	if f.workdir, err = private(spec.Workdir, spec.WorkdirFD); err != nil {
		return nil, invalid
	}
	if f.staging, err = private(spec.StagingDir, spec.StagingFD); err != nil {
		return nil, invalid
	}
	if f.control, err = private(spec.ControlDir, spec.ControlDirFD); err != nil {
		return nil, invalid
	}
	privates := []restrictedMountObject{f.workdir, f.staging, f.control}
	for i, a := range privates {
		if restrictedMountHasUnsafeFS(a, table) {
			return nil, invalid
		}
		for _, b := range privates[i+1:] {
			if restrictedMountExposes(a, b, table) {
				return nil, invalid
			}
		}
	}
	// Management roots may contain the registered workdir/staging/control leaves.
	// They are only guards against configured sources, never workload mounts or
	// members of the mutually disjoint private allocation directory set.
	guards := append([]restrictedMountObject(nil), privates...)
	for _, root := range []struct {
		name string
		fd   int
	}{{spec.StateDir, spec.StateDirFD}, {spec.RuntimeDir, spec.RuntimeDirFD}} {
		if root.name == "" && root.fd == 0 {
			continue
		}
		object, err := private(root.name, root.fd)
		if err != nil || restrictedMountHasUnsafeFS(object, table) {
			return nil, invalid
		}
		guards = append(guards, object)
		// A child filesystem has its own device identity. Pin its actual mountpoint
		// so aliases of that tree, including binds nested in other sources, are guarded.
		for _, mount := range table {
			if !restrictedMountContainsPoint(object, mount.point, table) {
				continue
			}
			child, err := pin(mount.point)
			if err != nil {
				return nil, invalid
			}
			guards = append(guards, child)
		}
	}
	helperObject, err := pin(helper)
	if err != nil {
		return nil, invalid
	}
	helperDir, err := pin(filepath.Dir(helper))
	if err != nil {
		return nil, invalid
	}
	bwrapObject, err := pin(bwrap)
	if err != nil {
		return nil, invalid
	}
	bwrapDir, err := pin(filepath.Dir(bwrapObject.path))
	if err != nil {
		return nil, invalid
	}
	var reserved []restrictedMountObject
	for _, name := range []string{"/proc", "/dev", "/run", "/tmp", "/workspace", restrictedRoot} {
		object, err := pin(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, invalid
		}
		reserved = append(reserved, object)
	}
	var configured []restrictedMountObject
	for _, group := range []struct {
		names    []string
		writable bool
	}{{spec.EffectiveSpec.Filesystem.ReadOnly, false}, {spec.EffectiveSpec.Filesystem.ReadWrite, true}} {
		for _, name := range group.names {
			object, err := pin(name)
			if err != nil || restrictedMountHasUnsafeFS(object, table) {
				return nil, invalid
			}
			for _, candidate := range []string{object.name, object.path} {
				for _, root := range []string{"/proc", "/dev", "/run", "/workspace", restrictedRoot} {
					if restrictedMountPathsOverlap(candidate, root) {
						return nil, invalid
					}
				}
				if candidate == "/tmp" {
					return nil, invalid
				}
			}
			for _, guard := range guards {
				if restrictedMountExposes(object, guard, table) {
					return nil, invalid
				}
			}
			for _, root := range reserved {
				if root.name == "/tmp" {
					if restrictedMountSameObject(object, root) {
						return nil, invalid
					}
					continue
				}
				if restrictedMountExposes(object, root, table) {
					return nil, invalid
				}
			}
			for _, previous := range configured {
				if restrictedMountSameObject(object, previous) {
					return nil, invalid
				}
			}
			if group.writable && (restrictedMountExposes(object, helperDir, table) || restrictedMountSameObject(object, helperObject) ||
				restrictedMountExposes(object, bwrapDir, table) || restrictedMountSameObject(object, bwrapObject)) {
				return nil, invalid
			}
			configured = append(configured, object)
			f.mounts = append(f.mounts, restrictedMount{File: object.file, Target: object.name, Writable: group.writable})
		}
	}
	for _, name := range spec.EffectiveSpec.Filesystem.Hidden {
		// Hidden remains "not separately mounted", not a parent masking feature.
		for _, object := range configured {
			if object.name == filepath.Clean(name) {
				return nil, invalid
			}
		}
		object, err := pin(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, invalid
		}
		for _, guard := range guards {
			if restrictedMountExposes(object, guard, table) {
				return nil, invalid
			}
		}
		for _, previous := range configured {
			if restrictedMountSameObject(object, previous) {
				return nil, invalid
			}
		}
	}
	// The service's source is never rewritten by the owner. Reject links and
	// non-regular staging entries so read-only staging cannot expose other trees.
	staging, err := os.Open("/proc/self/fd/" + strconv.Itoa(int(f.staging.file.Fd())))
	if err != nil {
		return nil, invalid
	}
	entries, err := staging.Readdir(-1)
	staging.Close()
	if err != nil || len(entries) > 256 {
		return nil, invalid
	}
	for _, entry := range entries {
		var st unix.Stat_t
		if unix.Fstatat(int(f.staging.file.Fd()), entry.Name(), &st, unix.AT_SYMLINK_NOFOLLOW) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || st.Uid != uint32(os.Geteuid()) || st.Mode&0077 != 0 {
			return nil, invalid
		}
	}
	f.mounts = append(f.mounts, restrictedMount{File: f.workdir.file, Target: "/workspace", Writable: true}, restrictedMount{File: f.staging.file, Target: restrictedRoot + "/staging"}, restrictedMount{File: helperObject.file, Target: restrictedRoot + "/helper"})
	ok = true
	return f, nil
}

func (f *managedFiles) createRelay() (string, error) {
	fd := int(f.control.file.Fd())
	if err := unix.Mkdirat(fd, "relay", 0700); err != nil {
		return "", err
	}
	// Resolve through the already pinned directory, not the mutable host path.
	name := "/proc/self/fd/" + strconv.Itoa(fd) + "/relay"
	table, err := readRestrictedMountInfo()
	if err != nil {
		unix.Unlinkat(fd, "relay", unix.AT_REMOVEDIR)
		return "", err
	}
	object, err := pinRestrictedMountObject(name, table)
	if err != nil {
		unix.Unlinkat(fd, "relay", unix.AT_REMOVEDIR)
		return "", err
	}
	f.relay, f.relayCreated = object, true
	f.objects = append(f.objects, object)
	f.mounts = append(f.mounts, restrictedMount{File: object.file, Target: restrictedRoot + "/relay"})
	return "/proc/self/fd/" + strconv.Itoa(int(object.file.Fd())) + "/proxy.sock", nil
}

func managedArgs(spec managed.Spec, inodes []string, mounts []restrictedMount) []string {
	args := []string{"--new-session", "--die-with-parent", "--unshare-user", "--disable-userns", "--unshare-pid", "--as-pid-1", "--unshare-ipc", "--unshare-uts", "--hostname", "confine", "--cap-drop", "ALL", "--clearenv"}
	if spec.EffectiveSpec.Network.Mode != "share" {
		args = append(args, "--unshare-net")
	}
	args = append(args, "--tmpfs", "/tmp", "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/run", "--dir", restrictedRoot)
	for i, mount := range mounts {
		flag := "--ro-bind-fd"
		if mount.Writable {
			flag = "--bind-fd"
		}
		args = append(args, flag, strconv.Itoa(9+i), mount.Target)
	}
	args = append(args, "--setenv", "PATH", "/usr/local/bin:/usr/bin:/bin", "--setenv", "LANG", "C.UTF-8", "--chdir", "/workspace", "--remount-ro", "/", "--seccomp", "3", "--", restrictedRoot+"/helper", "managed-init", spec.EffectiveSpec.Network.Mode, "4", "5", "6", restrictedRoot+"/relay/proxy.sock")
	return append(args, inodes...)
}
