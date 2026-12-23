package fsops

import (
	"os"
	"path/filepath"
)

// List returns the immediate children of a directory.
func (o *Ops) List(path string) (*ListResult, error) {
	const op = "list"

	validPath, err := o.requireDir(op, path)
	if err != nil {
		return nil, err
	}

	dirEntries, err := os.ReadDir(validPath)
	if err != nil {
		return nil, wrapOSError(op, validPath, err)
	}

	entries := make([]DirEntry, 0, len(dirEntries))
	for _, dirEntry := range dirEntries {
		entry := DirEntry{
			Name: dirEntry.Name(),
			Path: filepath.Join(validPath, dirEntry.Name()),
			Type: KindFile,
		}
		switch {
		case dirEntry.IsDir():
			entry.Type = KindDir
		case dirEntry.Type()&os.ModeSymlink != 0:
			entry.Type = KindSymlink
		}
		// A stat failure on one entry should not lose the whole listing; the
		// name and type still came from the directory itself.
		if info, err := dirEntry.Info(); err == nil && !dirEntry.IsDir() {
			entry.Size = info.Size()
		}
		entries = append(entries, entry)
	}

	return &ListResult{Path: validPath, Entries: entries}, nil
}

// Mkdir ensures a directory exists, creating parents as needed. An existing
// directory is a success, not a conflict.
func (o *Ops) Mkdir(path string) (*MkdirResult, error) {
	const op = "mkdir"

	validPath, err := o.validatePath(op, path)
	if err != nil {
		return nil, err
	}

	if info, err := os.Stat(validPath); err == nil {
		if !info.IsDir() {
			return nil, newError(TypeExists, op, validPath, "path exists but is not a directory")
		}
		return &MkdirResult{Path: validPath, Created: false}, nil
	}

	if err := os.MkdirAll(validPath, dirPerm); err != nil {
		return nil, wrapOSError(op, validPath, err)
	}
	return &MkdirResult{Path: validPath, Created: true}, nil
}

// Tree walks a directory into a nested structure, depth-limited so that a large
// tree cannot produce an unbounded result.
func (o *Ops) Tree(path string, depth int, followSymlinks bool) (*FileNode, error) {
	const op = "tree"

	if depth < 0 {
		return nil, invalidErr(op, "depth cannot be negative")
	}
	if depth == 0 {
		depth = 3
	}

	validPath, err := o.requireDir(op, path)
	if err != nil {
		return nil, err
	}
	return o.buildTree(op, validPath, depth, 0, followSymlinks)
}

func (o *Ops) buildTree(op, path string, maxDepth, currentDepth int, followSymlinks bool) (*FileNode, error) {
	validPath, err := o.validatePath(op, path)
	if err != nil {
		return nil, err
	}

	info, err := os.Stat(validPath)
	if err != nil {
		return nil, wrapOSError(op, validPath, err)
	}

	node := &FileNode{
		Name:     filepath.Base(validPath),
		Path:     validPath,
		Type:     KindFile,
		Modified: info.ModTime(),
	}
	if !info.IsDir() {
		node.Size = info.Size()
		return node, nil
	}

	node.Type = KindDir
	if currentDepth >= maxDepth {
		return node, nil
	}

	entries, err := os.ReadDir(validPath)
	if err != nil {
		return nil, wrapOSError(op, validPath, err)
	}

	for _, entry := range entries {
		entryPath := filepath.Join(validPath, entry.Name())

		if entry.Type()&os.ModeSymlink != 0 {
			if !followSymlinks {
				continue
			}
			linkDest, err := filepath.EvalSymlinks(entryPath)
			if err != nil || !o.isPathInAllowedDirs(linkDest) {
				continue
			}
			entryPath = linkDest
		}

		// An entry that cannot be walked — a permission denial, a race with a
		// delete — is skipped rather than failing the whole tree.
		child, err := o.buildTree(op, entryPath, maxDepth, currentDepth+1, followSymlinks)
		if err != nil {
			continue
		}
		node.Children = append(node.Children, child)
	}
	return node, nil
}
