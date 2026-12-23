//go:build linux || darwin

package execution

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const probeFixtureMetadata = `{"protocolVersion":1,"backend":"local-restricted","managementRootFDs":true,"networkModes":["unshare","share","restricted"],"features":["start_gate","exec_proof","structured_workload","private_control","main_exit_reap","main_exit_facts","registered_directories","pinned_mounts"],"heartbeatSeconds":1,"heartbeatTimeoutSeconds":5,"maxFrameBytes":65536}`

func TestProbeProtocolFixture(t *testing.T) {
	mode := os.Getenv("AGENT_COMPUTER_TEST_PROBE_MODE")
	if mode == "" {
		return
	}
	switch mode {
	case "positive":
		fmt.Fprint(os.Stdout, probeFixtureMetadata)
	case "missing_main_exit_facts":
		fmt.Fprint(os.Stdout, strings.Replace(probeFixtureMetadata, `"main_exit_facts",`, "", 1))
	case "missing_management_fds":
		fmt.Fprint(os.Stdout, strings.Replace(probeFixtureMetadata, `"managementRootFDs":true,`, "", 1))
	case "false_management_fds", "null_management_fds", "string_management_fds", "number_management_fds":
		value := map[string]string{"false_management_fds": "false", "null_management_fds": "null", "string_management_fds": `"true"`, "number_management_fds": "1"}[mode]
		fmt.Fprint(os.Stdout, strings.Replace(probeFixtureMetadata, `"managementRootFDs":true`, `"managementRootFDs":`+value, 1))
	case "held_stdout":
		binary, e := os.Executable()
		if e != nil {
			os.Exit(2)
		}
		readyR, readyW, e := os.Pipe()
		if e != nil {
			os.Exit(2)
		}
		if readyR.SetReadDeadline(time.Now().Add(4*time.Second)) != nil {
			_ = readyR.Close()
			_ = readyW.Close()
			os.Exit(2)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		child := exec.CommandContext(ctx, binary, "-test.run=^TestProbeProtocolFixture$")
		child.Env = []string{"AGENT_COMPUTER_TEST_PROBE_MODE=stdout_child", "AGENT_COMPUTER_TEST_PROBE_SOCKET=" + os.Getenv("AGENT_COMPUTER_TEST_PROBE_SOCKET")}
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		child.ExtraFiles = []*os.File{readyW}
		if child.Start() != nil {
			cancel()
			_ = readyR.Close()
			_ = readyW.Close()
			os.Exit(2)
		}
		_ = readyW.Close()
		done := make(chan error, 1)
		go func() { done <- child.Wait() }()
		var ready [1]byte
		n, e := readyR.Read(ready[:])
		_ = readyR.Close()
		if e != nil || n != 1 || ready[0] != 1 {
			cancel()
			select {
			case <-done:
			case <-time.After(time.Second):
			}
			os.Exit(2)
		}
		fmt.Fprint(os.Stdout, probeFixtureMetadata)
	case "stdout_child":
		conn, e := net.DialTimeout("unix", os.Getenv("AGENT_COMPUTER_TEST_PROBE_SOCKET"), time.Second)
		if e != nil {
			os.Exit(2)
		}
		// The owning test stops this bounded stdout holder through its private socket.
		if conn.SetDeadline(time.Now().Add(3*time.Second)) != nil {
			os.Exit(2)
		}
		if _, e = fmt.Fprintln(conn, "ready"); e != nil {
			os.Exit(2)
		}
		ready := os.NewFile(3, "probe-ready")
		if _, e = ready.Write([]byte{1}); e != nil {
			os.Exit(2)
		}
		_ = ready.Close()
		var stop [1]byte
		_, _ = conn.Read(stop[:])
		_ = os.Stdout.Close()
		fmt.Fprintln(conn, "done")
		_ = conn.Close()
	default:
		os.Exit(2)
	}
	// Do not let the testing harness append PASS to the capability metadata.
	os.Exit(0)
}

func probeFixtureExecutable(t *testing.T, root, mode, socket string) string {
	t.Helper()
	binary, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	path := filepath.Join(root, mode)
	// probeProtocol intentionally strips the caller's environment. Only this
	// fixture launcher installs the helper flags, then execs the same test binary.
	script := "#!/bin/sh\nAGENT_COMPUTER_TEST_PROBE_MODE=" + quote(mode) + " AGENT_COMPUTER_TEST_PROBE_SOCKET=" + quote(socket) + " exec " + quote(binary) + " '-test.run=^TestProbeProtocolFixture$'\n"
	if e = os.WriteFile(path, []byte(script), 0700); e != nil {
		t.Fatal(e)
	}
	return path
}

func TestProbeProtocolValidMetadataAndInheritedStdout(t *testing.T) {
	// Keep the Unix socket path short enough for macOS as well as Linux.
	root, e := os.MkdirTemp("", "ab-probe-")
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	t.Run("valid_metadata", func(t *testing.T) {
		binary := probeFixtureExecutable(t, root, "positive", "")
		if !probeProtocol(context.Background(), binary) {
			t.Fatal("real valid capability metadata rejected")
		}
	})
	for _, mode := range []string{"missing_main_exit_facts", "missing_management_fds", "false_management_fds", "null_management_fds", "string_management_fds", "number_management_fds"} {
		t.Run(mode, func(t *testing.T) {
			binary := probeFixtureExecutable(t, root, mode, "")
			if probeProtocol(context.Background(), binary) {
				t.Fatal("accepted owner without explicit management root FD support")
			}
		})
	}
	t.Run("inherited_stdout", func(t *testing.T) {
		socket := filepath.Join(root, "control")
		listener, e := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
		if e != nil {
			t.Fatal(e)
		}
		defer listener.Close()
		if e = listener.SetDeadline(time.Now().Add(4 * time.Second)); e != nil {
			t.Fatal(e)
		}
		binary := probeFixtureExecutable(t, root, "held_stdout", socket)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		var accepted bool
		go func() {
			accepted = probeProtocol(ctx, binary)
			close(done)
		}()
		var conn *net.UnixConn
		var reader *bufio.Reader
		t.Cleanup(func() {
			cancel()
			if conn != nil {
				_ = conn.SetDeadline(time.Now().Add(time.Second))
				_, _ = conn.Write([]byte{1})
				if line, e := reader.ReadString('\n'); e != nil || line != "done\n" {
					t.Errorf("fixture-owned child did not close stdout: %q, %v", line, e)
				}
				_ = conn.Close()
			}
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Error("probe did not return after cleanup cancellation")
			}
		})
		conn, e = listener.AcceptUnix()
		if e != nil {
			t.Fatal("stdout-holding child did not connect:", e)
		}
		reader = bufio.NewReader(conn)
		if e = conn.SetDeadline(time.Now().Add(4 * time.Second)); e != nil {
			t.Fatal(e)
		}
		if line, e := reader.ReadString('\n'); e != nil || line != "ready\n" {
			t.Fatalf("stdout-holding child was not ready: %q, %v", line, e)
		}
		readyAt := time.Now()
		deadline := time.AfterFunc(500*time.Millisecond, cancel)
		defer deadline.Stop()
		select {
		case <-done:
			elapsed := time.Since(readyAt)
			if accepted || elapsed >= time.Second {
				t.Fatalf("inherited stdout accepted=%t, elapsed=%s; want rejection in <1s from readiness", accepted, elapsed)
			}
			t.Logf("inherited stdout rejected in %s from readiness", elapsed)
		case <-time.After(time.Second):
			t.Fatal("probe did not return within 1s of stdout-holding child readiness")
		}
	})
}
