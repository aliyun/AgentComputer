//go:build !linux && !darwin

package restricted

import (
	"errors"
	"os"
)

func openControl(string) (*os.File, error) {
	return nil, errors.New("restricted execution requires Linux")
}
