# web/console

`dist/` here is the built admin console, produced by `make console` from the Vite
project in the repository root's `console/` directory. It is not tracked: the
bundle is a build artifact, and committing hashed asset filenames makes every
frontend change a large, unreviewable diff.

This README is tracked on purpose. `web/embed.go` embeds this directory with
`//go:embed all:console`, and a `//go:embed` pattern that matches no files is a
compile error — without a tracked file here, `go build`, `go vet` and
`go test ./...` would all fail on a checkout where `npm` has never run, forcing
anyone touching only Go code to install Node.

`make build` depends on `make console`, so a binary produced through make always
contains a current bundle. A binary produced by a bare `go build` may contain
none, in which case the server logs a warning at startup and `/admin/` answers
with a plain-text hint instead of the console.
