package docker

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Store only opaque request IDs, never command text, source or credentials.
// A marker is written BEFORE sending a command and removed only after both a
// cleanup receipt and Docker exit inspection. Process crashes therefore fail
// closed on recovery instead of silently reusing an uncertain environment.
func (p *ContainerPool) journalDir(id string) string {
	return filepath.Join(p.cfg.StateDir, fmt.Sprintf("%x", sha256.Sum256([]byte(p.containerOwner(id)))), fmt.Sprintf("%x", sha256.Sum256([]byte(id))))
}

func (p *ContainerPool) beginRequest(id, token string) (func() error, error) {
	// Serialize registration with removal, so Stop/shutdown cannot leave a
	// newly written journal behind after deleting the container's directory.
	p.mu.RLock()
	defer p.mu.RUnlock()
	available := false
	for _, mc := range p.containers {
		if mc.ID == id && mc.Status == "running" {
			available = true
			break
		}
	}
	if p.closed || !available {
		return nil, fmt.Errorf("container %s is not available", id)
	}
	if p.cfg.StateDir == "" {
		return func() error { return nil }, nil
	}
	dir := p.journalDir(id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("create execution journal: %w", err)
	}
	path := filepath.Join(dir, token)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, fmt.Errorf("record pending execution: %w", err)
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return nil, fmt.Errorf("persist pending execution: %w", err)
	}
	return func() error {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("complete execution journal: %w", err)
		}
		return nil
	}, nil
}

func (p *ContainerPool) pendingRequests(id string) (bool, error) {
	if p.cfg.StateDir == "" {
		return false, nil
	}
	entries, err := os.ReadDir(p.journalDir(id))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return len(entries) != 0, err
}

func (p *ContainerPool) removeJournal(id string) error {
	if p.cfg.StateDir == "" {
		return nil
	}
	return os.RemoveAll(p.journalDir(id))
}
