// Package fsops implements the filesystem operations Agent Computer exposes, as
// protocol-neutral functions: each one takes a plain request struct and returns
// a plain result struct or an *Error. The MCP tools in internal/mcpserver and
// the REST endpoints in internal/api are thin adapters over this package.
//
// Every path is confined to the configured allowed directories, symlinks
// included — see validatePath.
//
// The operations were ported from github.com/mark3labs/mcp-filesystem-server
// (MIT, Copyright (c) 2024 Mark III Labs, LLC.), whose handlers returned MCP
// results directly and so could not be reused over HTTP.
package fsops

import "agentcomputer/internal/fstypes"

// The request and result shapes live in internal/fstypes so the agc client can
// decode them without linking this package's implementation dependencies. They
// are aliased rather than re-declared, so fsops.FileInfo and fstypes.FileInfo
// are the same type and no call site here or in the adapters had to change.
const (
	MaxInlineSize        = fstypes.MaxInlineSize
	MaxBase64Size        = fstypes.MaxBase64Size
	MaxSearchResults     = fstypes.MaxSearchResults
	MaxSearchableSize    = fstypes.MaxSearchableSize
	MaxReadMultipleFiles = fstypes.MaxReadMultipleFiles
)

type Encoding = fstypes.Encoding

const (
	EncodingAuto   = fstypes.EncodingAuto
	EncodingText   = fstypes.EncodingText
	EncodingBase64 = fstypes.EncodingBase64
)

const (
	KindFile    = fstypes.KindFile
	KindDir     = fstypes.KindDir
	KindSymlink = fstypes.KindSymlink
)

type (
	FileInfo       = fstypes.FileInfo
	DirEntry       = fstypes.DirEntry
	FileNode       = fstypes.FileNode
	ReadRequest    = fstypes.ReadRequest
	FileContent    = fstypes.FileContent
	MultiReadEntry = fstypes.MultiReadEntry
	WriteRequest   = fstypes.WriteRequest
	WriteResult    = fstypes.WriteResult
	ReplaceRequest = fstypes.ReplaceRequest
	ReplaceResult  = fstypes.ReplaceResult
	DeleteResult   = fstypes.DeleteResult
	ListResult     = fstypes.ListResult
	MkdirResult    = fstypes.MkdirResult
	TransferResult = fstypes.TransferResult
	FindMatch      = fstypes.FindMatch
	FindResult     = fstypes.FindResult
	GrepRequest    = fstypes.GrepRequest
	GrepMatch      = fstypes.GrepMatch
	GrepResult     = fstypes.GrepResult
)
