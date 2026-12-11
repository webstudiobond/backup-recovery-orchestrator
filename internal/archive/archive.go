// Package archive creates, checksum-verifies, and extracts modular uncompressed TAR backup containers.
package archive

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/cmdexec"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/safepath"
)

// Engine packages and verifies modular uncompressed TAR backup containers.
type Engine struct {
	Runner cmdexec.Runner
	Now    func() time.Time
}

// NewEngine builds an archive Engine backed by OSRunner when runner is nil.
func NewEngine(runner cmdexec.Runner) *Engine {
	if runner == nil {
		runner = cmdexec.OSRunner{}
	}
	return &Engine{
		Runner: runner,
		Now:    time.Now,
	}
}

// ArchiveStackFiles creates a sanitized zstd-compressed tar archive of stackRelDir from inside the LVM snapshot mount
// using default stream limits.
func (e *Engine) ArchiveStackFiles(
	ctx context.Context,
	snapshotMount string,
	stackRelDir string,
	filesCfg *config.FilesConfig,
	zstdLevel int,
	outPath string,
) (StackArchiveResult, error) {
	return e.ArchiveStackFilesWithLimits(ctx, snapshotMount, stackRelDir, filesCfg, zstdLevel, outPath, 0)
}

// ArchiveStackFilesWithLimits creates a sanitized zstd-compressed tar archive of stackRelDir from inside the LVM
// snapshot mount under the provided uncompressed byte ceiling. The stack directory is addressed relative to the mount,
// because the snapshot mirrors the home volume root and never the host directory tree itself. It is opened once without
// following symlinks and handed to tar as a descriptor, so tar and the sanitizer read the same directory and never
// resolve a path again.
func (e *Engine) ArchiveStackFilesWithLimits(
	ctx context.Context,
	snapshotMount string,
	stackRelDir string,
	filesCfg *config.FilesConfig,
	zstdLevel int,
	outPath string,
	maxBytes int64,
) (StackArchiveResult, error) {
	if err := ctx.Err(); err != nil {
		return StackArchiveResult{}, fmt.Errorf("context canceled before archiving stack files: %w", err)
	}
	if err := safepath.ValidateRelDir(stackRelDir, "snapshot stack directory"); err != nil {
		return StackArchiveResult{}, fmt.Errorf("validate snapshot stack directory: %w", err)
	}

	snapSourceDir := filepath.Join(filepath.Clean(snapshotMount), stackRelDir)
	stackDir, openErr := openStackDir(snapSourceDir)
	if openErr != nil {
		return StackArchiveResult{}, fmt.Errorf("open snapshot source directory: %w", openErr)
	}

	res, runErr := e.archiveOpenStackDir(ctx, stackDir, snapSourceDir, filesCfg, zstdLevel, outPath, maxBytes)
	if closeErr := stackDir.Close(); closeErr != nil {
		runErr = errors.Join(runErr, fmt.Errorf("close snapshot source directory %q: %w", snapSourceDir, closeErr))
	}
	if runErr != nil {
		return StackArchiveResult{}, fmt.Errorf("archive stack files from %q: %w", snapSourceDir, runErr)
	}
	return res, nil
}

func (e *Engine) archiveOpenStackDir(
	ctx context.Context,
	stackDir *os.File,
	snapSourceDir string,
	filesCfg *config.FilesConfig,
	zstdLevel int,
	outPath string,
	maxBytes int64,
) (StackArchiveResult, error) {
	if mkErr := os.MkdirAll(filepath.Dir(outPath), 0o700); mkErr != nil {
		return StackArchiveResult{}, fmt.Errorf("create archive staging directory: %w", mkErr)
	}

	args := make([]string, 0, 12+len(filesCfg.Excludes))
	args = append(args, "--wildcards")
	if filesCfg.NoWildcardsMatchSlash {
		args = append(args, "--no-wildcards-match-slash")
	}
	args = append(args, "-cpf", "-", "--numeric-owner")
	if filesCfg.ExcludesFile != "" {
		args = append(args, "--exclude-from="+filesCfg.ExcludesFile)
	}
	for _, pat := range filesCfg.Excludes {
		if strings.TrimSpace(pat) == "" {
			continue
		}
		args = append(args, "--exclude="+pat)
	}
	args = append(args, "-C", cmdexec.ChildDirPath, "--", ".")

	return e.streamSanitizedStackTarToZstdFile(ctx, snapSourceDir, stackDir, args, zstdLevel, outPath, maxBytes)
}

// ArchiveHostFiles captures configured host paths outside stack_dir into outPath relative to root.
func (e *Engine) ArchiveHostFiles(
	ctx context.Context,
	items []config.HostFileConfig,
	zstdLevel int,
	outPath string,
) ([]ManifestHostFile, int64, error) {
	res, err := e.ArchiveHostFilesWithLimits(ctx, items, zstdLevel, outPath, 0)
	if err != nil {
		return nil, 0, err
	}
	return res.Records, res.UncompressedBytes, nil
}

// ArchiveHostFilesWithLimits captures strict host_files entries without symlinks under an uncompressed byte ceiling.
func (e *Engine) ArchiveHostFilesWithLimits(
	ctx context.Context,
	items []config.HostFileConfig,
	zstdLevel int,
	outPath string,
	maxBytes int64,
) (HostArchiveResult, error) {
	return e.archiveHostPaths(ctx, toHostFileConfigItems(items), zstdLevel, outPath, maxBytes, false)
}

// ArchiveSelfBackupFilesWithLimits captures bro self-backup host files under maxBytes, dereferencing symlinks to regular files.
func (e *Engine) ArchiveSelfBackupFilesWithLimits(
	ctx context.Context,
	items []config.HostFileConfig,
	zstdLevel int,
	outPath string,
	maxBytes int64,
) (HostArchiveResult, error) {
	return e.archiveHostPaths(ctx, toHostFileConfigItems(items), zstdLevel, outPath, maxBytes, true)
}

func toHostFileConfigItems(items []config.HostFileConfig) []HostFileConfigItem {
	out := make([]HostFileConfigItem, 0, len(items))
	for i := range items {
		out = append(out, HostFileConfigItem{
			Path:     items[i].Path,
			Optional: items[i].Optional,
		})
	}
	return out
}

func defaultArchiveCreateFile(path string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Clean(path), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create archive output %q: %w", path, err)
	}
	return f, nil
}

func defaultArchiveCloseFile(f *os.File) error {
	if err := f.Close(); err != nil {
		return fmt.Errorf("close archive file: %w", err)
	}
	return nil
}

var (
	archivePipe       = os.Pipe
	archiveCreateFile = defaultArchiveCreateFile
	archiveCloseFile  = defaultArchiveCloseFile
)

func validateHostRelPath(cleanPath, tarRel string) error {
	if !filepath.IsAbs(cleanPath) || tarRel == "" || tarRel == "." || strings.HasPrefix(tarRel, "-") {
		return fmt.Errorf("unsafe host_file path %q", cleanPath)
	}
	return nil
}

func ensureNonEmptyFile(path string) error {
	info, err := os.Stat(filepath.Clean(path))
	if err != nil {
		return fmt.Errorf("stat archive %q: %w", path, err)
	}
	if info.Size() == 0 {
		return fmt.Errorf("archive %q is unexpectedly empty", path)
	}
	return nil
}
