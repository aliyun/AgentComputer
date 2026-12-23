// Package fstypes holds the filesystem request and result shapes as plain data,
// with no dependency beyond the standard library.
//
// They live apart from internal/fsops, which implements the operations, because
// the agc client has to decode them too. Importing fsops would pull in its
// mimetype, glob and times dependencies; importing the packages that adapt it —
// internal/api, and through it internal/executor and internal/docker — would
// pull in the Docker SDK. A client binary needs none of that, and duplicating
// the structs instead would let the wire format drift between the two sides.
//
// internal/fsops aliases every name defined here, so server-side code keeps
// referring to fsops.FileInfo and friends.
package fstypes

import "time"

const (
	// MaxInlineSize caps a whole-file text read. Larger files must be read by
	// line range or streamed through Open.
	MaxInlineSize = 5 * 1024 * 1024
	// MaxBase64Size caps a base64 read, which inflates by a third on the wire
	// and has to be held in memory twice.
	MaxBase64Size = 1 * 1024 * 1024
	// MaxSearchResults bounds Grep when the caller sets no limit.
	MaxSearchResults = 1000
	// MaxSearchableSize skips files too big to scan line by line during Grep.
	MaxSearchableSize = 10 * 1024 * 1024
	// MaxReadMultipleFiles bounds one ReadMultiple call.
	MaxReadMultipleFiles = 50
)

// Encoding selects how file bytes are represented in a request or result.
type Encoding string

const (
	// EncodingAuto picks utf-8 for text files and base64 for everything else.
	EncodingAuto   Encoding = ""
	EncodingText   Encoding = "utf-8"
	EncodingBase64 Encoding = "base64"
)

const (
	KindFile    = "file"
	KindDir     = "directory"
	KindSymlink = "symlink"
)

// FileInfo is the metadata Stat reports.
type FileInfo struct {
	Path        string    `json:"path"`
	Name        string    `json:"name"`
	Size        int64     `json:"size"`
	Permissions string    `json:"permissions"`
	IsDirectory bool      `json:"is_directory"`
	IsFile      bool      `json:"is_file"`
	MIMEType    string    `json:"mime_type"`
	Created     time.Time `json:"created"`
	Modified    time.Time `json:"modified"`
	Accessed    time.Time `json:"accessed"`
}

// DirEntry is one line of a List result.
type DirEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Type string `json:"type"`
	Size int64  `json:"size"`
}

// FileNode is a node of a Tree result.
type FileNode struct {
	Name     string      `json:"name"`
	Path     string      `json:"path"`
	Type     string      `json:"type"`
	Size     int64       `json:"size,omitempty"`
	Modified time.Time   `json:"modified"`
	Children []*FileNode `json:"children,omitempty"`
}

type ReadRequest struct {
	Path     string   `json:"path"`
	Encoding Encoding `json:"encoding,omitempty"`
	// StartLine is 0-based and EndLine is exclusive, both for utf-8 reads only.
	// Zero values mean "the whole file".
	StartLine int `json:"start_line,omitempty"`
	EndLine   int `json:"end_line,omitempty"`
}

type FileContent struct {
	Path      string   `json:"path"`
	Content   string   `json:"content"`
	Encoding  Encoding `json:"encoding"`
	MIMEType  string   `json:"mime_type"`
	Size      int64    `json:"size"`
	LineCount int      `json:"line_count,omitempty"`
	// Partial reports that a line range was applied, so Content is a slice of
	// the file rather than all of it.
	Partial bool `json:"partial,omitempty"`
}

// MultiReadEntry is one file's outcome within ReadMultiple. A failure on one
// path does not fail the call, so Error is per entry.
type MultiReadEntry struct {
	Path      string    `json:"path"`
	Content   string    `json:"content,omitempty"`
	Encoding  Encoding  `json:"encoding,omitempty"`
	MIMEType  string    `json:"mime_type,omitempty"`
	Size      int64     `json:"size,omitempty"`
	LineCount int       `json:"line_count,omitempty"`
	Error     string    `json:"error,omitempty"`
	ErrorType ErrorType `json:"error_type,omitempty"`
}

type WriteRequest struct {
	Path            string   `json:"path"`
	Content         string   `json:"content"`
	Encoding        Encoding `json:"encoding,omitempty"`
	Append          bool     `json:"append,omitempty"`
	LeadingNewline  bool     `json:"leading_newline,omitempty"`
	TrailingNewline bool     `json:"trailing_newline,omitempty"`
}

type WriteResult struct {
	Path         string `json:"path"`
	BytesWritten int64  `json:"bytes_written"`
	Size         int64  `json:"size"`
	Created      bool   `json:"created"`
}

type ReplaceRequest struct {
	Path    string `json:"path"`
	Find    string `json:"find"`
	Replace string `json:"replace"`
	// AllOccurrences defaults to true when nil, matching the modify_file tool.
	AllOccurrences *bool `json:"all_occurrences,omitempty"`
	Regex          bool  `json:"regex,omitempty"`
}

type ReplaceResult struct {
	Path         string `json:"path"`
	Replacements int    `json:"replacements"`
	Size         int64  `json:"size"`
}

type DeleteResult struct {
	Path string `json:"path"`
	Type string `json:"type"`
}

type ListResult struct {
	Path    string     `json:"path"`
	Entries []DirEntry `json:"entries"`
}

type MkdirResult struct {
	Path string `json:"path"`
	// Created is false when the directory was already there, which is not an
	// error: create_directory is defined as "ensure it exists".
	Created bool `json:"created"`
}

type TransferResult struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
	Type        string `json:"type"`
}

type FindMatch struct {
	Path string `json:"path"`
	Type string `json:"type"`
	Size int64  `json:"size"`
}

type FindResult struct {
	Path    string      `json:"path"`
	Pattern string      `json:"pattern"`
	Matches []FindMatch `json:"matches"`
}

type GrepRequest struct {
	Path      string `json:"path"`
	Substring string `json:"substring"`
	// Depth bounds how deep the walk goes; 0 means unlimited.
	Depth int `json:"depth,omitempty"`
	// MaxResults defaults to MaxSearchResults when 0.
	MaxResults int `json:"max_results,omitempty"`
}

type GrepMatch struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

type GrepResult struct {
	Path      string      `json:"path"`
	Substring string      `json:"substring"`
	Matches   []GrepMatch `json:"matches"`
	// Truncated reports that MaxResults was reached and more matches exist.
	Truncated bool `json:"truncated"`
}
