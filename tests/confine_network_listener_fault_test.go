//go:build linux && confine_listener_probe

// Compile under runner/ in a private module copy with -tags=confine_listener_probe.
package runner

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/aliyun/AgentComputer/confine/network/policy"
)

type listenerProbeSpec struct {
	Nonce    string `json:"nonce"`
	Trigger  string `json:"trigger"`
	Evidence string `json:"evidence"`
}

type listenerProbe struct {
	net.Listener
	spec     listenerProbeSpec
	evidence *os.File
	closing  atomic.Bool
	sequence int
}

func (p *listenerProbe) emit(record map[string]any) {
	record["nonce"], record["pid"] = p.spec.Nonce, os.Getpid()
	if err := json.NewEncoder(p.evidence).Encode(record); err != nil {
		panic(err)
	}
}

func (p *listenerProbe) Accept() (net.Conn, error) {
	p.sequence++
	p.emit(map[string]any{"kind": "accept_wait", "sequence": p.sequence})
	conn, err := p.Listener.Accept()
	switch {
	case err == nil:
		p.emit(map[string]any{"kind": "accepted", "sequence": p.sequence, "connection_nil": conn == nil})
	case p.closing.Load():
		p.emit(map[string]any{"kind": "accept_closed", "sequence": p.sequence,
			"is_net_closed": errors.Is(err, net.ErrClosed), "connection_nil": conn == nil})
	}
	return conn, err
}

func (p *listenerProbe) waitForTrigger(done <-chan struct{}) {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			info, err := os.Lstat(p.spec.Trigger)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil || !info.Mode().IsRegular() {
				panic("invalid listener probe trigger")
			}
			p.closing.Store(true)
			p.emit(map[string]any{"kind": "close_listener", "success": p.Listener.Close() == nil})
			return
		}
	}
}

func TestConfineListenerProbe(t *testing.T) {
	var spec listenerProbeSpec
	if err := json.Unmarshal([]byte(os.Getenv("CONFINE_LISTENER_TEST_SPEC")), &spec); err != nil {
		t.Fatal("invalid listener probe spec")
	}
	nonce, err := hex.DecodeString(spec.Nonce)
	if err != nil || len(nonce) != 16 || !filepath.IsAbs(spec.Evidence) || !filepath.IsAbs(spec.Trigger) ||
		filepath.Dir(spec.Evidence) != filepath.Dir(spec.Trigger) || spec.Trigger == spec.Evidence {
		t.Fatal("invalid listener probe nonce or paths")
	}
	parent, err := os.Lstat(filepath.Dir(spec.Evidence))
	if err != nil || !parent.IsDir() || parent.Mode().Perm() != 0700 ||
		parent.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		t.Fatal("listener probe requires a private owned directory")
	}
	var args []string
	for index, arg := range os.Args {
		if arg == "--" {
			args = os.Args[index+1:]
			break
		}
	}
	req := Request{Stdout: os.Stdout, Stderr: os.Stderr}
	flags := flag.NewFlagSet("listener probe", flag.ContinueOnError)
	flags.StringVar(&req.Isolation.Networks, "network", "", "")
	flags.StringVar(&req.BwrapPath, "bwrap", "", "")
	flags.StringVar(&req.WorkingDirectory, "workdir", "", "")
	flags.StringVar(&req.Script, "c", "", "")
	flags.IntVar(&req.Timeout, "timeout", 0, "")
	policyArg := flags.String("network-policy", "", "")
	flags.Func("ro-bind", "", func(value string) error {
		req.Isolation.ReadonlyPaths = append(req.Isolation.ReadonlyPaths, value)
		return nil
	})
	flags.Func("bind", "", func(value string) error {
		req.Isolation.WritablePaths = append(req.Isolation.WritablePaths, value)
		return nil
	})
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || req.Script == "" || req.Isolation.Networks != "restricted" {
		t.Fatal("expected restricted runner arguments after --")
	}
	if field, err := req.Isolation.Validate(); err != nil {
		t.Fatalf("invalid runner field %s: %v", field, err)
	}
	policyPath, ok := strings.CutPrefix(*policyArg, "@")
	if !ok || !filepath.IsAbs(policyPath) {
		t.Fatal("expected an absolute @policy path")
	}
	data, err := os.ReadFile(policyPath)
	if err != nil {
		t.Fatal(err)
	}
	req.NetworkPolicy, err = policy.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := os.OpenFile(spec.Evidence, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		t.Fatal(err)
	}
	done, joined := make(chan struct{}), make(chan struct{})
	started := false
	code := runRestrictedCLI(req, false, func(network, address string) (net.Listener, error) {
		listener, err := net.Listen(network, address)
		if err != nil {
			return nil, err
		}
		probe := &listenerProbe{Listener: listener, spec: spec, evidence: evidence}
		started = true
		go func() {
			defer close(joined)
			probe.waitForTrigger(done)
		}()
		return probe, nil
	})
	close(done)
	if started {
		<-joined
	}
	if err := evidence.Close(); err != nil {
		t.Fatal(err)
	}
	os.Exit(code)
}
