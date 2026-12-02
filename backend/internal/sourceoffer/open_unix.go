//go:build unix

package sourceoffer

import (
	"fmt"
	"os"
	"syscall"
)

func openRegular(path string) (*os.File, error) {
	if path == "" {
		return nil, fmt.Errorf("source archive path is empty")
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("open source archive: %w", err)
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, fmt.Errorf("stat source archive: %w", err)
	}
	if !info.Mode().IsRegular() {
		file.Close()
		return nil, fmt.Errorf("source archive must be a regular file")
	}
	return file, nil
}
