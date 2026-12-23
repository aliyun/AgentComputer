//go:build !linux && !darwin

package execution

import "os"

func fileIdentity(info os.FileInfo) (identity, error) { return identity{}, os.ErrInvalid }
func lockExclusive(file *os.File) error               { return os.ErrInvalid }
func diskBudget(root *os.Root) error                  { return os.ErrInvalid }
