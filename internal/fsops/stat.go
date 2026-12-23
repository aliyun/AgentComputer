package fsops

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/djherbis/times"
)

// Stat reports metadata for a file or directory.
func (o *Ops) Stat(path string) (*FileInfo, error) {
	const op = "stat"

	validPath, osInfo, err := o.statPath(op, path)
	if err != nil {
		return nil, err
	}
	return o.fileInfo(op, validPath, osInfo)
}

func (o *Ops) fileInfo(op, validPath string, osInfo os.FileInfo) (*FileInfo, error) {
	timespec, err := times.Stat(validPath)
	if err != nil {
		return nil, wrapOSError(op, validPath, err)
	}

	// Not every filesystem records a birth time; an unset Created is more
	// honest than passing the modification time off as the creation time.
	created := time.Time{}
	if timespec.HasBirthTime() {
		created = timespec.BirthTime()
	}

	info := &FileInfo{
		Path:        validPath,
		Name:        filepath.Base(validPath),
		Size:        osInfo.Size(),
		Permissions: fmt.Sprintf("%04o", osInfo.Mode().Perm()),
		IsDirectory: osInfo.IsDir(),
		IsFile:      !osInfo.IsDir(),
		MIMEType:    "inode/directory",
		Created:     created,
		Modified:    timespec.ModTime(),
		Accessed:    timespec.AccessTime(),
	}
	if !osInfo.IsDir() {
		info.MIMEType = detectMimeType(validPath)
	}
	return info, nil
}
