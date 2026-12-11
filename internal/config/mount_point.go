package config

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/safepath"
)

const snapshotMountRoot = "/mnt"

func validateSnapshotMountPoint(mountPoint string) error {
	if mountPoint == "" {
		return nil
	}
	if trimmed := strings.TrimSpace(mountPoint); trimmed != mountPoint {
		return fmt.Errorf("lvm.mount_point %q must not start or end with whitespace", mountPoint)
	}
	if err := safepath.ValidateAbsDir(mountPoint, "lvm.mount_point"); err != nil {
		return fmt.Errorf("validate lvm.mount_point: %w", err)
	}
	inside, err := filepath.Rel(snapshotMountRoot, mountPoint)
	if err != nil || inside == "." || inside == ".." || strings.HasPrefix(inside, ".."+string(filepath.Separator)) {
		return fmt.Errorf("lvm.mount_point %q must be a directory strictly inside %q", mountPoint, snapshotMountRoot)
	}
	return nil
}
