package archive

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

func defaultOpenStackDir(path string) (*os.File, error) {
	file, err := os.OpenFile(filepath.Clean(path), os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("open %q: %w", path, err)
	}
	return file, nil
}

var openStackDir = defaultOpenStackDir

func sameOpenDirectory(file *os.File, root *os.Root) (bool, error) {
	fileInfo, err := file.Stat()
	if err != nil {
		return false, fmt.Errorf("stat directory descriptor: %w", err)
	}
	rootInfo, err := root.Stat(".")
	if err != nil {
		return false, fmt.Errorf("stat sanitizer root: %w", err)
	}
	return os.SameFile(fileInfo, rootInfo), nil
}
