package execsupervisor

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
)

const outputToken = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"

func writeOutput(t *testing.T, writer io.Writer, text string) {
	t.Helper()
	if n, err := io.WriteString(writer, text); n != len(text) || err != nil {
		t.Fatalf("write consumed %d/%d bytes: %v", n, len(text), err)
	}
}

func TestOutputCompletionChunks(t *testing.T) {
	for _, code := range []int{0, 1, 23, 125, 137, 255} {
		text := "ordinary\x1estderr\n" + Completion(outputToken, code)
		for split := 0; split <= len(text); split++ {
			o := NewOutput(outputToken)
			writeOutput(t, o.Stdout, "stdout")
			writeOutput(t, o.Stderr, text[:split])
			writeOutput(t, o.Stderr, text[split:])
			stdout, stderr, confirmed := o.Finish(code)
			if stdout != "stdout" || stderr != "ordinary\x1estderr\n" || !confirmed {
				t.Fatalf("code=%d split=%d: %q, %q, %v", code, split, stdout, stderr, confirmed)
			}
		}
	}
}

func TestOutputBackgroundChunksAndFreeze(t *testing.T) {
	for _, code := range []int{0, 7, 125, 255} {
		text := "foreground-error" + Background(outputToken, code) + "background-error"
		for chunk := 1; chunk <= len(text); chunk++ {
			o := NewOutput(outputToken)
			stdoutText := "foreground-output" + Background(outputToken, code) + "background-output"
			for start := 0; start < len(stdoutText); start += chunk {
				writeOutput(t, o.Stdout, stdoutText[start:min(start+chunk, len(stdoutText))])
			}
			for start := 0; start < len(text); start += chunk {
				writeOutput(t, o.Stderr, text[start:min(start+chunk, len(text))])
			}
			select {
			case actual := <-o.Background:
				if actual != code {
					t.Fatalf("background code=%d, want %d", actual, code)
				}
			default:
				t.Fatalf("chunk=%d: background not announced", chunk)
			}
			stdout, stderr := o.Snapshot()
			if stdout != "foreground-output" || stderr != "foreground-error" {
				t.Fatalf("chunk=%d: snapshot=%q, %q", chunk, stdout, stderr)
			}
			writeOutput(t, o.Stdout, strings.Repeat("late stdout", 10000))
			writeOutput(t, o.Stderr, Background(outputToken, code)+"late stderr"+Completion(outputToken, code))
			out, errout, confirmed := o.Finish(code)
			if out != stdout || errout != stderr || !confirmed {
				t.Fatalf("frozen finish=%q, %q, %v", out, errout, confirmed)
			}
			select {
			case duplicate := <-o.Background:
				t.Fatalf("duplicate background notification: %d", duplicate)
			default:
			}
		}
	}
}

func TestOutputBackgroundCheckpointArrivalOrder(t *testing.T) {
	for _, order := range []string{"stderr-before-stdout", "stdout-before-stderr"} {
		t.Run(order, func(t *testing.T) {
			o := NewOutput(outputToken)
			first, second := o.Stderr, o.Stdout
			if order == "stdout-before-stderr" {
				first, second = o.Stdout, o.Stderr
			}
			writeOutput(t, first, "first foreground"+Background(outputToken, 17)+"first background")
			select {
			case code := <-o.Background:
				t.Fatalf("single checkpoint announced background: %d", code)
			default:
			}
			// Foreground bytes may still be pending in the other OS/Docker pipe.
			writeOutput(t, second, "pending foreground PID=123\n")
			stdout, stderr := o.Snapshot()
			wantOut, wantErr := "pending foreground PID=123\n", "first foreground"
			if order == "stdout-before-stderr" {
				wantOut, wantErr = wantErr, wantOut
			}
			if stdout != wantOut || stderr != wantErr {
				t.Fatalf("pending foreground lost: %q, %q", stdout, stderr)
			}
			// Completion may also reach stderr before stdout's checkpoint.
			if order == "stderr-before-stdout" {
				writeOutput(t, o.Stderr, Completion(outputToken, 17))
			}
			writeOutput(t, second, Background(outputToken, 17)+"second background")
			select {
			case code := <-o.Background:
				if code != 17 {
					t.Fatalf("background code=%d", code)
				}
			default:
				t.Fatal("matching checkpoints did not announce background")
			}
			if order == "stdout-before-stderr" {
				writeOutput(t, o.Stderr, Completion(outputToken, 17))
			}
			if stdout, stderr := o.Snapshot(); stdout != wantOut || stderr != wantErr {
				t.Fatalf("snapshot changed after handoff: %q, %q", stdout, stderr)
			}
			stdout, stderr, confirmed := o.Finish(17)
			if stdout != wantOut || stderr != wantErr || !confirmed {
				t.Fatalf("frozen finish=%q, %q, %v", stdout, stderr, confirmed)
			}
		})
	}
}

func TestOutputBackgroundRequiresMatchingCheckpoints(t *testing.T) {
	for _, test := range []struct {
		name          string
		first, second []int
	}{
		{"single", []int{17}, nil},
		{"duplicate single", []int{17, 17}, nil},
		{"mismatch", []int{17}, []int{23}},
		{"mismatch then matching", []int{17}, []int{23, 17}},
		{"conflicting duplicate", []int{17, 23}, []int{17}},
		{"conflicting duplicate then matching", []int{17, 23, 17}, []int{17}},
	} {
		for _, firstStream := range []string{"stdout", "stderr"} {
			t.Run(test.name+"/"+firstStream, func(t *testing.T) {
				o := NewOutput(outputToken)
				first, second := o.Stdout, o.Stderr
				if firstStream == "stderr" {
					first, second = o.Stderr, o.Stdout
				}
				for _, code := range test.first {
					writeOutput(t, first, Background(outputToken, code))
				}
				for _, code := range test.second {
					writeOutput(t, second, Background(outputToken, code))
				}
				writeOutput(t, o.Stderr, Completion(outputToken, 17))
				_, _, confirmed := o.Finish(17)
				if !confirmed {
					t.Fatal("final Completion not parsed")
				}
				select {
				case code := <-o.Background:
					t.Fatalf("invalid checkpoint pair announced background: %d", code)
				default:
				}
			})
		}
	}
}

func TestOutputInvalidFramesRemainText(t *testing.T) {
	for _, prefix := range []string{"\x1eagentcomputer-background:", "\x1eagentcomputer-exec:"} {
		for _, value := range []string{"", "-1", "256", "999", "+1", "1x", "1:2", "1234", "1\n", strings.Repeat("0", 100000)} {
			text := "before" + prefix + outputToken + ":" + value + "\x1fafter"
			o := NewOutput(outputToken)
			for start := 0; start < len(text); start += 7 {
				writeOutput(t, o.Stderr, text[start:min(start+7, len(text))])
				if len(o.stderr.tail) > len(o.prefixes[0])+4 {
					t.Fatal("unbounded parser tail")
				}
			}
			_, stderr, confirmed := o.Finish(0)
			if stderr != text[:min(retainedOutput, len(text))] || confirmed {
				t.Fatalf("invalid value %q altered or confirmed", value[:min(20, len(value))])
			}
			select {
			case code := <-o.Background:
				t.Fatalf("invalid frame announced %d", code)
			default:
			}
		}
	}
}

func TestOutputForeignAndIncompleteFrames(t *testing.T) {
	texts := []string{
		Background("OTHER", 0) + Completion("OTHER", 0),
		"text\x1e",
		"text\x1eagentcomputer-",
		"text\x1eagentcomputer-background:" + outputToken + ":23",
		"text\x1eagentcomputer-exec:" + outputToken + ":0",
		"\x1e\x1eordinary\x1f",
	}
	for _, text := range texts {
		for _, stream := range []string{"stdout", "stderr"} {
			o := NewOutput(outputToken)
			writer := o.Stdout
			if stream == "stderr" {
				writer = o.Stderr
			}
			for _, b := range []byte(text) {
				writeOutput(t, writer, string([]byte{b}))
			}
			stdout, stderr, confirmed := o.Finish(0)
			if stdout+stderr != text || confirmed {
				t.Fatalf("%s lost bytes: %q, %q; expected %q", stream, stdout, stderr, text)
			}
		}
	}
}

func TestOutputFinalReceipt(t *testing.T) {
	for _, test := range []struct {
		name, text, want string
		confirmed        bool
	}{
		{"missing", "ordinary", "ordinary", false},
		{"mismatch", "ordinary" + Completion(outputToken, 125), "ordinary", false},
		{"trailing text", Completion(outputToken, 0) + "ordinary", "ordinary", false},
		{"trailing partial frame", Completion(outputToken, 0) + "\x1e", "\x1e", false},
		{"last receipt wins", Completion(outputToken, 125) + "ordinary" + Completion(outputToken, 0), "ordinary", true},
		{"nested start", "\x1eagentcomputer-exec:" + Completion(outputToken, 0), "\x1eagentcomputer-exec:", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			o := NewOutput(outputToken)
			writeOutput(t, o.Stderr, test.text)
			_, stderr, confirmed := o.Finish(0)
			if stderr != test.want || confirmed != test.confirmed {
				t.Fatalf("got %q, %v; want %q, %v", stderr, confirmed, test.want, test.confirmed)
			}
			_, again, confirmedAgain := o.Finish(0)
			if again != stderr || confirmedAgain != confirmed {
				t.Fatal("Finish is not idempotent")
			}
		})
	}
}

func TestOutputBoundedOverflow(t *testing.T) {
	for _, background := range []bool{false, true} {
		o := NewOutput(outputToken)
		large := strings.Repeat("x", retainedOutput*4)
		writeOutput(t, o.Stdout, large)
		writeOutput(t, o.Stderr, large)
		if background {
			writeOutput(t, o.Stderr, Background(outputToken, 23))
			writeOutput(t, o.Stdout, Background(outputToken, 23))
			select {
			case code := <-o.Background:
				if code != 23 {
					t.Fatalf("background code=%d", code)
				}
			default:
				t.Fatal("matching checkpoints did not announce background")
			}
		}
		if stdout, stderr := o.Snapshot(); stdout != large[:retainedOutput] || stderr != stdout {
			t.Fatalf("snapshot exceeded retention or lost bytes: %d, %d", len(stdout), len(stderr))
		}
		writeOutput(t, o.Stdout, large)
		writeOutput(t, o.Stderr, large+Completion(outputToken, 23))
		stdout, stderr, confirmed := o.Finish(23)
		if stdout != large[:retainedOutput] || stderr != stdout || !confirmed {
			t.Fatalf("overflow lost receipt or retained bytes: %d, %d, %v", len(stdout), len(stderr), confirmed)
		}
		if cap(o.stdout.data) != retainedOutput || cap(o.stderr.data) != retainedOutput {
			t.Fatal("output grew beyond retention limit")
		}
	}
}

func TestOutputConcurrentWritersAndSnapshot(t *testing.T) {
	o := NewOutput(outputToken)
	var wg sync.WaitGroup
	for _, writer := range []io.Writer{o.Stdout, o.Stdout, o.Stderr, o.Stderr} {
		wg.Add(1)
		go func(writer io.Writer) {
			defer wg.Done()
			for i := 0; i < 1000; i++ {
				_, _ = fmt.Fprint(writer, "text\n")
				o.Snapshot()
			}
		}(writer)
	}
	wg.Wait()
	for _, writer := range []io.Writer{o.Stdout, o.Stderr} {
		wg.Add(1)
		go func(writer io.Writer) {
			defer wg.Done()
			_, _ = io.WriteString(writer, Background(outputToken, 17)+"immediate background output")
		}(writer)
	}
	wg.Wait()
	select {
	case code := <-o.Background:
		if code != 17 {
			t.Fatalf("background code=%d", code)
		}
	default:
		t.Fatal("matching checkpoints did not announce background")
	}
	stdout, stderr := o.Snapshot()
	if stdout != strings.Repeat("text\n", 2000) || stderr != stdout {
		t.Fatal("concurrent output lost bytes or handoff included descendant output")
	}
	for _, writer := range []io.Writer{o.Stdout, o.Stderr} {
		wg.Add(1)
		go func(writer io.Writer) {
			defer wg.Done()
			for i := 0; i < 1000; i++ {
				_, _ = fmt.Fprint(writer, "late\n")
				out, errout := o.Snapshot()
				if out != stdout || errout != stderr {
					t.Error("background snapshot changed")
				}
			}
		}(writer)
	}
	wg.Wait()
	writeOutput(t, o.Stderr, Completion(outputToken, 17))
	out, errout, confirmed := o.Finish(17)
	if out != stdout || errout != stderr || !confirmed {
		t.Fatal("concurrent background drain changed result")
	}
}

func TestBackgroundFrame(t *testing.T) {
	if got := Background("TOKEN", 23); got != "\x1eagentcomputer-background:TOKEN:23\x1f" {
		t.Fatalf("incorrect protocol frame: %q", got)
	}
}
