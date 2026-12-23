package config

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"agentcomputer/internal/storage"
	"golang.org/x/sys/unix"
)

func tokenPrivateDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestGenerateSecureToken(t *testing.T) {
	tok, err := GenerateSecureToken()
	if err != nil {
		t.Fatal(err)
	}
	if len(tok) != 32 {
		t.Errorf("expected 32-char token, got %d", len(tok))
	}
	tok2, err := GenerateSecureToken()
	if err != nil || tok == tok2 {
		t.Fatalf("tokens should be random: %v", err)
	}
}

func TestReadTokenMissingNeverCreates(t *testing.T) {
	dir := tokenPrivateDir(t)
	path := filepath.Join(dir, "token")
	if _, err := ReadToken(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected missing-file error: %v", err)
	}
	cfg := DefaultConfig()
	cfg.Auth.TokenPath = path
	if _, err := InitializeToken(cfg); err == nil {
		t.Fatal("ordinary initialization created a missing token")
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("read changed the filesystem")
	}
	if cfg.Auth.Token != "" {
		t.Fatal("failed read injected a token")
	}
	missingDir := filepath.Join(dir, "missing")
	if _, err := CreateToken(filepath.Join(missingDir, "token")); err == nil {
		t.Fatal("installer must provision the private parent first")
	}
	if _, err := os.Lstat(missingDir); !os.IsNotExist(err) {
		t.Fatal("token function created a parent directory")
	}
}

func TestCreateTokenDurableAndReuse(t *testing.T) {
	path := filepath.Join(tokenPrivateDir(t), "token")
	created, err := CreateToken(path)
	if err != nil {
		t.Fatal(err)
	}
	if !created.IsNewToken || len(created.Token) != 32 || created.TokenFile != path {
		t.Fatalf("unexpected creation result: %+v", created)
	}
	if err := storage.ValidateFile(path); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	read, err := ReadToken(path)
	if err != nil || read != created.Token {
		t.Fatalf("creation/read mismatch: %v", err)
	}
	reused, err := CreateToken(path)
	if err != nil || reused.IsNewToken || reused.Token != created.Token {
		t.Fatalf("token rotated on reuse: %v", err)
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) || before.ModTime() != after.ModTime() {
		t.Fatal("reusing token changed its file")
	}
	cfg := DefaultConfig()
	cfg.Auth.TokenPath = path
	result, err := InitializeToken(cfg)
	if err != nil || result.IsNewToken || cfg.Auth.Token != created.Token {
		t.Fatalf("readonly compatibility wrapper failed: %v", err)
	}
}

func TestReadAndCreateTokenPreserveLegacyFormat(t *testing.T) {
	path := filepath.Join(tokenPrivateDir(t), "token")
	const data = "  existing-token:v1\n"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	token, err := ReadToken(path)
	if err != nil || token != "existing-token:v1" {
		t.Fatalf("legacy credential rejected: %v", err)
	}
	result, err := CreateToken(path)
	if err != nil || result.IsNewToken || result.Token != token {
		t.Fatalf("legacy credential not reused: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != data {
		t.Fatal("legacy token file was rewritten")
	}
}

func TestInvalidTokenFilesRejectWithoutOverwrite(t *testing.T) {
	for _, contents := range []string{"", "   \n\t", "first\r\nsecond", "token\x00suffix", "token\x7f", "token\xff"} {
		path := filepath.Join(tokenPrivateDir(t), "token")
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadToken(path); err == nil {
			t.Fatal("invalid token accepted")
		}
		if _, err := CreateToken(path); err == nil {
			t.Fatal("invalid token regenerated")
		}
		cfg := DefaultConfig()
		cfg.Auth.TokenPath = path
		if _, err := InitializeToken(cfg); err == nil {
			t.Fatal("compatibility wrapper accepted an invalid token")
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != contents {
			t.Fatal("invalid token file was overwritten")
		}
	}
}

func TestTokenUnsafeFilesAndPaths(t *testing.T) {
	for _, name := range []string{"permissions", "unreadable", "directory", "symlink", "hardlink", "parent-permissions", "parent-symlink", "ancestor-symlink", "parent-file", "fifo", "relative", "empty", "unclean"} {
		t.Run(name, func(t *testing.T) {
			dir := tokenPrivateDir(t)
			path := filepath.Join(dir, "token")
			const content = "keep-existing-token"
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			candidate := path
			var err error
			switch name {
			case "permissions":
				err = os.Chmod(path, 0644)
			case "unreadable":
				err = os.Chmod(path, 0000)
			case "directory":
				candidate = filepath.Join(dir, "directory")
				err = os.Mkdir(candidate, 0700)
			case "symlink":
				candidate = filepath.Join(dir, "link")
				err = os.Symlink(path, candidate)
			case "hardlink":
				err = os.Link(path, filepath.Join(dir, "other-link"))
			case "parent-permissions":
				err = os.Chmod(dir, 0755)
			case "parent-symlink":
				link := filepath.Join(dir, "alias")
				err = os.Symlink(dir, link)
				candidate = filepath.Join(link, "token")
			case "ancestor-symlink":
				child := filepath.Join(dir, "child")
				if err := os.Mkdir(child, 0700); err != nil {
					t.Fatal(err)
				}
				link := filepath.Join(dir, "alias")
				err = os.Symlink(dir, link)
				candidate = filepath.Join(link, "child", "token")
			case "parent-file":
				candidate = filepath.Join(path, "child", "token")
			case "fifo":
				candidate = filepath.Join(dir, "fifo")
				err = unix.Mkfifo(candidate, 0600)
			case "relative":
				candidate = "relative/token"
			case "empty":
				candidate = ""
			case "unclean":
				candidate = dir + "/./token"
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ReadToken(candidate); err == nil {
				t.Fatal("unsafe token read accepted")
			}
			if _, err := CreateToken(candidate); err == nil {
				t.Fatal("unsafe token creation/reuse accepted")
			}
			if name != "unreadable" {
				got, err := os.ReadFile(path)
				if err != nil || string(got) != content {
					t.Fatal("unsafe failure changed the existing token")
				}
			}
		})
	}
}

func TestTokenRejectsForeignOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("changing fixture ownership requires root; storage verifies UID via fstat")
	}
	path := filepath.Join(tokenPrivateDir(t), "token")
	if err := os.WriteFile(path, []byte("foreign-token"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(path, 1, -1); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadToken(path); err == nil {
		t.Fatal("foreign-owned token read")
	}
	if _, err := CreateToken(path); err == nil {
		t.Fatal("foreign-owned token replaced")
	}
}

func TestCreateTokenExclusiveConcurrent(t *testing.T) {
	path := filepath.Join(tokenPrivateDir(t), "token")
	const count = 16
	start := make(chan struct{})
	results := make(chan *TokenInitResult, count)
	var wg sync.WaitGroup
	for range count {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			result, err := CreateToken(path)
			if err == nil {
				results <- result
			}
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	token, err := ReadToken(path)
	if err != nil {
		t.Fatal(err)
	}
	created := 0
	for result := range results {
		if result.Token != token {
			t.Fatal("concurrent creator replaced the token")
		}
		if result.IsNewToken {
			created++
		}
	}
	if created != 1 {
		t.Fatalf("expected exactly one exclusive creator, got %d", created)
	}
}

func TestInitializeTokenNil(t *testing.T) {
	if _, err := InitializeToken(nil); err == nil {
		t.Fatal("nil config accepted")
	}
}
