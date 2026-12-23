package execopts

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestValidateWorkingDir(t *testing.T) {
	for _, dir := range []string{"/", "/workspace/project", "/a b/引号'\"", "/" + strings.Repeat("a", MaxWorkingDirBytes-1)} {
		if err := ValidateWorkingDir(dir); err != nil {
			t.Errorf("rejected %q: %v", dir, err)
		}
	}
	for _, dir := range []string{"", "relative", "./x", "~/x", " /leading-space", "/nul\x00", "/bad\xff", "/" + strings.Repeat("a", MaxWorkingDirBytes)} {
		var invalid *InvalidArgumentError
		if err := ValidateWorkingDir(dir); !errors.As(err, &invalid) || invalid.Field != "cwd" {
			t.Errorf("accepted %q: %v", dir, err)
		}
	}
}

func TestValidateAndCloneEnv(t *testing.T) {
	ok := map[string]string{
		"APP_ENV": "test", "_x": "", "A1": "a=b \"quoted\"\nline", "PATH": "$PATH:/app/bin",
		strings.Repeat("N", MaxEnvNameBytes): strings.Repeat("v", MaxEnvValueBytes),
	}
	got, err := ValidateAndClone(Options{WorkingDir: "/w", Env: ok}, Shell)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Env, ok) || got.WorkingDir != "/w" {
		t.Fatalf("options changed: %+v", got)
	}
	got.Env["APP_ENV"] = "mutated"
	if ok["APP_ENV"] != "test" {
		t.Fatal("clone shares the caller's map")
	}

	for name, env := range map[string]map[string]string{
		"empty name":      {"": "x"},
		"leading digit":   {"1A": "x"},
		"dash":            {"A-B": "x"},
		"equals":          {"A=B": "x"},
		"unicode name":    {"É": "x"},
		"long name":       {strings.Repeat("N", MaxEnvNameBytes+1): "x"},
		"NUL value":       {"A": "x\x00"},
		"invalid UTF-8":   {"A": "\xff"},
		"long value":      {"A": strings.Repeat("v", MaxEnvValueBytes+1)},
		"PWD reserved":    {"PWD": "/x"},
		"too many":        manyEnv(MaxEnvCount + 1),
		"total too large": largeEnv(MaxEnvTotalBytes + 1),
	} {
		t.Run(name, func(t *testing.T) {
			var invalid *InvalidArgumentError
			if _, err := ValidateAndClone(Options{Env: env}, Shell); !errors.As(err, &invalid) {
				t.Fatalf("accepted: %v", err)
			}
		})
	}
	if _, err := ValidateAndClone(Options{Env: manyEnv(MaxEnvCount)}, Shell); err != nil {
		t.Fatalf("rejected %d variables: %v", MaxEnvCount, err)
	}
	if _, err := ValidateAndClone(Options{Env: largeEnv(MaxEnvTotalBytes)}, Shell); err != nil {
		t.Fatalf("rejected exactly %d bytes: %v", MaxEnvTotalBytes, err)
	}
	if _, err := ValidateAndClone(Options{Env: map[string]string{"A": "x"}, WorkingDir: "rel"}, Shell); err == nil {
		t.Fatal("accepted relative cwd")
	}
}

func TestReservedNamesDependOnKind(t *testing.T) {
	for _, name := range []string{"TMPDIR", "GOTMPDIR", "GOCACHE"} {
		if _, err := ValidateAndClone(Options{Env: map[string]string{name: "/x"}}, Shell); err != nil {
			t.Errorf("shell rejected %s: %v", name, err)
		}
		if _, err := ValidateAndClone(Options{Env: map[string]string{name: "/x"}}, Code); err == nil {
			t.Errorf("code accepted %s", name)
		}
	}
	if _, err := ValidateAndClone(Options{Env: map[string]string{"pwd": "/x", "HOME": "/h"}}, Code); err != nil {
		t.Fatalf("names are case-sensitive and HOME is allowed: %v", err)
	}
}

func TestErrorsDoNotEchoValues(t *testing.T) {
	const secret = "PRIVATE-SECRET-VALUE"
	for _, options := range []Options{
		{Env: map[string]string{"A": secret + "\x00"}},
		{Env: map[string]string{"A": secret + strings.Repeat("x", MaxEnvValueBytes)}},
		{Env: map[string]string{secret + "-": "x"}},
		{WorkingDir: secret},
	} {
		_, err := ValidateAndClone(options, Code)
		if err == nil || strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaks the submitted value: %v", err)
		}
	}
}

func TestEmptyEnvClonesToNil(t *testing.T) {
	got, err := ValidateAndClone(Options{Env: map[string]string{}}, Shell)
	if err != nil || got.Env != nil || !got.Empty() {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestMergeEnv(t *testing.T) {
	base := []string{"B=1", "A=old", "A=base", "KEEP=yes", "malformed"}
	baseCopy := append([]string(nil), base...)
	overrides := map[string]string{"A": "override", "C": "", "Z": "a=b"}
	got := MergeEnv(base, overrides)
	want := []string{"A=override", "B=1", "C=", "KEEP=yes", "Z=a=b", "malformed"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("MergeEnv = %q, want %q", got, want)
	}
	if !reflect.DeepEqual(base, baseCopy) || len(overrides) != 3 {
		t.Fatal("MergeEnv modified its inputs")
	}
	if got := MergeEnv(nil, nil); got == nil || len(got) != 0 {
		t.Fatalf("empty merge must be a non-nil empty slice: %#v", got)
	}
}

func TestWithPWD(t *testing.T) {
	env := []string{"HOME=/home/u", "PWD=/old", "X=1"}
	if got := WithPWD(env, ""); !reflect.DeepEqual(got, env) {
		t.Fatalf("empty cwd changed env: %q", got)
	}
	got := WithPWD(env, "/new")
	if want := []string{"HOME=/home/u", "X=1", "PWD=/new"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("WithPWD = %q, want %q", got, want)
	}
	if env[1] != "PWD=/old" {
		t.Fatal("WithPWD modified its input")
	}
}

func TestEnvBytesAndList(t *testing.T) {
	env := map[string]string{"B": "22", "A": ""}
	if got := EnvBytes(env); got != len("B=22\x00")+len("A=\x00") {
		t.Fatalf("EnvBytes = %d", got)
	}
	if got := EnvList(env); !reflect.DeepEqual(got, []string{"A=", "B=22"}) {
		t.Fatalf("EnvList = %q", got)
	}
}

func manyEnv(n int) map[string]string {
	env := make(map[string]string, n)
	for i := 0; i < n; i++ {
		env["V"+strings.Repeat("_", i)] = "x"
	}
	return env
}

// largeEnv builds an env whose contract size is exactly total bytes.
func largeEnv(total int) map[string]string {
	env := map[string]string{}
	for i := 0; total > 0; i++ {
		name := "V" + strings.Repeat("_", i)
		valueLen := min(MaxEnvValueBytes, total-len(name)-2)
		env[name] = strings.Repeat("v", valueLen)
		total -= len(name) + valueLen + 2
	}
	return env
}
