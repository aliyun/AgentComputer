//go:build linux

package reclaim

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/moby/moby/client"
	"golang.org/x/sys/unix"
)

func TestPolicyRecoveryLockRejectsLiveWriter(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root for the trusted policy journal")
	}
	target := Target{ContainerID: testID, Owner: "policy-lock-test-" + t.Name()}
	first, err := lockPolicy(target)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if _, err := lockPolicy(target); !errors.Is(err, errPolicyPending) {
		t.Fatalf("writer lock bypassed: %v", err)
	}
	r := recoverTarget(context.Background(), target, environment{})
	if r.Status != "busy" || r.Error != "policy_pending" {
		t.Fatalf("live writer recovery: %+v", r)
	}
	first.lock.Close()
	r = recoverTarget(context.Background(), target, environment{})
	if r.Status != "skipped" || !r.PolicyRestored {
		t.Fatalf("absent record recovery: %+v", r)
	}
	unix.Unlinkat(int(first.dir.Fd()), first.name[:len(first.name)-5]+".lock", 0)
}

func TestPolicyJournalCrashWriter(t *testing.T) {
	if os.Getenv("AC_RECLAIM_POLICY_WRITER") != "1" {
		t.Skip("only the opt-in Docker crash recovery test starts this writer")
	}
	target := Target{ContainerID: os.Getenv("AC_RECLAIM_POLICY_ID"), Owner: os.Getenv("AC_RECLAIM_POLICY_OWNER")}
	if os.Geteuid() != 0 || !validID(target.ContainerID) || !strings.HasPrefix(target.Owner, "ac-reclaim-testowner-") {
		t.Fatal("invalid crash writer target")
	}
	ctx := context.Background()
	cli, err := client.NewClientWithOpts(client.WithHost("unix:///var/run/docker.sock"), client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	res, err := cli.ContainerInspect(ctx, target.ContainerID, client.ContainerInspectOptions{})
	if err != nil || res.Container.Config == nil || res.Container.State == nil {
		t.Fatalf("inspect crash target: %v", err)
	}
	s := res.Container
	if r := inspectResult(inspection{id: s.ID, labels: s.Config.Labels, pid: s.State.Pid, running: s.State.Running, paused: s.State.Paused}, target.ContainerID, target.Owner); r.Status != "" {
		t.Fatal(r)
	}
	path, err := actualPath(s.State.Pid, target.ContainerID)
	if err != nil {
		t.Fatal(err)
	}
	g, err := openGroup(path)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	g.target = target
	if frozen, err := g.Frozen(); err != nil || !frozen {
		t.Fatalf("crash target not frozen: %v", err)
	}
	control := "memory.high"
	if g.version == 1 {
		control = "memory.limit_in_bytes"
	}
	value, err := readAt(g.dir, control)
	if err != nil {
		t.Fatal(err)
	}
	usage, _, _, err := g.Counters()
	if err != nil {
		t.Fatal(err)
	}
	lowered := usage + 32<<20
	original := strings.TrimSpace(string(value))
	if original != "max" {
		limit, err := counter(value)
		if err != nil || lowered >= limit {
			t.Fatal("crash fixture lacks safe limit headroom")
		}
	}
	l, err := lockPolicy(target)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if existing, err := l.read(); err != nil || existing != nil {
		t.Fatal("crash fixture already has a pending journal")
	}
	device, inode, err := policyIdentity(g)
	if err != nil {
		t.Fatal(err)
	}
	record := policyRecord{Target: target, Control: control, Value: original, Device: device, Inode: inode}
	if err := l.save(record); err != nil {
		t.Fatal(err)
	}
	if err := writePolicy(g, control, strconv.FormatUint(lowered, 10)); err != nil {
		restorePolicy(g, l, &record)
		t.Fatal(err)
	}
	fmt.Println("AC_RECLAIM_POLICY_WRITER_READY")
	io.Copy(io.Discard, os.Stdin)
	if err := restorePolicy(g, l, &record); err != nil {
		t.Fatal(err)
	}
}
