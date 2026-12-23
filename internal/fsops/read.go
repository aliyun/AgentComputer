package fsops

import (
	"bufio"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"
)

// Read returns a file's contents. Text files come back as-is, everything else
// base64-encoded. A file too large to return whole is not a dead end: ask for a
// line range, or stream it through Open.
func (o *Ops) Read(req ReadRequest) (*FileContent, error) {
	const op = "read"

	validPath, info, err := o.statPath(op, req.Path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, newError(TypeIsDir, op, validPath,
			"path is a directory; use list_directory or tree to inspect it")
	}

	mimeType := detectMimeType(validPath)
	encoding := req.Encoding
	if encoding == EncodingAuto {
		if isTextFile(mimeType) {
			encoding = EncodingText
		} else {
			encoding = EncodingBase64
		}
	}

	ranged := req.StartLine > 0 || req.EndLine > 0
	if err := validateLineRange(op, req, encoding, ranged); err != nil {
		return nil, err
	}

	result := &FileContent{
		Path:     validPath,
		Encoding: encoding,
		MIMEType: mimeType,
		Size:     info.Size(),
	}

	if encoding == EncodingBase64 {
		if info.Size() > MaxBase64Size {
			return nil, tooLargeErr(op, validPath, info.Size(), MaxBase64Size,
				"download the file instead")
		}
		content, err := os.ReadFile(validPath)
		if err != nil {
			return nil, wrapOSError(op, validPath, err)
		}
		result.Content = base64.StdEncoding.EncodeToString(content)
		return result, nil
	}

	if ranged {
		lines, err := readLineRange(op, validPath, req.StartLine, req.EndLine)
		if err != nil {
			return nil, err
		}
		result.Content = strings.Join(lines, "\n")
		result.LineCount = len(lines)
		result.Partial = true
		return result, nil
	}

	if info.Size() > MaxInlineSize {
		return nil, tooLargeErr(op, validPath, info.Size(), MaxInlineSize,
			"read a line range with start_line/end_line, or download the file")
	}

	content, err := os.ReadFile(validPath)
	if err != nil {
		return nil, wrapOSError(op, validPath, err)
	}
	if !utf8.Valid(content) {
		return nil, newError(TypeDecode, op, validPath,
			"file is not valid UTF-8; read it with encoding=base64")
	}
	result.Content = string(content)
	result.LineCount = countLines(content)
	return result, nil
}

func validateLineRange(op string, req ReadRequest, encoding Encoding, ranged bool) error {
	if encoding != EncodingText && encoding != EncodingBase64 {
		return invalidErr(op, fmt.Sprintf("unsupported encoding %q", encoding))
	}
	if req.StartLine < 0 || req.EndLine < 0 {
		return invalidErr(op, "start_line and end_line cannot be negative")
	}
	if req.EndLine > 0 && req.EndLine <= req.StartLine {
		return invalidErr(op, "end_line must be greater than start_line")
	}
	if ranged && encoding != EncodingText {
		return invalidErr(op, "start_line and end_line only apply to utf-8 reads")
	}
	return nil
}

func tooLargeErr(op, path string, size, limit int64, hint string) *Error {
	return newError(TypeTooLarge, op, path, fmt.Sprintf(
		"file is %d bytes, over the %d byte limit; %s", size, limit, hint))
}

// readLineRange streams the file so that a range can be taken from a file too
// large to hold in memory. startLine is 0-based and endLine is exclusive; an
// endLine of 0 means "to the end".
func readLineRange(op, path string, startLine, endLine int) ([]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, wrapOSError(op, path, err)
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	// Leave room for CRLF or EOF lookahead after an exact-limit line.
	scanner.Buffer(make([]byte, 0, 64*1024), MaxInlineSize+2)

	tooLarge := func() error {
		return newError(TypeTooLarge, op, path,
			"line range exceeds the inline byte limit; request a smaller range or download the file")
	}
	var lines []string
	size := 0
	for i := 0; (endLine == 0 || i < endLine) && scanner.Scan(); i++ {
		if len(scanner.Bytes()) > MaxInlineSize {
			return nil, tooLarge()
		}
		if i < startLine {
			continue
		}
		line := scanner.Text()
		if !utf8.ValidString(line) {
			return nil, newError(TypeDecode, op, path,
				"file is not valid UTF-8; read it with encoding=base64")
		}
		size += len(line)
		if len(lines) > 0 {
			size++ // strings.Join adds a newline between selected lines.
		}
		if size > MaxInlineSize {
			return nil, tooLarge()
		}
		lines = append(lines, line)
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return nil, tooLarge()
		}
		return nil, wrapOSError(op, path, err)
	}
	return lines, nil
}

func countLines(content []byte) int {
	if len(content) == 0 {
		return 0
	}
	count := strings.Count(string(content), "\n")
	if content[len(content)-1] != '\n' {
		count++
	}
	return count
}

// ReadMultiple reads several files in one call. A failure on one path is
// reported in its own entry rather than failing the whole call, so a caller
// listing ten files still gets the nine that worked.
func (o *Ops) ReadMultiple(paths []string) ([]MultiReadEntry, error) {
	const op = "read_multiple"

	if len(paths) == 0 {
		return nil, invalidErr(op, "at least one path is required")
	}
	if len(paths) > MaxReadMultipleFiles {
		return nil, invalidErr(op, fmt.Sprintf(
			"too many paths: %d requested, maximum is %d", len(paths), MaxReadMultipleFiles))
	}

	entries := make([]MultiReadEntry, 0, len(paths))
	for _, path := range paths {
		content, err := o.Read(ReadRequest{Path: path})
		if err != nil {
			entry := MultiReadEntry{Path: path, Error: err.Error(), ErrorType: TypeIO}
			if fsErr, ok := AsError(err); ok {
				entry.ErrorType = fsErr.Type
				entry.Path = fsErr.Path
				if entry.Path == "" {
					entry.Path = path
				}
			}
			entries = append(entries, entry)
			continue
		}
		entries = append(entries, MultiReadEntry{
			Path:      content.Path,
			Content:   content.Content,
			Encoding:  content.Encoding,
			MIMEType:  content.MIMEType,
			Size:      content.Size,
			LineCount: content.LineCount,
		})
	}
	return entries, nil
}

// Open returns a reader over a file's raw bytes for streaming to a client. The
// caller owns closing it.
func (o *Ops) Open(path string) (io.ReadCloser, *FileInfo, error) {
	const op = "download"

	validPath, osInfo, err := o.statPath(op, path)
	if err != nil {
		return nil, nil, err
	}
	if osInfo.IsDir() {
		return nil, nil, newError(TypeIsDir, op, validPath,
			"path is a directory; only files can be downloaded")
	}

	info, err := o.fileInfo(op, validPath, osInfo)
	if err != nil {
		return nil, nil, err
	}

	file, err := os.Open(validPath)
	if err != nil {
		return nil, nil, wrapOSError(op, validPath, err)
	}
	return file, info, nil
}
