package lvm

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

func TestVerifySnapshotOrigin(t *testing.T) {
	t.Parallel()

	cfg := &config.LVMConfig{VGName: "vg-origin", LVName: "lv-origin", SnapshotName: "origin_snap", MountPoint: "/mnt/origin_snap"}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	cases := []struct {
		name        string
		ctx         context.Context
		cfg         *config.LVMConfig
		stackRelDir string
		verifyFn    func(string, string) error
		wantErr     string
	}{
		{name: "context canceled before the check", ctx: canceledCtx, cfg: cfg, verifyFn: mockMatchingOrigin, wantErr: "before verifying snapshot origin"},
		{name: "missing config", cfg: nil, verifyFn: mockMatchingOrigin, wantErr: "must not be nil"},
		{name: "empty mount point", cfg: &config.LVMConfig{}, verifyFn: mockMatchingOrigin, wantErr: "must not be empty"},
		{name: "stack directory escapes the snapshot", cfg: cfg, stackRelDir: "../home", verifyFn: mockMatchingOrigin, wantErr: "must be a relative path inside its base directory"},
		{name: "origin differs", cfg: cfg, verifyFn: mockDifferingOrigin, wantErr: `stack directory "/home/origin" does not match snapshot directory "/mnt/origin_snap/origin": simulated origin mismatch`},
		{name: "origin matches", cfg: cfg, verifyFn: mockMatchingOrigin},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := tc.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			stackRelDir := tc.stackRelDir
			if stackRelDir == "" {
				stackRelDir = "origin"
			}

			mgr := &Manager{VerifyOriginFn: tc.verifyFn}
			err := mgr.VerifySnapshotOrigin(ctx, tc.cfg, "/home/origin", stackRelDir)

			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestVerifySnapshotOriginPassesSnapshotDirectory(t *testing.T) {
	t.Parallel()

	mountPoint := t.TempDir()
	var gotLive, gotSnapshot string
	mgr := &Manager{VerifyOriginFn: func(liveDir, snapshotDir string) error {
		gotLive, gotSnapshot = liveDir, snapshotDir
		return nil
	}}

	err := mgr.VerifySnapshotOrigin(context.Background(), snapshotTestConfig(mountPoint), "/home/nested-stack", "nested-stack")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	wantSnapshot := filepath.Join(mountPoint, "nested-stack")
	if gotLive != "/home/nested-stack" || gotSnapshot != wantSnapshot {
		t.Fatalf("expected live %q and snapshot %q, got %q and %q", "/home/nested-stack", wantSnapshot, gotLive, gotSnapshot)
	}
}

func TestVerifySnapshotOriginUsesHostCheck(t *testing.T) {
	t.Parallel()

	mountPoint := t.TempDir()
	snapshotDir := filepath.Join(mountPoint, "origin")
	if err := os.Mkdir(snapshotDir, 0o750); err != nil {
		t.Fatalf("mkdir snapshot directory: %v", err)
	}
	cfg := snapshotTestConfig(mountPoint)
	mgr := &Manager{}

	if err := mgr.VerifySnapshotOrigin(context.Background(), cfg, snapshotDir, "origin"); err != nil {
		t.Fatalf("expected one directory to be its own origin, got %v", err)
	}

	liveDir := filepath.Join(t.TempDir(), "origin")
	if err := os.Mkdir(liveDir, 0o750); err != nil {
		t.Fatalf("mkdir live directory: %v", err)
	}
	if err := mgr.VerifySnapshotOrigin(context.Background(), cfg, liveDir, "origin"); err == nil || !strings.Contains(err.Error(), "inode") {
		t.Fatalf("expected a foreign live directory to be rejected, got %v", err)
	}
}

func TestDefaultVerifyOrigin(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	liveDir := filepath.Join(root, "live")
	snapshotDir := filepath.Join(root, "snap")
	if err := os.Mkdir(liveDir, 0o750); err != nil {
		t.Fatalf("mkdir live directory: %v", err)
	}
	if err := os.Mkdir(snapshotDir, 0o750); err != nil {
		t.Fatalf("mkdir snapshot directory: %v", err)
	}
	linkedDir := filepath.Join(root, "linked")
	if err := os.Symlink(liveDir, linkedDir); err != nil {
		t.Fatalf("symlink snapshot directory: %v", err)
	}
	regularFile := filepath.Join(root, "file")
	if err := os.WriteFile(regularFile, []byte("data"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	cases := []struct {
		live      string
		name      string
		wantErr   string
		snapshots []string
	}{
		{name: "same directory", live: snapshotDir, snapshots: []string{snapshotDir}},
		{name: "inode differs", live: liveDir, snapshots: []string{snapshotDir}, wantErr: "differs from inode"},
		{name: "live directory missing", live: filepath.Join(root, "absent"), snapshots: []string{snapshotDir}, wantErr: "lstat "},
		{name: "snapshot is not a directory", live: liveDir, snapshots: []string{linkedDir, regularFile}, wantErr: "is not a directory"},
	}

	for _, tc := range cases {
		for _, snapshot := range tc.snapshots {
			t.Run(tc.name+" "+filepath.Base(snapshot), func(t *testing.T) {
				t.Parallel()

				err := defaultVerifyOrigin(tc.live, snapshot)

				if tc.wantErr == "" {
					if err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q for %q, got %v", tc.wantErr, snapshot, err)
				}
			})
		}
	}
}

func TestDefaultVerifyOriginWithInjectedFailures(t *testing.T) {
	root := t.TempDir()
	liveDir := filepath.Join(root, "live")
	snapshotDir := filepath.Join(root, "snap")
	for _, dir := range []string{liveDir, snapshotDir} {
		if err := os.Mkdir(dir, 0o750); err != nil {
			t.Fatalf("mkdir %q: %v", dir, err)
		}
	}

	origStatfs, origLstat := statfsFn, osLstat
	t.Cleanup(func() {
		statfsFn = origStatfs
		osLstat = origLstat
	})

	cases := []struct {
		name    string
		setup   func()
		wantErr string
	}{
		{name: "statfs failure", setup: func() { statfsFn = mockFailingStatfs }, wantErr: "simulated statfs error"},
		{name: "different filesystems", setup: func() { statfsFn = mockSplitFileSystemStatfs }, wantErr: "different filesystems"},
		{name: "missing inode metadata", setup: func() { osLstat = mockMetadatalessLstat }, wantErr: "no inode metadata"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			statfsFn, osLstat = origStatfs, origLstat
			tc.setup()

			err := defaultVerifyOrigin(liveDir, snapshotDir)

			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}
