package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"

	"agentcomputer/internal/config"
	"agentcomputer/internal/settings"
	"agentcomputer/internal/storage"
)

// init.pending is staged by the installer's --no-init-storage (cloud image
// distribution) and authorizes exactly one automatic storage initialization on
// the first service start. Without the marker, startup keeps failing closed on
// missing storage so a lost data disk is never mistaken for a new installation.
func initializeFirstBootIfPending(layout config.InstallationContext, loc settings.Location) error {
	return initializeFirstBootIfPendingWithModes(layout, loc, defaultExecutionModeDependencies())
}

func initializeFirstBootIfPendingWithModes(layout config.InstallationContext, loc settings.Location, deps executionModeDependencies) error {
	marker := filepath.Join(layout.ConfigDir, "init.pending")
	pending, err := storage.Exists(marker)
	if err != nil {
		return fmt.Errorf("first-boot initialization marker is unsafe; preserve files and inspect %s", marker)
	}
	if !pending {
		return nil
	}
	cfg, err := factorySettings(layout, loc)
	if err != nil {
		return err
	}
	essentials := []string{loc.DatabasePath, loc.DatabasePath + ".initialized", loc.KeyPath, cfg.Auth.TokenPath}
	sidecars := []string{loc.DatabasePath + "-wal", loc.DatabasePath + "-shm", loc.DatabasePath + ".lock"}
	essentialPresent, sidecarPresent := 0, 0
	for _, path := range essentials {
		exists, err := storage.Exists(path)
		if err != nil {
			return fmt.Errorf("first-boot storage state is unsafe; preserve files and inspect %s", path)
		}
		if exists {
			essentialPresent++
		}
	}
	for _, path := range sidecars {
		exists, err := storage.Exists(path)
		if err != nil {
			return fmt.Errorf("first-boot storage state is unsafe; preserve files and inspect %s", path)
		}
		if exists {
			sidecarPresent++
		}
	}
	switch {
	case essentialPresent == 0 && sidecarPresent == 0:
		if err := initFactorySettingsWithModes(layout, loc, false, deps); err != nil {
			return fmt.Errorf("first-boot storage initialization failed; preserve existing files and verify the installation")
		}
		log.Printf("First-boot storage initialized; token created at %s", cfg.Auth.TokenPath)
	case essentialPresent == len(essentials):
		// Initialization completed but marker removal was interrupted; the
		// normal startup path below validates the complete storage pair.
		log.Print("First-boot marker found with complete storage; consuming marker")
	default:
		return fmt.Errorf("first-boot marker found with partial storage state; preserve files and use --recover-storage-init or restore matching backups")
	}
	if err := os.Remove(marker); err != nil {
		return fmt.Errorf("first-boot marker could not be consumed; preserve files and inspect %s", marker)
	}
	return nil
}