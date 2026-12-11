package lvm

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

func snapshotTestConfig(mountPoint string) *config.LVMConfig {
	return &config.LVMConfig{
		VGName:       "vg-chain",
		LVName:       "lv-chain",
		SnapshotName: "chain_snap",
		SnapshotSize: "5G",
		MountPoint:   mountPoint,
	}
}

func TestCreateSnapshotRejectsSymlinksOnTheWayToMountPoint(t *testing.T) {
	t.Parallel()

	cases := []struct {
		resolveFn    func(string) (string, error)
		name         string
		wantErr      string
		appearsLater bool
	}{
		{name: "chain without symlinks"},
		{name: "symlink in the existing part of the chain", resolveFn: mockResolvedOtherPath, wantErr: "must not contain symlinks"},
		{name: "resolver failure", resolveFn: mockFailingResolvePath, wantErr: "simulated resolve error"},
		{name: "symlink at the mount point after it was created", appearsLater: true, wantErr: "must not contain symlinks"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mountPoint := filepath.Join(t.TempDir(), "nested", "home_snap")
			runner := newFreshSnapshotRunner()
			mgr := newMockedManager(runner)
			if tc.resolveFn != nil {
				mgr.ResolvePathFn = tc.resolveFn
			}
			if tc.appearsLater {
				mgr.ResolvePathFn = func(path string) (string, error) {
					if path == mountPoint {
						return mockResolvedOtherPath(path)
					}
					return mockResolvedSamePath(path)
				}
			}

			err := mgr.CreateSnapshot(context.Background(), snapshotTestConfig(mountPoint))

			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				assertLVMScript(t, runner.calls, snapshotScript())
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
			assertNoLVMCall(t, runner.calls)
		})
	}
}

func TestCreateSnapshotStopsOnRealSymlinkAtMountPoint(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.Mkdir(target, 0o750); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	mountPoint := filepath.Join(root, "home_snap")
	if err := os.Symlink(target, mountPoint); err != nil {
		t.Fatalf("symlink mount point: %v", err)
	}

	runner := &fakeLVMRunner{}
	mgr := &Manager{Runner: runner, MountPointStatFn: mockTrustedChainStat, VerifyOriginFn: mockMatchingOrigin}

	err := mgr.CreateSnapshot(context.Background(), snapshotTestConfig(mountPoint))

	if err == nil || !strings.Contains(err.Error(), "resolves to") {
		t.Fatalf("expected the symlinked mount point to be rejected, got %v", err)
	}
	assertNoLVMCall(t, runner.calls)
}

func TestCreateSnapshotStopsOnDanglingSymlinkAtMountPoint(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	mountPoint := filepath.Join(root, "home_snap")
	if err := os.Symlink(filepath.Join(root, "missing"), mountPoint); err != nil {
		t.Fatalf("symlink mount point: %v", err)
	}
	runner := &fakeLVMRunner{}
	mgr := newMockedManager(runner)

	err := mgr.CreateSnapshot(context.Background(), snapshotTestConfig(mountPoint))

	if err == nil || !strings.Contains(err.Error(), "create snapshot mount point") {
		t.Fatalf("expected the dangling symlink to stop before any command, got %v", err)
	}
	assertNoLVMCall(t, runner.calls)
}

func TestCreateSnapshotRejectsUntrustedChainToMountPoint(t *testing.T) {
	t.Parallel()

	cases := []struct {
		statFn          func(string) (fs.FileInfo, error)
		name            string
		wantErr         string
		crossFileSystem bool
	}{
		{name: "chain owned by root"},
		{name: "directory owned by another user", statFn: mockForeignOwnerChainStat, wantErr: "must be owned by root"},
		{name: "directory writable by group", statFn: mockGroupWritableChainStat, wantErr: "must not grant write permission to group or others"},
		{name: "directory writable by others", statFn: mockOthersWritableChainStat, wantErr: "must not grant write permission"},
		{name: "directory is a file", statFn: mockFileChainStat, wantErr: "is not a directory"},
		{name: "directory cannot be inspected", statFn: mockMissingChainStat, wantErr: "simulated chain stat error"},
		{name: "directory without ownership metadata", statFn: mockMetadatalessChainStat, wantErr: "has no ownership metadata"},
		{name: "directory with nil ownership metadata", statFn: mockNilMetadataChainStat, wantErr: "has no ownership metadata"},
		{name: "chain crosses a mount point", crossFileSystem: true, wantErr: "is a mount point"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mountPoint := filepath.Join(t.TempDir(), "nested", "home_snap")
			runner := newFreshSnapshotRunner()
			mgr := newMockedManager(runner)
			if tc.statFn != nil {
				mgr.MountPointStatFn = tc.statFn
			}
			if tc.crossFileSystem {
				mgr.MountPointStatFn = mockCrossedFileSystemChainStat()
			}

			err := mgr.CreateSnapshot(context.Background(), snapshotTestConfig(mountPoint))

			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				assertLVMScript(t, runner.calls, snapshotScript())
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
			assertNoLVMCall(t, runner.calls)
		})
	}
}

func TestMountPointChecksFallBackToHostFunctions(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.Mkdir(target, 0o750); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink target: %v", err)
	}

	mgr := &Manager{}
	if err := mgr.verifyNoSymlink("/"); err != nil {
		t.Fatalf("expected the filesystem root to pass the symlink check, got %v", err)
	}
	if err := mgr.verifyNoSymlink(link); err == nil || !strings.Contains(err.Error(), "resolves to") {
		t.Fatalf("expected the real symlink to fail the symlink check, got %v", err)
	}
	if err := mgr.verifyMountPointChain("/usr/bro-chain-probe"); err != nil {
		t.Fatalf("expected the host chain owned by root to pass, got %v", err)
	}
}
