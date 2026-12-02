package archive

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

func TestEnsureRootDirAndPendingMetadata(t *testing.T) {
	tmp := t.TempDir()
	root, err := os.OpenRoot(tmp)
	if err != nil {
		t.Fatalf("open root: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := root.Close(); closeErr != nil {
			t.Errorf("close root: %v", closeErr)
		}
	})

	if err := ensureRootDirNoSymlink(root, strings.Repeat("a", 300)); err == nil {
		t.Fatal("expected Lstat non-ErrNotExist error for overlong component")
	}

	origMkdir := rootMkdir
	t.Cleanup(func() {
		rootMkdir = origMkdir
	})
	rootMkdir = func(*os.Root, string, os.FileMode) error {
		return errors.New("simulated root mkdir failure")
	}
	if err := ensureRootDirNoSymlink(root, "mkdir_err_dir"); err == nil {
		t.Fatal("expected rootMkdir error")
	}
	rootMkdir = origMkdir

	if err := applyPendingDirMetadata(root, []pendingDirMeta{{relOS: "missing_dir", mode: 0o750}}); err == nil {
		t.Fatal("expected Chmod error on missing directory")
	}

	var dirs []pendingDirMeta
	symlinks := make(map[string]string)
	if err := extractStackEntry(root, &tar.Header{Name: "abs_bad_sym", Typeflag: tar.TypeSymlink, Linkname: "/etc/fstab"}, bytes.NewReader(nil), "abs_bad_sym", &dirs, symlinks, OwnerRemap{}); err == nil || !strings.Contains(err.Error(), "unsafe symlink target") {
		t.Fatalf("expected unsafe symlink target error in extractStackEntry, got %v", err)
	}
	if err := extractStackEntry(root, &tar.Header{Name: "bad_fifo", Typeflag: tar.TypeFifo, Mode: 0o600}, bytes.NewReader(nil), "bad_fifo", &dirs, symlinks, OwnerRemap{}); err == nil || !strings.Contains(err.Error(), "unsupported stack tar entry type") {
		t.Fatalf("expected unsupported stack tar entry type error in extractStackEntry, got %v", err)
	}
}

func TestApplyNumericOwnerAndTruncatedEntry(t *testing.T) {
	tmp := t.TempDir()
	fileForChown := "owned.txt"
	if wErr := os.WriteFile(filepath.Join(tmp, fileForChown), []byte("x"), 0o600); wErr != nil {
		t.Fatalf("write owned file: %v", wErr)
	}
	if wErr := os.MkdirAll(filepath.Join(tmp, "owned_dir"), 0o750); wErr != nil {
		t.Fatalf("mkdir owned_dir: %v", wErr)
	}

	root, err := os.OpenRoot(tmp)
	if err != nil {
		t.Fatalf("open root: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := root.Close(); closeErr != nil {
			t.Errorf("close root: %v", closeErr)
		}
	})

	origEuid := currentEuid
	origLchown := rootLchown
	t.Cleanup(func() {
		currentEuid = origEuid
		rootLchown = origLchown
	})

	currentEuid = func() int { return 0 }
	rootLchown = func(*os.Root, string, int, int) error {
		return errors.New("simulated lchown failure")
	}
	if err := applyPendingDirMetadata(root, []pendingDirMeta{{relOS: "owned_dir", mode: 0o750, uid: 1000, gid: 1000}}); err == nil {
		t.Fatal("expected applyNumericOwner failure in applyPendingDirMetadata")
	}

	rootLchown = func(*os.Root, string, int, int) error {
		return nil
	}
	if err := applyNumericOwner(root, fileForChown, 1000, 1000); err != nil {
		t.Fatalf("expected applyNumericOwner success, got %v", err)
	}

	truncatedTar := makeCustomTarBytes(t, []customTarEntry{
		{header: &tar.Header{Name: "part.txt", Mode: 0o600, Typeflag: tar.TypeReg, Size: 10}, body: []byte("0123456789")},
	})
	tr := tar.NewReader(bytes.NewReader(truncatedTar[:517]))
	if _, err := tr.Next(); err != nil {
		t.Fatalf("next header: %v", err)
	}
	if err := writeRegularRootEntryNoFollow(root, "trunc.txt", tr, 0o600, 0, 0); err == nil {
		t.Fatal("expected io.Copy error on truncated tar entry")
	}
}

func TestExtractStackFilesCleanSlateWithRemap(t *testing.T) {
	origEuid := currentEuid
	origLchown := rootLchown
	currentEuid = func() int { return 0 }
	recorded := make(map[string][2]int)
	rootLchown = func(_ *os.Root, relPath string, uid, gid int) error {
		recorded[filepath.ToSlash(relPath)] = [2]int{uid, gid}
		return nil
	}
	t.Cleanup(func() {
		currentEuid = origEuid
		rootLchown = origLchown
	})

	tmp := t.TempDir()
	stackDir := filepath.Join(tmp, "stack")
	rawTar := makeCustomTarBytes(t, []customTarEntry{
		{header: &tar.Header{Name: "remap_dir", Mode: 0o700, Typeflag: tar.TypeDir, Uid: 1001, Gid: 1001}},
		{header: &tar.Header{Name: "remap_dir/app.dat", Mode: 0o600, Typeflag: tar.TypeReg, Size: 4, Uid: 1001, Gid: 1001}, body: []byte("data")},
		{header: &tar.Header{Name: "remap_dir/current", Typeflag: tar.TypeSymlink, Linkname: "app.dat", Uid: 1001, Gid: 1001}},
		{header: &tar.Header{Name: "docker-compose.yaml", Mode: 0o600, Typeflag: tar.TypeReg, Size: 2, Uid: 0, Gid: 0}, body: []byte("{}")},
	})
	archivePath := filepath.Join(tmp, "remap.tar.zst")
	if err := os.WriteFile(archivePath, rawTar, 0o600); err != nil {
		t.Fatalf("write archive: %v", err)
	}

	engine := NewEngine(&fakeArchiveRunner{})
	remap := NewOwnerRemap(config.UserConfig{UID: 1001, GID: 1001}, config.UserConfig{UID: 1010, GID: 1010})
	if err := engine.ExtractStackFilesCleanSlate(context.Background(), archivePath, stackDir, int64(len(rawTar)), remap); err != nil {
		t.Fatalf("ExtractStackFilesCleanSlate failed: %v", err)
	}

	want := map[string][2]int{
		"remap_dir":           {1010, 1010},
		"remap_dir/app.dat":   {1010, 1010},
		"remap_dir/current":   {1010, 1010},
		"docker-compose.yaml": {0, 0},
	}
	for k, wantIDs := range want {
		got, ok := recorded[k]
		if !ok || got != wantIDs {
			t.Fatalf("owner for %q = %v (present=%t), want %v", k, got, ok, wantIDs)
		}
	}
}
