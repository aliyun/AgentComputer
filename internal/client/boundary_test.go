package client_test

import (
	"os/exec"
	"strings"
	"testing"
)

// forbidden are the packages a client must never link.
//
// Each one reaches something a client has no use for and pays dearly to carry:
// internal/docker pulls in the Docker SDK, internal/executor reaches it through
// internal/docker, internal/api reaches internal/executor, and internal/fsops
// brings its mimetype, glob and times dependencies for filesystem work that
// happens on the server. internal/storage and internal/secrets bring server-side
// persistence and secret resolution, including the SQLite driver and its runtime.
// internal/fstypes and internal/apitypes exist precisely so the wire shapes can
// be shared without any of that.
var forbidden = []string{
	"agentcomputer/internal/docker",
	"agentcomputer/internal/executor",
	"agentcomputer/internal/api",
	"agentcomputer/internal/fsops",
	"agentcomputer/internal/mcpserver",
	"agentcomputer/internal/storage",
	"agentcomputer/internal/secrets",
	"github.com/moby/moby/client",
	"github.com/moby/moby/api",
	"database/sql",
	"database/sql/driver",
	"modernc.org/sqlite",
	"modernc.org/libc",
	"modernc.org/mathutil",
	"modernc.org/memory",
}

// TestClientPackagesStayLeaf fails when a new import drags a server dependency
// into the client. The check is worth automating because nothing about adding
// `import "agentcomputer/internal/fsops"` to a client file looks wrong — it compiles,
// the types are the ones you want, and the cost only shows up as a binary that
// has grown by megabytes and a client that cannot build without the Docker SDK.
func TestClientPackagesStayLeaf(t *testing.T) {
	for _, pkg := range []string{"agentcomputer/internal/client", "agentcomputer/cmd/agc"} {
		t.Run(pkg, func(t *testing.T) {
			for _, dep := range dependencies(t, pkg) {
				for _, bad := range forbidden {
					// An exact match or a subpackage, never a prefix:
					// agentcomputer/internal/apitypes starts with agentcomputer/internal/api
					// and is allowed.
					if dep == bad || strings.HasPrefix(dep, bad+"/") {
						t.Errorf("%s imports %s, which a client must not link", pkg, dep)
					}
				}
			}
		})
	}
}

// TestExecoptsStaysStandardLibrary guards the one server package the client
// links on purpose. internal/execopts carries the cwd/env contract both sides
// validate against; a non-standard import added to it for the server's sake
// would reach every client binary without any client file changing.
func TestExecoptsStaysStandardLibrary(t *testing.T) {
	const pkg = "agentcomputer/internal/execopts"
	out, err := exec.Command("go", "list", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", pkg).Output()
	if err != nil {
		t.Fatalf("go list -deps %s: %v", pkg, err)
	}
	for _, dep := range strings.Fields(string(out)) {
		if dep != pkg {
			t.Errorf("%s depends on %s; it must use the standard library only", pkg, dep)
		}
	}
}

func dependencies(t *testing.T, pkg string) []string {
	t.Helper()

	out, err := exec.Command("go", "list", "-deps", pkg).Output()
	if err != nil {
		t.Fatalf("go list -deps %s: %v", pkg, err)
	}
	return strings.Fields(string(out))
}
