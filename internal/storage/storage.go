// Package storage synchronizes backup containers to offsite mounts, directories, or rclone remotes and enforces retention.
package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/atomicfile"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/cmdexec"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/mount"
)

const copyBufferSize = 1 << 20

// SyncResult records which archives were copied, skipped, or pruned on a destination.
type SyncResult struct {
	Destination string
	Copied      []string
	Skipped     []string
	Pruned      []string
}

// Manager coordinates offsite synchronization, remote/local retention pruning, and rclone cleanup.
type Manager struct {
	Runner   cmdexec.Runner
	Verifier *mount.Verifier
}

// NewManager creates a storage Manager using OSRunner and a default Verifier when arguments are nil.
func NewManager(runner cmdexec.Runner, verifier *mount.Verifier) *Manager {
	if runner == nil {
		runner = cmdexec.OSRunner{}
	}
	if verifier == nil {
		verifier = mount.NewVerifier(runner)
	}
	return &Manager{
		Runner:   runner,
		Verifier: verifier,
	}
}

// SyncArchive copies a newly created local archive to dest and enforces remote retention for stackName.
func (m *Manager) SyncArchive(ctx context.Context, dest *config.DestinationConfig, stackName, srcArchivePath string, remoteKeepCount int) (SyncResult, error) {
	if err := ctx.Err(); err != nil {
		return SyncResult{}, fmt.Errorf("context canceled before syncing %q: %w", stackName, err)
	}
	if dest == nil {
		return SyncResult{}, errors.New("destination config must not be nil")
	}
	if dest.Type == config.DestTypeRclone {
		return m.syncArchiveRclone(ctx, dest, stackName, srcArchivePath, remoteKeepCount)
	}
	if err := m.Verifier.EnsureReady(ctx, dest); err != nil {
		return SyncResult{}, fmt.Errorf("verify destination %q: %w", dest.Name, err)
	}

	remoteStackDir, mkErr := prepareRemoteStackDir(dest.BackupDir, stackName)
	if mkErr != nil {
		return SyncResult{}, mkErr
	}

	res := SyncResult{Destination: dest.Name}
	copied, err := copyArchiveIfChanged(ctx, srcArchivePath, remoteStackDir)
	if err != nil {
		return SyncResult{}, err
	}
	if copied {
		res.Copied = append(res.Copied, filepath.Base(srcArchivePath))
	} else {
		res.Skipped = append(res.Skipped, filepath.Base(srcArchivePath))
	}

	pruned, pruneErr := pruneDirectory(ctx, remoteStackDir, stackName, remoteKeepCount)
	if pruneErr != nil {
		return res, pruneErr
	}
	res.Pruned = pruned
	return res, nil
}

// SyncStack synchronizes up to remoteKeepCount latest local archives of stackName to dest and prunes older remote copies.
func (m *Manager) SyncStack(ctx context.Context, dest *config.DestinationConfig, localStackDir, stackName string, remoteKeepCount int) (SyncResult, error) {
	if err := ctx.Err(); err != nil {
		return SyncResult{}, fmt.Errorf("context canceled before syncing stack %q: %w", stackName, err)
	}
	if dest == nil {
		return SyncResult{}, errors.New("destination config must not be nil")
	}
	if dest.Type == config.DestTypeRclone {
		return m.syncStackRclone(ctx, dest, localStackDir, stackName, remoteKeepCount)
	}
	if err := m.Verifier.EnsureReady(ctx, dest); err != nil {
		return SyncResult{}, fmt.Errorf("verify destination %q: %w", dest.Name, err)
	}

	archives, err := listStackArchives(localStackDir, stackName)
	if err != nil {
		return SyncResult{}, err
	}
	if len(archives) == 0 {
		return SyncResult{}, fmt.Errorf("no local archives found for stack %q in %q", stackName, localStackDir)
	}

	limit := len(archives)
	if remoteKeepCount > 0 && remoteKeepCount < limit {
		limit = remoteKeepCount
	}

	remoteStackDir, mkErr := prepareRemoteStackDir(dest.BackupDir, stackName)
	if mkErr != nil {
		return SyncResult{}, mkErr
	}

	res := SyncResult{Destination: dest.Name}
	for _, srcPath := range archives[:limit] {
		copied, copyErr := copyArchiveIfChanged(ctx, srcPath, remoteStackDir)
		if copyErr != nil {
			return res, copyErr
		}
		if copied {
			res.Copied = append(res.Copied, filepath.Base(srcPath))
		} else {
			res.Skipped = append(res.Skipped, filepath.Base(srcPath))
		}
	}

	pruned, pruneErr := pruneDirectory(ctx, remoteStackDir, stackName, remoteKeepCount)
	if pruneErr != nil {
		return res, pruneErr
	}
	res.Pruned = pruned
	return res, nil
}

// CleanupRemote runs optional rclone trash cleanup for a destination after retention pruning completes.
func (m *Manager) CleanupRemote(ctx context.Context, dest *config.DestinationConfig) error {
	if dest == nil || strings.TrimSpace(dest.RcloneCleanupRemote) == "" {
		return nil
	}
	remote := strings.TrimSpace(dest.RcloneCleanupRemote)
	if strings.ContainsAny(remote, ":/\\ \t\r\n") {
		return fmt.Errorf("invalid rclone cleanup remote name %q", remote)
	}
	if err := m.runRclone(ctx, dest.RcloneConfig, "cleanup", remote+":"); err != nil {
		return fmt.Errorf("rclone cleanup on %q: %w", remote, err)
	}
	return nil
}

func prepareRemoteStackDir(backupDir, stackName string) (string, error) {
	remoteStackDir := filepath.Join(backupDir, stackName)
	if err := os.MkdirAll(remoteStackDir, 0o700); err != nil {
		return "", fmt.Errorf("create remote backup directory %q: %w", remoteStackDir, err)
	}
	if err := atomicfile.PruneStaleParts(remoteStackDir); err != nil {
		return "", fmt.Errorf("prune stale partial files in %q: %w", remoteStackDir, err)
	}
	return remoteStackDir, nil
}

func copyArchiveIfChanged(ctx context.Context, srcPath, dstDir string) (bool, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, fmt.Errorf("context canceled before copying %q: %w", srcPath, ctxErr)
	}

	cleanSrc := filepath.Clean(srcPath)
	srcInfo, statErr := os.Stat(cleanSrc)
	if statErr != nil {
		return false, fmt.Errorf("stat source archive %q: %w", cleanSrc, statErr)
	}

	cleanDstDir := filepath.Clean(dstDir)
	baseName := filepath.Base(cleanSrc)
	dstPath := filepath.Join(cleanDstDir, baseName)
	if dstInfo, dstStatErr := os.Lstat(dstPath); dstStatErr == nil && dstInfo.Mode().IsRegular() && dstInfo.Size() == srcInfo.Size() {
		return false, nil
	}

	srcFile, openErr := os.Open(cleanSrc)
	if openErr != nil {
		return false, fmt.Errorf("open source archive %q: %w", cleanSrc, openErr)
	}

	writeErr := atomicfile.Write(cleanDstDir, baseName, 0o600, func(dstFile *os.File) error {
		buf := make([]byte, copyBufferSize)
		if _, copyErr := io.CopyBuffer(dstFile, srcFile, buf); copyErr != nil {
			return fmt.Errorf("stream archive data: %w", copyErr)
		}
		return nil
	})
	closeSrcErr := srcFile.Close()
	if combined := errors.Join(writeErr, closeSrcErr); combined != nil {
		return false, fmt.Errorf("copy archive to %q: %w", dstPath, combined)
	}

	return true, nil
}
