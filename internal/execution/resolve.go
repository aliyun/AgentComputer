package execution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/executor"
)

// MountRejected explains why one requested mount path was refused. Rule is a
// stable code for callers to branch and translate on; Path is the mount and
// Conflicts the protected, reserved or already-mounted path it collided with.
type MountRejected struct {
	Path      string `json:"path"`
	Rule      string `json:"rule"`
	Conflicts string `json:"conflicts,omitempty"`
}

func (e *MountRejected) Error() string {
	path := e.Path
	if len(path) > 200 {
		path = path[:200] + "…"
	}
	switch e.Rule {
	case "too_many":
		return "filesystem mount list exceeds 256 entries"
	case "invalid_path":
		return fmt.Sprintf("mount path %q is not an absolute, NUL-free path of at most 4096 bytes", path)
	case "duplicate":
		return fmt.Sprintf("mount %q is listed more than once", path)
	case "missing_path":
		return fmt.Sprintf("mount %q does not exist on the host", path)
	case "unusable_path":
		return fmt.Sprintf("mount %q cannot be inspected on the host", path)
	case "protected_path":
		return fmt.Sprintf("mount %q rejected: overlaps protected path %q", path, e.Conflicts)
	case "reserved_path":
		return fmt.Sprintf("mount %q rejected: overlaps reserved path %q", path, e.Conflicts)
	case "conflicting_mount":
		return fmt.Sprintf("mount %q rejected: aliases the already mounted %q", path, e.Conflicts)
	}
	return fmt.Sprintf("mount %q rejected (%s)", path, e.Rule)
}

// Rejection exposes the structured fields to packages that must not import
// this one; callers recover it from the wrapped chain with errors.As.
func (e *MountRejected) Rejection() (rule, path, conflicts string) {
	return e.Rule, e.Path, e.Conflicts
}

type language struct {
	argv      []string
	extension string
}
type snapshot struct {
	spec      Spec
	revision  string
	missing   []string
	languages map[string]language
	protected []string
}

func makeSnapshot(cfg *config.Config) snapshot {
	return makeSnapshotContext(context.Background(), cfg)
}

func makeSnapshotContext(ctx context.Context, cfg *config.Config) snapshot {
	s := snapshot{spec: Spec{Type: Backend, Filesystem: Filesystem{ReadOnly: []string{}, ReadWrite: []string{}, Hidden: []string{}}, Network: Network{Mode: cfg.RestrictedExecution.Network}}, languages: map[string]language{}, missing: []string{}}
	for _, p := range cfg.RestrictedExecution.HiddenPaths {
		s.spec.Filesystem.Hidden = append(s.spec.Filesystem.Hidden, filepath.Clean(p))
	}
	if s.spec.Network.Mode == "" {
		s.spec.Network.Mode = "unshare"
	}
	for _, pair := range []struct {
		paths []string
		dst   *[]string
	}{{cfg.RestrictedExecution.ReadonlyPaths, &s.spec.Filesystem.ReadOnly}, {cfg.RestrictedExecution.WritablePaths, &s.spec.Filesystem.ReadWrite}} {
		for _, p := range pair.paths {
			switch {
			case pathMissing(p):
				s.missing = append(s.missing, p)
			case escapesToReserved(p):
				// e.g. /etc/resolv.conf under systemd-resolved: unusable as a
				// mount on this host, skipped like a missing default instead of
				// invalidating the whole policy. Explicit paths stay rejected.
				s.missing = append(s.missing, p)
			default:
				*pair.dst = append(*pair.dst, filepath.Clean(p))
			}
		}
	}
	for _, p := range []string{
		cfg.ExecutionSpecs.StateDir, cfg.ExecutionSpecs.RuntimeDir,
		filepath.Dir(cfg.Storage.DatabasePath), cfg.Storage.DatabasePath, cfg.Secrets.KeyPath,
	} {
		p = filepath.Clean(p)
		s.protected = append(s.protected, p)
		if real := realProtectedPath(p); real != p {
			s.protected = append(s.protected, real)
		}
	}
	data, _ := json.Marshal(s.spec)
	sum := sha256.Sum256(data)
	s.revision = hex.EncodeToString(sum[:16])
	// Detection is bounded and always host-based, even with legacy docker mode.
	for _, entry := range executor.DefaultLocalLanguages {
		if ctx.Err() != nil {
			break
		}
		binary, e := exec.LookPath(entry.Command)
		if e != nil {
			continue
		}
		binary, e = filepath.Abs(binary)
		if e != nil {
			continue
		}
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		cmd := exec.CommandContext(probeCtx, binary, entry.VersionArgs...)
		cmd.WaitDelay = 100 * time.Millisecond
		cmd.Env = engineEnv()
		cmd.Stdout = nil
		cmd.Stderr = nil
		e = cmd.Run()
		cancel()
		if e != nil {
			continue
		}
		s.languages[entry.Name] = language{argv: append([]string{binary}, entry.RunArgs...), extension: entry.FileExt}
	}
	return s
}

// The startup location can name a file or directory that is created later.
// Resolve its existing ancestors so mount aliases cannot expose it meanwhile.
func realProtectedPath(path string) string {
	for p := path; ; p = filepath.Dir(p) {
		real, err := filepath.EvalSymlinks(p)
		if err == nil {
			rest, err := filepath.Rel(p, path)
			if err == nil {
				return filepath.Join(real, rest)
			}
			return path
		}
		if !os.IsNotExist(err) || filepath.Dir(p) == p {
			return path
		}
	}
}

func cloneSpec(spec Spec) Spec {
	data, _ := json.Marshal(spec)
	var copy Spec
	_ = json.Unmarshal(data, &copy)
	return copy
}
func (s snapshot) resolve(req *Request) (Resolved, *APIError) {
	effective := cloneSpec(s.spec)
	for name, paths := range req.Filesystem {
		for _, p := range paths {
			if _, err := os.Stat(p); err != nil {
				return Resolved{}, reject(400, "invalid_filesystem", "spec.filesystem."+name)
			}
		}
		copy := append([]string{}, paths...)
		switch name {
		case "readOnly":
			effective.Filesystem.ReadOnly = copy
		case "readWrite":
			effective.Filesystem.ReadWrite = copy
		case "hidden":
			effective.Filesystem.Hidden = copy
		}
	}
	if req.Network != nil {
		effective.Network = *req.Network
		effective = cloneSpec(effective)
	}
	if err := validateFilesystem(&effective.Filesystem, s.protected); err != nil {
		return Resolved{}, reject(400, "invalid_filesystem", "spec.filesystem")
	}
	r := Resolved{Request: *req, EffectiveSpec: effective, DefaultsRevision: s.revision, Argv: []string{"/bin/sh"}, Extension: ".sh"}
	r.Env = map[string]string{}
	for k, v := range req.Env {
		r.Env[k] = v
	}
	if req.Kind == "code" {
		lang, ok := s.languages[req.Language]
		if !ok {
			return Resolved{}, reject(400, "unsupported_language", "language")
		}
		r.Argv = append([]string{}, lang.argv...)
		r.Extension = lang.extension
	}
	if r.Timeout == 0 {
		r.Timeout = 120
		if r.Kind == "code" {
			r.Timeout = 30
		}
	}
	return r, nil
}
func inside(a, b string) bool { return a == b || a == "/" || strings.HasPrefix(b, a+"/") }

// reservedMountPaths are owned by the isolation runtime and cannot be mounted over.
var reservedMountPaths = []string{"/proc", "/dev", "/run", "/workspace", "/.confine"}

func underAny(p string, roots []string) bool {
	for _, root := range roots {
		if inside(root, p) {
			return true
		}
	}
	return false
}

func pathMissing(p string) bool {
	_, err := os.Stat(p)
	return os.IsNotExist(err)
}

// escapesToReserved reports a path that is itself outside the reserved space
// but resolves into it through a symlink.
func escapesToReserved(p string) bool {
	if underAny(filepath.Clean(p), reservedMountPaths) {
		return false
	}
	real, err := filepath.EvalSymlinks(p)
	return err == nil && underAny(real, reservedMountPaths)
}
func validateFilesystem(fs *Filesystem, protected []string) error {
	type mount struct {
		path, real string
		info       os.FileInfo
		group      int
	}
	var mounts []mount
	for group, list := range [][]string{fs.ReadOnly, fs.ReadWrite, fs.Hidden} {
		if len(list) > 256 {
			return &MountRejected{Rule: "too_many"}
		}
		seen := map[string]bool{}
		for i, p := range list {
			if !filepath.IsAbs(p) || len(p) > 4096 || strings.IndexByte(p, 0) >= 0 {
				return &MountRejected{Path: p, Rule: "invalid_path"}
			}
			p = filepath.Clean(p)
			list[i] = p
			if seen[p] {
				return &MountRejected{Path: p, Rule: "duplicate", Conflicts: p}
			}
			seen[p] = true
			real, e := filepath.EvalSymlinks(p)
			info, statErr := os.Stat(p)
			// Missing inherited hidden paths retain their no-mount meaning. Explicit
			// hidden paths are checked separately by Resolve before calling this helper.
			if e != nil || statErr != nil {
				if group == 2 && os.IsNotExist(statErr) {
					real = p
					info = nil
				} else if os.IsNotExist(statErr) {
					return &MountRejected{Path: p, Rule: "missing_path"}
				} else {
					return &MountRejected{Path: p, Rule: "unusable_path"}
				}
			}
			for _, root := range protected {
				if inside(p, root) || inside(root, p) || inside(real, root) || inside(root, real) {
					return &MountRejected{Path: p, Rule: "protected_path", Conflicts: root}
				}
			}
			if group != 2 {
				if p == "/tmp" || real == "/tmp" {
					return &MountRejected{Path: p, Rule: "reserved_path", Conflicts: "/tmp"}
				}
				for _, reserved := range reservedMountPaths {
					if inside(p, reserved) || inside(reserved, p) || inside(real, reserved) || inside(reserved, real) {
						return &MountRejected{Path: p, Rule: "reserved_path", Conflicts: reserved}
					}
				}
			}
			for _, old := range mounts {
				if p == old.path || real == old.real || (info != nil && old.info != nil && os.SameFile(info, old.info)) {
					if p == old.path {
						return &MountRejected{Path: p, Rule: "duplicate", Conflicts: old.path}
					}
					return &MountRejected{Path: p, Rule: "conflicting_mount", Conflicts: old.path}
				}
				// Distinct nested binds retain the engine's existing mount semantics;
				// only duplicate objects/aliases are rejected here. The managed
				// owner additionally pins and checks mount topology before READY.
			}
			mounts = append(mounts, mount{p, real, info, group})
		}
	}
	return nil
}
func engineEnv() []string {
	return []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C.UTF-8"}
}
func (s snapshot) languageNames() []string {
	names := []string{}
	for n := range s.languages {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}
