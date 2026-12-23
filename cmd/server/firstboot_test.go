package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"agentcomputer/internal/config"
	"agentcomputer/internal/restricted"
	"agentcomputer/internal/settings"
	"agentcomputer/internal/storage"
)

func firstBootDeps() executionModeDependencies {
	return executionModeDependencies{
		platform: "linux",
		dockerSupport: func(context.Context) (bool, string) {
			return true, ""
		},
		resolveRestricted: func(c config.RestrictedExecConfig) (config.RestrictedExecConfig, error) {
			return c, nil
		},
		newRestricted: func(config.RestrictedExecConfig) (*restricted.Runner, error) {
			return nil, nil
		},
		probeRestricted: func(context.Context, *restricted.Runner) error {
			return nil
		},
	}
}

func stageFirstBootMarker(t *testing.T, layout config.InstallationContext) string {
	t.Helper()
	marker := filepath.Join(layout.ConfigDir, "init.pending")
	if err := storage.CreatePrivateFile(marker, nil); err != nil {
		t.Fatal(err)
	}
	return marker
}

func requireFirstBootStorage(t *testing.T, layout config.InstallationContext, loc settings.Location) string {
	t.Helper()
	for _, path := range []string{loc.DatabasePath, loc.DatabasePath + ".initialized", loc.KeyPath, filepath.Join(layout.ConfigDir, "token")} {
		if exists, err := storage.Exists(path); err != nil || !exists {
			t.Fatalf("expected %s to exist after first-boot initialization (err=%v)", path, err)
		}
	}
	token, err := config.ReadToken(filepath.Join(layout.ConfigDir, "token"))
	if err != nil || token == "" {
		t.Fatalf("expected a usable token after first-boot initialization: %v", err)
	}
	return token
}

func TestFirstBootWithoutMarkerKeepsStorageUntouched(t *testing.T) {
	layout, loc := bootstrapLayout(t)
	if err := initializeFirstBootIfPendingWithModes(layout, loc, firstBootDeps()); err != nil {
		t.Fatal(err)
	}
	if exists, err := storage.Exists(loc.DatabasePath); err != nil || exists {
		t.Fatal("startup without the marker must not initialize storage")
	}
}

func TestFirstBootInitializesPristineInstanceOnce(t *testing.T) {
	layout, loc := bootstrapLayout(t)
	marker := stageFirstBootMarker(t, layout)
	if err := initializeFirstBootIfPendingWithModes(layout, loc, firstBootDeps()); err != nil {
		t.Fatal(err)
	}
	token := requireFirstBootStorage(t, layout, loc)
	if _, err := os.Lstat(marker); !os.IsNotExist(err) {
		t.Fatal("marker must be consumed after successful initialization")
	}
	if err := initializeFirstBootIfPendingWithModes(layout, loc, firstBootDeps()); err != nil {
		t.Fatal(err)
	}
	again, err := config.ReadToken(filepath.Join(layout.ConfigDir, "token"))
	if err != nil || again != token {
		t.Fatal("second startup must not reinitialize or rotate the token")
	}
}

func TestFirstBootPartialStateFailsClosed(t *testing.T) {
	for _, residue := range []string{"key", "lock", "initialized"} {
		t.Run(residue, func(t *testing.T) {
			layout, loc := bootstrapLayout(t)
			marker := stageFirstBootMarker(t, layout)
			var path string
			switch residue {
			case "key":
				path = loc.KeyPath
			case "lock":
				path = loc.DatabasePath + ".lock"
			case "initialized":
				path = loc.DatabasePath + ".initialized"
			}
			if err := storage.CreatePrivateFile(path, []byte("residue")); err != nil {
				t.Fatal(err)
			}
			if err := initializeFirstBootIfPendingWithModes(layout, loc, firstBootDeps()); err == nil {
				t.Fatal("partial storage state must fail closed")
			}
			if exists, err := storage.Exists(marker); err != nil || !exists {
				t.Fatal("marker must be preserved for owner-confirmed recovery")
			}
			if exists, err := storage.Exists(loc.DatabasePath); err != nil || exists {
				t.Fatal("partial state must not be initialized over")
			}
		})
	}
}

func TestFirstBootCompleteStorageConsumesMarker(t *testing.T) {
	layout, loc := bootstrapLayout(t)
	if err := initFactorySettingsWithModes(layout, loc, false, firstBootDeps()); err != nil {
		t.Fatal(err)
	}
	token := requireFirstBootStorage(t, layout, loc)
	marker := stageFirstBootMarker(t, layout)
	if err := initializeFirstBootIfPendingWithModes(layout, loc, firstBootDeps()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(marker); !os.IsNotExist(err) {
		t.Fatal("marker must be consumed when storage is already complete")
	}
	again, err := config.ReadToken(filepath.Join(layout.ConfigDir, "token"))
	if err != nil || again != token {
		t.Fatal("consuming the marker must not rotate the token")
	}
}

func TestFirstBootUnsafeMarkerFailsClosed(t *testing.T) {
	layout, loc := bootstrapLayout(t)
	marker := filepath.Join(layout.ConfigDir, "init.pending")
	if err := os.WriteFile(marker, nil, 0644); err != nil {
		t.Fatal(err)
	}
	if err := initializeFirstBootIfPendingWithModes(layout, loc, firstBootDeps()); err == nil {
		t.Fatal("a world-readable marker must not authorize initialization")
	}
	if exists, err := storage.Exists(loc.DatabasePath); err != nil || exists {
		t.Fatal("unsafe marker must not initialize storage")
	}
}

func TestFirstBootInstancesGetUniqueCredentials(t *testing.T) {
	layoutA, locA := bootstrapLayout(t)
	layoutB, locB := bootstrapLayout(t)
	stageFirstBootMarker(t, layoutA)
	stageFirstBootMarker(t, layoutB)
	if err := initializeFirstBootIfPendingWithModes(layoutA, locA, firstBootDeps()); err != nil {
		t.Fatal(err)
	}
	if err := initializeFirstBootIfPendingWithModes(layoutB, locB, firstBootDeps()); err != nil {
		t.Fatal(err)
	}
	tokenA := requireFirstBootStorage(t, layoutA, locA)
	tokenB := requireFirstBootStorage(t, layoutB, locB)
	if tokenA == tokenB {
		t.Fatal("instances initialized from the same image state must not share a token")
	}
	keyA, err := os.ReadFile(locA.KeyPath)
	if err != nil {
		t.Fatal(err)
	}
	keyB, err := os.ReadFile(locB.KeyPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(keyA) == string(keyB) {
		t.Fatal("instances must not share a Secrets master key")
	}
}