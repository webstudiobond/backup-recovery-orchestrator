package lvm

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/safepath"
)

var osLstat = os.Lstat

// VerifySnapshotOrigin verifies that liveDir is the origin of the stack directory stackRelDir inside the mounted
// snapshot, so the backup never archives a same-named directory of another volume.
func (m *Manager) VerifySnapshotOrigin(ctx context.Context, cfg *config.LVMConfig, liveDir, stackRelDir string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("context canceled before verifying snapshot origin: %w", err)
	}
	if err := validateLVMPaths(cfg); err != nil {
		return err
	}
	if err := safepath.ValidateRelDir(stackRelDir, "snapshot stack directory"); err != nil {
		return fmt.Errorf("validate snapshot stack directory: %w", err)
	}

	verifyFn := m.VerifyOriginFn
	if verifyFn == nil {
		verifyFn = defaultVerifyOrigin
	}
	snapshotDir := filepath.Join(filepath.Clean(cfg.MountPoint), stackRelDir)
	if err := verifyFn(liveDir, snapshotDir); err != nil {
		return fmt.Errorf("stack directory %q does not match snapshot directory %q: %w", liveDir, snapshotDir, err)
	}
	return nil
}

type originIdentity struct {
	inode        uint64
	fileSystemID syscall.Fsid
}

func defaultVerifyOrigin(liveDir, snapshotDir string) error {
	liveID, err := originIdentityOf(liveDir)
	if err != nil {
		return err
	}
	snapshotID, err := originIdentityOf(snapshotDir)
	if err != nil {
		return err
	}
	if liveID.fileSystemID != snapshotID.fileSystemID {
		return fmt.Errorf("%q and %q are on different filesystems", liveDir, snapshotDir)
	}
	if liveID.inode != snapshotID.inode {
		return fmt.Errorf("inode %d of %q differs from inode %d of %q", liveID.inode, liveDir, snapshotID.inode, snapshotDir)
	}
	return nil
}

func originIdentityOf(dir string) (originIdentity, error) {
	info, err := osLstat(dir)
	if err != nil {
		return originIdentity{}, fmt.Errorf("lstat %q: %w", dir, err)
	}
	if !info.IsDir() {
		return originIdentity{}, fmt.Errorf("%q is not a directory", dir)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat == nil {
		return originIdentity{}, fmt.Errorf("%q has no inode metadata", dir)
	}
	var fileSystem syscall.Statfs_t
	if err := statfsFn(dir, &fileSystem); err != nil {
		return originIdentity{}, fmt.Errorf("statfs %q: %w", dir, err)
	}
	return originIdentity{inode: stat.Ino, fileSystemID: fileSystem.Fsid}, nil
}
