package lock

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestAcquireAndRelease(t *testing.T) {
	t.Parallel()

	if defaultLockPath != "/run/bro/bro.lock" {
		t.Fatalf("expected defaultLockPath /run/bro/bro.lock, got %q", defaultLockPath)
	}

	tempDir := t.TempDir()
	targetPath := filepath.Join(tempDir, "nested", "bro.lock")
	ctx := context.Background()

	first, err := acquirePath(ctx, targetPath)
	if err != nil {
		t.Fatalf("unexpected error acquiring first lock: %v", err)
	}
	if first.Path() != targetPath {
		t.Fatalf("expected path %q, got %q", targetPath, first.Path())
	}

	dirInfo, dirErr := os.Stat(filepath.Dir(targetPath))
	if dirErr != nil {
		t.Fatalf("stat lock directory: %v", dirErr)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("expected lock directory mode 0700, got %04o", perm)
	}

	fileInfo, fileErr := os.Stat(targetPath)
	if fileErr != nil {
		t.Fatalf("stat lock file: %v", fileErr)
	}
	if perm := fileInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected lock file mode 0600, got %04o", perm)
	}

	second, lockErr := acquirePath(ctx, targetPath)
	if !errors.Is(lockErr, ErrLocked) {
		if second != nil {
			if relErr := second.Release(); relErr != nil {
				t.Errorf("failed to release unexpected second lock: %v", relErr)
			}
		}
		t.Fatalf("expected ErrLocked on concurrent acquire, got %v", lockErr)
	}

	if relErr := first.Release(); relErr != nil {
		t.Fatalf("unexpected error releasing first lock: %v", relErr)
	}
	if relErr := first.Release(); relErr != nil {
		t.Fatalf("expected idempotent Release, got %v", relErr)
	}

	reacquired, reErr := acquirePath(ctx, targetPath)
	if reErr != nil {
		t.Fatalf("unexpected error reacquiring lock after release: %v", reErr)
	}
	if relErr := reacquired.Release(); relErr != nil {
		t.Fatalf("unexpected error releasing reacquired lock: %v", relErr)
	}
}

func TestAcquireValidationAndContext(t *testing.T) {
	t.Parallel()

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	cases := []struct {
		ctx  context.Context
		name string
		path string
	}{
		{
			ctx:  context.Background(),
			name: "empty path",
			path: "",
		},
		{
			ctx:  context.Background(),
			name: "dot path",
			path: ".",
		},
		{
			ctx:  context.Background(),
			name: "root path",
			path: "/",
		},
		{
			ctx:  context.Background(),
			name: "relative path",
			path: "relative/lock.file",
		},
		{
			ctx:  canceledCtx,
			name: "canceled context",
			path: filepath.Join(t.TempDir(), "bro.lock"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			held, err := acquirePath(tc.ctx, tc.path)
			if err == nil {
				if held != nil {
					if relErr := held.Release(); relErr != nil {
						t.Errorf("failed to release unexpected lock: %v", relErr)
					}
				}
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestAcquireFilesystemFailures(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	filePath := filepath.Join(tmpDir, "file_blocking_dir")
	if err := os.WriteFile(filePath, []byte("data"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	existingDir := filepath.Join(tmpDir, "existing_dir")
	if err := os.MkdirAll(existingDir, 0o700); err != nil {
		t.Fatalf("mkdir existing_dir: %v", err)
	}

	cases := []struct {
		name        string
		path        string
		errContains string
	}{
		{
			name:        "mkdir failure on file parent",
			path:        filepath.Join(filePath, "nested", "fail.lock"),
			errContains: "create lock directory",
		},
		{
			name:        "open failure on existing directory",
			path:        existingDir,
			errContains: "open lock file",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			held, err := acquirePath(context.Background(), tc.path)
			if err == nil {
				if held != nil {
					if relErr := held.Release(); relErr != nil {
						t.Errorf("cleanup release: %v", relErr)
					}
				}
				t.Fatalf("expected error containing %q, got nil", tc.errContains)
			}
			if !strings.Contains(err.Error(), tc.errContains) {
				t.Fatalf("expected error containing %q, got %v", tc.errContains, err)
			}
		})
	}
}

func TestAcquireSecurityHardening(t *testing.T) {
	t.Parallel()

	cases := []struct {
		setup       func(t *testing.T, root string) string
		name        string
		errContains string
	}{
		{
			name: "symlink lock file rejected",
			setup: func(t *testing.T, root string) string {
				t.Helper()
				target := filepath.Join(root, "real_target.txt")
				if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
					t.Fatalf("write target: %v", err)
				}
				linkPath := filepath.Join(root, "sym.lock")
				if err := os.Symlink(target, linkPath); err != nil {
					t.Fatalf("symlink lock file: %v", err)
				}
				return linkPath
			},
			errContains: "sym.lock",
		},
		{
			name: "dangling symlink lock file rejected",
			setup: func(t *testing.T, root string) string {
				t.Helper()
				linkPath := filepath.Join(root, "dangling.lock")
				if err := os.Symlink(filepath.Join(root, "absent_target"), linkPath); err != nil {
					t.Fatalf("dangling symlink: %v", err)
				}
				return linkPath
			},
			errContains: "dangling.lock",
		},
		{
			name: "symlink lock directory rejected",
			setup: func(t *testing.T, root string) string {
				t.Helper()
				realDir := filepath.Join(root, "real_dir")
				if err := os.MkdirAll(realDir, 0o700); err != nil {
					t.Fatalf("mkdir real_dir: %v", err)
				}
				symDir := filepath.Join(root, "sym_dir")
				if err := os.Symlink(realDir, symDir); err != nil {
					t.Fatalf("symlink dir: %v", err)
				}
				return filepath.Join(symDir, "dirsym.lock")
			},
			errContains: "must be a real directory",
		},
		{
			name: "fifo lock path rejected as non-regular file",
			setup: func(t *testing.T, root string) string {
				t.Helper()
				fifoDir := filepath.Join(root, "fifo_dir")
				if err := os.MkdirAll(fifoDir, 0o700); err != nil {
					t.Fatalf("mkdir fifo_dir: %v", err)
				}
				fifoPath := filepath.Join(fifoDir, "pipe.lock")
				if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
					t.Fatalf("mkfifo: %v", err)
				}
				return fifoPath
			},
			errContains: "must be a regular file",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			targetPath := tc.setup(t, root)
			held, err := acquirePath(context.Background(), targetPath)
			if err == nil {
				if held != nil {
					if relErr := held.Release(); relErr != nil {
						t.Errorf("cleanup release: %v", relErr)
					}
				}
				t.Fatalf("expected error containing %q, got nil", tc.errContains)
			}
			if !strings.Contains(err.Error(), tc.errContains) {
				t.Fatalf("expected error containing %q, got %v", tc.errContains, err)
			}
		})
	}
}

func TestAcquireMockErrors(t *testing.T) {
	origLstat := osLstat
	origGeteuid := osGeteuid
	origFileStat := fileStat
	origStatSys := statSysFn
	origFlock := flockFn
	origClose := closeFile
	origMaxInt := maxIntLimit
	t.Cleanup(func() {
		osLstat = origLstat
		osGeteuid = origGeteuid
		fileStat = origFileStat
		statSysFn = origStatSys
		flockFn = origFlock
		closeFile = origClose
		maxIntLimit = origMaxInt
	})

	cases := []struct {
		lstatSetup    func(string) (fs.FileInfo, error)
		geteuidSetup  func() int
		fileStatSetup func(*os.File) (fs.FileInfo, error)
		statSysSetup  func(fs.FileInfo) (*syscall.Stat_t, bool)
		flockSetup    func(int, int) error
		name          string
		errContains   string
		maxInt        uintptr
	}{
		{
			name:        "acquire lstat failure",
			maxInt:      origMaxInt,
			lstatSetup:  mockFailingLstat,
			errContains: "stat lock directory",
		},
		{
			name:         "acquire missing ownership metadata",
			maxInt:       origMaxInt,
			statSysSetup: mockMissingStatSys,
			errContains:  "missing ownership metadata",
		},
		{
			name:         "acquire lock directory uid mismatch",
			maxInt:       origMaxInt,
			geteuidSetup: mockNegativeGeteuid,
			errContains:  "lock directory",
		},
		{
			name:         "acquire group or world writable lock directory",
			maxInt:       origMaxInt,
			lstatSetup:   mockWritableDirLstat,
			geteuidSetup: mockZeroGeteuid,
			errContains:  "group or world writable mode",
		},
		{
			name:          "acquire file stat failure",
			maxInt:        origMaxInt,
			fileStatSetup: mockFailingFileStat,
			errContains:   "stat lock file",
		},
		{
			name:         "acquire lock file uid mismatch",
			maxInt:       origMaxInt,
			geteuidSetup: (&mockSequentialGeteuid{remainingMatches: 1}).geteuid,
			errContains:  "lock file",
		},
		{
			name:        "acquire fd exceeds max int",
			maxInt:      0,
			errContains: "file descriptor exceeds int range",
		},
		{
			name:        "acquire flock failure",
			maxInt:      origMaxInt,
			flockSetup:  mockFailingFlock,
			errContains: "acquire flock on",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			osLstat = origLstat
			osGeteuid = origGeteuid
			fileStat = origFileStat
			statSysFn = origStatSys
			flockFn = origFlock
			closeFile = origClose
			maxIntLimit = tc.maxInt
			if tc.lstatSetup != nil {
				osLstat = tc.lstatSetup
			}
			if tc.geteuidSetup != nil {
				osGeteuid = tc.geteuidSetup
			}
			if tc.fileStatSetup != nil {
				fileStat = tc.fileStatSetup
			}
			if tc.statSysSetup != nil {
				statSysFn = tc.statSysSetup
			}
			if tc.flockSetup != nil {
				flockFn = tc.flockSetup
			}

			testPath := filepath.Join(t.TempDir(), "test.lock")
			held, err := acquirePath(context.Background(), testPath)
			if err == nil {
				if held != nil {
					if relErr := held.Release(); relErr != nil {
						t.Errorf("cleanup release: %v", relErr)
					}
				}
				t.Fatalf("expected acquire error containing %q, got nil", tc.errContains)
			}
			if !strings.Contains(err.Error(), tc.errContains) {
				t.Fatalf("expected error containing %q, got %v", tc.errContains, err)
			}
		})
	}
}

func TestReleaseMockErrors(t *testing.T) {
	origLockPath := lockPath
	origFlock := flockFn
	origClose := closeFile
	origMaxInt := maxIntLimit
	t.Cleanup(func() {
		lockPath = origLockPath
		flockFn = origFlock
		closeFile = origClose
		maxIntLimit = origMaxInt
	})

	cases := []struct {
		flockSetup  func(int, int) error
		closeSetup  func(*os.File) error
		name        string
		errContains string
	}{
		{
			name:        "release flock failure",
			flockSetup:  mockFailingFlock,
			errContains: "release flock on",
		},
		{
			name:        "release close failure",
			closeSetup:  mockFailingCloseFile,
			errContains: "close lock file",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			flockFn = origFlock
			closeFile = origClose
			maxIntLimit = origMaxInt

			testPath := filepath.Join(t.TempDir(), "test.lock")
			held, err := acquirePath(context.Background(), testPath)
			if err != nil {
				t.Fatalf("acquire failed: %v", err)
			}

			if tc.flockSetup != nil {
				flockFn = tc.flockSetup
			}
			if tc.closeSetup != nil {
				closeFile = tc.closeSetup
			}

			relErr := held.Release()
			if relErr == nil || !strings.Contains(relErr.Error(), tc.errContains) {
				t.Fatalf("expected release error containing %q, got %v", tc.errContains, relErr)
			}
		})
	}

	publicPath := filepath.Join(t.TempDir(), "maxint_release.lock")
	lockPath = publicPath
	flockFn = origFlock
	closeFile = origClose
	maxIntLimit = origMaxInt
	held, err := Acquire(context.Background())
	if err != nil {
		t.Fatalf("acquire failed: %v", err)
	}
	if held.Path() != publicPath {
		t.Fatalf("expected path %q, got %q", publicPath, held.Path())
	}
	maxIntLimit = 0
	if err := held.Release(); err != nil {
		t.Fatalf("expected successful release when maxInt is 0, got %v", err)
	}
}

func TestDefaultHelpersDirect(t *testing.T) {
	t.Parallel()

	if err := defaultFlock(-1, 0); err == nil {
		t.Fatal("expected error from defaultFlock with invalid fd")
	}

	closedFile, err := os.CreateTemp(t.TempDir(), "closed")
	if err != nil {
		t.Fatalf("create temp: %v", err)
	}
	if err := closedFile.Close(); err != nil {
		t.Fatalf("close temp: %v", err)
	}
	if err := defaultCloseFile(closedFile); err == nil {
		t.Fatal("expected error from defaultCloseFile on closed file")
	}
	if _, statErr := defaultFileStat(closedFile); statErr == nil {
		t.Fatal("expected error from defaultFileStat on closed file")
	}
}
