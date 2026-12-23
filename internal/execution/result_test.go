package execution

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"testing"
	"time"
)

func TestTrustedStatusAndMandatoryNulls(t *testing.T) {
	for _, exit := range []int{0, 1, 124, 125} {
		base := Result{Started: boolPtr(false), CleanupComplete: true, OutputComplete: true}
		final := &message{Started: boolPtr(true), ExitCode: &exit, TerminationReason: "natural_exit", CleanupComplete: true}
		result := terminalResult(base, final, true, "", "")
		if result.Status != "exited" || result.ExitCode == nil || *result.ExitCode != exit || result.ErrorCode != nil {
			t.Fatalf("natural exit %d misclassified: %+v", exit, result)
		}
		if result.OK() != (exit == 0) {
			t.Fatal("ok incorrect")
		}
	}
	exit := 0
	final := &message{Started: boolPtr(true), ExitCode: &exit, TerminationReason: "natural_exit", CleanupComplete: true}
	for _, tc := range []struct {
		clean, output bool
		fault         string
		code          string
	}{{false, true, "control_protocol_invalid", "cleanup_incomplete"}, {true, false, "control_protocol_invalid", "control_protocol_invalid"}, {true, false, "", "output_incomplete"}} {
		r := terminalResult(Result{Started: boolPtr(false), CleanupComplete: tc.clean, OutputComplete: tc.output}, final, true, "natural_exit", tc.fault)
		if r.Status != "runtime_error" || r.ErrorCode == nil || *r.ErrorCode != tc.code || r.OK() {
			t.Fatalf("fault priority incorrect: %+v", r)
		}
	}
	unknown := terminalResult(Result{Started: boolPtr(false), CleanupComplete: true, OutputComplete: true}, nil, true, "execution_timeout", "")
	if unknown.Started != nil || unknown.ExitCode != nil || unknown.Status != "runtime_error" || unknown.TerminationReason != "execution_timeout" {
		t.Fatalf("unknown execution falsely classified: %+v", unknown)
	}
	timeout := terminalResult(Result{CleanupComplete: true, OutputComplete: true}, &message{Started: boolPtr(false), TerminationReason: "execution_timeout", CleanupComplete: true}, false, "execution_timeout", "")
	if timeout.Status != "timeout" || timeout.Started == nil || *timeout.Started {
		t.Fatal("pre-start timeout incorrect")
	}
	encoded, e := json.Marshal(Result{Kind: "shell"})
	if e != nil {
		t.Fatal(e)
	}
	for _, key := range []string{`"started":null`, `"exitCode":null`, `"errorCode":null`, `"cleanupComplete":false`, `"outputComplete":false`} {
		if !bytes.Contains(encoded, []byte(key)) {
			t.Fatalf("mandatory field %s absent", key)
		}
	}
	if bytes.Contains(encoded, []byte(`"language"`)) {
		t.Fatal("shell language must be omitted")
	}
}

func TestTerminalResultOwnerOutputCompletion(t *testing.T) {
	for _, reason := range []struct {
		name, reason, finalReason, wantReason, wantStatus string
	}{
		{"natural_exit", "", "natural_exit", "natural_exit", "exited"},
		{"earliest_timeout", "execution_timeout", "natural_exit", "execution_timeout", "timeout"},
		{"earliest_cancel", "client_disconnected", "natural_exit", "client_disconnected", "cancelled"},
		{"earliest_shutdown", "server_shutdown", "natural_exit", "server_shutdown", "cancelled"},
		{"owner_timeout", "", "execution_timeout", "execution_timeout", "timeout"},
		{"owner_cancel", "", "client_disconnected", "client_disconnected", "cancelled"},
	} {
		t.Run(reason.name, func(t *testing.T) {
			for _, tc := range []struct {
				name, ownerError, fault     string
				cleanupComplete, wantOutput bool
				wantError                   string
			}{
				{"owner_output_incomplete", "output_incomplete", "", true, false, "output_incomplete"},
				{"control_fault", "output_incomplete", "control_protocol_invalid", true, false, "control_protocol_invalid"},
				{"engine_fault", "output_incomplete", "engine_failure", true, false, "engine_failure"},
				{"cleanup_incomplete", "output_incomplete", "", false, false, "cleanup_incomplete"},
				{"cleanup_over_control", "output_incomplete", "control_protocol_invalid", false, false, "cleanup_incomplete"},
				{"owner_complete", "", "", true, true, ""},
			} {
				t.Run(tc.name, func(t *testing.T) {
					exit := 0
					final := &message{Started: boolPtr(true), ExitCode: &exit, TerminationReason: reason.finalReason, CleanupComplete: true}
					if tc.ownerError != "" {
						final.ErrorCode = stringPtr(tc.ownerError)
					}
					// A local pipe EOF does not prove the owner's output was complete.
					base := Result{Started: boolPtr(false), CleanupComplete: tc.cleanupComplete, OutputComplete: true}
					result := terminalResult(base, final, true, reason.reason, tc.fault)
					wantStatus := reason.wantStatus
					if tc.wantError != "" {
						wantStatus = "runtime_error"
					}
					if result.Status != wantStatus || result.OutputComplete != tc.wantOutput || result.CleanupComplete != tc.cleanupComplete {
						t.Fatalf("terminal completion incorrect: %+v", result)
					}
					if (result.ErrorCode == nil) != (tc.wantError == "") || result.ErrorCode != nil && *result.ErrorCode != tc.wantError {
						t.Fatalf("error priority incorrect: %+v, want %q", result, tc.wantError)
					}
					if result.Started == nil || !*result.Started || result.ExitCode == nil || *result.ExitCode != exit || result.TerminationReason != reason.wantReason {
						t.Fatalf("terminal result lost trusted facts: %+v", result)
					}
					if result.OK() != (tc.wantError == "" && reason.wantStatus == "exited") {
						t.Fatalf("ok incorrect: %+v", result)
					}
				})
			}
		})
	}
}

func TestIncompleteObservationPreservesOutputFacts(t *testing.T) {
	for _, tc := range []struct {
		name, ownerError                     string
		stderrEOF, missingStderr, wantOutput bool
	}{
		{"dual_eof", "", true, false, true},
		{"stderr_read_error", "", false, false, false},
		{"missing_stderr", "", false, true, false},
		{"owner_output_incomplete", "output_incomplete", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capturePipe := func(payload string, eof bool) *captureState {
				r, w, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { r.Close(); w.Close() })
				if _, err := w.Write([]byte(payload)); err != nil {
					t.Fatal(err)
				}
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
				if !eof {
					if err := r.Close(); err != nil {
						t.Fatal(err)
					}
					if _, err := r.Read(make([]byte, 1)); err == nil || errors.Is(err, io.EOF) {
						t.Fatalf("fixture did not produce a real read error: %v", err)
					}
				}
				state := &captureState{}
				done := make(chan capture, 1)
				drainInto(r, state, done)
				if captured := <-done; captured.complete != eof {
					t.Fatalf("unexpected pipe completion: %+v", captured)
				}
				return state
			}
			exit := 0
			final := &message{Started: boolPtr(true), ExitCode: &exit, TerminationReason: "natural_exit", CleanupComplete: true}
			if tc.ownerError != "" {
				final.ErrorCode = stringPtr(tc.ownerError)
			}
			o := &observation{
				lifecycle: &lifecycle{startReleased: true, reason: "natural_exit"},
				stdout:    capturePipe("stdout\n", true), started: true, final: final,
			}
			if !tc.missingStderr {
				o.stderr = capturePipe("stderr\n", tc.stderrEOF)
			}
			result := o.incomplete("observed-exit", Resolved{Request: Request{Kind: "shell", Timeout: 1}}, "")
			if result.OutputComplete != tc.wantOutput || result.Stdout != "stdout\n" || result.StderrTruncated || result.StdoutTruncated {
				t.Fatalf("output facts were lost: %+v", result)
			}
			if tc.stderrEOF && result.Stderr != "stderr\n" {
				t.Fatalf("stderr facts were lost: %+v", result)
			}
			if result.Started == nil || !*result.Started || result.ExitCode == nil || *result.ExitCode != 0 || result.TerminationReason != "natural_exit" {
				t.Fatalf("trusted exit facts were lost: %+v", result)
			}
			if result.CleanupComplete || result.Status != "runtime_error" || result.ErrorCode == nil || *result.ErrorCode != "cleanup_incomplete" || result.OK() {
				t.Fatalf("incomplete cleanup was reported as success: %+v", result)
			}
		})
	}
}

func TestOutputDrainsAfterRawByteLimit(t *testing.T) {
	r, w, e := os.Pipe()
	if e != nil {
		t.Fatal(e)
	}
	done := make(chan capture, 1)
	readerExited, writerExited := make(chan struct{}), make(chan struct{})
	written := make(chan error, 1)
	t.Cleanup(func() {
		r.Close()
		w.Close()
		for _, exited := range []<-chan struct{}{readerExited, writerExited} {
			select {
			case <-exited:
			case <-time.After(3 * time.Second):
				t.Error("output worker did not exit")
			}
		}
	})
	go func() {
		defer close(readerExited)
		drain(r, done)
	}()
	raw := bytes.Repeat([]byte{0xff}, OutputLimit+32768)
	go func() {
		defer close(writerExited)
		_, err := w.Write(raw)
		w.Close()
		written <- err
	}()
	var captured capture
	select {
	case captured = <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("output drain exceeded its bound")
	}
	select {
	case err := <-written:
		if err != nil {
			t.Fatal("large output write failed:", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("output writer exceeded its bound")
	}
	if !captured.complete || !captured.truncated || !bytes.Equal(captured.bytes, raw[:OutputLimit]) {
		t.Fatal("raw output accounting incorrect")
	}
}

func TestOutputReadError(t *testing.T) {
	for _, method := range []string{"drain", "drainInto"} {
		t.Run(method, func(t *testing.T) {
			for _, fixture := range []string{"directory", "closed_file", "regular_file", "pipe"} {
				t.Run(fixture, func(t *testing.T) {
					payload := []byte("complete output\n")
					var reader *os.File
					var err error
					switch fixture {
					case "directory":
						reader, err = os.Open(t.TempDir())
					case "closed_file", "regular_file":
						reader, err = os.CreateTemp(t.TempDir(), "output-")
						if err != nil {
							t.Fatal(err)
						}
						t.Cleanup(func() { reader.Close() })
						if _, err = reader.Write(payload); err != nil {
							t.Fatal(err)
						}
						if _, err = reader.Seek(0, io.SeekStart); err != nil {
							t.Fatal(err)
						}
						if fixture == "closed_file" {
							err = reader.Close()
						}
					case "pipe":
						var writer *os.File
						reader, writer, err = os.Pipe()
						if err != nil {
							t.Fatal(err)
						}
						t.Cleanup(func() { reader.Close(); writer.Close() })
						if _, err = writer.Write(payload); err != nil {
							t.Fatal(err)
						}
						err = writer.Close()
					}
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { reader.Close() })
					wantComplete := fixture == "regular_file" || fixture == "pipe"
					if !wantComplete {
						if _, err := reader.Read(make([]byte, 1)); err == nil || errors.Is(err, io.EOF) {
							t.Fatalf("negative fixture did not produce a real non-EOF read failure: %v", err)
						}
					}
					done := make(chan capture, 1)
					state := &captureState{}
					if method == "drain" {
						drain(reader, done)
					} else {
						drainInto(reader, state, done)
					}
					captured := <-done
					wantBytes := payload
					if !wantComplete {
						wantBytes = nil
					}
					if captured.complete != wantComplete || captured.truncated || !bytes.Equal(captured.bytes, wantBytes) {
						t.Fatalf("read completion confused an error with EOF: %+v", captured)
					}
					if method == "drainInto" {
						snapshot := state.snapshot()
						if snapshot.complete != captured.complete || snapshot.truncated != captured.truncated || !bytes.Equal(snapshot.bytes, captured.bytes) {
							t.Fatalf("drainInto state lost read facts: %+v", snapshot)
						}
					}
					exit := 0
					final := &message{Started: boolPtr(true), ExitCode: &exit, TerminationReason: "natural_exit", CleanupComplete: true}
					r := terminalResult(Result{Started: boolPtr(false), CleanupComplete: true, OutputComplete: captured.complete}, final, true, "", "")
					if r.OutputComplete != wantComplete || r.Started == nil || !*r.Started || r.ExitCode == nil || *r.ExitCode != 0 || r.TerminationReason != "natural_exit" || !r.CleanupComplete {
						t.Fatalf("terminal result lost trusted facts: %+v", r)
					}
					if !wantComplete {
						if r.Status != "runtime_error" || r.ErrorCode == nil || *r.ErrorCode != "output_incomplete" || r.OK() {
							t.Fatalf("exit zero hid a real read failure: %+v", r)
						}
					} else if r.Status != "exited" || r.ErrorCode != nil || !r.OK() {
						t.Fatalf("successful EOF was rejected: %+v", r)
					}
				})
			}
		})
	}
}
