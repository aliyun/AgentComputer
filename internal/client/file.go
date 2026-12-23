package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"path/filepath"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/fstypes"
)

// Every path below is an absolute path on the server's filesystem, inside one of
// its allowed directories. In docker mode these are host paths, not the paths a
// command sees inside the container.

// fileCall performs a file endpoint call and unwraps the {success, message,
// data} envelope, so callers receive the operation's own result.
//
// retry is a parameter rather than a property of the endpoint list because it is
// the one thing that differs between an idempotent read and a write: replaying a
// read that never reached the server is free, replaying a write is not.
func fileCall[Out any](ctx context.Context, c *Client, endpoint string, body any, retry bool) (*Out, error) {
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	req := request{
		method: http.MethodPost,
		path:   "/file/" + endpoint,
		body:   body,
		retry:  retry,
	}
	if err := c.doJSON(ctx, req, &env); err != nil {
		return nil, err
	}

	var out Out
	if len(env.Data) == 0 {
		return &out, nil
	}
	if err := json.Unmarshal(env.Data, &out); err != nil {
		return nil, fmt.Errorf("decode %s result: %w", endpoint, err)
	}
	return &out, nil
}

func (c *Client) ReadFile(ctx context.Context, req fstypes.ReadRequest) (*fstypes.FileContent, error) {
	return fileCall[fstypes.FileContent](ctx, c, "read_file", req, true)
}

func (c *Client) ReadMultipleFiles(ctx context.Context, paths []string) ([]fstypes.MultiReadEntry, error) {
	out, err := fileCall[apitypes.MultiReadResponse](ctx, c, "read_multiple_files",
		apitypes.MultiReadRequest{Paths: paths}, true)
	if err != nil {
		return nil, err
	}
	return out.Files, nil
}

func (c *Client) WriteFile(ctx context.Context, req fstypes.WriteRequest) (*fstypes.WriteResult, error) {
	return fileCall[fstypes.WriteResult](ctx, c, "write_file", req, false)
}

func (c *Client) ModifyFile(ctx context.Context, req fstypes.ReplaceRequest) (*fstypes.ReplaceResult, error) {
	return fileCall[fstypes.ReplaceResult](ctx, c, "modify_file", req, false)
}

func (c *Client) DeleteFile(ctx context.Context, path string, recursive bool) (*fstypes.DeleteResult, error) {
	return fileCall[fstypes.DeleteResult](ctx, c, "delete_file",
		apitypes.DeleteRequest{Path: path, Recursive: recursive}, false)
}

func (c *Client) CopyFile(ctx context.Context, source, destination string) (*fstypes.TransferResult, error) {
	return fileCall[fstypes.TransferResult](ctx, c, "copy_file",
		apitypes.TransferRequest{Source: source, Destination: destination}, false)
}

func (c *Client) MoveFile(ctx context.Context, source, destination string) (*fstypes.TransferResult, error) {
	return fileCall[fstypes.TransferResult](ctx, c, "move_file",
		apitypes.TransferRequest{Source: source, Destination: destination}, false)
}

func (c *Client) ListDirectory(ctx context.Context, path string) (*fstypes.ListResult, error) {
	return fileCall[fstypes.ListResult](ctx, c, "list_directory",
		apitypes.PathRequest{Path: path}, true)
}

// CreateDirectory ensures the directory exists. An existing directory is not an
// error; the result reports Created false.
func (c *Client) CreateDirectory(ctx context.Context, path string) (*fstypes.MkdirResult, error) {
	return fileCall[fstypes.MkdirResult](ctx, c, "create_directory",
		apitypes.PathRequest{Path: path}, false)
}

func (c *Client) Tree(ctx context.Context, path string, depth int, followSymlinks bool) (*fstypes.FileNode, error) {
	return fileCall[fstypes.FileNode](ctx, c, "tree",
		apitypes.TreeRequest{Path: path, Depth: depth, FollowSymlinks: followSymlinks}, true)
}

func (c *Client) GetFileInfo(ctx context.Context, path string) (*fstypes.FileInfo, error) {
	return fileCall[fstypes.FileInfo](ctx, c, "get_file_info",
		apitypes.PathRequest{Path: path}, true)
}

func (c *Client) SearchFiles(ctx context.Context, path, pattern string) (*fstypes.FindResult, error) {
	return fileCall[fstypes.FindResult](ctx, c, "search_files",
		apitypes.FindRequest{Path: path, Pattern: pattern}, true)
}

func (c *Client) SearchWithinFiles(ctx context.Context, req fstypes.GrepRequest) (*fstypes.GrepResult, error) {
	return fileCall[fstypes.GrepResult](ctx, c, "search_within_files", req, true)
}

func (c *Client) ListAllowedDirectories(ctx context.Context) ([]string, error) {
	out, err := fileCall[apitypes.AllowedDirsResponse](ctx, c, "list_allowed_directories", struct{}{}, true)
	if err != nil {
		return nil, err
	}
	return out.Directories, nil
}

// Upload streams src to the server as a multipart body, so a large file is never
// held in memory on either side. filename is what the server sees as the part
// name; it only matters when path names an existing directory, in which case the
// server uploads into it under this name.
//
// The call is not retried: the body is a one-shot stream, and a replay would
// need the caller to seek back to the start.
func (c *Client) Upload(ctx context.Context, path string, filename string, src io.Reader) (*fstypes.WriteResult, error) {
	if filename == "" {
		filename = filepath.Base(path)
	}

	// io.Pipe lets multipart.Writer produce the body while the request consumes
	// it, which is what keeps the upload streaming rather than buffered.
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)

	go func() {
		part, err := mw.CreateFormFile("file", filename)
		if err != nil {
			pw.CloseWithError(err)
			return
		}
		if _, err := io.Copy(part, src); err != nil {
			pw.CloseWithError(err)
			return
		}
		pw.CloseWithError(mw.Close())
	}()
	defer pr.Close()

	var env struct {
		Data json.RawMessage `json:"data"`
	}
	err := c.doJSON(ctx, request{
		method:      http.MethodPost,
		path:        "/file/upload",
		query:       url.Values{"path": {path}},
		rawBody:     pr,
		contentType: mw.FormDataContentType(),
	}, &env)
	if err != nil {
		return nil, err
	}

	var out fstypes.WriteResult
	if len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, &out); err != nil {
			return nil, fmt.Errorf("decode upload result: %w", err)
		}
	}
	return &out, nil
}

// Download opens the file for streaming. The caller must close the returned
// reader. name is the filename the server suggested, which may differ from the
// last element of path only in that the server resolved it.
func (c *Client) Download(ctx context.Context, path string) (body io.ReadCloser, name string, size int64, err error) {
	resp, err := c.do(ctx, request{
		method: http.MethodGet,
		path:   "/file/download",
		query:  url.Values{"path": {path}},
		retry:  true,
	})
	if err != nil {
		return nil, "", 0, err
	}

	name = filepath.Base(path)
	if _, params, err := mime.ParseMediaType(resp.Header.Get("Content-Disposition")); err == nil {
		if got := params["filename"]; got != "" {
			name = got
		}
	}
	return resp.Body, name, resp.ContentLength, nil
}
