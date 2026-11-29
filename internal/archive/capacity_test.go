package archive

import (
	"context"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestCheckExtractCapacityHelpers(t *testing.T) {
	tmp := t.TempDir()
	var stat syscall.Statfs_t
	if err := defaultExtractStatfs(tmp, &stat); err != nil {
		t.Fatalf("defaultExtractStatfs valid dir error: %v", err)
	}
	if err := defaultExtractStatfs(filepath.Join(tmp, "absent_probe"), &stat); err == nil {
		t.Fatal("expected defaultExtractStatfs error on missing path")
	}

	if err := CheckExtractCapacity(context.Background(), tmp, StackTarStats{}, CapacityOptions{}); err != nil {
		t.Fatalf("expected zero stats check to succeed, got %v", err)
	}
	if got := saturatingAddUint64(math.MaxUint64-1, 10); got != math.MaxUint64 {
		t.Fatalf("expected saturated MaxUint64, got %d", got)
	}

	origOSStat := archiveOSStat
	t.Cleanup(func() { archiveOSStat = origOSStat })
	archiveOSStat = func(string) (os.FileInfo, error) {
		return nil, os.ErrNotExist
	}
	if got := existingArchiveAncestor(filepath.Join(string(filepath.Separator), "missing", "child")); got != string(filepath.Separator) {
		t.Fatalf("expected ancestor fallback to root, got %q", got)
	}
}

func TestCheckExtractCapacity(t *testing.T) {
	tmp := t.TempDir()
	reclaimDir := filepath.Join(tmp, "reclaim_stack")
	if err := os.MkdirAll(reclaimDir, 0o750); err != nil {
		t.Fatalf("mkdir reclaimDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(reclaimDir, "old.bin"), make([]byte, 8192), 0o600); err != nil {
		t.Fatalf("write old.bin: %v", err)
	}

	origStatfs := extractStatfsFn
	origOSLstat := archiveOSLstat
	t.Cleanup(func() {
		extractStatfsFn = origStatfs
		archiveOSLstat = origOSLstat
	})

	cases := []struct {
		statErr  error
		name     string
		wantErr  string
		mockStat syscall.Statfs_t
		stats    StackTarStats
		opts     CapacityOptions
	}{
		{
			name:    "statfs_error",
			statErr: errors.New("statfs failed"),
			stats:   StackTarStats{DiskBytes: 4096, Inodes: 1},
			wantErr: "statfs",
		},
		{
			name:     "invalid_block_size",
			mockStat: syscall.Statfs_t{Bsize: 0, Bavail: 100},
			stats:    StackTarStats{DiskBytes: 4096, Inodes: 1},
			wantErr:  "invalid filesystem block size",
		},
		{
			name:     "reserve_exceeds_avail_insufficient",
			mockStat: syscall.Statfs_t{Bsize: 4096, Bavail: 1, Files: 100, Ffree: 50},
			stats:    StackTarStats{DiskBytes: 4096, Inodes: 1},
			opts:     CapacityOptions{ReserveBytes: 8192},
			wantErr:  "insufficient free space",
		},
		{
			name:     "insufficient_free_inodes",
			mockStat: syscall.Statfs_t{Bsize: 4096, Bavail: 100, Files: 100, Ffree: 2},
			stats:    StackTarStats{DiskBytes: 4096, Inodes: 3},
			wantErr:  "insufficient free inodes",
		},
		{
			name:     "reclaim_rescues_capacity",
			mockStat: syscall.Statfs_t{Bsize: 4096, Bavail: 1, Files: 100, Ffree: 1},
			stats:    StackTarStats{DiskBytes: 8192, Inodes: 2},
			opts:     CapacityOptions{AllowReclaim: true},
		},
		{
			name:     "sufficient_without_reclaim",
			mockStat: syscall.Statfs_t{Bsize: 4096, Bavail: 100, Files: 100, Ffree: 10},
			stats:    StackTarStats{DiskBytes: 4096, Inodes: 3},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			extractStatfsFn = func(_ string, s *syscall.Statfs_t) error {
				if tc.statErr != nil {
					return tc.statErr
				}
				*s = tc.mockStat
				return nil
			}
			err := CheckExtractCapacity(context.Background(), reclaimDir, tc.stats, tc.opts)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected capacity error: %v", err)
			}
		})
	}

	archiveOSLstat = func(string) (fs.FileInfo, error) {
		return nil, os.ErrPermission
	}
	extractStatfsFn = func(_ string, s *syscall.Statfs_t) error {
		*s = syscall.Statfs_t{Bsize: 4096, Bavail: 100, Files: 100, Ffree: 10}
		return nil
	}
	if err := CheckExtractCapacity(context.Background(), reclaimDir, StackTarStats{DiskBytes: 4096, Inodes: 1}, CapacityOptions{AllowReclaim: true}); err == nil || !strings.Contains(err.Error(), "lstat stack_dir") {
		t.Fatalf("expected reclaim error propagation, got %v", err)
	}
}

func setupReclaimableStackFixture(t *testing.T, tmp, stackDir string) {
	t.Helper()

	outsideFile := filepath.Join(tmp, "outside_shared.bin")
	if err := os.WriteFile(outsideFile, make([]byte, 8192), 0o600); err != nil {
		t.Fatalf("write outsideFile: %v", err)
	}

	subDir := filepath.Join(stackDir, "sub")
	crossMountDir := filepath.Join(stackDir, "other_fs")
	for _, d := range []string{subDir, crossMountDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	subRoot, rootErr := os.OpenRoot(subDir)
	if rootErr != nil {
		t.Fatalf("open subDir root: %v", rootErr)
	}
	sf, sErr := subRoot.OpenFile("sparse.bin", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if sErr != nil {
		if closeErr := subRoot.Close(); closeErr != nil {
			t.Errorf("close subDir root: %v", closeErr)
		}
		t.Fatalf("create sparse: %v", sErr)
	}
	if truncErr := sf.Truncate(100 << 20); truncErr != nil {
		t.Fatalf("truncate sparse: %v", truncErr)
	}
	if closeErr := sf.Close(); closeErr != nil {
		t.Fatalf("close sparse: %v", closeErr)
	}
	if closeRootErr := subRoot.Close(); closeRootErr != nil {
		t.Fatalf("close subDir root: %v", closeRootErr)
	}

	intraPath := filepath.Join(subDir, "intra_a.bin")
	if err := os.WriteFile(intraPath, make([]byte, 8192), 0o600); err != nil {
		t.Fatalf("write intra_a: %v", err)
	}
	if err := os.Link(intraPath, filepath.Join(subDir, "intra_b.bin")); err != nil {
		t.Fatalf("link intra_b: %v", err)
	}
	if err := os.Link(outsideFile, filepath.Join(subDir, "half_external.bin")); err != nil {
		t.Fatalf("link half_external: %v", err)
	}
	if err := os.Symlink("intra_a.bin", filepath.Join(stackDir, "sym.link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
}

func TestMeasureReclaimableStackUsageBehavior(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	if stats, err := MeasureReclaimableStackUsage(ctx, filepath.Join(tmp, "not_created_yet")); err != nil || stats != (StackTarStats{}) {
		t.Fatalf("expected zero stats on nonexistent dir, got %+v err=%v", stats, err)
	}
	plainFile := filepath.Join(tmp, "plain.txt")
	if err := os.WriteFile(plainFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("write plain: %v", err)
	}
	if stats, err := MeasureReclaimableStackUsage(ctx, plainFile); err != nil || stats != (StackTarStats{}) {
		t.Fatalf("expected zero stats on non-dir, got %+v err=%v", stats, err)
	}

	stackDir := filepath.Join(tmp, "stack")
	setupReclaimableStackFixture(t, tmp, stackDir)

	origStatSys := capStatSysFn
	t.Cleanup(func() { capStatSysFn = origStatSys })
	capStatSysFn = func(info fs.FileInfo) (*syscall.Stat_t, bool) {
		raw, ok := defaultStatSys(info)
		if !ok {
			return nil, false
		}
		if info.Name() == "other_fs" {
			copied := *raw
			copied.Dev++
			return &copied, true
		}
		return raw, true
	}

	stats, err := MeasureReclaimableStackUsage(ctx, stackDir)
	if err != nil {
		t.Fatalf("MeasureReclaimableStackUsage failed: %v", err)
	}
	if stats.Inodes != 4 {
		t.Fatalf("expected 4 reclaimable inodes (sub, sparse, intra, sym.link; excluding ., half_external, other_fs), got %+v", stats)
	}
	if stats.DiskBytes >= (1 << 20) {
		t.Fatalf("expected sparse file to contribute allocated blocks only, got %d", stats.DiskBytes)
	}
	if got := allocatedDiskBytes(-1); got != 0 {
		t.Fatalf("allocatedDiskBytes(-1) = %d, want 0", got)
	}
}

func TestMeasureReclaimableErrorsAndEdgeBranches(t *testing.T) {
	tmp := t.TempDir()
	stackDir := filepath.Join(tmp, "stack")
	subDir := filepath.Join(stackDir, "child")
	if err := os.MkdirAll(subDir, 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "f.txt"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	origLstat := archiveOSLstat
	origOpenRoot := openRoot
	origRootStat := capRootStatFn
	origSameFile := archiveSameFile
	origStatSys := capStatSysFn
	origRootOpen := capRootOpenFn
	origReadDir := capReadDirFn
	origRootLstat := archiveRootLstat
	t.Cleanup(func() {
		archiveOSLstat = origLstat
		openRoot = origOpenRoot
		capRootStatFn = origRootStat
		archiveSameFile = origSameFile
		capStatSysFn = origStatSys
		capRootOpenFn = origRootOpen
		capReadDirFn = origReadDir
		archiveRootLstat = origRootLstat
	})

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := MeasureReclaimableStackUsage(canceledCtx, stackDir); err == nil {
		t.Fatal("expected canceled ctx error")
	}

	root, openErr := os.OpenRoot(stackDir)
	if openErr != nil {
		t.Fatalf("open root: %v", openErr)
	}
	t.Cleanup(func() {
		if cErr := root.Close(); cErr != nil {
			t.Errorf("close root: %v", cErr)
		}
	})
	if err := walkReclaimableDir(canceledCtx, root, ".", &syscall.Stat_t{}, map[uint64]uint64{}, &StackTarStats{}); err == nil {
		t.Fatal("expected canceled walk error")
	}
	if err := defaultCapRootStatAndOpenNegativeChecks(t, root); err != nil {
		t.Fatalf("negative default checks failed: %v", err)
	}

	cases := []struct {
		setup   func()
		name    string
		wantErr string
	}{
		{
			name: "root_lstat_error",
			setup: func() {
				archiveOSLstat = func(string) (fs.FileInfo, error) { return nil, os.ErrPermission }
			},
			wantErr: "lstat stack_dir",
		},
		{
			name: "root_missing_sys",
			setup: func() {
				capStatSysFn = func(fs.FileInfo) (*syscall.Stat_t, bool) { return nil, false }
			},
			wantErr: "missing filesystem metadata",
		},
		{
			name: "open_root_enoent_nil",
			setup: func() {
				openRoot = func(string) (*os.Root, error) { return nil, os.ErrNotExist }
			},
		},
		{
			name: "open_root_err",
			setup: func() {
				openRoot = func(string) (*os.Root, error) { return nil, os.ErrPermission }
			},
			wantErr: "open stack_dir",
		},
		{
			name: "dot_stat_enoent_nil",
			setup: func() {
				capRootStatFn = func(*os.Root, string) (fs.FileInfo, error) { return nil, os.ErrNotExist }
			},
		},
		{
			name: "dot_stat_err",
			setup: func() {
				capRootStatFn = func(*os.Root, string) (fs.FileInfo, error) { return nil, os.ErrPermission }
			},
			wantErr: "stat opened stack_dir",
		},
		{
			name: "dot_samefile_mismatch_nil",
			setup: func() {
				archiveSameFile = func(fs.FileInfo, fs.FileInfo) bool { return false }
			},
		},
		{
			name: "root_open_enoent_nil",
			setup: func() {
				capRootOpenFn = func(*os.Root, string) (*os.File, error) { return nil, os.ErrNotExist }
			},
		},
		{
			name: "root_open_err",
			setup: func() {
				capRootOpenFn = func(*os.Root, string) (*os.File, error) { return nil, os.ErrPermission }
			},
			wantErr: "open directory",
		},
		{
			name: "readdir_err",
			setup: func() {
				capReadDirFn = func(*os.File) ([]fs.DirEntry, error) { return nil, errors.New("readdir err") }
			},
			wantErr: "read directory",
		},
		{
			name: "entry_lstat_enoent_ignored",
			setup: func() {
				archiveRootLstat = func(*os.Root, string) (fs.FileInfo, error) { return nil, os.ErrNotExist }
			},
		},
		{
			name: "entry_lstat_err",
			setup: func() {
				archiveRootLstat = func(*os.Root, string) (fs.FileInfo, error) { return nil, os.ErrPermission }
			},
			wantErr: "permission",
		},
		{
			name: "entry_missing_sys",
			setup: func() {
				var count int
				capStatSysFn = func(info fs.FileInfo) (*syscall.Stat_t, bool) {
					count++
					if count > 1 {
						return nil, false
					}
					return defaultStatSys(info)
				}
			},
			wantErr: "missing filesystem metadata",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			archiveOSLstat = origLstat
			openRoot = origOpenRoot
			capRootStatFn = origRootStat
			archiveSameFile = origSameFile
			capStatSysFn = origStatSys
			capRootOpenFn = origRootOpen
			capReadDirFn = origReadDir
			archiveRootLstat = origRootLstat
			tc.setup()

			_, err := MeasureReclaimableStackUsage(context.Background(), stackDir)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func defaultCapRootStatAndOpenNegativeChecks(t *testing.T, root *os.Root) error {
	t.Helper()

	if _, err := defaultCapRootStat(root, "missing_dot"); err == nil {
		return errors.New("expected error from defaultCapRootStat")
	}
	if _, err := defaultCapRootOpen(root, "missing_open"); err == nil {
		return errors.New("expected error from defaultCapRootOpen")
	}
	f, err := os.CreateTemp(t.TempDir(), "cap-closed")
	if err != nil {
		return err
	}
	if closeErr := f.Close(); closeErr != nil {
		return closeErr
	}
	if _, rdErr := defaultCapReadDir(f); rdErr == nil {
		return errors.New("expected error from defaultCapReadDir on closed file")
	}
	return nil
}
