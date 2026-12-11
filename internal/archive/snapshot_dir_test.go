package archive

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestDefaultOpenStackDir(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	stackDir := filepath.Join(root, "stack")
	if err := os.Mkdir(stackDir, 0o750); err != nil {
		t.Fatalf("mkdir stack directory: %v", err)
	}
	regularFile := filepath.Join(root, "file")
	if err := os.WriteFile(regularFile, []byte("data"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	file, err := defaultOpenStackDir(stackDir)
	if err != nil {
		t.Fatalf("unexpected error for a real directory: %v", err)
	}
	if info, statErr := file.Stat(); statErr != nil || !info.IsDir() {
		t.Fatalf("expected an open directory, got %v and %v", info, statErr)
	}
	if closeErr := file.Close(); closeErr != nil {
		t.Fatalf("close directory: %v", closeErr)
	}

	cases := []struct {
		wantErr error
		path    string
		name    string
	}{
		{name: "regular file", path: regularFile, wantErr: syscall.ENOTDIR},
		{name: "missing directory", path: filepath.Join(root, "absent"), wantErr: syscall.ENOENT},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			file, err := defaultOpenStackDir(tc.path)

			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected %v for %q, got %v", tc.wantErr, tc.path, err)
			}
			if file != nil {
				t.Fatalf("expected no descriptor for %q, got %v", tc.path, file)
			}
		})
	}
}

func TestDefaultOpenStackDirRefusesSymlink(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.Mkdir(target, 0o750); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	linkedDir := filepath.Join(root, "linked")
	if err := os.Symlink(target, linkedDir); err != nil {
		t.Fatalf("symlink target: %v", err)
	}

	file, err := defaultOpenStackDir(linkedDir)

	if err == nil {
		t.Fatal("expected the symlink to be refused")
	}
	if file != nil {
		t.Fatalf("expected no descriptor for a symlink, got %v", file)
	}
}

func TestSameOpenDirectory(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	stackDir := filepath.Join(root, "stack")
	otherDir := filepath.Join(root, "other")
	for _, dir := range []string{stackDir, otherDir} {
		if err := os.Mkdir(dir, 0o750); err != nil {
			t.Fatalf("mkdir %q: %v", dir, err)
		}
	}

	stackFile := openTestDirectory(t, stackDir)
	stackRoot := openTestRoot(t, stackDir)
	otherRoot := openTestRoot(t, otherDir)

	if matches, err := sameOpenDirectory(stackFile, stackRoot); err != nil || !matches {
		t.Fatalf("expected the stack directory to match its own root, got %t and %v", matches, err)
	}
	if matches, err := sameOpenDirectory(stackFile, otherRoot); err != nil || matches {
		t.Fatalf("expected another directory not to match, got %t and %v", matches, err)
	}

	closedFile := openTestDirectory(t, stackDir)
	if err := closedFile.Close(); err != nil {
		t.Fatalf("close stack directory: %v", err)
	}
	closedRoot := openTestRoot(t, stackDir)
	if err := closedRoot.Close(); err != nil {
		t.Fatalf("close stack root: %v", err)
	}

	cases := []struct {
		wantErr string
		file    *os.File
		root    *os.Root
		name    string
	}{
		{name: "closed descriptor", file: closedFile, root: stackRoot, wantErr: "stat directory descriptor"},
		{name: "closed root", file: stackFile, root: closedRoot, wantErr: "stat sanitizer root"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := sameOpenDirectory(tc.file, tc.root)

			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}
