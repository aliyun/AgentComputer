package fsops

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/gobwas/glob"
)

// Find walks a directory tree and returns every entry whose base name matches
// the glob pattern.
func (o *Ops) Find(path, pattern string) (*FindResult, error) {
	const op = "find"

	if pattern == "" {
		return nil, invalidErr(op, "pattern is required")
	}
	globPattern, err := glob.Compile(pattern)
	if err != nil {
		return nil, invalidErr(op, "invalid glob pattern: "+pattern)
	}

	validPath, err := o.requireDir(op, path)
	if err != nil {
		return nil, err
	}

	result := &FindResult{Path: validPath, Pattern: pattern, Matches: []FindMatch{}}

	// Unreadable entries are skipped rather than failing the walk: a search over
	// a large tree should still return what it could see.
	walkErr := filepath.Walk(validPath, func(entry string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if !o.isPathInAllowedDirs(entry) {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if globPattern.Match(info.Name()) {
			match := FindMatch{Path: entry, Type: entryType(info)}
			if !info.IsDir() {
				match.Size = info.Size()
			}
			result.Matches = append(result.Matches, match)
		}
		return nil
	})
	if walkErr != nil {
		return nil, wrapOSError(op, validPath, walkErr)
	}

	return result, nil
}

// Grep scans the text files under a directory for a literal substring, line by
// line so that a large tree never has to be held in memory.
func (o *Ops) Grep(req GrepRequest) (*GrepResult, error) {
	const op = "grep"

	if req.Substring == "" {
		return nil, invalidErr(op, "substring is required")
	}
	if req.Depth < 0 {
		return nil, invalidErr(op, "depth cannot be negative")
	}
	if req.MaxResults < 0 {
		return nil, invalidErr(op, "max_results cannot be negative")
	}
	maxResults := req.MaxResults
	if maxResults == 0 {
		maxResults = MaxSearchResults
	}

	validPath, err := o.requireDir(op, req.Path)
	if err != nil {
		return nil, err
	}

	result := &GrepResult{Path: validPath, Substring: req.Substring, Matches: []GrepMatch{}}

	walkErr := filepath.Walk(validPath, func(entry string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if len(result.Matches) >= maxResults {
			return filepath.SkipAll
		}
		if !o.isPathInAllowedDirs(entry) {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		if info.IsDir() {
			if req.Depth > 0 && depthOf(validPath, entry) >= req.Depth {
				return filepath.SkipDir
			}
			return nil
		}

		// Walk uses Lstat: a link's size and lexical path say nothing about
		// the file Open (or MIME sniffing) will read. Resolve and validate first.
		resolved, targetInfo, err := o.statPath(op, entry)
		if err != nil || !targetInfo.Mode().IsRegular() || targetInfo.Size() > MaxSearchableSize {
			return nil
		}
		if !isTextFile(detectMimeType(resolved)) {
			return nil
		}

		matches, truncated := grepFile(resolved, req.Substring, maxResults-len(result.Matches))
		for i := range matches {
			matches[i].Path = entry
		}
		result.Matches = append(result.Matches, matches...)
		result.Truncated = result.Truncated || truncated
		if len(result.Matches) >= maxResults {
			return filepath.SkipAll
		}
		return nil
	})
	if walkErr != nil {
		return nil, wrapOSError(op, validPath, walkErr)
	}

	return result, nil
}

// depthOf reports how many levels below root dir sits; root itself is 0.
func depthOf(root, dir string) int {
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == "" || rel == "." {
		return 0
	}
	return strings.Count(rel, string(filepath.Separator)) + 1
}

// grepFile collects at most limit matches from one file, reporting whether it
// stopped early because of the result limit or a scanning error.
func grepFile(path, substring string, limit int) ([]GrepMatch, bool) {
	file, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer file.Close()

	var matches []GrepMatch
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), MaxInlineSize+2)

	for lineNum := 1; scanner.Scan(); lineNum++ {
		line := scanner.Text()
		if len(line) > MaxInlineSize {
			return matches, true
		}
		if !utf8.ValidString(line) {
			return nil, false
		}
		if !strings.Contains(line, substring) {
			continue
		}
		matches = append(matches, GrepMatch{Path: path, Line: lineNum, Text: line})
		if len(matches) >= limit {
			return matches, true
		}
	}

	return matches, scanner.Err() != nil
}
