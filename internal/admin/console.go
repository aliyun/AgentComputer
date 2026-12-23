package admin

import (
	"io/fs"
	"log"
	"net/http"
	"path"
	"strings"
)

// NewConsoleHandler serves the built console bundle. The filesystem passed in is
// rooted at the bundle itself, and the request path is expected to be relative to
// the console's mount point, so the caller strips the /admin prefix.
//
// Anything present in the bundle is served as a file; everything else falls back
// to index.html. The console owns its own routes (/admin/tools and the rest), so
// a deep link or a reload has to reach the shell rather than a 404.
//
// A missing bundle is not fatal. web/embed.go anchors its //go:embed on the
// parent directory precisely so the Go toolchain works without Node, which means
// a bare `go build` produces a binary with no console in it. That case gets a
// plain-text explanation rather than a confusing blank page.
func NewConsoleHandler(bundle fs.FS) http.Handler {
	index, err := fs.ReadFile(bundle, "index.html")
	if err != nil {
		log.Printf("admin console not built, /admin/ will explain how (run 'make console')")
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte("The admin console was not built into this binary.\n" +
				"Run 'make console' (or 'make build', which depends on it) and restart.\n"))
		})
	}

	files := http.FileServer(http.FS(bundle))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")

		if name != "" && isFile(bundle, name) {
			// Vite fingerprints everything under assets/, so those URLs can never
			// mean different bytes later. Nothing else in the bundle is hashed.
			if strings.HasPrefix(name, "assets/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			}
			files.ServeHTTP(w, r)
			return
		}

		// index.html must not be cached: it names the hashed asset files, so a
		// stale copy asks for chunks that an upgraded binary no longer has.
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(index)
	})
}

func isFile(fsys fs.FS, name string) bool {
	info, err := fs.Stat(fsys, name)
	return err == nil && !info.IsDir()
}
