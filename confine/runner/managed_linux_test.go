//go:build linux

package runner

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/aliyun/AgentComputer/confine/managed"
)

func managedUnitSpec(t *testing.T) (managed.Spec, string) {
	t.Helper()
	root := t.TempDir()
	spec := managed.Spec{ProtocolVersion: 1, ExecutionID: "unit", Backend: "local-restricted", BwrapPath: "/usr/bin/bwrap", ExecutionTimeoutMillis: 30000, EffectiveSpec: managed.EffectiveSpec{Type: "local-restricted", Filesystem: managed.Filesystem{ReadOnly: []string{}, ReadWrite: []string{}, Hidden: []string{}}, Network: managed.Network{Mode: "unshare"}}, Workload: managed.Workload{Argv: []string{"/bin/sh", "/.confine/staging/source.sh"}, Cwd: "/workspace", Env: map[string]string{"VALUE": "literal\n$(x)'"}}}
	for i, destination := range []*string{&spec.Workdir, &spec.StagingDir, &spec.ControlDir} {
		*destination = filepath.Join(root, []string{"work", "stage", "control"}[i])
		if err := os.Mkdir(*destination, 0700); err != nil {
			t.Fatal(err)
		}
	}
	helper := filepath.Join(root, "helper")
	if err := os.WriteFile(helper, []byte("unit helper"), 0700); err != nil {
		t.Fatal(err)
	}
	// Keep bwrap outside the helper installation and all private directories so
	// its protection cannot accidentally be supplied by those existing guards.
	spec.BwrapPath = filepath.Join(t.TempDir(), "bwrap")
	if err := os.WriteFile(spec.BwrapPath, []byte("unit bwrap"), 0700); err != nil {
		t.Fatal(err)
	}
	return spec, helper
}

func TestManagedPinnedMountsAndPrivateFacilities(t *testing.T) {
	spec, helper := managedUnitSpec(t)
	files, err := pinManagedMounts(spec, helper, spec.BwrapPath)
	if err != nil {
		t.Fatal(err)
	}
	defer files.close()
	if len(files.mounts) != 3 || files.mounts[0].Target != "/workspace" || !files.mounts[0].Writable || files.mounts[1].Target != "/.confine/staging" || files.mounts[1].Writable {
		t.Fatal("private mount layout", files.mounts)
	}
	for _, mount := range files.mounts {
		if strings.Contains(mount.Target, "control") {
			t.Fatal("exposed private control")
		}
	}
	for _, mode := range []string{"share", "unshare", "restricted"} {
		spec.EffectiveSpec.Network.Mode = mode
		args := managedArgs(spec, []string{"1", "2", "3", "4", "5", "6"}, files.mounts)
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "--unshare-net") != (mode != "share") || strings.Contains(joined, "PROXY") {
			t.Fatal("wrong network branch", joined)
		}
		if !strings.Contains(joined, "--bind-fd 9 /workspace") || !strings.Contains(joined, "--ro-bind-fd 10 /.confine/staging") || !strings.Contains(joined, "--seccomp 3") {
			t.Fatal("wrong fixed FD layout", joined)
		}
	}
}

func TestManagedRejectsAliasAndManagementMounts(t *testing.T) {
	for _, scenario := range []string{"parent-readonly", "control-readonly", "workdir-duplicate", "staging-symlink", "staging-hardlink", "private-mode"} {
		t.Run(scenario, func(t *testing.T) {
			spec, helper := managedUnitSpec(t)
			switch scenario {
			case "parent-readonly":
				spec.EffectiveSpec.Filesystem.ReadOnly = []string{filepath.Dir(spec.Workdir)}
			case "control-readonly":
				spec.EffectiveSpec.Filesystem.ReadOnly = []string{spec.ControlDir}
			case "workdir-duplicate":
				spec.StagingDir = spec.Workdir
			case "staging-symlink":
				os.Symlink(helper, filepath.Join(spec.StagingDir, "source"))
			case "staging-hardlink":
				os.Link(helper, filepath.Join(spec.StagingDir, "source"))
			case "private-mode":
				os.Chmod(spec.ControlDir, 0755)
			}
			files, err := pinManagedMounts(spec, helper, spec.BwrapPath)
			if err == nil {
				files.close()
				t.Fatal("accepted unsafe management exposure", scenario)
			}
		})
	}
}

func TestManagedJournalRootGuards(t *testing.T) {
	spec, helper := managedUnitSpec(t)
	spec.StateDir = t.TempDir()
	// The runtime guard contains the normal private allocation leaves.
	spec.RuntimeDir = filepath.Dir(spec.Workdir)
	for i, path := range []string{spec.StateDir, spec.RuntimeDir} {
		if err := os.Chmod(path, 0700); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if i == 0 {
			spec.StateDirFD = int(f.Fd())
		} else {
			spec.RuntimeDirFD = int(f.Fd())
		}
	}
	shared := t.TempDir()
	nested := filepath.Join(shared, "nested")
	hidden := filepath.Join(nested, "not-separately-mounted")
	if err := os.MkdirAll(hidden, 0700); err != nil {
		t.Fatal(err)
	}
	spec.EffectiveSpec.Filesystem.ReadWrite = []string{shared, nested}
	// Inherited defaults may be absent; an existing hidden child does not mask
	// its mounted parent or make distinct nested writable sources conflict.
	spec.EffectiveSpec.Filesystem.Hidden = []string{filepath.Join(shared, "missing-default-hidden"), hidden}
	files, err := pinManagedMounts(spec, helper, spec.BwrapPath)
	if err != nil {
		t.Fatal("runtime guard rejected private leaves or legal nested writable sources", err)
	}
	if len(files.mounts) != 5 || files.mounts[0].Target != shared || files.mounts[1].Target != nested || !files.mounts[0].Writable || !files.mounts[1].Writable {
		t.Fatal("management/hidden guards changed workload mounts", files.mounts)
	}
	for _, mount := range files.mounts {
		if mount.Target == spec.StateDir || mount.Target == spec.RuntimeDir {
			t.Fatal("exposed management guard", mount)
		}
	}
	files.close()
	for _, root := range []string{spec.StateDir, spec.RuntimeDir} {
		child := filepath.Join(root, "guard-child")
		if err := os.Mkdir(child, 0700); err != nil {
			t.Fatal(err)
		}
		alias := filepath.Join(t.TempDir(), "guard-symlink")
		if err := os.Symlink(root, alias); err != nil {
			t.Fatal(err)
		}
		for _, source := range []string{root, child, filepath.Dir(root), alias} {
			for _, field := range []string{"readonly", "readwrite", "hidden"} {
				spec.EffectiveSpec.Filesystem.ReadOnly = []string{}
				spec.EffectiveSpec.Filesystem.ReadWrite = []string{}
				spec.EffectiveSpec.Filesystem.Hidden = []string{}
				switch field {
				case "readonly":
					spec.EffectiveSpec.Filesystem.ReadOnly = []string{source}
				case "readwrite":
					spec.EffectiveSpec.Filesystem.ReadWrite = []string{source}
				case "hidden":
					spec.EffectiveSpec.Filesystem.Hidden = []string{source}
				}
				files, err := pinManagedMounts(spec, helper, spec.BwrapPath)
				if err == nil {
					files.close()
					t.Fatalf("accepted journal guard source=%s field=%s", source, field)
				}
				if err.Error() != "invalid_filesystem" || files != nil {
					t.Fatalf("unexpected rejection: files=%v error=%v", files, err)
				}
			}
		}
	}
}

func TestManagedHiddenConfiguredObjectAliases(t *testing.T) {
	for _, writable := range []bool{false, true} {
		for _, kind := range []string{"symlink", "hardlink"} {
			t.Run(kind+"/writable="+strconv.FormatBool(writable), func(t *testing.T) {
				spec, helper := managedUnitSpec(t)
				source := filepath.Join(t.TempDir(), "source")
				alias := filepath.Join(filepath.Dir(source), "alias")
				if err := os.WriteFile(source, []byte("configured"), 0600); err != nil {
					t.Fatal(err)
				}
				link := os.Symlink
				if kind == "hardlink" {
					link = os.Link
				}
				if err := link(source, alias); err != nil {
					t.Fatal(err)
				}
				if writable {
					spec.EffectiveSpec.Filesystem.ReadWrite = []string{source}
				} else {
					spec.EffectiveSpec.Filesystem.ReadOnly = []string{source}
				}
				spec.EffectiveSpec.Filesystem.Hidden = []string{alias}
				files, err := pinManagedMounts(spec, helper, spec.BwrapPath)
				if err == nil {
					files.close()
					t.Fatal("accepted hidden alias of a configured object")
				}
				if err.Error() != "invalid_filesystem" || files != nil {
					t.Fatalf("unexpected rejection: files=%v error=%v", files, err)
				}
			})
		}
	}
}

func TestManagedProtectsSeparateBwrapInstallation(t *testing.T) {
	spec, helper := managedUnitSpec(t)
	binary, installation := spec.BwrapPath, filepath.Dir(spec.BwrapPath)
	aliases := t.TempDir()
	binaryAlias := filepath.Join(aliases, "binary-symlink")
	directoryAlias := filepath.Join(aliases, "directory-symlink")
	hardlink := filepath.Join(aliases, "binary-hardlink")
	if err := os.Symlink(binary, binaryAlias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(installation, directoryAlias); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(binary, hardlink); err != nil {
		t.Fatal(err)
	}
	// FindBwrap only checks executable metadata; the fixture content is never run.
	// Resolve via a symlink to also protect the actual installation directory.
	spec.BwrapPath = binaryAlias
	bwrap, err := FindBwrap(spec.BwrapPath)
	if err != nil {
		t.Fatal(err)
	}
	scenarios := []struct{ name, source string }{
		{"binary", binary},
		{"parent", installation},
		{"binary-symlink", binaryAlias},
		{"directory-symlink", directoryAlias},
		{"binary-hardlink", hardlink},
	}
	for _, scenario := range scenarios {
		t.Run("readonly/"+scenario.name, func(t *testing.T) {
			spec.EffectiveSpec.Filesystem.ReadOnly = []string{scenario.source}
			spec.EffectiveSpec.Filesystem.ReadWrite = []string{}
			files, err := pinManagedMounts(spec, helper, bwrap)
			if err != nil {
				t.Fatalf("rejected legal read-only bwrap access: %v", err)
			}
			defer files.close()
			if files.mounts[0].Writable || files.mounts[0].Target != scenario.source {
				t.Fatal("lost read-only target semantics", files.mounts[0])
			}
		})
	}
	for _, scenario := range scenarios {
		t.Run("writable/"+scenario.name, func(t *testing.T) {
			spec.EffectiveSpec.Filesystem.ReadOnly = []string{}
			spec.EffectiveSpec.Filesystem.ReadWrite = []string{scenario.source}
			files, err := pinManagedMounts(spec, helper, bwrap)
			if err == nil {
				files.close()
				t.Fatal("accepted writable bwrap exposure")
			}
			if err.Error() != "invalid_filesystem" || files != nil {
				t.Fatalf("unexpected rejection: files=%v error=%v", files, err)
			}
		})
	}
}

func TestManagedSourcePinSurvivesRename(t *testing.T) {
	spec, helper := managedUnitSpec(t)
	files, err := pinManagedMounts(spec, helper, spec.BwrapPath)
	if err != nil {
		t.Fatal(err)
	}
	defer files.close()
	original := files.workdir.stat
	if err := os.Rename(spec.Workdir, spec.Workdir+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(spec.Workdir, 0700); err != nil {
		t.Fatal(err)
	}
	var current unix.Stat_t
	if err := unix.Fstat(int(files.mounts[0].File.Fd()), &current); err != nil {
		t.Fatal(err)
	}
	if current.Dev != original.Dev || current.Ino != original.Ino {
		t.Fatal("redirected pinned source")
	}
}

func TestManagedSealedStructuredPayload(t *testing.T) {
	for _, mode := range []string{"share", "unshare", "restricted"} {
		spec, _ := managedUnitSpec(t)
		spec.EffectiveSpec.Network.Mode = mode
		file, err := managedWorkloadFD(spec)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		seals, err := unix.FcntlInt(file.Fd(), unix.F_GET_SEALS, 0)
		if err != nil || seals&(unix.F_SEAL_WRITE|unix.F_SEAL_GROW|unix.F_SEAL_SHRINK|unix.F_SEAL_SEAL) != unix.F_SEAL_WRITE|unix.F_SEAL_GROW|unix.F_SEAL_SHRINK|unix.F_SEAL_SEAL {
			t.Fatal("unsealed payload", seals, err)
		}
		data := make([]byte, 32768)
		n, err := unix.Pread(int(file.Fd()), data, 0)
		if err != nil {
			t.Fatal(err)
		}
		data = data[:n]
		if string(data[:8]) != "CFMW0001" || binary.LittleEndian.Uint32(data[8:12]) != 2 || !bytes.Contains(data, []byte("VALUE=literal\n$(x)'\x00")) {
			t.Fatal("lost structured input")
		}
		if bytes.Contains(data, []byte("HTTP_PROXY=")) != (mode == "restricted") {
			t.Fatal("wrong proxy injection", mode)
		}
		if _, err := unix.Pwrite(int(file.Fd()), []byte("bad"), 0); err == nil {
			t.Fatal("payload remained writable")
		}
	}
}

func TestManagedStartupTimeoutLateHelperFacts(t *testing.T) {
	no, yes, exit := false, true, 125
	for _, scenario := range []struct {
		name    string
		started *bool
		exit    *int
		reason  string
	}{
		{"unknown", nil, nil, "engine_failure"},
		{"not-started", &no, nil, "setup_failed"},
		{"late-exec", &yes, nil, "engine_failure"},
		{"late-exec-and-exit", &yes, &exit, "engine_failure"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			// Model the select ordering directly, with no sleep race: GO was
			// released, then the startup timer classified an unknown start.
			result := managed.NewMessage("finished", "late-helper-facts")
			fault := "startup_timeout"
			result.TerminationReason = "setup_failed"
			result.ErrorCode = &fault
			result.CleanupComplete = true
			// Buffered trusted EXEC/EXIT (or NOTSTARTED) update these facts even
			// during finalization; EXIT alone also confirms a successful exec.
			result.Started = scenario.started
			result.ExitCode = scenario.exit
			normalizeManagedSetupFailure(&result)
			if result.Started != scenario.started || result.ExitCode != scenario.exit || result.ErrorCode != &fault {
				t.Fatal("normalization replaced trusted facts", result)
			}
			data, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			finished, err := managed.ParseMessage(data)
			if err != nil {
				t.Fatalf("invalid finished frame: %s: %v", data, err)
			}
			if finished.TerminationReason != scenario.reason || finished.ErrorCode == nil || *finished.ErrorCode != "startup_timeout" || !finished.CleanupComplete {
				t.Fatal("lost timer fault or cleanup facts", finished)
			}
			if (finished.Started == nil) != (scenario.started == nil) || (scenario.started != nil && *finished.Started != *scenario.started) {
				t.Fatal("lost trusted start fact", finished)
			}
			if (finished.ExitCode == nil) != (scenario.exit == nil) || (scenario.exit != nil && *finished.ExitCode != *scenario.exit) {
				t.Fatal("lost trusted exit fact", finished)
			}
		})
	}
}

func TestManagedReadinessGateBothOrders(t *testing.T) {
	for _, order := range [][]string{{"helper", "relay"}, {"relay", "helper"}} {
		t.Run(strings.Join(order, "-"), func(t *testing.T) {
			check := newRestrictedCheck()
			readySeen := false
			if managedReadinessPrepared(readySeen, &check) {
				t.Fatal("managed readiness accepted before observations")
			}
			for index, event := range order {
				var accepted bool
				if event == "helper" {
					accepted = check.observeHelperReady()
					readySeen = accepted
				} else {
					accepted = check.observeRelayReady()
				}
				if !accepted {
					t.Fatal("valid observation rejected", event)
				}
				if managedReadinessPrepared(readySeen, &check) != (index == 1) {
					t.Fatal("managed ready/GO gate did not require both observations", event)
				}
			}
			if managedReadinessPrepared(false, &check) {
				t.Fatal("prepared network bypassed the helper's initial-state guard")
			}
			if check.observeHelperReady() || check.observeRelayReady() {
				t.Fatal("duplicate managed readiness observation accepted")
			}
		})
	}
}

func TestManagedReadinessGateMissingChecks(t *testing.T) {
	for _, name := range []string{"namespaces", "workloadFilter", "helperProtocol", "relay", "controlIsolation"} {
		t.Run(name, func(t *testing.T) {
			check := newRestrictedCheck()
			if !check.observeHelperReady() || !check.observeRelayReady() {
				t.Fatal("valid observations rejected")
			}
			check.Checks[name] = false
			if managedReadinessPrepared(true, &check) {
				t.Fatal("managed ready/GO gate accepted a missing check", name)
			}
		})
	}
	check := newRestrictedCheck()
	if managedReadinessPrepared(true, &check) {
		t.Fatal("helper state alone bypassed missing network observations")
	}
}

func TestManagedReadinessNonrestrictedUnchanged(t *testing.T) {
	// Share and unshare never instantiate a network gate; initial helper READY
	// remains required, but no restricted relay checks are imposed on them.
	if managedReadinessPrepared(false, nil) || !managedReadinessPrepared(true, nil) {
		t.Fatal("changed nonrestricted helper readiness semantics")
	}
}

func TestManagedFaultPriority(t *testing.T) {
	for _, scenario := range []struct{ current, next, want string }{
		{"", "output_incomplete", "output_incomplete"},
		{"output_incomplete", "helper_lost", "helper_lost"},
		{"control_lost", "output_incomplete", "control_lost"},
		{"helper_lost", "cleanup_incomplete", "cleanup_incomplete"},
		{"cleanup_incomplete", "helper_lost", "cleanup_incomplete"},
	} {
		if got := higherManagedFault(scenario.current, scenario.next); got != scenario.want {
			t.Fatalf("fault priority %q + %q = %q; want %q", scenario.current, scenario.next, got, scenario.want)
		}
	}
}
