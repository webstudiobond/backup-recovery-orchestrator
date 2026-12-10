package config

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

const groupOrOtherPerm os.FileMode = 0o077

type fileOwner struct {
	uid int
	gid int
}

func defaultRequiredOwner() fileOwner {
	return fileOwner{uid: 0, gid: 0}
}

func defaultFileStat(file *os.File) (fs.FileInfo, error) {
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("fstat: %w", err)
	}
	return info, nil
}

func defaultStatSys(info fs.FileInfo) (*syscall.Stat_t, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return stat, ok
}

var (
	requiredOwner = defaultRequiredOwner
	osLstat       = os.Lstat
	osOpenFile    = os.OpenFile
	fileStat      = defaultFileStat
	statSysFn     = defaultStatSys
)

func verifyTrustedDir(path string) error {
	info, err := osLstat(filepath.Clean(path))
	if err != nil {
		return fmt.Errorf("stat config directory %q: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("config directory %q must be a real directory and not a symlink", path)
	}
	return verifyTrustedOwner("config directory", path, info)
}

func readTrustedFile(path string) (data []byte, err error) {
	cleanPath := filepath.Clean(path)

	info, err := osLstat(cleanPath)
	if err != nil {
		return nil, fmt.Errorf("stat config file %q: %w", cleanPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("config file %q must not be a symlink", cleanPath)
	}

	file, err := osOpenFile(cleanPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open config file %q: %w", cleanPath, err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close config file %q: %w", cleanPath, closeErr))
		}
	}()

	openedInfo, err := fileStat(file)
	if err != nil {
		return nil, fmt.Errorf("stat config file %q: %w", cleanPath, err)
	}
	if !openedInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("config file %q must be a regular file", cleanPath)
	}
	if ownerErr := verifyTrustedOwner("config file", cleanPath, openedInfo); ownerErr != nil {
		return nil, ownerErr
	}

	data, err = io.ReadAll(file)
	if err != nil {
		return nil, fmt.Errorf("read config file %q: %w", cleanPath, err)
	}
	return data, nil
}

func verifyTrustedOwner(label, path string, info fs.FileInfo) error {
	stat, ok := statSysFn(info)
	if !ok || stat == nil {
		return fmt.Errorf("%s %q missing ownership metadata", label, path)
	}

	owner := requiredOwner()
	if owner.uid < 0 || owner.gid < 0 || uint64(stat.Uid) != uint64(owner.uid) || uint64(stat.Gid) != uint64(owner.gid) {
		return fmt.Errorf("%s %q owned by uid %d gid %d, expected uid %d gid %d", label, path, stat.Uid, stat.Gid, owner.uid, owner.gid)
	}
	if perm := info.Mode().Perm(); perm&groupOrOtherPerm != 0 {
		return fmt.Errorf("%s %q has mode %04o and must grant no permissions to group and others", label, path, perm)
	}
	return nil
}
