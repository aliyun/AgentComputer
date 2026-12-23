package executor

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"agentcomputer/internal/config"
)

func TestVersionParsers(t *testing.T) {
	byName := map[string]LocalLanguageSpec{}
	for _, s := range languageSpecs {
		byName[s.Name] = s
	}

	if got := byName["python"].VersionParser("Python 3.12.1"); got != "3.12.1" {
		t.Errorf("python parser got %q", got)
	}
	if got := byName["python"].VersionParser("garbage"); got != "" {
		t.Errorf("python parser should return empty, got %q", got)
	}
	if got := byName["javascript"].VersionParser("v20.10.0\n"); got != "20.10.0" {
		t.Errorf("node parser got %q", got)
	}
	if got := byName["golang"].VersionParser("go version go1.25.0 darwin/arm64"); got != "1.25.0" {
		t.Errorf("go parser got %q", got)
	}
	if got := byName["golang"].VersionParser("no version here"); got != "" {
		t.Errorf("go parser should return empty, got %q", got)
	}
}

func TestProbeGoVersion(t *testing.T) {
	spec, _ := findLanguageSpec("golang")
	for _, tc := range []struct{ output, want string }{
		{"go version go1.26.10 linux/amd64", "1.26.10"},
		{"go version go1.26.10-X:nodwarf5 linux/amd64", "1.26.10"},
		{"go version go1.26rc1-X:nodwarf5,jsonv2 linux/amd64", "1.26rc1"},
		{"go version gononsense-X:nodwarf5 linux/amd64", ""},
		{"go version go1.26.10-X:! linux/amd64", ""},
	} {
		got, missing := probeLanguage(context.Background(), spec, func(context.Context, []string) (string, string, int, error) {
			return tc.output, "", 0, nil
		})
		if got != tc.want || missing {
			t.Errorf("probe %q = %q (missing=%t), want %q", tc.output, got, missing, tc.want)
		}
	}
}

func TestCheckLanguageInstalled(t *testing.T) {
	var goSpec LocalLanguageSpec
	for _, s := range languageSpecs {
		if s.Name == "golang" {
			goSpec = s
		}
	}
	if _, ok := CheckLanguageInstalled(goSpec); !ok {
		t.Error("expected go to be installed in test environment")
	}

	missing := LocalLanguageSpec{
		Command:       "definitely-not-a-real-binary-xyz",
		VersionArgs:   []string{"--version"},
		VersionParser: func(string) string { return "" },
	}
	if _, ok := CheckLanguageInstalled(missing); ok {
		t.Error("expected missing binary to report not installed")
	}
}

func TestDetectLocal(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	d := NewLanguageDetector(cfg)

	langs := d.Detect()
	if len(langs) == 0 {
		t.Fatal("expected at least one local language detected")
	}
	for _, l := range langs {
		if l.Source != "local" {
			t.Errorf("expected source local, got %q", l.Source)
		}
	}

	names := d.DetectNames()
	// must be sorted
	for i := 1; i < len(names); i++ {
		if names[i-1] > names[i] {
			t.Errorf("names not sorted: %v", names)
		}
	}
}

func TestHostDetectionIsFixedAndReadOnly(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	newExecutor := func() *CodeExecutor {
		t.Helper()
		code, err := NewCodeExecutor(cfg, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return code
	}
	install := func(name, script string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if got := newExecutor().LanguageInventory().Status; got != LanguagesUnavailable {
		t.Fatalf("empty PATH: %s", got)
	}
	install("ruby", "exit 0\n")
	install("node", "printf 'bogus\\n'\n")
	if got := newExecutor().LanguageInventory(); got.Status != LanguagesFailed || !slices.Equal(got.FailedCommands, []string{"node"}) {
		t.Fatalf("invalid version result: %+v", got)
	}
	install("python3", `[ "$#" = 1 ] && [ "$1" = --version ] && printf 'Python 3.12.1\n' >&2`+"\n")
	code := newExecutor()
	if err := os.Remove(filepath.Join(bin, "python3")); err != nil {
		t.Fatal(err)
	}
	if got := code.LanguageInventory(); got.Status != LanguagesReady || !slices.Equal(got.Names(), []string{"python"}) {
		t.Fatalf("lookup reprobed or added non-product commands: %+v", got)
	}
	if got := newExecutor().LanguageInventory(); got.Status != LanguagesFailed || len(got.Languages) != 0 {
		t.Fatalf("new environment reused an old scan: %+v", got)
	}
}

func TestDetectDocker(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	d := NewLanguageDetector(cfg)

	if inventory := d.Inventory(); inventory.Status != LanguagesPending || len(inventory.Languages) != 0 {
		t.Fatalf("standalone Docker lookup used declarations: %+v", inventory)
	}
}

func TestGolangPrepareCommand(t *testing.T) {
	var goSpec LocalLanguageSpec
	for _, s := range languageSpecs {
		if s.Name == "golang" {
			goSpec = s
		}
	}
	if goSpec.PrepareCommand == nil {
		t.Fatal("golang spec should have PrepareCommand")
	}

	args, env, cleanup, err := goSpec.PrepareCommand("package main\nfunc main(){}")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer cleanup()

	if len(args) < 2 || args[0] != "run" {
		t.Errorf("unexpected args %v", args)
	}
	foundCache := false
	for _, e := range env {
		if len(e) >= 8 && e[:8] == "GOCACHE=" {
			foundCache = true
		}
	}
	if !foundCache {
		t.Error("expected GOCACHE in env")
	}
}
