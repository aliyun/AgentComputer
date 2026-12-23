//go:build linux

package runner

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/aliyun/AgentComputer/confine/model"
	"github.com/aliyun/AgentComputer/confine/workdir"
)

type restrictedMount struct {
	File     *os.File
	Target   string
	Writable bool
}

type restrictedMountInfo struct {
	id                      int
	device, root, point, fs string
}

type restrictedMountObject struct {
	file         *os.File
	name, path   string
	device, root string
	stat         unix.Stat_t
	fs           unix.Statfs_t
}

func pinRestrictedMounts(req Request, wd *workdir.WorkDir, helper, control string) (mounts []restrictedMount, err error) {
	invalid := errors.New("policy_invalid")
	if wd == nil || req.Isolation.Networks != model.NetworkModeRestricted || req.NetworkPolicy == nil || req.Timeout <= 0 {
		return nil, invalid
	}
	if _, e := req.Isolation.Validate(); e != nil {
		return nil, invalid
	}
	table, e := readRestrictedMountInfo()
	if e != nil {
		return nil, invalid
	}
	var files []*os.File
	defer func() {
		keep := make(map[*os.File]bool)
		if err == nil {
			for _, mount := range mounts {
				keep[mount.File] = true
			}
		}
		for _, file := range files {
			if !keep[file] {
				file.Close()
			}
		}
		if err != nil {
			mounts = nil
		}
	}()
	pin := func(name string) (restrictedMountObject, error) {
		object, e := pinRestrictedMountObject(name, table)
		if e == nil {
			files = append(files, object.file)
		}
		return object, e
	}

	helperObject, e := pin(helper)
	if e != nil || helperObject.stat.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, invalid
	}
	controlObject, e := pin(control)
	if e != nil || controlObject.stat.Mode&unix.S_IFMT != unix.S_IFDIR {
		return nil, invalid
	}
	helperDir, e := pin(filepath.Dir(helperObject.path))
	if e != nil || helperDir.stat.Mode&unix.S_IFMT != unix.S_IFDIR {
		return nil, invalid
	}
	var reserved []restrictedMountObject
	for _, name := range []string{"/proc", "/dev", "/run", restrictedRoot, "/workspace", "/tmp"} {
		object, e := pin(name)
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			return nil, invalid
		}
		reserved = append(reserved, object)
	}

	add := func(object restrictedMountObject, target string, writable, internal bool) error {
		target = filepath.Clean(target)
		if !filepath.IsAbs(target) || restrictedMountHasUnsafeFS(object, table) {
			return invalid
		}
		for i, candidate := range []string{object.name, object.path, target} {
			if internal && i == 2 {
				continue
			}
			for _, root := range []string{"/proc", "/dev", "/run", restrictedRoot, "/workspace"} {
				if restrictedMountPathsOverlap(candidate, root) {
					return invalid
				}
			}
			if candidate == "/tmp" {
				return invalid
			}
		}
		for _, root := range reserved {
			if root.name == "/tmp" {
				if restrictedMountSameObject(object, root) {
					return invalid
				}
				continue
			}
			if restrictedMountExposes(object, root, table) {
				return invalid
			}
		}
		if writable {
			for _, root := range []restrictedMountObject{helperDir, controlObject} {
				if restrictedMountExposes(object, root, table) || restrictedMountPathsOverlap(target, root.name) || restrictedMountPathsOverlap(target, root.path) {
					return invalid
				}
			}
			if restrictedMountSameObject(object, helperObject) {
				return invalid
			}
		}
		mounts = append(mounts, restrictedMount{File: object.file, Target: target, Writable: writable})
		return nil
	}
	for _, group := range []struct {
		names    []string
		writable bool
	}{{req.Isolation.ReadonlyPaths, false}, {req.Isolation.WritablePaths, true}} {
		for _, name := range group.names {
			object, e := pin(name)
			if e != nil || add(object, name, group.writable, false) != nil {
				return nil, invalid
			}
		}
	}
	bind := wd.BindArgs()
	if len(bind) != 3 || bind[0] != "--bind" {
		return nil, invalid
	}
	wdObject, e := pin(bind[1])
	auto := wd.IsTemporary() && req.WorkingDirectory == "" && bind[2] == workdir.IsolationWorkspacePath
	if e != nil || wdObject.stat.Mode&unix.S_IFMT != unix.S_IFDIR || add(wdObject, bind[2], true, auto) != nil {
		return nil, invalid
	}
	if add(helperObject, restrictedRoot+"/helper", false, true) != nil || add(controlObject, restrictedRoot+"/control", false, true) != nil {
		return nil, invalid
	}
	return mounts, nil
}

func pinRestrictedMountObject(name string, table []restrictedMountInfo) (object restrictedMountObject, err error) {
	if !filepath.IsAbs(name) {
		return object, errors.New("mount source is not absolute")
	}
	// Cleaning first changes kernel traversal of symlink/.. into a different source.
	resolved, err := filepath.EvalSymlinks(name)
	if err != nil {
		return object, err
	}
	fd, err := openRestrictedMountPath(resolved)
	if err != nil {
		return object, err
	}
	object.file = os.NewFile(uintptr(fd), resolved)
	defer func() {
		if err != nil {
			object.file.Close()
		}
	}()
	if err = unix.Fstat(fd, &object.stat); err != nil {
		return object, err
	}
	if mode := object.stat.Mode & unix.S_IFMT; mode != unix.S_IFREG && mode != unix.S_IFDIR {
		return object, errors.New("unsupported mount source type")
	}
	if err = unix.Fstatfs(fd, &object.fs); err != nil {
		return object, err
	}
	object.name = filepath.Clean(name)
	object.path, err = os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd))
	if err != nil {
		return object, err
	}
	if !filepath.IsAbs(object.path) || strings.HasSuffix(object.path, " (deleted)") {
		return object, errors.New("mount source disappeared")
	}
	info, err := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", fd))
	if err != nil {
		return object, err
	}
	id := 0
	for _, line := range strings.Split(string(info), "\n") {
		if strings.HasPrefix(line, "mnt_id:") {
			id, err = strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "mnt_id:")))
			if err != nil {
				return object, err
			}
		}
	}
	object.device = fmt.Sprintf("%d:%d", unix.Major(uint64(object.stat.Dev)), unix.Minor(uint64(object.stat.Dev)))
	for _, mount := range table {
		if mount.id == id && mount.device == object.device && pathWithin(object.path, mount.point) {
			rel, e := filepath.Rel(mount.point, object.path)
			if e != nil {
				return object, e
			}
			object.root = filepath.Join(mount.root, rel)
			return object, nil
		}
	}
	return object, errors.New("mount source is absent from mountinfo")
}

func openRestrictedMountPath(resolved string) (int, error) {
	fd, err := unix.Open("/", unix.O_PATH|unix.O_CLOEXEC|unix.O_DIRECTORY, 0)
	if err != nil || resolved == "/" {
		return fd, err
	}
	parts := strings.Split(strings.TrimPrefix(resolved, "/"), "/")
	for i, part := range parts {
		flags := unix.O_PATH | unix.O_CLOEXEC | unix.O_NOFOLLOW
		if i < len(parts)-1 {
			flags |= unix.O_DIRECTORY
		}
		// Each parent stays pinned, so a concurrent symlink replacement cannot redirect the walk.
		next, e := unix.Openat(fd, part, flags, 0)
		unix.Close(fd)
		if e != nil {
			return -1, e
		}
		fd = next
	}
	return fd, nil
}

func readRestrictedMountInfo() ([]restrictedMountInfo, error) {
	file, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(file.Fd()), &fs); err != nil {
		return nil, err
	}
	if fs.Type != unix.PROC_SUPER_MAGIC {
		return nil, errors.New("mountinfo is not procfs")
	}
	return parseRestrictedMountInfo(file)
}

func parseRestrictedMountInfo(reader io.Reader) ([]restrictedMountInfo, error) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	unescape := strings.NewReplacer("\\040", " ", "\\011", "\t", "\\012", "\n", "\\134", "\\")
	var table []restrictedMountInfo
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		separator := 6
		for separator < len(fields) && fields[separator] != "-" {
			separator++
		}
		if separator+3 >= len(fields) {
			return nil, errors.New("invalid mountinfo")
		}
		id, err := strconv.Atoi(fields[0])
		if err != nil {
			return nil, err
		}
		root, point := unescape.Replace(fields[3]), unescape.Replace(fields[4])
		fs := fields[separator+1]
		// nsfs roots identify namespace handles, not filesystem paths.
		if !filepath.IsAbs(point) || (!filepath.IsAbs(root) && fs != "nsfs") {
			return nil, errors.New("invalid mountinfo path")
		}
		table = append(table, restrictedMountInfo{id: id, device: fields[2], root: root, point: point, fs: fs})
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(table) == 0 {
		return nil, errors.New("empty mountinfo")
	}
	return table, nil
}

func restrictedMountPathsOverlap(a, b string) bool {
	return pathWithin(a, b) || pathWithin(b, a)
}

func restrictedMountSameObject(a, b restrictedMountObject) bool {
	return a.stat.Dev == b.stat.Dev && a.stat.Ino == b.stat.Ino
}

func restrictedMountViews(object restrictedMountObject, table []restrictedMountInfo) []string {
	var views []string
	for _, mount := range table {
		if !filepath.IsAbs(mount.root) || mount.device != object.device || !restrictedMountPathsOverlap(object.root, mount.root) {
			continue
		}
		view := mount.point
		if pathWithin(object.root, mount.root) {
			rel, _ := filepath.Rel(mount.root, object.root)
			view = filepath.Join(view, rel)
		}
		views = append(views, view)
	}
	return views
}

func restrictedMountContainsPoint(object restrictedMountObject, point string, table []restrictedMountInfo) bool {
	if object.stat.Mode&unix.S_IFMT != unix.S_IFDIR {
		return false
	}
	for _, view := range restrictedMountViews(object, table) {
		if pathWithin(point, view) {
			return true
		}
	}
	return false
}

func restrictedMountExposes(a, b restrictedMountObject, table []restrictedMountInfo) bool {
	if restrictedMountSameObject(a, b) || (a.device == b.device && restrictedMountPathsOverlap(a.root, b.root)) {
		return true
	}
	// A protected tree may enter an otherwise unrelated source through a nested bind mount.
	for _, view := range restrictedMountViews(b, table) {
		if restrictedMountContainsPoint(a, view, table) {
			return true
		}
	}
	return false
}

func restrictedMountHasUnsafeFS(object restrictedMountObject, table []restrictedMountInfo) bool {
	switch object.fs.Type {
	case unix.PROC_SUPER_MAGIC, unix.SYSFS_MAGIC, unix.DEVPTS_SUPER_MAGIC, unix.NSFS_MAGIC, 0x1373:
		return true
	}
	for _, mount := range table {
		switch mount.fs {
		case "proc", "sysfs", "devfs", "devtmpfs", "devpts", "nsfs":
		default:
			continue
		}
		// devtmpfs shares tmpfs magic; its superblock identity also identifies bind aliases.
		if mount.device == object.device || restrictedMountContainsPoint(object, mount.point, table) {
			return true
		}
	}
	return false
}
