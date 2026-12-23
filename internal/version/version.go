// Package version holds the build version, injected at link time.
package version

// Version is overridden via -ldflags "-X agentcomputer/internal/version.Version=..."
// by the Makefile. A plain `go build` leaves it as "dev".
var Version = "dev"
