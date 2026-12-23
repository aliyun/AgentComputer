package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentcomputer/internal/storage"
)

func TestLegacySettingsValidationRedactsRejectedValues(t *testing.T) {
	layout, location := bootstrapLayout(t)
	path := filepath.Join(layout.ConfigDir, "legacy.json")
	const privateValue = "fixture-private-config-value"
	body := []byte(`{"docker_execution":{"ports":["` + privateValue + `"]}}`)
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	err := migrateLegacySettings(context.Background(), path, location, true)
	if err == nil || strings.Contains(err.Error(), privateValue) {
		t.Fatalf("migration must reject invalid values without echoing them: %v", err)
	}
	if after := readBootstrapFixture(t, path); !bytes.Equal(after, body) {
		t.Fatal("failed migration rewrote its input")
	}
	for _, path := range []string{location.DatabasePath, location.KeyPath} {
		if exists, err := storage.Exists(path); err != nil || exists {
			t.Fatalf("failed validation initialized shared storage: exists=%v error=%v", exists, err)
		}
	}
}
