package config

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"agentcomputer/internal/storage"
)

type TokenInitResult struct {
	Token      string
	TokenFile  string
	IsNewToken bool
}

func GenerateSecureToken() (string, error) {
	bytes := make([]byte, 16)
	if _, err := rand.Read(bytes); err != nil {
		return "", fmt.Errorf("failed to generate random token: %w", err)
	}
	return hex.EncodeToString(bytes), nil
}

// ReadToken is strictly read-only. The canonical parent must already be private
// (0700); the file must be service-owned, regular, 0600, single-linked and not a
// symlink. Missing, unreadable, unsafe or empty files require offline maintenance.
// Existing nonempty tokens are trimmed as before; no new hex/length restriction
// invalidates legacy credentials.
func ReadToken(tokenPath string) (string, error) {
	exists, err := storage.Exists(tokenPath)
	if err != nil {
		return "", err
	}
	if !exists {
		return "", fmt.Errorf("auth token does not exist: %w", os.ErrNotExist)
	}
	file, err := storage.OpenPrivateFile(tokenPath)
	if err != nil {
		return "", err
	}
	data, readErr := io.ReadAll(file)
	closeErr := file.Close()
	if readErr != nil || closeErr != nil {
		return "", storage.ErrUnavailable
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("auth token is empty; offline maintenance required")
	}
	if !utf8.ValidString(token) || strings.IndexFunc(token, func(r rune) bool {
		return r < ' ' && r != '\t' || r == 0x7f
	}) >= 0 {
		return "", fmt.Errorf("auth token is malformed; offline maintenance required")
	}
	return token, nil
}

// CreateToken is only for explicitly authorized new installation. The installer
// provisions the canonical private parent directory first. A valid existing
// token is reused; any residue/error fails closed. Exclusive, durable creation
// never truncates a file, including one created concurrently. Failed creation
// leaves any residue for owner-confirmed recovery, not automatic retry/rotation.
func CreateToken(tokenPath string) (*TokenInitResult, error) {
	exists, err := storage.Exists(tokenPath)
	if err != nil {
		return nil, err
	}
	if exists {
		token, err := ReadToken(tokenPath)
		if err != nil {
			return nil, err
		}
		return &TokenInitResult{Token: token, TokenFile: tokenPath}, nil
	}
	token, err := GenerateSecureToken()
	if err != nil {
		return nil, err
	}
	if err := storage.CreatePrivateFile(tokenPath, []byte(token)); err != nil {
		return nil, err
	}
	return &TokenInitResult{Token: token, TokenFile: tokenPath, IsNewToken: true}, nil
}

// InitializeToken now only reads the configured token and injects it into cfg.
// Deprecated: new wiring should call ReadToken at startup, or CreateToken only
// during explicit new installation. This wrapper never creates or rotates files.
func InitializeToken(cfg *Config) (*TokenInitResult, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config must not be nil")
	}
	token, err := ReadToken(cfg.Auth.TokenPath)
	if err != nil {
		return nil, err
	}
	cfg.Auth.Token = token
	return &TokenInitResult{Token: token, TokenFile: cfg.Auth.TokenPath}, nil
}
