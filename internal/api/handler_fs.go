package api

import (
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/audit"
	"agentcomputer/internal/fsops"

	"github.com/go-chi/chi/v5"
)

// maxFormValueSize bounds a non-file multipart field, so a malformed upload
// cannot grow the destination path without limit.
const maxFormValueSize = 4 << 10

// mountFileRoutes registers the file endpoints, which mirror the MCP tool set
// one for one. Unlike the MCP tools they are not subject to the admin console's
// tool switches: those exist to shape what a model may reach for,
// while an API client is already trusted by its bearer token.
func mountFileRoutes(r chi.Router, ops *fsops.Ops) {
	if ops == nil {
		r.HandleFunc("/file/*", func(w http.ResponseWriter, r *http.Request) {
			fileUnavailable(w, r, "filesystem access is disabled")
		})
		return
	}
	registerFileRoutes(r, func(handler func(*fsops.Ops) http.HandlerFunc) http.HandlerFunc {
		return handler(ops)
	})
}

func fileUnavailable(w http.ResponseWriter, r *http.Request, message string) {
	writeFileFailure(w, r, http.StatusServiceUnavailable, message, apitypes.FileErrorData{ErrorType: "unavailable"})
}

type bindFileHandler func(func(*fsops.Ops) http.HandlerFunc) http.HandlerFunc

func registerFileRoutes(r chi.Router, bind bindFileHandler) {
	r.Post("/file/read_file", fileHandler(bind, (*fsops.Ops).Read))
	r.Post("/file/read_multiple_files", fileHandler(bind, func(ops *fsops.Ops, req apitypes.MultiReadRequest) (apitypes.MultiReadResponse, error) {
		entries, err := ops.ReadMultiple(req.Paths)
		return apitypes.MultiReadResponse{Files: entries}, err
	}))
	r.Post("/file/write_file", fileHandler(bind, (*fsops.Ops).Write))
	r.Post("/file/modify_file", fileHandler(bind, (*fsops.Ops).Replace))
	r.Post("/file/delete_file", fileHandler(bind, func(ops *fsops.Ops, req apitypes.DeleteRequest) (*fsops.DeleteResult, error) {
		return ops.Delete(req.Path, req.Recursive)
	}))
	r.Post("/file/copy_file", fileHandler(bind, func(ops *fsops.Ops, req apitypes.TransferRequest) (*fsops.TransferResult, error) {
		return ops.Copy(req.Source, req.Destination)
	}))
	r.Post("/file/move_file", fileHandler(bind, func(ops *fsops.Ops, req apitypes.TransferRequest) (*fsops.TransferResult, error) {
		return ops.Move(req.Source, req.Destination)
	}))
	r.Post("/file/list_directory", fileHandler(bind, func(ops *fsops.Ops, req apitypes.PathRequest) (*fsops.ListResult, error) {
		return ops.List(req.Path)
	}))
	r.Post("/file/create_directory", fileHandler(bind, func(ops *fsops.Ops, req apitypes.PathRequest) (*fsops.MkdirResult, error) {
		return ops.Mkdir(req.Path)
	}))
	r.Post("/file/tree", fileHandler(bind, func(ops *fsops.Ops, req apitypes.TreeRequest) (*fsops.FileNode, error) {
		return ops.Tree(req.Path, req.Depth, req.FollowSymlinks)
	}))
	r.Post("/file/get_file_info", fileHandler(bind, func(ops *fsops.Ops, req apitypes.PathRequest) (*fsops.FileInfo, error) {
		return ops.Stat(req.Path)
	}))
	r.Post("/file/search_files", fileHandler(bind, func(ops *fsops.Ops, req apitypes.FindRequest) (*fsops.FindResult, error) {
		return ops.Find(req.Path, req.Pattern)
	}))
	r.Post("/file/search_within_files", fileHandler(bind, (*fsops.Ops).Grep))
	r.Post("/file/list_allowed_directories", bind(func(ops *fsops.Ops) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			writeFileData(w, r, apitypes.AllowedDirsResponse{Directories: ops.AllowedDirs()})
		}
	}))
	r.Post("/file/upload", bind(makeFileUploadHandler))
	r.Get("/file/download", bind(makeFileDownloadHandler))
}

// fileHandler decodes the request body into T and renders whatever the
// operation returns, so each route above is just the call it makes.
func fileHandler[T, V any](bind bindFileHandler, run func(*fsops.Ops, T) (V, error)) http.HandlerFunc {
	return bind(func(ops *fsops.Ops) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var req T
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeFileFailure(w, r, http.StatusBadRequest, "invalid request body",
					apitypes.FileErrorData{ErrorType: fsops.TypeInvalidArg})
				return
			}

			auditFileRequest(r.Context(), req)
			data, err := run(ops, req)
			if err != nil {
				writeFileError(w, r, err)
				return
			}
			writeFileData(w, r, data)
		}
	})
}

func makeFileUploadHandler(ops *fsops.Ops) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Query().Get("path")
		auditPath(r.Context(), path)
		audit.Update(r.Context(), func(e *audit.Event) { e.Details["transferred_bytes"] = int64(0) })
		reader, err := r.MultipartReader()
		if err != nil {
			writeFileFailure(w, r, http.StatusBadRequest,
				"expected a multipart/form-data body with a file part",
				apitypes.FileErrorData{ErrorType: fsops.TypeInvalidArg})
			return
		}

		// The path may arrive as a query parameter or as a form field. A form
		// field only works when it precedes the file part, because the body is
		// streamed to disk rather than buffered.
		for {
			part, err := reader.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				writeFileFailure(w, r, http.StatusBadRequest, "malformed multipart body",
					apitypes.FileErrorData{ErrorType: fsops.TypeInvalidArg})
				return
			}

			if part.FormName() == "path" {
				value, err := io.ReadAll(io.LimitReader(part, maxFormValueSize))
				part.Close()
				if err != nil {
					writeFileFailure(w, r, http.StatusBadRequest, "malformed multipart body",
						apitypes.FileErrorData{ErrorType: fsops.TypeInvalidArg})
					return
				}
				path = strings.TrimSpace(string(value))
				auditPath(r.Context(), path)
				continue
			}
			if part.FormName() != "file" {
				part.Close()
				continue
			}

			if path == "" {
				part.Close()
				writeFileFailure(w, r, http.StatusBadRequest,
					"path is required, as a query parameter or as a form field sent before the file",
					apitypes.FileErrorData{ErrorType: fsops.TypeInvalidArg})
				return
			}

			destination := uploadDestination(ops, path, part.FileName())
			auditPath(r.Context(), destination)
			stream := &uploadCounter{reader: part}
			result, err := ops.WriteFrom(destination, stream)
			// Exclude bytes drained when closing an oversized multipart part.
			audit.Update(r.Context(), func(e *audit.Event) { e.Details["transferred_bytes"] = stream.bytes })
			part.Close()
			if err != nil {
				writeFileError(w, r, err)
				if stream.err != nil {
					audit.Outcome(r.Context(), audit.Failure, "transfer_failed")
				}
				return
			}
			writeFileData(w, r, result)
			return
		}

		writeFileFailure(w, r, http.StatusBadRequest, "no file part in the multipart body",
			apitypes.FileErrorData{ErrorType: fsops.TypeInvalidArg})
	}
}

// uploadDestination treats a path that names an existing directory as the
// directory to upload into, which is what a client sending a whole file expects.
// The uploaded name is reduced to its last element so it cannot climb out.
func uploadDestination(ops *fsops.Ops, path, filename string) string {
	name := filepath.Base(filepath.Clean("/" + filename))
	if name == "." || name == string(filepath.Separator) {
		return path
	}
	if info, err := ops.Stat(path); err == nil && info.IsDirectory {
		return filepath.Join(path, name)
	}
	return path
}

// Exposing WriterTo would bypass byte and source-error tracking.
type uploadCounter struct {
	reader io.Reader
	bytes  int64
	err    error
}

func (c *uploadCounter) Read(p []byte) (int, error) {
	n, err := c.reader.Read(p)
	c.bytes += int64(n)
	if err != nil && err != io.EOF {
		c.err = err
	}
	return n, err
}

func makeFileDownloadHandler(ops *fsops.Ops) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Query().Get("path")
		auditPath(r.Context(), path)
		audit.Update(r.Context(), func(e *audit.Event) { e.Details["transferred_bytes"] = int64(0) })
		body, info, err := ops.Open(path)
		if err != nil {
			writeFileError(w, r, err)
			return
		}
		defer body.Close()
		auditPath(r.Context(), info.Path)
		audit.Update(r.Context(), func(e *audit.Event) { e.Details["expected_bytes"] = info.Size })

		w.Header().Set("Content-Type", info.MIMEType)
		w.Header().Set("Content-Length", strconv.FormatInt(info.Size, 10))
		w.Header().Set("Content-Disposition",
			mime.FormatMediaType("attachment", map[string]string{"filename": info.Name}))

		// Appending an error JSON after a failed copy would corrupt the download.
		w.WriteHeader(http.StatusOK)
		n, copyErr := io.Copy(w, body)
		audit.Update(r.Context(), func(e *audit.Event) { e.Details["transferred_bytes"] = n })
		if copyErr != nil || n != info.Size {
			audit.Outcome(r.Context(), audit.Failure, "transfer_failed")
			return
		}
		audit.Outcome(r.Context(), audit.Success, "")
	}
}

func writeFileData(w http.ResponseWriter, r *http.Request, data any) {
	auditFileResult(r.Context(), data)
	writeJSON(w, http.StatusOK, apitypes.FileResponse{Success: true, Data: data})
}

func writeFileFailure(w http.ResponseWriter, r *http.Request, status int, message string, data apitypes.FileErrorData) {
	auditFileFailure(r.Context(), data.ErrorType)
	writeJSON(w, status, apitypes.FileResponse{Message: message, Data: data})
}

func writeFileError(w http.ResponseWriter, r *http.Request, err error) {
	fsErr, ok := fsops.AsError(err)
	if !ok {
		writeFileFailure(w, r, http.StatusInternalServerError, err.Error(),
			apitypes.FileErrorData{ErrorType: fsops.TypeIO})
		return
	}

	writeFileFailure(w, r, fileErrorStatus(fsErr.Type), fsErr.Error(), apitypes.FileErrorData{
		ErrorType: fsErr.Type,
		ErrnoName: fsErr.ErrnoName(),
		Path:      fsErr.Path,
		Retryable: fsErr.Retryable,
	})
}

func fileErrorStatus(t fsops.ErrorType) int {
	switch t {
	case fsops.TypeDenied:
		return http.StatusForbidden
	case fsops.TypeNotFound:
		return http.StatusNotFound
	case fsops.TypeInvalidArg, fsops.TypeDecode:
		return http.StatusBadRequest
	case fsops.TypeExists, fsops.TypeIsDir, fsops.TypeNotDir:
		return http.StatusConflict
	case fsops.TypeTooLarge:
		return http.StatusRequestEntityTooLarge
	default:
		return http.StatusInternalServerError
	}
}
