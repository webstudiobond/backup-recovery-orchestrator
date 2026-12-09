package hooks

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestWaitForFileDefaultsAndErrors(t *testing.T) {
	t.Parallel()

	stackDir := t.TempDir()
	readyFile := writeWaitFile(t, stackDir, "ready")
	runner := &Runner{PollInterval: 0}

	if err := runner.waitForFile(context.Background(), stackDir, readyFile, time.Second); err != nil {
		t.Fatalf("expected waitForFile to succeed with default poll interval, got %v", err)
	}

	if err := runner.waitForFile(context.Background(), stackDir, readyFile, 0); err == nil {
		t.Fatal("expected error on non-positive timeout")
	}
}

func TestWaitForFileOutcomes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		prepare func(t *testing.T, stackDir string) string
		wantErr string
		timeout time.Duration
	}{
		{
			name:    "regular file is ready",
			timeout: 5 * time.Second,
			prepare: func(t *testing.T, stackDir string) string {
				t.Helper()
				return writeWaitFile(t, stackDir, "data", "ready")
			},
		},
		{
			name:    "fifo counts as ready",
			timeout: 5 * time.Second,
			prepare: func(t *testing.T, stackDir string) string {
				t.Helper()
				path := filepath.Join(stackDir, "data", "events.pipe")
				if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
					t.Fatalf("mkdir data: %v", err)
				}
				if err := syscall.Mkfifo(path, 0o600); err != nil {
					t.Fatalf("mkfifo: %v", err)
				}
				return path
			},
		},
		{
			name:    "relative symlink inside stack_dir is followed",
			timeout: 5 * time.Second,
			prepare: func(t *testing.T, stackDir string) string {
				t.Helper()
				writeWaitFile(t, stackDir, "data", "ready")
				if err := os.Symlink("data", filepath.Join(stackDir, "current")); err != nil {
					t.Fatalf("symlink inside stack_dir: %v", err)
				}
				return filepath.Join(stackDir, "current", "ready")
			},
		},
		{
			name:    "absolute symlink inside stack_dir is refused",
			timeout: 10 * time.Second,
			wantErr: hookActionWaitForFile,
			prepare: func(t *testing.T, stackDir string) string {
				t.Helper()
				readyFile := writeWaitFile(t, stackDir, "data", "ready")
				linkPath := filepath.Join(stackDir, "absolute_link")
				if err := os.Symlink(readyFile, linkPath); err != nil {
					t.Fatalf("absolute symlink inside stack_dir: %v", err)
				}
				return linkPath
			},
		},
		{
			name:    "symlinked directory escaping stack_dir is refused",
			timeout: 10 * time.Second,
			wantErr: hookActionWaitForFile,
			prepare: func(t *testing.T, stackDir string) string {
				t.Helper()
				outsideFile := writeWaitFile(t, t.TempDir(), "shared", "ready")
				if err := os.Symlink(filepath.Dir(filepath.Dir(outsideFile)), filepath.Join(stackDir, "escape")); err != nil {
					t.Fatalf("symlink outside stack_dir: %v", err)
				}
				return filepath.Join(stackDir, "escape", "shared", "ready")
			},
		},
		{
			name:    "symlinked file escaping stack_dir is refused",
			timeout: 10 * time.Second,
			wantErr: hookActionWaitForFile,
			prepare: func(t *testing.T, stackDir string) string {
				t.Helper()
				outsideFile := writeWaitFile(t, t.TempDir(), "ready")
				linkPath := filepath.Join(stackDir, "current")
				if err := os.Symlink(outsideFile, linkPath); err != nil {
					t.Fatalf("symlink to outside file: %v", err)
				}
				return linkPath
			},
		},
		{
			name:    "path outside stack_dir is refused",
			timeout: 10 * time.Second,
			wantErr: "refusing wait_for_file",
			prepare: func(t *testing.T, _ string) string {
				t.Helper()
				return writeWaitFile(t, t.TempDir(), "ready")
			},
		},
		{
			name:    "stack_dir itself is refused",
			timeout: 10 * time.Second,
			wantErr: "refusing wait_for_file",
			prepare: func(t *testing.T, stackDir string) string {
				t.Helper()
				return stackDir
			},
		},
		{
			name:    "missing file times out",
			timeout: 40 * time.Millisecond,
			wantErr: "timed out waiting",
			prepare: func(t *testing.T, stackDir string) string {
				t.Helper()
				return filepath.Join(stackDir, "missing")
			},
		},
		{
			name:    "directory is not ready",
			timeout: 40 * time.Millisecond,
			wantErr: "timed out waiting",
			prepare: func(t *testing.T, stackDir string) string {
				t.Helper()
				path := filepath.Join(stackDir, "data", "ready")
				if err := os.MkdirAll(path, 0o750); err != nil {
					t.Fatalf("mkdir ready directory: %v", err)
				}
				return path
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			stackDir := t.TempDir()
			path := tc.prepare(t, stackDir)
			runner := &Runner{PollInterval: 2 * time.Millisecond}

			err := runner.waitForFile(context.Background(), stackDir, path, tc.timeout)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected no error, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestWaitForFileMissingStackDir(t *testing.T) {
	t.Parallel()

	stackDir := filepath.Join(t.TempDir(), "missing")
	runner := &Runner{PollInterval: time.Millisecond}

	err := runner.waitForFile(context.Background(), stackDir, filepath.Join(stackDir, "ready"), time.Second)
	if err == nil || !strings.Contains(err.Error(), "open stack_dir") {
		t.Fatalf("expected stack_dir open error, got %v", err)
	}
}

func TestWaitForFileCanceledContext(t *testing.T) {
	t.Parallel()

	stackDir := t.TempDir()
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	runner := &Runner{PollInterval: time.Millisecond}
	err := runner.waitForFile(canceledCtx, stackDir, filepath.Join(stackDir, "missing"), time.Second)
	if err == nil || !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("expected canceled context error, got %v", err)
	}
}

func TestWaitForFileMockErrors(t *testing.T) {
	origAbs := filepathAbs
	origOpenRoot := openRoot
	origRootStat := rootStat
	origRootClose := rootClose
	t.Cleanup(func() {
		filepathAbs = origAbs
		openRoot = origOpenRoot
		rootStat = origRootStat
		rootClose = origRootClose
	})

	stackDir := t.TempDir()
	readyFile := writeWaitFile(t, stackDir, "data", "ready")
	failTarget := writeWaitFile(t, stackDir, "fail_target")

	cases := []struct {
		errContains string
		setup       func()
		path        string
	}{
		{path: readyFile, setup: func() { filepathAbs = mockFailingAbs }, errContains: "resolve stack_dir"},
		{path: failTarget, setup: func() { filepathAbs = mockFailingTargetPathAbs }, errContains: "resolve wait_for_file"},
		{path: readyFile, setup: func() { openRoot = mockFailingOpenRoot }, errContains: "open stack_dir"},
		{path: readyFile, setup: func() { rootStat = mockFailingRootStat }, errContains: "simulated root stat error"},
		{path: readyFile, setup: func() { rootClose = mockFailingRootClose }, errContains: "simulated root close error"},
	}

	runner := &Runner{PollInterval: time.Millisecond}
	for i, tc := range cases {
		filepathAbs = origAbs
		openRoot = origOpenRoot
		rootStat = origRootStat
		rootClose = origRootClose
		tc.setup()

		err := runner.waitForFile(context.Background(), stackDir, tc.path, time.Second)
		if err == nil || !strings.Contains(err.Error(), tc.errContains) {
			t.Fatalf("case %d: expected error containing %q, got %v", i, tc.errContains, err)
		}
	}
}
