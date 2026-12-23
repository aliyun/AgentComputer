//go:build linux || darwin

package restricted

import (
	"os"
	"syscall"
)

func openControl(path string) (*os.File, error) {
	if err := syscall.Mkfifo(path, 0600); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0600)
}
