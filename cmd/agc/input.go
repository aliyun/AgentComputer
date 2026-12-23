package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"golang.org/x/term"
)

// stdinMarker is the conventional positional argument that means "read stdin".
const stdinMarker = "-"

// maxSourceSize bounds what agc will read from a file or stdin before giving up.
// It is the server's own inline write limit, which is the ceiling for anything
// that has to travel as a JSON string.
const maxSourceSize = 5 * 1024 * 1024

// source is where a command's script or code came from. origin names it for
// error messages and for inferring a language from a file extension.
type source struct {
	content string
	origin  string
	// fromFile holds the local path when the content came from one, so a
	// language can be inferred from its extension.
	fromFile string
}

// resolveSource picks exactly one of the three ways to supply content: inline as
// an argument, from a local file with --file, or from stdin.
//
// Ambiguity is refused rather than resolved by precedence. Someone who typed both
// an argument and --file meant one of them, and guessing which would eventually
// run the wrong thing.
func resolveSource(ctx context.Context, args []string, file string, what string) (source, error) {
	inline := ""
	hasInline := false
	wantStdin := false
	switch len(args) {
	case 0:
	case 1:
		if args[0] == stdinMarker {
			wantStdin = true
		} else {
			inline = args[0]
			hasInline = true
		}
	default:
		return source{}, fmt.Errorf("expected at most one %s argument, got %d; quote it as a single argument", what, len(args))
	}

	switch {
	case hasInline && file != "":
		return source{}, fmt.Errorf("give the %s either as an argument or with --file, not both", what)
	case wantStdin && file != "":
		return source{}, fmt.Errorf("give the %s either on stdin or with --file, not both", what)
	}

	switch {
	case file != "":
		return readSourceFile(ctx, file)
	case hasInline:
		content, err := readLimited(strings.NewReader(inline), "argument")
		if err != nil {
			return source{}, err
		}
		if strings.TrimSpace(content) == "" {
			return source{}, fmt.Errorf("no %s in argument", what)
		}
		return source{content: content, origin: "argument"}, nil
	case wantStdin:
		return readSourceStdin(ctx, what)
	}

	// No source named at all. Reading a piped stdin is what makes
	// `generate | agc run` work; a terminal means the user simply forgot.
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return readSourceStdin(ctx, what)
	}
	return source{}, fmt.Errorf("no %s given: pass it as an argument, with --file, or on stdin", what)
}

func readSourceFile(ctx context.Context, path string) (source, error) {
	f, err := openSourceFile(path)
	if err != nil {
		return source{}, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	content, err := readSourceStream(ctx, f, fmt.Sprintf("file %s", path))
	if err != nil {
		return source{}, err
	}
	if strings.TrimSpace(content) == "" {
		return source{}, fmt.Errorf("%s is empty", path)
	}
	return source{content: content, origin: path, fromFile: path}, nil
}

func readSourceStdin(ctx context.Context, what string) (source, error) {
	content, err := readSourceStream(ctx, os.Stdin, "stdin")
	if err != nil {
		return source{}, err
	}
	if strings.TrimSpace(content) == "" {
		return source{}, fmt.Errorf("no %s on stdin", what)
	}
	return source{content: content, origin: "stdin"}, nil
}

// readLimited reads at most maxSourceSize and requires valid UTF-8, because the
// content travels as a JSON string. Rejecting it here names the file; letting it
// through would produce replacement characters in the script the server runs.
func readLimited(r io.Reader, origin string) (string, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxSourceSize+1))
	if err != nil {
		return "", fmt.Errorf("read %s: %w", origin, err)
	}
	if len(data) > maxSourceSize {
		return "", fmt.Errorf("%s is larger than %d bytes", origin, maxSourceSize)
	}
	if !utf8.Valid(data) {
		return "", fmt.Errorf("%s is not valid UTF-8; use agc upload to transfer a binary file", origin)
	}
	return string(data), nil
}

// extensionLanguages maps a file extension to the language name the server
// knows. It covers what Agent Computer actually ships; anything else has to be named
// with --language, and the server reports an unsupported language plainly.
var extensionLanguages = map[string]string{
	".py":  "python",
	".js":  "javascript",
	".mjs": "javascript",
	".cjs": "javascript",
	".go":  "golang",
}

// inferLanguage guesses the language from a source file's extension, so
// `agc code -f script.py` needs no --language.
func inferLanguage(path string) (string, bool) {
	lang, ok := extensionLanguages[strings.ToLower(filepath.Ext(path))]
	return lang, ok
}
