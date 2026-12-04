// Package atomicfile writes files atomically via exclusive sibling .part files and prunes stale temporary artifacts.
package atomicfile

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	partFilePrefix     = ".bro-"
	partFileSuffix     = ".part"
	partTokenBytes     = 8
	maxPartCreateTries = 16
	defaultFileMode    = 0o600
)

var (
	osOpenRoot   = os.OpenRoot
	randRead     = rand.Read
	rootClose    = (*os.Root).Close
	rootOpen     = (*os.Root).Open
	rootOpenFile = (*os.Root).OpenFile
	rootLstat    = (*os.Root).Lstat
	rootRemove   = (*os.Root).Remove
	rootRename   = (*os.Root).Rename
	fileSync     = (*os.File).Sync
	fileChmod    = (*os.File).Chmod
	fileClose    = (*os.File).Close
	fileStat     = (*os.File).Stat
	fileReadDir  = (*os.File).ReadDir
)

// PruneStaleParts removes leftover regular .bro-*.part files inside dir while ignoring symlinks and directories.
func PruneStaleParts(dir string) error {
	cleanDir := filepath.Clean(dir)
	root, openErr := osOpenRoot(cleanDir)
	if openErr != nil {
		if errors.Is(openErr, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open directory %q to prune stale parts: %w", cleanDir, openErr)
	}

	pruneErr := pruneStalePartsInRoot(root, cleanDir)
	if closeErr := rootClose(root); closeErr != nil {
		return errors.Join(pruneErr, fmt.Errorf("close directory %q: %w", cleanDir, closeErr))
	}
	return pruneErr
}

// Write streams non-empty content through an exclusive sibling .part file, flushes it, and atomically renames it to finalName.
func Write(dir, finalName string, mode os.FileMode, writeFn func(f *os.File) error) error {
	if err := validateFinalName(finalName); err != nil {
		return err
	}
	if writeFn == nil {
		return errors.New("write callback must not be nil")
	}

	if mode == 0 {
		mode = defaultFileMode
	}

	cleanDir := filepath.Clean(dir)
	root, openErr := osOpenRoot(cleanDir)
	if openErr != nil {
		return fmt.Errorf("open target directory %q: %w", cleanDir, openErr)
	}

	writeErr := writeIntoRoot(root, finalName, mode, writeFn)
	if closeErr := rootClose(root); closeErr != nil {
		return errors.Join(writeErr, fmt.Errorf("close target directory %q: %w", cleanDir, closeErr))
	}
	return writeErr
}

func validateFinalName(finalName string) error {
	if finalName == "" || finalName == "." || finalName == ".." || strings.ContainsAny(finalName, "/\\\x00") {
		return fmt.Errorf("invalid target filename %q", finalName)
	}
	return nil
}

func isPartFileName(name string) bool {
	return len(name) > len(partFilePrefix)+len(partFileSuffix) &&
		!strings.ContainsAny(name, "/\\\x00") &&
		strings.HasPrefix(name, partFilePrefix) &&
		strings.HasSuffix(name, partFileSuffix)
}

func pruneStalePartsInRoot(root *os.Root, cleanDir string) error {
	dirFile, openErr := rootOpen(root, ".")
	if openErr != nil {
		return fmt.Errorf("open directory %q: %w", cleanDir, openErr)
	}
	entries, readErr := fileReadDir(dirFile, -1)
	closeErr := fileClose(dirFile)
	if combined := errors.Join(readErr, closeErr); combined != nil {
		return fmt.Errorf("read directory %q: %w", cleanDir, combined)
	}

	var errs []error
	for _, entry := range entries {
		name := entry.Name()
		if !isPartFileName(name) {
			continue
		}
		if err := pruneSinglePartEntry(root, name); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func pruneSinglePartEntry(root *os.Root, name string) error {
	info, statErr := rootLstat(root, name)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat stale partial file %q: %w", name, statErr)
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	if rmErr := rootRemove(root, name); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		return fmt.Errorf("remove stale partial file %q: %w", name, rmErr)
	}
	return nil
}

func writeIntoRoot(root *os.Root, finalName string, mode os.FileMode, writeFn func(f *os.File) error) error {
	partName, partFile, createErr := createExclusivePartFile(root, mode)
	if createErr != nil {
		return createErr
	}

	if writeErr := writeAndFlushPartFile(partFile, finalName, mode, writeFn); writeErr != nil {
		return cleanupPartOnError(root, partName, writeErr)
	}

	if renameErr := rootRename(root, partName, finalName); renameErr != nil {
		return cleanupPartOnError(root, partName, fmt.Errorf("rename %q to %q: %w", partName, finalName, renameErr))
	}

	return syncRootDir(root)
}

func createExclusivePartFile(root *os.Root, mode os.FileMode) (string, *os.File, error) {
	for range maxPartCreateTries {
		token, randErr := randomPartToken()
		if randErr != nil {
			return "", nil, randErr
		}
		partName := partFilePrefix + token + partFileSuffix
		file, openErr := rootOpenFile(root, partName, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode)
		if openErr == nil {
			return partName, file, nil
		}
		if errors.Is(openErr, os.ErrExist) {
			continue
		}
		return "", nil, fmt.Errorf("create temporary file %q: %w", partName, openErr)
	}
	return "", nil, errors.New("create temporary file: exhausted unique name attempts")
}

func randomPartToken() (string, error) {
	var raw [partTokenBytes]byte
	if _, err := randRead(raw[:]); err != nil {
		return "", fmt.Errorf("generate temporary file suffix: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

func writeAndFlushPartFile(partFile *os.File, finalName string, mode os.FileMode, writeFn func(f *os.File) error) error {
	writeErr := writeFn(partFile)
	var flushErr error
	if writeErr == nil {
		flushErr = flushPartFile(partFile, finalName, mode)
	}
	closeErr := fileClose(partFile)

	if combined := errors.Join(writeErr, flushErr, closeErr); combined != nil {
		return fmt.Errorf("write %q: %w", finalName, combined)
	}
	return nil
}

func flushPartFile(partFile *os.File, finalName string, mode os.FileMode) error {
	if err := verifyNonEmptyOpenFile(partFile, finalName); err != nil {
		return err
	}
	if err := fileChmod(partFile, mode); err != nil {
		return fmt.Errorf("chmod partial file for %q: %w", finalName, err)
	}
	if err := fileSync(partFile); err != nil {
		return fmt.Errorf("sync partial file for %q: %w", finalName, err)
	}
	return nil
}

func verifyNonEmptyOpenFile(file *os.File, finalName string) error {
	info, err := fileStat(file)
	if err != nil {
		return fmt.Errorf("stat partial file for %q: %w", finalName, err)
	}
	if info.Size() == 0 {
		return fmt.Errorf("archive %q is unexpectedly empty", finalName)
	}
	return nil
}

func cleanupPartOnError(root *os.Root, partName string, baseErr error) error {
	rmErr := rootRemove(root, partName)
	if rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		return errors.Join(baseErr, fmt.Errorf("remove temporary file %q: %w", partName, rmErr))
	}
	return baseErr
}

func syncRootDir(root *os.Root) error {
	dirFile, openErr := rootOpen(root, ".")
	if openErr != nil {
		return fmt.Errorf("open directory for sync: %w", openErr)
	}
	syncErr := fileSync(dirFile)
	if syncErr != nil && isUnsupportedDirSyncErr(syncErr) {
		syncErr = nil
	}
	closeErr := fileClose(dirFile)
	if combined := errors.Join(syncErr, closeErr); combined != nil {
		return fmt.Errorf("sync target directory: %w", combined)
	}
	return nil
}

func isUnsupportedDirSyncErr(err error) bool {
	return errors.Is(err, syscall.EINVAL) ||
		errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.EOPNOTSUPP) ||
		errors.Is(err, syscall.ENOSYS)
}
