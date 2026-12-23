package web

import "embed"

// ConsoleFS carries the built admin console under console/dist, and DocsFS the
// documentation site under docsite/dist. Both patterns anchor on the parent
// directory rather than on dist, so that the tracked console/README.md and
// docsite/README.md satisfy them: //go:embed is a compile error when it matches
// nothing, and a bare `go build`, `go vet` or `go test ./...` must not require
// Node. Serving code therefore has to tolerate an absent dist.
//
// `make build` still depends on `make console`, so a binary produced through
// make necessarily carries a current bundle — the anchor only keeps the Go
// toolchain usable on a checkout where npm has never run.
//
//go:embed all:console
var ConsoleFS embed.FS

//go:embed all:docsite
var DocsFS embed.FS
