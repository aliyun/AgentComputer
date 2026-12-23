//go:build linux

package reclaim_test

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"debug/elf"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"agentcomputer/internal/docker/reclaim"
	"golang.org/x/sys/unix"
)

const (
	dockerTestOwnerPrefix = "ac-reclaim-testowner-"
	dockerTestEvidence    = "AC_RECLAIM_TEST_EVIDENCE "
	dockerTestFIFO        = "/var/tmp/reclaim-resume"
	dockerTestFile        = "/var/tmp/reclaim-cache.bin"
	dockerTestMiB         = uint64(1 << 20)
)

func init() {
	if len(os.Args) > 1 && os.Args[1] == reclaim.Argument {
		// Unit-test mock invocations remain with the package's TestMain.
		self, _ := os.Executable()
		if strings.HasPrefix(self, "/opt/agentcomputer-reclaim-test-") ||
			(len(os.Args) > 4 && strings.HasPrefix(os.Args[4], dockerTestOwnerPrefix)) {
			os.Exit(reclaim.Main(os.Args[2:]))
		}
	}
	if os.Getenv("AC_RECLAIM_TEST_SIGNAL") == "1" {
		os.Exit(dockerWorkloadSignal())
	}
	if os.Getenv("AC_RECLAIM_TEST_WORKLOAD") == "1" {
		os.Exit(dockerWorkload())
	}
}

// Mmap prevents runtime scavenging from being mistaken for cgroup reclaim.
func dockerWorkload() int {
	fail := func(err error) int {
		fmt.Fprintln(os.Stderr, "workload:", err)
		return 1
	}
	anon, err := unix.Mmap(-1, 0, 64<<20, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	if err != nil {
		return fail(err)
	}
	defer unix.Munmap(anon)
	for i := range anon {
		anon[i] = byte(i*31 + 90)
	}
	anonHash := sha256.Sum256(anon)
	fileBytes := int64(64 << 20)
	if os.Getenv("AC_RECLAIM_TEST_ANON_ONLY") == "1" {
		fileBytes = 0
	}
	chunk := bytes.Repeat([]byte{'C'}, 1<<20)
	expectedFile := sha256.New()
	if fileBytes != 0 {
		f, err := os.OpenFile(dockerTestFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return fail(err)
		}
		for n := int64(0); n < fileBytes; n += int64(len(chunk)) {
			if _, err = f.Write(chunk); err != nil {
				f.Close()
				return fail(err)
			}
			expectedFile.Write(chunk)
		}
		err = f.Sync()
		closeErr := f.Close()
		if err != nil {
			return fail(err)
		}
		if closeErr != nil {
			return fail(closeErr)
		}
	}
	if err = unix.Mkfifo(dockerTestFIFO, 0600); err != nil {
		return fail(err)
	}
	fd, err := unix.Open(dockerTestFIFO, unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return fail(err)
	}
	fifo := os.NewFile(uintptr(fd), dockerTestFIFO)
	defer fifo.Close()
	enc := json.NewEncoder(os.Stdout)
	if err = enc.Encode(map[string]any{"event": "ready", "anon_bytes": len(anon), "file_bytes": fileBytes}); err != nil {
		return fail(err)
	}
	for cycle := 1; ; cycle++ {
		var signal [1]byte
		if _, err = io.ReadFull(fifo, signal[:]); err != nil {
			return fail(err)
		}
		fileOK := true
		if fileBytes != 0 {
			f, err := os.Open(dockerTestFile)
			if err != nil {
				return fail(err)
			}
			h := sha256.New()
			n, readErr := io.CopyBuffer(h, f, chunk)
			st, statErr := f.Stat()
			f.Close()
			fileOK = readErr == nil && statErr == nil && n == fileBytes && st.Size() == fileBytes && bytes.Equal(h.Sum(nil), expectedFile.Sum(nil))
		}
		anonOK := sha256.Sum256(anon) == anonHash
		if err = enc.Encode(map[string]any{"event": "verified", "cycle": cycle, "anon_ok": anonOK,
			"file_ok": fileOK, "verified": anonOK && fileOK, "anon_sha256": hex.EncodeToString(anonHash[:])}); err != nil {
			return fail(err)
		}
		if !anonOK || !fileOK {
			return 1
		}
	}
}

func dockerWorkloadSignal() int {
	deadline := time.Now().Add(3 * time.Second)
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		fd, err := unix.Open(dockerTestFIFO, unix.O_WRONLY|unix.O_NONBLOCK|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if err == nil {
			var st unix.Stat_t
			err = unix.Fstat(fd, &st)
			if err == nil && st.Mode&unix.S_IFMT != unix.S_IFIFO {
				err = unix.EINVAL
			}
			if err == nil {
				var n int
				n, err = unix.Write(fd, []byte{'R'})
				if err == nil && n != 1 {
					err = io.ErrShortWrite
				}
			}
			unix.Close(fd)
			if err == nil {
				return 0
			}
		}
		if !errors.Is(err, unix.ENXIO) && !errors.Is(err, unix.ENOENT) || time.Now().After(deadline) {
			fmt.Fprintln(os.Stderr, "resume signal failed:", err)
			return 1
		}
		<-tick.C
	}
}

func dockerEvidence(event string, values map[string]any) {
	values["event"] = event
	b, err := json.Marshal(values)
	if err == nil {
		fmt.Println(dockerTestEvidence + string(b))
	}
}

type dockerIntegration struct {
	host, runID, owner, imageID, tarPath string
	leftovers                            []map[string]any
	blocked                              bool
	hostSwap                             bool
	cases                                []string
}

type dockerInspection struct {
	ID     string `json:"Id"`
	Image  string
	Config struct {
		Labels map[string]string
	}
	State struct {
		Pid       int
		Running   bool
		Paused    bool
		OOMKilled bool
		Dead      bool
	}
}

type dockerSnapshot struct {
	PID            int               `json:"pid"`
	Version        int               `json:"cgroup_version"`
	MemoryPath     string            `json:"memory_path"`
	FreezerPath    string            `json:"freezer_path"`
	Device         uint64            `json:"device"`
	Inode          uint64            `json:"inode"`
	UsageBytes     uint64            `json:"usage_bytes"`
	AnonBytes      uint64            `json:"anon_bytes"`
	FileBytes      uint64            `json:"file_bytes"`
	SwapKnown      bool              `json:"swap_known"`
	SwapBytes      uint64            `json:"swap_bytes"`
	Native         bool              `json:"native_available"`
	Frozen         bool              `json:"frozen"`
	Policy         map[string]string `json:"policy"`
	Events         map[string]uint64 `json:"memory_events"`
	Membership     string            `json:"pid_membership"`
	RelevantMounts []string          `json:"mounts"`
}

type dockerFixture struct {
	suite         *dockerIntegration
	id, name      string
	original      dockerSnapshot
	exitConfirmed bool
	cycle         int
}

func (s *dockerIntegration) command(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", append([]string{"--host", s.host}, args...)...)
	// Never dump docker info, environment, or unrelated container metadata.
	var stdout, stderr dockerLimitedBuffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		return stdout.String(), fmt.Errorf("docker %s: %w: %s", args[0], err, stderr.String())
	}
	if stdout.overflow || stderr.overflow {
		return "", fmt.Errorf("docker %s output exceeded test bound", args[0])
	}
	return strings.TrimSpace(stdout.String()), nil
}

type dockerLimitedBuffer struct {
	bytes.Buffer
	overflow bool
}

func (b *dockerLimitedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	remaining := (256 << 10) - b.Len()
	if len(p) > remaining {
		p, b.overflow = p[:remaining], true
	}
	b.Buffer.Write(p)
	return n, nil
}

func (s *dockerIntegration) must(t *testing.T, args ...string) string {
	t.Helper()
	out, err := s.command(args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (s *dockerIntegration) inspect(id string) (dockerInspection, error) {
	out, err := s.command("inspect", "--type", "container", id)
	if err != nil {
		return dockerInspection{}, err
	}
	var values []dockerInspection
	if err = json.Unmarshal([]byte(out), &values); err != nil || len(values) != 1 {
		return dockerInspection{}, errors.New("invalid targeted docker inspect")
	}
	return values[0], nil
}

func (s *dockerIntegration) owned(d dockerInspection) bool {
	return d.Config.Labels["managed-by"] == "agentcomputer" &&
		d.Config.Labels["agentcomputer.owner"] == s.owner &&
		d.Config.Labels["agentcomputer.strategy"] == "persistent" &&
		d.Config.Labels["agentcomputer.reclaim-test"] == s.runID
}

func dockerTestTrustedBinary() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(self, "/opt/agentcomputer-reclaim-test-") || filepath.Base(self) != "probe" {
		return "", errors.New("install the static binary as /opt/agentcomputer-reclaim-test-<unique>/probe")
	}
	for p := self; ; p = filepath.Dir(p) {
		st, err := os.Lstat(p)
		if err != nil {
			return "", err
		}
		stat, ok := st.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != 0 || st.Mode()&os.ModeSymlink != 0 ||
			(st.Mode().Perm()&0022 != 0 && !(st.IsDir() && st.Mode()&os.ModeSticky != 0)) {
			return "", fmt.Errorf("untrusted executable ancestor: %s", p)
		}
		if p == self && (!st.Mode().IsRegular() || st.Mode().Perm()&0111 == 0) {
			return "", errors.New("probe is not a regular executable")
		}
		if p == "/" {
			break
		}
	}
	f, err := elf.Open(self)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if f.Machine != elf.EM_X86_64 {
		return "", errors.New("probe must be Linux amd64")
	}
	for _, p := range f.Progs {
		if p.Type == elf.PT_INTERP {
			return "", errors.New("probe must be static (CGO_ENABLED=0)")
		}
	}
	return self, nil
}

func (s *dockerIntegration) importImage(t *testing.T, self string) {
	t.Helper()
	f, err := os.CreateTemp("/var/tmp", s.runID+"-*.tar")
	if err != nil {
		t.Fatal(err)
	}
	s.tarPath = f.Name()
	tw := tar.NewWriter(f)
	for _, entry := range []struct {
		name string
		mode int64
	}{{"var/", 0755}, {"var/tmp/", 01777}} {
		if err = tw.WriteHeader(&tar.Header{Name: entry.name, Mode: entry.mode, Typeflag: tar.TypeDir}); err != nil {
			f.Close()
			t.Fatal(err)
		}
	}
	probe, err := os.Open(self)
	if err != nil {
		f.Close()
		t.Fatal(err)
	}
	st, err := probe.Stat()
	if err == nil {
		err = tw.WriteHeader(&tar.Header{Name: "probe", Mode: 0755, Size: st.Size(), Typeflag: tar.TypeReg})
	}
	if err == nil {
		_, err = io.Copy(tw, probe)
	}
	probe.Close()
	closeTarErr := tw.Close()
	closeFileErr := f.Close()
	if err != nil || closeTarErr != nil || closeFileErr != nil {
		t.Fatalf("rootfs tar: %v / %v / %v", err, closeTarErr, closeFileErr)
	}
	imageID := s.must(t, "import", "--change", "LABEL agentcomputer.reclaim-test="+s.runID, s.tarPath, s.runID+":probe")
	if !strings.HasPrefix(imageID, "sha256:") || len(imageID) != 71 {
		t.Fatal("import did not return an exact image ID")
	}
	if digest, err := hex.DecodeString(strings.TrimPrefix(imageID, "sha256:")); err != nil || len(digest) != 32 {
		t.Fatal("import returned a malformed image digest")
	}
	s.imageID = imageID
	if err := s.checkImage(); err != nil {
		t.Fatal(err)
	}
	dockerEvidence("image", map[string]any{"run_id": s.runID, "image_id": s.imageID, "tar": s.tarPath})
}

func (s *dockerIntegration) checkImage() error {
	out, err := s.command("image", "inspect", "--format", "{{json .}}", s.imageID)
	if err != nil {
		return err
	}
	var image struct {
		ID     string `json:"Id"`
		Config struct{ Labels map[string]string }
	}
	if json.Unmarshal([]byte(out), &image) != nil || image.ID != s.imageID || image.Config.Labels["agentcomputer.reclaim-test"] != s.runID {
		return errors.New("exact imported image ownership was not confirmed")
	}
	return nil
}

func (s *dockerIntegration) fixture(t *testing.T, anonOnly, allowSwap bool) *dockerFixture {
	t.Helper()
	name := s.runID + "-" + strconv.Itoa(len(s.cases))
	f := &dockerFixture{suite: s, name: name, id: name, exitConfirmed: true}
	t.Cleanup(func() { f.cleanup(t) })
	swapLimit := "256m"
	if allowSwap {
		swapLimit = "384m"
	}
	args := []string{"create", "--name", name, "--label", "managed-by=agentcomputer", "--label", "agentcomputer.owner=" + s.owner,
		"--label", "agentcomputer.strategy=persistent", "--label", "agentcomputer.reclaim-test=" + s.runID,
		"--memory", "256m", "--memory-swap", swapLimit, "--network", "none", "--cpu-period", "100000", "--cpu-quota", "50000",
		"--pids-limit", "64", "--log-driver", "json-file", "--log-opt", "max-size=1m", "--log-opt", "max-file=1",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--env", "AC_RECLAIM_TEST_WORKLOAD=1", "--env", "GOMAXPROCS=2"}
	if !allowSwap {
		args = append(args, "--memory-swappiness", "0")
	} else {
		args = append(args, "--memory-swappiness", "60")
	}
	if anonOnly {
		args = append(args, "--env", "AC_RECLAIM_TEST_ANON_ONLY=1")
	}
	args = append(args, s.imageID, "/probe")
	f.id = s.must(t, args...)
	s.must(t, "start", f.id)
	ready := f.waitLog(t, "ready", 0)
	if ready["anon_bytes"] != float64(64<<20) || (!anonOnly && ready["file_bytes"] != float64(64<<20)) {
		t.Fatal("unexpected workload size")
	}
	f.original = f.snapshot(t)
	if !allowSwap {
		if value, ok := f.original.Policy["memory.swap.max"]; ok && value != "0" {
			t.Fatal("Docker did not enforce zero swap")
		}
		if value, ok := f.original.Policy["memory.memsw.limit_in_bytes"]; ok && value != f.original.Policy["memory.limit_in_bytes"] {
			t.Fatal("Docker did not enforce equal memory/memsw limits")
		}
		if f.original.Version == 1 && f.original.Policy["memory.swappiness"] != "0" {
			t.Fatal("Docker did not disable anonymous reclaim using v1 swappiness")
		}
		if s.hostSwap && f.original.Version == 2 && f.original.Policy["memory.swap.max"] == "" {
			t.Skip("host has swap but kernel cannot enforce a per-container no-swap policy")
		}
	}
	dockerEvidence("container", map[string]any{"case": t.Name(), "container_id": f.id, "owner": s.owner,
		"memory_swap": swapLimit, "ready": ready, "original": f.original})
	return f
}

func (f *dockerFixture) waitLog(t *testing.T, event string, cycle int) map[string]any {
	t.Helper()
	deadline := time.Now().Add(12 * time.Second)
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		out := f.suite.must(t, "logs", "--tail", "20", f.id)
		for _, line := range strings.Split(out, "\n") {
			var record map[string]any
			if json.Unmarshal([]byte(line), &record) == nil && record["event"] == event &&
				(cycle == 0 || record["cycle"] == float64(cycle)) {
				return record
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("bounded workload %s log wait expired", event)
		}
		<-tick.C
	}
}

// Independent discovery prevents the implementation from validating itself.
func dockerDiscover(pid int) (dockerSnapshot, error) {
	s := dockerSnapshot{PID: pid, Policy: map[string]string{}, Events: map[string]uint64{}}
	membership, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return s, err
	}
	s.Membership = string(membership)
	mountinfo, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return s, err
	}
	members := map[string]string{}
	for _, line := range strings.Split(string(membership), "\n") {
		p := strings.SplitN(line, ":", 3)
		if len(p) != 3 {
			continue
		}
		if p[0] == "0" && p[1] == "" {
			members["unified"] = p[2]
		}
		for _, c := range strings.Split(p[1], ",") {
			members[c] = p[2]
		}
	}
	s.Version = 2
	memoryController := "unified"
	if members["memory"] != "" {
		s.Version, memoryController = 1, "memory"
	}
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	resolve := func(controller string) (string, error) {
		var found string
		for _, line := range strings.Split(string(mountinfo), "\n") {
			parts := strings.SplitN(line, " - ", 2)
			if len(parts) != 2 {
				continue
			}
			left, right := strings.Fields(parts[0]), strings.Fields(parts[1])
			if len(left) < 6 || len(right) < 3 {
				continue
			}
			matches := controller == "unified" && right[0] == "cgroup2"
			if controller != "unified" && right[0] == "cgroup" {
				for _, c := range strings.Split(right[2], ",") {
					matches = matches || c == controller
				}
			}
			if !matches {
				continue
			}
			root, mount, member := unescape.Replace(left[3]), unescape.Replace(left[4]), members[controller]
			if member == "" || !filepath.IsAbs(member) || filepath.Clean(member) != member ||
				(member != root && !strings.HasPrefix(member, strings.TrimSuffix(root, "/")+"/")) {
				continue
			}
			if found != "" {
				return "", errors.New("ambiguous cgroup mount")
			}
			found = filepath.Join(mount, strings.TrimPrefix(strings.TrimPrefix(member, root), "/"))
			s.RelevantMounts = append(s.RelevantMounts, line)
		}
		if found == "" {
			return "", fmt.Errorf("no actual %s membership mount", controller)
		}
		return found, nil
	}
	s.MemoryPath, err = resolve(memoryController)
	if err != nil {
		return s, err
	}
	s.FreezerPath = s.MemoryPath
	if s.Version == 1 {
		s.FreezerPath, err = resolve("freezer")
		if err != nil {
			return s, err
		}
	}
	var stat unix.Stat_t
	if err = unix.Stat(s.MemoryPath, &stat); err != nil {
		return s, err
	}
	s.Device, s.Inode = uint64(stat.Dev), stat.Ino
	read := func(name string) (string, error) {
		b, err := os.ReadFile(filepath.Join(s.MemoryPath, name))
		return strings.TrimSpace(string(b)), err
	}
	usage, controls, native := "memory.current", []string{"memory.high", "memory.max", "memory.swap.max"}, "memory.reclaim"
	if s.Version == 1 {
		usage, controls, native = "memory.usage_in_bytes", []string{"memory.limit_in_bytes", "memory.memsw.limit_in_bytes", "memory.swappiness"}, "memory.force_empty"
	}
	value, err := read(usage)
	if err != nil {
		return s, err
	}
	s.UsageBytes, err = strconv.ParseUint(value, 10, 64)
	if err != nil {
		return s, err
	}
	for _, name := range controls {
		value, err := read(name)
		if err == nil {
			s.Policy[name] = value
		} else if !errors.Is(err, os.ErrNotExist) || name == "memory.high" || name == "memory.max" || name == "memory.limit_in_bytes" {
			return s, err
		}
	}
	_, err = os.Stat(filepath.Join(s.MemoryPath, native))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return s, err
	}
	s.Native = err == nil
	statsText, err := read("memory.stat")
	if err != nil {
		return s, err
	}
	stats := dockerParseCounters(statsText)
	s.AnonBytes, s.FileBytes = stats["anon"], stats["file"]
	if s.Version == 1 {
		s.AnonBytes, s.FileBytes = stats["total_rss"], stats["total_cache"]
		if _, ok := stats["total_rss"]; !ok {
			s.AnonBytes = stats["rss"]
		}
		if _, ok := stats["total_cache"]; !ok {
			s.FileBytes = stats["cache"]
		}
		// Missing hierarchical swap accounting must remain unknown.
		s.SwapBytes, s.SwapKnown = stats["total_swap"]
	} else {
		value, err = read("memory.swap.current")
		if err == nil {
			s.SwapBytes, err = strconv.ParseUint(value, 10, 64)
			if err != nil {
				return s, err
			}
			s.SwapKnown = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return s, err
		}
	}
	if s.Version == 2 {
		events, err := read("cgroup.events")
		if err != nil {
			return s, err
		}
		s.Frozen = dockerParseCounters(events)["frozen"] == 1
		value, err = read("memory.events")
		if err != nil {
			return s, err
		}
		s.Events = dockerParseCounters(value)
	} else {
		b, err := os.ReadFile(filepath.Join(s.FreezerPath, "freezer.state"))
		if err != nil {
			return s, err
		}
		s.Frozen = strings.TrimSpace(string(b)) == "FROZEN"
		if value, err = read("memory.oom_control"); err == nil {
			s.Events = dockerParseCounters(value)
		}
	}
	return s, nil
}

func dockerParseCounters(text string) map[string]uint64 {
	values := map[string]uint64{}
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) == 2 {
			if value, err := strconv.ParseUint(f[1], 10, 64); err == nil {
				values[f[0]] = value
			}
		}
	}
	return values
}

func (f *dockerFixture) snapshot(t *testing.T) dockerSnapshot {
	t.Helper()
	d, err := f.suite.inspect(f.id)
	if err != nil || !f.suite.owned(d) || d.ID != f.id || d.Image != f.suite.imageID || d.State.Pid <= 0 || !d.State.Running || d.State.Dead || d.State.OOMKilled {
		t.Fatalf("target identity/state invalid: %v", err)
	}
	s, err := dockerDiscover(d.State.Pid)
	if err != nil {
		t.Fatal(err)
	}
	containsID := func(path string) bool {
		for _, component := range strings.Split(path, "/") {
			if component == f.id || component == "docker-"+f.id+".scope" {
				return true
			}
		}
		return false
	}
	if !containsID(s.MemoryPath) || !containsID(s.FreezerPath) || s.Frozen != d.State.Paused {
		t.Fatal("actual PID cgroup identity/frozen state mismatch")
	}
	return s
}

func (f *dockerFixture) samePolicy(t *testing.T, actual dockerSnapshot) {
	t.Helper()
	if actual.PID != f.original.PID || actual.Device != f.original.Device || actual.Inode != f.original.Inode ||
		actual.MemoryPath != f.original.MemoryPath || actual.FreezerPath != f.original.FreezerPath {
		t.Fatal("target cgroup identity changed")
	}
	if len(actual.Policy) != len(f.original.Policy) {
		t.Fatal("policy controls changed")
	}
	for name, expected := range f.original.Policy {
		if actual.Policy[name] != expected {
			t.Fatalf("exact %s restoration mismatch: before=%s after=%s", name, expected, actual.Policy[name])
		}
	}
	if actual.Events["oom_kill"] > f.original.Events["oom_kill"] {
		t.Fatal("target OOM kill counter increased")
	}
}

func (f *dockerFixture) await(t *testing.T, job *reclaim.Job, operation string) reclaim.Result {
	t.Helper()
	timer := time.NewTimer(7 * time.Second)
	defer timer.Stop()
	var result reclaim.Result
	select {
	case r, ok := <-job.Result:
		if !ok {
			t.Fatal("Job.Result closed without a result")
		}
		result = r
	case <-timer.C:
		f.suite.blocked = true
		dockerEvidence("helper_exit_unconfirmed", map[string]any{"case": t.Name(), "operation": operation, "container_id": f.id})
		t.Fatal("Job.Result not received within seven seconds; retaining frozen target")
	}
	select {
	case <-job.Done:
		f.exitConfirmed = true
	case <-timer.C:
		// A Result (including cancellation) is never actual-helper-exit proof.
		f.suite.blocked = true
		dockerEvidence("helper_exit_unconfirmed", map[string]any{"case": t.Name(), "operation": operation, "container_id": f.id, "result": result})
		t.Fatal("Job.Done unconfirmed within seven seconds; retaining frozen target")
	}
	dockerEvidence("job", map[string]any{"case": t.Name(), "operation": operation, "container_id": f.id, "result": result, "done": true})
	return result
}

func (f *dockerFixture) reclaim(t *testing.T, ctx context.Context, owner string) reclaim.Result {
	t.Helper()
	f.exitConfirmed = false
	return f.await(t, reclaim.New(f.suite.host)(ctx, f.id, owner), "reclaim")
}

func (f *dockerFixture) recover(t *testing.T) {
	t.Helper()
	f.exitConfirmed = false
	r := f.await(t, reclaim.Recover(f.suite.host)(context.Background(), f.id, f.suite.owner), "recovery")
	if (r.Status != "ok" && r.Status != "skipped") || !r.PolicyRestored || r.Method != "recovery" {
		t.Fatalf("recovery does not authorize thaw: %+v", r)
	}
	f.samePolicy(t, f.snapshot(t))
}

func (f *dockerFixture) pause(t *testing.T) dockerSnapshot {
	t.Helper()
	f.suite.must(t, "pause", f.id)
	before := f.snapshot(t)
	if !before.Frozen {
		t.Fatal("docker pause did not freeze actual cgroup")
	}
	return before
}

func (f *dockerFixture) resume(t *testing.T) {
	t.Helper()
	f.recover(t) // Recovery plus readback is required before any thaw.
	f.suite.must(t, "unpause", f.id)
	f.suite.must(t, "exec", "--env", "AC_RECLAIM_TEST_SIGNAL=1", "--env", "AC_RECLAIM_TEST_WORKLOAD=0", f.id, "/probe")
	f.cycle++
	verified := f.waitLog(t, "verified", f.cycle)
	if verified["verified"] != true || verified["anon_ok"] != true || verified["file_ok"] != true {
		t.Fatal("anonymous/file integrity verification failed")
	}
	f.samePolicy(t, f.snapshot(t))
	dockerEvidence("verification", map[string]any{"case": t.Name(), "container_id": f.id, "verification": verified, "oom_killed": false})
}

func (f *dockerFixture) crashRecovery(t *testing.T) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	input, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer writer.Close()
	cmd := exec.Command(self, "-test.run", "^TestPolicyJournalCrashWriter$", "-test.timeout=30s")
	cmd.Stdin = input
	cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C", "GOMAXPROCS=2",
		"AC_RECLAIM_POLICY_WRITER=1", "AC_RECLAIM_POLICY_ID=" + f.id, "AC_RECLAIM_POLICY_OWNER=" + f.suite.owner}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr dockerLimitedBuffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	f.exitConfirmed = false
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	waited, recoveryConfirmed := false, true
	defer func() {
		if waited {
			return
		}
		cmd.Process.Kill()
		select {
		case <-exited:
			f.exitConfirmed = recoveryConfirmed
		case <-time.After(7 * time.Second):
			f.suite.blocked = true
		}
	}()
	ready := make(chan bool, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			if scanner.Text() == "AC_RECLAIM_POLICY_WRITER_READY" {
				ready <- true
				return
			}
		}
		ready <- false
	}()
	select {
	case ok := <-ready:
		if !ok {
			t.Fatal("crash writer exited before durable policy mutation")
		}
	case <-time.After(7 * time.Second):
		t.Fatal("crash writer readiness timed out")
	}
	changed := f.snapshot(t)
	control := "memory.high"
	if changed.Version == 1 {
		control = "memory.limit_in_bytes"
	}
	if changed.Policy[control] == f.original.Policy[control] {
		t.Fatal("crash writer did not change the target policy")
	}
	recoveryConfirmed = false
	busy := f.await(t, reclaim.Recover(f.suite.host)(context.Background(), f.id, f.suite.owner), "recover-live-writer")
	recoveryConfirmed, f.exitConfirmed = true, false
	if busy.Status != "busy" || busy.Error != "policy_pending" {
		t.Fatalf("live writer was not excluded from recovery: %+v", busy)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-exited:
		waited, f.exitConfirmed = true, true
		var status *exec.ExitError
		if !errors.As(err, &status) || status.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
			t.Fatalf("writer did not terminate by injected SIGKILL: %v", err)
		}
	case <-time.After(7 * time.Second):
		t.Fatal("crashed writer exit unconfirmed")
	}
	digest := sha256.Sum256([]byte(f.suite.owner + "\x00" + f.id))
	journal := "/var/lib/agentcomputer/reclaim/" + hex.EncodeToString(digest[:]) + ".json"
	if _, err := os.Stat(journal); err != nil {
		t.Fatalf("SIGKILL did not leave its durable journal: %v", err)
	}
	r := f.await(t, reclaim.Recover(f.suite.host)(context.Background(), f.id, f.suite.owner), "recover-crashed-writer")
	if r.Status != "ok" || !r.PolicyRestored {
		t.Fatalf("crashed writer policy not recovered: %+v", r)
	}
	f.samePolicy(t, f.snapshot(t))
	if _, err := os.Stat(journal); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recovered journal still exists: %v", err)
	}
	dockerEvidence("crash_recovery", map[string]any{"container_id": f.id, "writer_exit_confirmed": true,
		"live_writer_excluded": true, "journal_removed": true, "result": r, "control": control})
}

func (f *dockerFixture) measured(t *testing.T, before dockerSnapshot, r reclaim.Result, substantial bool) dockerSnapshot {
	t.Helper()
	after := f.snapshot(t)
	f.samePolicy(t, after)
	delta := uint64(0)
	if before.UsageBytes > after.UsageBytes {
		delta = before.UsageBytes - after.UsageBytes
	}
	dockerEvidence("measurement", map[string]any{"case": t.Name(), "container_id": f.id, "before": before, "after": after,
		"observed_reclaimed_bytes": delta, "result": r})
	if !r.CountersValid || !r.PolicyRestored || r.ReclaimedBytes != func() uint64 {
		if r.BeforeBytes > r.AfterBytes {
			return r.BeforeBytes - r.AfterBytes
		}
		return 0
	}() || r.SwapKnown != after.SwapKnown {
		t.Fatalf("invalid measured result: %+v", r)
	}
	if substantial {
		if (r.Status != "ok" && r.Status != "partial") || delta <= 32*dockerTestMiB || r.ReclaimedBytes <= 32*dockerTestMiB {
			t.Fatalf("mixed workload must release >32 MiB (partial is valid): result=%+v observed=%d", r, delta)
		}
	} else {
		if r.Status != "ok" && r.Status != "partial" && r.Status != "skipped" {
			t.Fatalf("unexpected anon-only outcome: %+v", r)
		}
		if r.ReclaimedBytes == 0 && r.Status != "skipped" {
			t.Fatal("no progress must be reported as skipped")
		}
		if before.AnonBytes > after.AnonBytes && before.AnonBytes-after.AnonBytes > 8*dockerTestMiB || delta > 16*dockerTestMiB {
			t.Fatal("no-swap anonymous workload unexpectedly released substantial memory")
		}
	}
	return after
}

func (f *dockerFixture) retain(t *testing.T, reason string) {
	f.suite.blocked = true
	leftover := map[string]any{"container_id": f.id, "name": f.name, "owner": f.suite.owner, "reason": reason,
		"helper_done": f.exitConfirmed, "original_policy": f.original.Policy}
	f.suite.leftovers = append(f.suite.leftovers, leftover)
	dockerEvidence("retained", leftover)
	t.Errorf("retaining only this test's container: %s", reason)
}

func (f *dockerFixture) cleanup(t *testing.T) {
	if !f.exitConfirmed {
		f.retain(t, "actual helper exit unconfirmed; do not thaw or force-delete")
		return
	}
	d, err := f.suite.inspect(f.id)
	if err != nil {
		// A failed create does not prove that no target exists.
		f.retain(t, "targeted cleanup inspect failed")
		return
	}
	if !f.suite.owned(d) || d.Image != f.suite.imageID {
		f.retain(t, "cleanup labels/image do not identify our target")
		return
	}
	f.id = d.ID
	if d.State.Paused {
		// Use a nested cleanup so a Fatal recovery/readback retains the target.
		thawSafe := false
		func() {
			defer func() {
				if !thawSafe {
					f.retain(t, "recovery/readback did not confirm thaw safety")
				}
			}()
			f.recover(t)
			thawSafe = true
		}()
		if !thawSafe {
			return
		}
		if _, err = f.suite.command("unpause", f.id); err != nil {
			f.retain(t, "owned container unpause failed")
			return
		}
	}
	if d.State.OOMKilled {
		t.Error("owned workload was OOMKilled")
	}
	if _, err = f.suite.command("rm", "--force", f.id); err != nil {
		f.retain(t, "owned container removal failed")
		return
	}
	dockerEvidence("container_cleanup", map[string]any{"container_id": f.id, "owner": f.suite.owner, "removed": true})
	// Stable production journal locks must never be unlinked here.
}

func TestDockerReclaimIntegration(t *testing.T) {
	if os.Getenv("AC_RECLAIM_DOCKER_TEST") != "1" {
		t.Skip("opt in with AC_RECLAIM_DOCKER_TEST=1 on a disposable Docker host")
	}
	self, err := dockerTestTrustedBinary()
	if err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		t.Fatal("integration binary must run as root")
	}
	var nonce [12]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		t.Fatal(err)
	}
	runID := "ac-reclaim-docker-" + hex.EncodeToString(nonce[:])
	s := &dockerIntegration{host: "unix:///var/run/docker.sock", runID: runID, owner: dockerTestOwnerPrefix + hex.EncodeToString(nonce[:])}
	t.Cleanup(func() {
		if s.tarPath != "" {
			if err := os.Remove(s.tarPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Error(err)
			}
		}
		if s.imageID != "" && len(s.leftovers) == 0 {
			err := s.checkImage()
			if err == nil {
				_, err = s.command("image", "rm", s.imageID)
			}
			if err != nil {
				t.Error(err)
				s.leftovers = append(s.leftovers, map[string]any{"image_id": s.imageID, "reason": "exact owned image cleanup failed"})
			} else {
				dockerEvidence("image_cleanup", map[string]any{"image_id": s.imageID, "removed": true})
			}
		}
		dockerEvidence("summary", map[string]any{"run_id": s.runID, "owner": s.owner, "image_id": s.imageID,
			"cases": s.cases, "leftovers": s.leftovers, "success": !t.Failed() && len(s.leftovers) == 0,
			"journals_untouched": true})
	})
	swaps, err := os.ReadFile("/proc/swaps")
	if err != nil {
		t.Fatal(err)
	}
	allowSwap := len(strings.Fields(string(swaps))) > 5
	if os.Getenv("AC_RECLAIM_TEST_SWAP") == "1" && !allowSwap {
		t.Fatal("swap-enabled validation requires active host swap")
	}
	s.hostSwap = allowSwap
	dockerEvidence("start", map[string]any{"run_id": runID, "owner": s.owner, "binary": self, "host_has_swap": allowSwap})
	s.must(t, "version", "--format", "{{.Server.Version}}")
	s.importImage(t, self)
	cases := []struct {
		name string
		run  func(*testing.T)
	}{
		{"helper_guard", func(t *testing.T) {
			cmd := exec.Command(self, reclaim.Argument, s.host, strings.Repeat("a", 64), s.owner)
			cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C"}
			var stdout, stderr dockerLimitedBuffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Run(); err == nil {
				t.Fatal("unguarded helper succeeded")
			}
			var r reclaim.Result
			dec := json.NewDecoder(strings.NewReader(stdout.String()))
			dec.DisallowUnknownFields()
			if dec.Decode(&r) != nil || dec.Decode(new(any)) != io.EOF || stdout.overflow || stderr.Len() != 0 ||
				r.Status != "unsupported" || r.Error != "supervision_unavailable" {
				t.Fatalf("helper guard did not return exactly one sanitized result: %q", stdout.String())
			}
			dockerEvidence("guard", map[string]any{"result": r, "structured_only": true})
		}},
		{"native_mixed", func(t *testing.T) {
			f := s.fixture(t, false, allowSwap)
			if !f.original.Native {
				t.Skip("native reclaim absent; fallback_high covers this kernel")
			}
			before := f.pause(t)
			r := f.reclaim(t, context.Background(), s.owner)
			f.measured(t, before, r, true)
			if before.Version == 2 && r.Method != "memory.reclaim" || before.Version == 1 && r.Method != "memory.force_empty" && r.Method != "memory.limit_in_bytes" {
				t.Fatalf("unexpected native/fallback method: %s", r.Method)
			}
			f.resume(t)
		}},
		{"fallback_high", func(t *testing.T) {
			f := s.fixture(t, false, allowSwap)
			if f.original.Version != 2 || f.original.Native {
				t.Skip("memory.high fallback requires a v2 kernel without memory.reclaim")
			}
			before := f.pause(t)
			r := f.reclaim(t, context.Background(), s.owner)
			f.measured(t, before, r, true)
			if r.Method != "memory.high" {
				t.Fatalf("expected memory.high fallback, got %s", r.Method)
			}
			f.resume(t)
		}},
		{"anon_only_no_swap", func(t *testing.T) {
			f := s.fixture(t, true, false)
			before := f.pause(t)
			r := f.reclaim(t, context.Background(), s.owner)
			f.measured(t, before, r, false)
			f.resume(t)
		}},
		{"ownership_mismatch", func(t *testing.T) {
			f := s.fixture(t, false, allowSwap)
			before := f.pause(t)
			r := f.reclaim(t, context.Background(), s.owner+"-wrong")
			if r.Status != "ownership_mismatch" || r.Error != "container_not_owned" || r.Method != "" || r.ReclaimedBytes != 0 {
				t.Fatalf("ownership was not rejected before reclaim: %+v", r)
			}
			after := f.snapshot(t)
			f.samePolicy(t, after)
			dockerEvidence("rejection", map[string]any{"case": t.Name(), "before": before, "after": after, "result": r})
			f.resume(t)
		}},
		{"running_target", func(t *testing.T) {
			f := s.fixture(t, false, allowSwap)
			r := f.reclaim(t, context.Background(), s.owner)
			if r.Status != "not_paused" || r.Error != "container_not_paused" || r.Method != "" || r.ReclaimedBytes != 0 {
				t.Fatalf("running target was not rejected: %+v", r)
			}
			f.pause(t)
			f.resume(t)
		}},
		{"canceled_job", func(t *testing.T) {
			f := s.fixture(t, false, allowSwap)
			f.pause(t)
			ctx, cancel := context.WithCancel(context.Background())
			// Completion may win the race against cancellation.
			f.exitConfirmed = false
			job := reclaim.New(s.host)(ctx, f.id, s.owner)
			cancelTimer := time.AfterFunc(50*time.Millisecond, cancel)
			defer cancelTimer.Stop()
			defer cancel()
			r := f.await(t, job, "cancel-after-submit")
			cancel()
			if r.Status != "canceled" && r.Status != "ok" && r.Status != "partial" && r.Status != "skipped" {
				t.Fatalf("unexpected cancellation race result: %+v", r)
			}
			f.recover(t)
			r = f.reclaim(t, ctx, s.owner)
			if r.Status != "canceled" || r.Error != "canceled" {
				t.Fatalf("pre-canceled job not canceled: %+v", r)
			}
			f.resume(t)
		}},
		{"policy_crash_recovery", func(t *testing.T) {
			f := s.fixture(t, false, false)
			f.pause(t)
			f.crashRecovery(t)
			f.resume(t)
		}},
		{"repeated_cycles_same_id", func(t *testing.T) {
			f := s.fixture(t, false, allowSwap)
			id := f.id
			for cycle := 1; cycle <= 3; cycle++ {
				before := f.pause(t)
				r := f.reclaim(t, context.Background(), s.owner)
				f.measured(t, before, r, true)
				f.resume(t)
				if f.id != id {
					t.Fatal("repeated cycle changed container ID")
				}
			}
		}},
	}
	if os.Getenv("AC_RECLAIM_TEST_SWAP") == "1" {
		cases = append(cases, struct {
			name string
			run  func(*testing.T)
		}{"anon_only_with_swap", func(t *testing.T) {
			f := s.fixture(t, true, true)
			before := f.pause(t)
			r := f.reclaim(t, context.Background(), s.owner)
			after := f.snapshot(t)
			f.samePolicy(t, after)
			if !r.CountersValid || !r.PolicyRestored || (r.Status != "ok" && r.Status != "partial" && r.Status != "skipped") {
				t.Fatalf("invalid swap-enabled anonymous outcome: %+v", r)
			}
			delta := uint64(0)
			if before.UsageBytes > after.UsageBytes {
				delta = before.UsageBytes - after.UsageBytes
			}
			swapDelta := uint64(0)
			if r.SwapKnown && r.SwapAfterBytes > r.SwapBeforeBytes {
				swapDelta = r.SwapAfterBytes - r.SwapBeforeBytes
			}
			wakeBegan := time.Now()
			f.resume(t)
			dockerEvidence("anonymous_swap", map[string]any{"container_id": f.id, "before": before, "after": after,
				"result": r, "observed_reclaimed_bytes": delta, "swap_increase_bytes": swapDelta,
				"swap_known": r.SwapKnown, "wake_and_verify_ms": time.Since(wakeBegan).Milliseconds(), "data_verified": true})
		}})
	}
	for _, test := range cases {
		if s.blocked {
			t.Log("stopping matrix after uncertain helper exit or cleanup; owned resources retained")
			break
		}
		s.cases = append(s.cases, test.name)
		t.Run(test.name, func(t *testing.T) {
			t.Cleanup(func() {
				status := "passed"
				if t.Skipped() {
					status = "skipped"
				}
				if t.Failed() {
					status = "failed"
				}
				dockerEvidence("case_result", map[string]any{"case": test.name, "status": status})
			})
			test.run(t)
		})
	}
}
