package lvm

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const groupOrOtherWriteBits = os.FileMode(0o022)

func (m *Manager) prepareMountPoint(mountPoint string) error {
	if err := m.verifyNoSymlink(existingAncestor(mountPoint)); err != nil {
		return err
	}
	if err := os.MkdirAll(mountPoint, 0o750); err != nil {
		return fmt.Errorf("create snapshot mount point %q: %w", mountPoint, err)
	}
	if err := m.verifyNoSymlink(mountPoint); err != nil {
		return err
	}
	return m.verifyMountPointChain(mountPoint)
}

func (m *Manager) verifyNoSymlink(path string) error {
	resolveFn := m.ResolvePathFn
	if resolveFn == nil {
		resolveFn = filepath.EvalSymlinks
	}
	resolved, err := resolveFn(path)
	if err != nil {
		return fmt.Errorf("resolve %q: %w", path, err)
	}
	if resolved != path {
		return fmt.Errorf("%q must not contain symlinks: it resolves to %q", path, resolved)
	}
	return nil
}

func (m *Manager) verifyMountPointChain(mountPoint string) error {
	statFn := m.MountPointStatFn
	if statFn == nil {
		statFn = os.Stat
	}

	separator := string(filepath.Separator)
	chain := strings.Split(mountPoint, separator)
	var (
		chainDirectory string
		fileSystem     uint64
		haveReference  bool
	)
	for _, part := range chain[:len(chain)-1] {
		chainDirectory += separator + part
		if chainDirectory == separator {
			continue
		}
		dirFileSystem, err := trustedDirectoryID(statFn, chainDirectory)
		if err != nil {
			return err
		}
		if !haveReference {
			fileSystem, haveReference = dirFileSystem, true
			continue
		}
		if dirFileSystem != fileSystem {
			return fmt.Errorf("%q is a mount point: snapshot mount point %q must stay on one filesystem", chainDirectory, mountPoint)
		}
	}
	return nil
}

func trustedDirectoryID(statFn func(string) (fs.FileInfo, error), dir string) (uint64, error) {
	info, err := statFn(dir)
	if err != nil {
		return 0, fmt.Errorf("stat %q: %w", dir, err)
	}
	if !info.IsDir() {
		return 0, fmt.Errorf("%q is not a directory", dir)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat == nil {
		return 0, fmt.Errorf("%q has no ownership metadata", dir)
	}
	if stat.Uid != 0 {
		return 0, fmt.Errorf("%q is owned by uid %d and must be owned by root", dir, stat.Uid)
	}
	if perm := info.Mode().Perm(); perm&groupOrOtherWriteBits != 0 {
		return 0, fmt.Errorf("%q has mode %04o and must not grant write permission to group or others", dir, perm)
	}
	return fileSystemID(stat.Dev), nil
}

func fileSystemID[T ~int32 | ~uint64](dev T) uint64 {
	return uint64(dev)
}
