//go:build linux

package runner

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/aliyun/AgentComputer/confine/model"
	"github.com/aliyun/AgentComputer/confine/network/policy"
	"github.com/aliyun/AgentComputer/confine/workdir"
)

func restrictedMountFixture(t *testing.T) (Request, *workdir.WorkDir, string, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"ro", "rw", "work", "install", "install/sub", "control", "control/sub", "rw/child"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	helper := filepath.Join(root, "install/helper")
	if err := os.WriteFile(helper, []byte("helper"), 0600); err != nil {
		t.Fatal(err)
	}
	p, err := policy.Parse([]byte(`{"version":1}`))
	if err != nil {
		t.Fatal(err)
	}
	req := Request{
		Isolation:        model.IsolationConfig{Networks: model.NetworkModeRestricted, ReadonlyPaths: []string{root + "/ro"}, WritablePaths: []string{root + "/rw"}},
		WorkingDirectory: root + "/work",
		NetworkPolicy:    p,
		Timeout:          10,
	}
	return req, workdir.Describe("mounts", req.WorkingDirectory), helper, root + "/control"
}

func closeRestrictedTestMounts(mounts []restrictedMount) {
	for _, mount := range mounts {
		mount.File.Close()
	}
}

func requireRestrictedMountRejected(t *testing.T, req Request, wd *workdir.WorkDir, helper, control string) {
	t.Helper()
	mounts, err := pinRestrictedMounts(req, wd, helper, control)
	defer closeRestrictedTestMounts(mounts)
	if err == nil || len(mounts) != 0 {
		t.Fatalf("accepted unsafe mounts: error=%v, mounts=%d", err, len(mounts))
	}
}

func TestRestrictedMountInfoNamespaceHandles(t *testing.T) {
	text := "64 1 259:3 / / rw - ext4 /dev/test rw\n" +
		"43 64 0:24 / /run rw - tmpfs tmpfs rw\n" +
		"283 43 0:4 net:[4026532265] /run/netns/test rw - nsfs nsfs rw\n"
	table, err := parseRestrictedMountInfo(strings.NewReader(text))
	if err != nil || len(table) != 3 || table[2].root != "net:[4026532265]" || table[2].fs != "nsfs" {
		t.Fatalf("valid namespace handle rejected: %v, %v", table, err)
	}
	object := restrictedMountObject{device: "0:4", root: "net:[4026532265]"}
	object.fs.Type = unix.NSFS_MAGIC
	if !restrictedMountHasUnsafeFS(object, table) || len(restrictedMountViews(object, table)) != 0 {
		t.Fatal("namespace handle treated as a shareable filesystem tree")
	}
	parent := restrictedMountObject{device: "0:24", root: "/netns"}
	parent.stat.Mode = unix.S_IFDIR
	parent.fs.Type = unix.TMPFS_MAGIC
	if !restrictedMountHasUnsafeFS(parent, table) {
		t.Fatal("nested namespace handle exposed through its parent directory")
	}
	for _, invalid := range []string{
		strings.Replace(text, "- nsfs nsfs", "- ext4 nsfs", 1),
		strings.Replace(text, "/run/netns/test", "relative", 1),
	} {
		if _, err := parseRestrictedMountInfo(strings.NewReader(invalid)); err == nil {
			t.Fatal("invalid filesystem path accepted")
		}
	}
}

func TestPinnedRestrictedMountOrderAndFlags(t *testing.T) {
	req, wd, helper, control := restrictedMountFixture(t)
	req.Isolation.ReadonlyPaths[0] += "/."
	req.Isolation.ReadonlyPaths = append(req.Isolation.ReadonlyPaths, helper)
	mounts, err := pinRestrictedMounts(req, wd, helper, control)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRestrictedTestMounts(mounts)
	targets := []string{filepath.Clean(req.Isolation.ReadonlyPaths[0]), helper, req.Isolation.WritablePaths[0], wd.BindArgs()[2], "/.confine/helper", "/.confine/control"}
	if len(mounts) != len(targets) {
		t.Fatalf("mount count: got %d, want %d", len(mounts), len(targets))
	}
	for i, mount := range mounts {
		if mount.Target != targets[i] || mount.Writable != (i == 2 || i == 3) {
			t.Errorf("mount %d: target=%q writable=%v", i, mount.Target, mount.Writable)
		}
		flags, err := unix.FcntlInt(mount.File.Fd(), unix.F_GETFL, 0)
		if err != nil || flags&unix.O_PATH == 0 {
			t.Errorf("mount %d does not have O_PATH: %x, %v", i, flags, err)
		}
		flags, err = unix.FcntlInt(mount.File.Fd(), unix.F_GETFD, 0)
		if err != nil || flags&unix.FD_CLOEXEC == 0 {
			t.Errorf("mount %d does not have CLOEXEC: %x, %v", i, flags, err)
		}
	}
}

func TestPinnedRestrictedMountResolvesBeforeCleaning(t *testing.T) {
	req, wd, helper, control := restrictedMountFixture(t)
	ro, rw := req.Isolation.ReadonlyPaths[0], req.Isolation.WritablePaths[0]
	if err := os.Symlink(rw+"/child", ro+"/link"); err != nil {
		t.Fatal(err)
	}
	req.Isolation.ReadonlyPaths = []string{ro + "/link/.."}
	req.Isolation.WritablePaths = nil
	mounts, err := pinRestrictedMounts(req, wd, helper, control)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRestrictedTestMounts(mounts)
	got, err := mounts[0].File.Stat()
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.Stat(rw)
	if err != nil {
		t.Fatal(err)
	}
	if mounts[0].Target != ro || !os.SameFile(got, want) {
		t.Fatal("symlink/.. selected the cleaned source instead of the kernel-resolved source")
	}
	if err := os.Remove(ro + "/link"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/proc/self", ro+"/link"); err != nil {
		t.Fatal(err)
	}
	requireRestrictedMountRejected(t, req, wd, helper, control)
}

func TestPinnedRestrictedMountPreservesBinTarget(t *testing.T) {
	if info, err := os.Stat("/bin"); err != nil || !info.IsDir() {
		t.Skip("/bin is unavailable")
	}
	req, wd, helper, control := restrictedMountFixture(t)
	req.Isolation.ReadonlyPaths = []string{"/bin"}
	mounts, err := pinRestrictedMounts(req, wd, helper, control)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRestrictedTestMounts(mounts)
	if mounts[0].Target != "/bin" {
		t.Fatal("resolved source replaced the user target")
	}
	got, err := mounts[0].File.Stat()
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.Stat("/bin")
	if err != nil || !os.SameFile(got, want) {
		t.Fatalf("wrong /bin source: %v", err)
	}
}

func TestPinnedRestrictedMountSurvivesReplacement(t *testing.T) {
	req, wd, helper, control := restrictedMountFixture(t)
	mounts, err := pinRestrictedMounts(req, wd, helper, control)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRestrictedTestMounts(mounts)
	before, err := mounts[0].File.Stat()
	if err != nil {
		t.Fatal(err)
	}
	name := req.Isolation.ReadonlyPaths[0]
	if err := os.Rename(name, name+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/proc", name); err != nil {
		t.Fatal(err)
	}
	after, err := mounts[0].File.Stat()
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("pinned object changed: %v", err)
	}
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(mounts[0].File.Fd()), &fs); err != nil || fs.Type == unix.PROC_SUPER_MAGIC {
		t.Fatalf("pinned source was redirected to procfs: %v", err)
	}
	_, err = openRestrictedMountPath(name + "/child")
	if err == nil {
		t.Fatal("no-follow walk followed a replaced parent")
	}
	requireRestrictedMountRejected(t, req, wd, helper, control)
}

func TestPinnedRestrictedMountReservedPaths(t *testing.T) {
	for _, name := range []string{"/", "/proc", "/proc/self/fd", "/dev", "/dev/null", "/run", "/run/sub", "/.confine", "/.confine/helper", "/workspace", "/workspace/sub", "/tmp", "/sys"} {
		t.Run(name, func(t *testing.T) {
			req, wd, helper, control := restrictedMountFixture(t)
			req.Isolation.ReadonlyPaths = []string{name}
			requireRestrictedMountRejected(t, req, wd, helper, control)
		})
	}
	req, wd, helper, control := restrictedMountFixture(t)
	ro := req.Isolation.ReadonlyPaths[0]
	for _, source := range []string{"/proc", "/sys", "/dev", "/run", "/tmp"} {
		alias := ro + "/alias"
		if err := os.Symlink(source, alias); err != nil {
			t.Fatal(err)
		}
		req.Isolation.ReadonlyPaths = []string{alias}
		requireRestrictedMountRejected(t, req, wd, helper, control)
		if err := os.Remove(alias); err != nil {
			t.Fatal(err)
		}
	}
	// The source is harmless, but its untrusted target still lies under the isolated environment's procfs.
	req.Isolation.ReadonlyPaths = []string{"/proc/self/root" + ro}
	requireRestrictedMountRejected(t, req, wd, helper, control)
}

func TestPinnedRestrictedMountProtectsPrivateDirectories(t *testing.T) {
	for _, which := range []string{"helper", "helper-child", "helper-alias", "helper-hardlink", "control", "control-child", "control-alias", "parent", "workdir"} {
		t.Run(which, func(t *testing.T) {
			req, wd, helper, control := restrictedMountFixture(t)
			name := filepath.Dir(helper)
			switch which {
			case "helper-child":
				name += "/sub"
			case "helper-alias", "control-alias":
				source := name
				if which == "control-alias" {
					source = control
				}
				name = req.Isolation.WritablePaths[0] + "/alias"
				if err := os.Symlink(source, name); err != nil {
					t.Fatal(err)
				}
			case "helper-hardlink":
				name = req.Isolation.WritablePaths[0] + "/helper-link"
				if err := os.Link(helper, name); err != nil {
					t.Fatal(err)
				}
			case "control":
				name = control
			case "control-child":
				name = control + "/sub"
			case "parent":
				name = filepath.Dir(control)
			case "workdir":
				req.WorkingDirectory = control
				wd = workdir.Describe("mounts", control)
			}
			if which != "workdir" {
				req.Isolation.WritablePaths = []string{name}
			}
			requireRestrictedMountRejected(t, req, wd, helper, control)
		})
	}
}

func TestPinnedRestrictedMountAutoWorkdir(t *testing.T) {
	req, _, helper, control := restrictedMountFixture(t)
	req.WorkingDirectory = ""
	wd, err := workdir.Prepare("pinned-mount-test", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { wd.Cleanup() })
	mounts, e := pinRestrictedMounts(req, wd, helper, control)
	if e != nil {
		t.Fatal(e)
	}
	defer closeRestrictedTestMounts(mounts)
	if mounts[2].Target != "/workspace" || !mounts[2].Writable {
		t.Fatal("auto workdir did not retain its reserved mapping")
	}
}

func TestPinnedRestrictedMountClosesFDsOnFailure(t *testing.T) {
	req, wd, helper, control := restrictedMountFixture(t)
	before, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 12; i++ {
		req.WorkingDirectory = control
		wd = workdir.Describe("mounts", control)
		requireRestrictedMountRejected(t, req, wd, helper, control)
	}
	after, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("failed pinning leaked descriptors: before=%d after=%d", len(before), len(after))
	}
}

func TestPinnedRestrictedMountBindAliases(t *testing.T) {
	const childEnv = "CONFINE_RESTRICTED_MOUNT_TEST_CHILD"
	if os.Getenv(childEnv) != "1" {
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		command := exec.Command(executable, "-test.run=^TestPinnedRestrictedMountBindAliases$", "-test.v")
		command.Env = append(os.Environ(), childEnv+"=1")
		command.SysProcAttr = &syscall.SysProcAttr{
			Cloneflags:                 unix.CLONE_NEWUSER | unix.CLONE_NEWNS,
			UidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
			GidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
			GidMappingsEnableSetgroups: false,
		}
		output, err := command.CombinedOutput()
		if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) {
			t.Skipf("real bind mounts require available user/mount namespaces: %v", err)
		}
		if err != nil {
			t.Fatalf("bind mount subprocess failed: %v\n%s", err, output)
		}
		if strings.Contains(string(output), "--- SKIP:") {
			t.Skipf("real bind mount coverage unavailable:\n%s", output)
		}
		t.Log(string(output))
		return
	}
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		t.Skipf("cannot make the test mount namespace private: %v", err)
	}
	for _, which := range []string{"proc", "sysfs", "devfs", "helper", "control", "run"} {
		t.Run(which, func(t *testing.T) {
			req, wd, helper, control := restrictedMountFixture(t)
			parent := req.Isolation.ReadonlyPaths[0]
			alias := parent + "/nested alias"
			if err := os.Mkdir(alias, 0700); err != nil {
				t.Fatal(err)
			}
			source := map[string]string{"proc": "/proc", "sysfs": "/sys", "devfs": "/dev", "helper": filepath.Dir(helper), "control": control, "run": "/run"}[which]
			if _, err := os.Stat(source); errors.Is(err, os.ErrNotExist) {
				t.Skipf("real mount source %s is unavailable", source)
			}
			if err := unix.Mount(source, alias, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
				if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) || errors.Is(err, unix.ENOSYS) {
					t.Skipf("real bind mount of %s is not permitted: %v", source, err)
				}
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := unix.Unmount(alias, unix.MNT_DETACH); err != nil {
					t.Errorf("unmount %s: %v", alias, err)
				}
			})
			req.Isolation.ReadonlyPaths = nil
			req.Isolation.WritablePaths = nil
			for _, name := range []string{alias, parent} {
				if which == "helper" || which == "control" {
					req.Isolation.WritablePaths = []string{name}
				} else {
					req.Isolation.ReadonlyPaths = []string{name}
				}
				t.Run(fmt.Sprintf("source=%s", name), func(t *testing.T) {
					requireRestrictedMountRejected(t, req, wd, helper, control)
				})
			}
		})
	}
}
