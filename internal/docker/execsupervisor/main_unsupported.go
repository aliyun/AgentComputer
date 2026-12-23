//go:build !linux

package execsupervisor

import "errors"

// Main is only supported on Linux, where child subreapers are available.
func Main() int {
	return report(errors.New("exec supervisor is supported only on Linux"))
}
