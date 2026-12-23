package fsops

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	filePerm = 0o644
	dirPerm  = 0o755
)

// Write creates or replaces a file, or appends to it. Parent directories are
// created as needed, which is what makes a single call enough to lay down a
// file in a fresh tree.
func (o *Ops) Write(req WriteRequest) (*WriteResult, error) {
	const op = "write"

	validPath, err := o.validatePath(op, req.Path)
	if err != nil {
		return nil, err
	}

	existed := false
	if info, err := os.Stat(validPath); err == nil {
		if info.IsDir() {
			return nil, newError(TypeIsDir, op, validPath, "path is a directory")
		}
		existed = true
	}

	data, err := decodeContent(op, req)
	if err != nil {
		return nil, err
	}

	if err := os.MkdirAll(filepath.Dir(validPath), dirPerm); err != nil {
		return nil, wrapOSError(op, filepath.Dir(validPath), err)
	}

	flags := os.O_WRONLY | os.O_CREATE
	if req.Append {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}

	file, err := os.OpenFile(validPath, flags, filePerm)
	if err != nil {
		return nil, wrapOSError(op, validPath, err)
	}
	written, writeErr := file.Write(data)
	closeErr := file.Close()
	if writeErr != nil {
		return nil, wrapOSError(op, validPath, writeErr)
	}
	if closeErr != nil {
		return nil, wrapOSError(op, validPath, closeErr)
	}

	result := &WriteResult{Path: validPath, BytesWritten: int64(written), Created: !existed}
	if info, err := os.Stat(validPath); err == nil {
		result.Size = info.Size()
	}
	return result, nil
}

func decodeContent(op string, req WriteRequest) ([]byte, error) {
	if req.Encoding == EncodingBase64 {
		if req.LeadingNewline || req.TrailingNewline {
			return nil, invalidErr(op, "leading_newline and trailing_newline only apply to utf-8 writes")
		}
		data, err := base64.StdEncoding.DecodeString(req.Content)
		if err != nil {
			return nil, newError(TypeDecode, op, req.Path,
				fmt.Sprintf("content is not valid base64: %v", err))
		}
		return data, nil
	}

	if req.Encoding != EncodingAuto && req.Encoding != EncodingText {
		return nil, invalidErr(op, fmt.Sprintf(
			"unsupported encoding %q; use %q or %q", req.Encoding, EncodingText, EncodingBase64))
	}

	var sb strings.Builder
	if req.LeadingNewline {
		sb.WriteString("\n")
	}
	sb.WriteString(req.Content)
	if req.TrailingNewline {
		sb.WriteString("\n")
	}
	return []byte(sb.String()), nil
}

// WriteFrom streams to a same-directory temporary file and atomically publishes
// it only after the entire upload succeeds. Failed uploads never truncate an
// existing destination or leave a partially uploaded file at the requested path.
func (o *Ops) WriteFrom(path string, src io.Reader) (*WriteResult, error) {
	const op = "upload"

	validPath, err := o.validatePath(op, path)
	if err != nil {
		return nil, err
	}

	existed := false
	var mode os.FileMode
	if info, err := os.Stat(validPath); err == nil {
		if info.IsDir() {
			return nil, newError(TypeIsDir, op, validPath, "path is a directory")
		}
		existed = true
		mode = info.Mode().Perm()
	} else if !os.IsNotExist(err) {
		return nil, wrapOSError(op, validPath, err)
	}

	if err := os.MkdirAll(filepath.Dir(validPath), dirPerm); err != nil {
		return nil, wrapOSError(op, filepath.Dir(validPath), err)
	}

	// Let file creation apply the umask, then make the empty temporary file
	// private before streaming. Never change the process-wide umask.
	var file *os.File
	for {
		name := filepath.Join(filepath.Dir(validPath), ".upload-"+rand.Text())
		file, err = os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, filePerm)
		if !os.IsExist(err) {
			break
		}
	}
	if err != nil {
		return nil, wrapOSError(op, validPath, err)
	}
	tempPath := file.Name()
	defer os.Remove(tempPath)
	defer file.Close()
	if !existed {
		info, err := file.Stat()
		if err != nil {
			return nil, wrapOSError(op, validPath, err)
		}
		mode = info.Mode().Perm()
	}
	if err := file.Chmod(0o600); err != nil {
		return nil, wrapOSError(op, validPath, err)
	}

	// Read one byte past the cap to distinguish an exact-limit upload. The
	// largest int64 cap needs no lookahead limit (adding one would overflow).
	reader := src
	if o.maxUpload > 0 && o.maxUpload < math.MaxInt64 {
		reader = io.LimitReader(src, o.maxUpload+1)
	}

	written, copyErr := io.Copy(file, reader)
	closeErr := file.Close()
	if copyErr != nil {
		return nil, wrapOSError(op, validPath, copyErr)
	}
	if closeErr != nil {
		return nil, wrapOSError(op, validPath, closeErr)
	}
	if o.maxUpload > 0 && written > o.maxUpload {
		return nil, newError(TypeTooLarge, op, validPath, fmt.Sprintf(
			"upload exceeds the %d byte limit", o.maxUpload))
	}
	if err := os.Chmod(tempPath, mode); err != nil {
		return nil, wrapOSError(op, validPath, err)
	}
	if err := os.Rename(tempPath, validPath); err != nil {
		return nil, wrapOSError(op, validPath, err)
	}

	return &WriteResult{Path: validPath, BytesWritten: written, Size: written, Created: !existed}, nil
}

// Replace rewrites a file by substituting text, either literally or by regular
// expression.
func (o *Ops) Replace(req ReplaceRequest) (*ReplaceResult, error) {
	const op = "replace"

	if req.Find == "" {
		return nil, invalidErr(op, "find cannot be empty")
	}

	validPath, info, err := o.statPath(op, req.Path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, newError(TypeIsDir, op, validPath, "path is a directory")
	}

	content, err := os.ReadFile(validPath)
	if err != nil {
		return nil, wrapOSError(op, validPath, err)
	}

	all := req.AllOccurrences == nil || *req.AllOccurrences
	modified, count, err := substitute(op, string(content), req, all)
	if err != nil {
		return nil, err
	}

	if err := os.WriteFile(validPath, []byte(modified), info.Mode().Perm()); err != nil {
		return nil, wrapOSError(op, validPath, err)
	}

	result := &ReplaceResult{Path: validPath, Replacements: count, Size: int64(len(modified))}
	return result, nil
}

func substitute(op, original string, req ReplaceRequest, all bool) (string, int, error) {
	if req.Regex {
		re, err := regexp.Compile(req.Find)
		if err != nil {
			return "", 0, invalidErr(op, fmt.Sprintf("invalid regular expression: %v", err))
		}
		if all {
			return re.ReplaceAllString(original, req.Replace), len(re.FindAllString(original, -1)), nil
		}
		match := re.FindStringIndex(original)
		if match == nil {
			return original, 0, nil
		}
		return original[:match[0]] + req.Replace + original[match[1]:], 1, nil
	}

	if all {
		return strings.ReplaceAll(original, req.Find, req.Replace),
			strings.Count(original, req.Find), nil
	}
	index := strings.Index(original, req.Find)
	if index == -1 {
		return original, 0, nil
	}
	return original[:index] + req.Replace + original[index+len(req.Find):], 1, nil
}
