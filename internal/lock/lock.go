// Package lock provides advisory file locking for single-instance orchestrator execution.
package lock

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

const defaultLockPath = "/run/bro/bro.lock"

// ErrLocked indicates another orchestrator process already holds the lock file.
var ErrLocked = errors.New("lock already held by another process")

// FileLock guards exclusive single-instance execution across scheduled and manual runs.
type FileLock struct {
	file *os.File
	path string
	mu   sync.Mutex
}

func defaultFlock(fd, how int) error {
	if err := syscall.Flock(fd, how); err != nil {
		return fmt.Errorf("flock: %w", err)
	}
	return nil
}

func defaultCloseFile(f *os.File) error {
	if err := f.Close(); err != nil {
		return fmt.Errorf("close file: %w", err)
	}
	return nil
}

func defaultFileStat(f *os.File) (fs.FileInfo, error) {
	info, err := f.Stat()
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
	lockPath    = defaultLockPath
	osMkdirAll  = os.MkdirAll
	osLstat     = os.Lstat
	osOpenFile  = os.OpenFile
	osGeteuid   = os.Geteuid
	fileStat    = defaultFileStat
	statSysFn   = defaultStatSys
	flockFn     = defaultFlock
	closeFile   = defaultCloseFile
	maxIntLimit = uintptr(math.MaxInt)
)

// Acquire obtains a non-blocking exclusive advisory lock on the host runtime lock file so overlapping runs fail immediately.
func Acquire(ctx context.Context) (*FileLock, error) {
	return acquirePath(ctx, lockPath)
}

func acquirePath(ctx context.Context, path string) (*FileLock, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("context canceled before acquiring lock: %w", err)
	}

	cleanPath := filepath.Clean(path)
	if !filepath.IsAbs(cleanPath) || cleanPath == string(filepath.Separator) {
		return nil, errors.New("lock file path must be an absolute non-root path")
	}

	if dirErr := ensureLockDir(filepath.Dir(cleanPath)); dirErr != nil {
		return nil, dirErr
	}

	file, openErr := openVerifiedLockFile(cleanPath)
	if openErr != nil {
		return nil, openErr
	}

	fd := file.Fd()
	if fd > maxIntLimit {
		closeErr := closeFile(file)
		return nil, errors.Join(errors.New("file descriptor exceeds int range"), closeErr)
	}

	if flockErr := flockFn(int(fd), syscall.LOCK_EX|syscall.LOCK_NB); flockErr != nil {
		closeErr := closeFile(file)
		if errors.Is(flockErr, syscall.EWOULDBLOCK) || errors.Is(flockErr, syscall.EAGAIN) {
			return nil, errors.Join(fmt.Errorf("%w: %s", ErrLocked, cleanPath), closeErr)
		}
		return nil, errors.Join(fmt.Errorf("acquire flock on %q: %w", cleanPath, flockErr), closeErr)
	}

	return &FileLock{
		file: file,
		path: cleanPath,
	}, nil
}

func ensureLockDir(dir string) error {
	if err := osMkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create lock directory %q: %w", dir, err)
	}

	info, statErr := osLstat(dir)
	if statErr != nil {
		return fmt.Errorf("stat lock directory %q: %w", dir, statErr)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("lock directory %q must be a real directory", dir)
	}
	if ownerErr := verifyOwnerUID(dir, "lock directory", info); ownerErr != nil {
		return ownerErr
	}
	if perm := info.Mode().Perm(); perm&0o022 != 0 {
		return fmt.Errorf("lock directory %q has group or world writable mode %04o", dir, perm)
	}
	return nil
}

func openVerifiedLockFile(cleanPath string) (*os.File, error) {
	file, err := osOpenFile(cleanPath, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file %q: %w", cleanPath, err)
	}

	info, statErr := fileStat(file)
	if statErr != nil {
		closeErr := closeFile(file)
		return nil, errors.Join(fmt.Errorf("stat lock file %q: %w", cleanPath, statErr), closeErr)
	}
	if !info.Mode().IsRegular() {
		closeErr := closeFile(file)
		return nil, errors.Join(fmt.Errorf("lock file %q must be a regular file", cleanPath), closeErr)
	}
	if ownerErr := verifyOwnerUID(cleanPath, "lock file", info); ownerErr != nil {
		closeErr := closeFile(file)
		return nil, errors.Join(ownerErr, closeErr)
	}
	return file, nil
}

func verifyOwnerUID(path, label string, info fs.FileInfo) error {
	stat, ok := statSysFn(info)
	if !ok || stat == nil {
		return fmt.Errorf("%s %q missing ownership metadata", label, path)
	}
	expectedUID := osGeteuid()
	if expectedUID < 0 || uint64(stat.Uid) != uint64(expectedUID) {
		return fmt.Errorf("%s %q owned by uid %d, expected %d", label, path, stat.Uid, expectedUID)
	}
	return nil
}

// Path returns the cleaned filesystem path of the held lock file.
func (l *FileLock) Path() string {
	return l.path
}

// Release unlocks and closes the underlying file descriptor idempotently so deferred cleanup is always safe.
func (l *FileLock) Release() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.file == nil {
		return nil
	}

	file := l.file
	l.file = nil

	var unlockErr error
	fd := file.Fd()
	if fd <= maxIntLimit {
		if flockErr := flockFn(int(fd), syscall.LOCK_UN); flockErr != nil {
			unlockErr = fmt.Errorf("release flock on %q: %w", l.path, flockErr)
		}
	}

	closeErr := closeFile(file)
	if closeErr != nil {
		closeErr = fmt.Errorf("close lock file %q: %w", l.path, closeErr)
	}

	return errors.Join(unlockErr, closeErr)
}
