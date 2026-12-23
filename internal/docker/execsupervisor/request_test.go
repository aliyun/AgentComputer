package execsupervisor

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func validRequest() Request {
	return Request{Args: []string{"command"}, Deadline: time.Now().Add(time.Minute)}
}

func TestRequestFraming(t *testing.T) {
	request := validRequest()
	data, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "cancel", "\n"} {
		t.Run("suffix_"+suffix, func(t *testing.T) {
			parsed, reader, err := readRequest(bytes.NewBufferString(string(data) + "\n" + suffix))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(parsed.Args, request.Args) || !parsed.Deadline.Equal(request.Deadline) {
				t.Fatalf("request changed: %#v", parsed)
			}
			remainder, err := io.ReadAll(reader)
			if err != nil || string(remainder) != suffix {
				t.Fatalf("control bytes = %q, %v", remainder, err)
			}
		})
	}
	for _, input := range []string{"", string(data), "not json\n", "null\n", "{}\n", "{} {}\n", `{"args":["x"],"deadline":"bad"}` + "\n"} {
		if _, _, err := readRequest(strings.NewReader(input)); err == nil {
			t.Fatalf("accepted invalid request %q", input)
		}
	}
}

func TestValidateRequest(t *testing.T) {
	tests := []struct {
		name   string
		change func(*Request)
	}{
		{"missing deadline", func(r *Request) { r.Deadline = time.Time{} }},
		{"short token", func(r *Request) { r.Token = "short" }},
		{"invalid token", func(r *Request) { r.Token = strings.Repeat("A", 25) + "\n" }},
		{"missing args", func(r *Request) { r.Args = nil }},
		{"empty executable", func(r *Request) { r.Args = []string{""} }},
		{"NUL argument", func(r *Request) { r.Args = []string{"x\x00"} }},
		{"missing file", func(r *Request) { r.Args = []string{"x", fileArgument + "missing"} }},
		{"invalid env", func(r *Request) { r.Env = []string{"NO_EQUALS"} }},
		{"empty env name", func(r *Request) { r.Env = []string{"=value"} }},
		{"NUL env", func(r *Request) { r.Env = []string{"X=\x00"} }},
		{"unknown env mode", func(r *Request) { r.EnvMode = "merge" }},
		{"replace with files", func(r *Request) {
			r.EnvMode, r.Files = EnvReplace, map[string]string{"main.go": "source"}
		}},
		{"relative working dir", func(r *Request) { r.WorkingDir = "relative" }},
		{"NUL working dir", func(r *Request) { r.WorkingDir = "/tmp/\x00" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r := validRequest()
			test.change(&r)
			if err := validateRequest(r); err == nil {
				t.Fatal("accepted invalid request")
			}
		})
	}
	for _, name := range []string{"", ".", "..", "../escape", "/absolute", "a/b", `a\b`, "a..b", "a\x00b"} {
		t.Run("filename_"+name, func(t *testing.T) {
			r := validRequest()
			r.Files = map[string]string{name: "source"}
			if err := validateRequest(r); err == nil {
				t.Fatalf("accepted unsafe filename %q", name)
			}
		})
	}
	r := validRequest()
	r.Files = map[string]string{"main.go": "source", "name with spaces.py": "source"}
	r.Args = append(r.Args, fileArgument+"main.go", "prefix"+fileArgument+"not-a-placeholder")
	r.Env = []string{"X=one=two", "EMPTY="}
	r.EnvMode, r.WorkingDir = EnvInherit, "/work dir"
	if err := validateRequest(r); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareReplaceUsesExactEnvironment(t *testing.T) {
	t.Setenv("AGENT_COMPUTER_EXEC_INHERITED", "inherited")
	for _, env := range [][]string{nil, {}, {"B=2", "A=1"}} {
		r := validRequest()
		r.EnvMode, r.Env, r.WorkingDir = EnvReplace, env, "/work"
		prepared, err := prepareRequest(r)
		if err != nil {
			t.Fatal(err)
		}
		// A nil slice would make os/exec inherit the supervisor environment.
		if prepared.env == nil || len(prepared.env) != len(env) || (len(env) > 0 && !reflect.DeepEqual(prepared.env, env)) {
			t.Fatalf("replace env = %#v, want exactly %#v", prepared.env, env)
		}
		if prepared.workingDir != "/work" || prepared.stagingDir != "" {
			t.Fatalf("dirs = %q, %q", prepared.workingDir, prepared.stagingDir)
		}
	}
}

func TestPrepareInheritAppliesOverridesAndPWD(t *testing.T) {
	t.Setenv("AGENT_COMPUTER_EXEC_INHERITED", "inherited")
	t.Setenv("PWD", "/supervisor")
	r := validRequest()
	r.Env = []string{"AGENT_COMPUTER_EXEC_INHERITED=override", "EMPTY="}
	r.WorkingDir = "/work"
	prepared, err := prepareRequest(r)
	if err != nil {
		t.Fatal(err)
	}
	env := environmentMap(prepared.env)
	if env["AGENT_COMPUTER_EXEC_INHERITED"] != "override" || env["PWD"] != "/work" || prepared.workingDir != "/work" {
		t.Fatalf("inherit env = %#v, dir=%q", env, prepared.workingDir)
	}
	if value, ok := env["EMPTY"]; !ok || value != "" {
		t.Fatalf("empty override lost: %#v", env)
	}
	// Without a working directory the supervisor's PWD stays as it was.
	r.WorkingDir = ""
	prepared, err = prepareRequest(r)
	if err != nil || environmentMap(prepared.env)["PWD"] != "/supervisor" {
		t.Fatalf("PWD changed without a working dir: %v", err)
	}
}

func TestPrepareStagingIsSeparateFromWorkingDir(t *testing.T) {
	work := t.TempDir()
	r := validRequest()
	r.Args = []string{"interpreter", fileArgument + "main.py"}
	r.Files = map[string]string{"main.py": "print(1)\n"}
	r.Env = []string{"TMPDIR=/user/tmp"}
	r.WorkingDir = work
	prepared, err := prepareRequest(r)
	defer os.RemoveAll(prepared.stagingDir)
	if err != nil {
		t.Fatal(err)
	}
	if prepared.stagingDir == work || strings.HasPrefix(prepared.args[1], work) {
		t.Fatalf("staging %q overlaps working dir %q", prepared.stagingDir, work)
	}
	env := environmentMap(prepared.env)
	if env["PWD"] != work || env["TMPDIR"] != prepared.stagingDir {
		t.Fatalf("env = %#v", env)
	}
	if entries, _ := os.ReadDir(work); len(entries) != 0 {
		t.Fatalf("working dir was written: %v", entries)
	}
}

func TestPrepareFilesAndEnvironment(t *testing.T) {
	t.Setenv("AGENT_COMPUTER_EXEC_INHERITED", "inherited")
	r := validRequest()
	r.Args = []string{"interpreter", fileArgument + "main.go", "prefix" + fileArgument + "main.go"}
	r.Env = []string{"TMPDIR=/host/tmp", "GOTMPDIR=/host/go", "GOCACHE=/host/cache", "AGENT_COMPUTER_EXEC_EXTRA=extra"}
	r.Files = map[string]string{"main.go": "hello\n"}
	first, err := prepareRequest(r)
	defer os.RemoveAll(first.stagingDir)
	if err != nil {
		t.Fatal(err)
	}
	second, err := prepareRequest(r)
	defer os.RemoveAll(second.stagingDir)
	if err != nil {
		t.Fatal(err)
	}
	if first.stagingDir == second.stagingDir || !strings.HasPrefix(first.stagingDir, "/tmp/agentcomputer-exec-") {
		t.Fatalf("directories not isolated: %q, %q", first.stagingDir, second.stagingDir)
	}
	if first.args[1] != filepath.Join(first.stagingDir, "main.go") || first.args[2] != r.Args[2] || r.Args[1] != fileArgument+"main.go" {
		t.Fatalf("incorrect argument substitution: %q", first.args)
	}
	content, err := os.ReadFile(first.args[1])
	if err != nil || string(content) != "hello\n" {
		t.Fatalf("file content = %q, %v", content, err)
	}
	stat, err := os.Stat(first.args[1])
	if err != nil || stat.Mode().Perm() != 0600 {
		t.Fatalf("file permissions: %v, %v", stat, err)
	}
	env := environmentMap(first.env)
	if env["TMPDIR"] != first.stagingDir || env["GOTMPDIR"] != first.stagingDir || !strings.HasPrefix(env["GOCACHE"], first.stagingDir+"/") || env["AGENT_COMPUTER_EXEC_INHERITED"] != "inherited" || env["AGENT_COMPUTER_EXEC_EXTRA"] != "extra" {
		t.Fatalf("unexpected request environment: %#v", env)
	}
}

func TestPrepareShellPreservesEnvironment(t *testing.T) {
	t.Setenv("TMPDIR", "/original/tmp")
	t.Setenv("GOTMPDIR", "/original/go")
	t.Setenv("GOCACHE", "/original/cache")
	r := validRequest()
	r.Env = []string{"GOCACHE=/request/cache"}
	prepared, err := prepareRequest(r)
	if err != nil {
		t.Fatal(err)
	}
	env := environmentMap(prepared.env)
	if prepared.stagingDir != "" || env["TMPDIR"] != "/original/tmp" || env["GOTMPDIR"] != "/original/go" || env["GOCACHE"] != "/request/cache" {
		t.Fatalf("shell environment changed: dir=%q env=%#v", prepared.stagingDir, env)
	}
}

func environmentMap(entries []string) map[string]string {
	values := make(map[string]string)
	for _, entry := range entries {
		key, value, _ := strings.Cut(entry, "=")
		values[key] = value
	}
	return values
}
