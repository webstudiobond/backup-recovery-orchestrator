package atomicfile

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func TestIsPartFileName(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		input string
		want  bool
	}{
		{name: "valid_hex_part", input: ".bro-0123456789abcdef.part", want: true},
		{name: "valid_short_part", input: ".bro-x.part", want: true},
		{name: "empty_token", input: ".bro-.part", want: false},
		{name: "final_tar", input: "app-check_2026-11-16_12-00-00.tar", want: false},
		{name: "missing_leading_dot", input: "bro-0123456789abcdef.part", want: false},
		{name: "wrong_suffix", input: ".bro-0123456789abcdef.tar", want: false},
		{name: "parent_traversal", input: "../.bro-0123456789abcdef.part", want: false},
		{name: "forward_slash", input: ".bro-a/b.part", want: false},
		{name: "backslash", input: `.bro-a\b.part`, want: false},
		{name: "null_byte", input: ".bro-a\x00b.part", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := isPartFileName(tc.input); got != tc.want {
				t.Fatalf("isPartFileName(%q) = %v, want %v", tc.input, got, tc.want)
			}
		})
	}
}

func TestWriteSuccess(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	targetName := "app-write_2026-11-16_12-00-00.tar"
	err := Write(dir, targetName, 0, func(f *os.File) error {
		_, writeErr := f.WriteString("payload-v1")
		return writeErr
	})
	if err != nil {
		t.Fatalf("Write error: %v", err)
	}

	data := readTestFile(t, filepath.Join(dir, targetName))
	if string(data) != "payload-v1" {
		t.Fatalf("unexpected file content: %q", data)
	}
	info, statErr := os.Stat(filepath.Join(dir, targetName))
	if statErr != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 mode, got %v, err=%v", info.Mode().Perm(), statErr)
	}
	assertNoPartFiles(t, dir)
}

func TestWriteReplacesSymlinkAndExistingFile(t *testing.T) {
	t.Parallel()

	t.Run("replaces_symlink_without_modifying_target", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		victim := filepath.Join(t.TempDir(), "victim.txt")
		if err := os.WriteFile(victim, []byte("untouched"), 0o600); err != nil {
			t.Fatalf("write victim: %v", err)
		}
		targetName := "app-beta_2026-11-16_12-00-00.tar"
		if err := os.Symlink(victim, filepath.Join(dir, targetName)); err != nil {
			t.Fatalf("create symlink: %v", err)
		}

		err := Write(dir, targetName, 0o640, func(f *os.File) error {
			_, writeErr := f.WriteString("new-archive")
			return writeErr
		})
		if err != nil {
			t.Fatalf("Write error: %v", err)
		}

		linfo, lerr := os.Lstat(filepath.Join(dir, targetName))
		if lerr != nil || !linfo.Mode().IsRegular() || linfo.Mode().Perm() != 0o640 {
			t.Fatalf("expected regular 0640 file, got mode=%v err=%v", linfo.Mode(), lerr)
		}
		if victimData := readTestFile(t, victim); string(victimData) != "untouched" {
			t.Fatalf("symlink victim modified: %q", victimData)
		}
	})

	t.Run("replaces_existing_regular_file", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		targetName := "app-gamma_2026-11-16_12-00-00.tar"
		if err := os.WriteFile(filepath.Join(dir, targetName), []byte("old-bytes"), 0o600); err != nil {
			t.Fatalf("write existing: %v", err)
		}

		err := Write(dir, targetName, 0, func(f *os.File) error {
			_, writeErr := f.WriteString("fresh-bytes")
			return writeErr
		})
		if err != nil {
			t.Fatalf("Write error: %v", err)
		}
		if data := readTestFile(t, filepath.Join(dir, targetName)); string(data) != "fresh-bytes" {
			t.Fatalf("expected fresh-bytes, got %q", data)
		}
	})
}

func TestWriteValidationErrors(t *testing.T) {
	t.Parallel()

	validDir := t.TempDir()
	noopWrite := func(*os.File) error { return nil }

	cases := []struct {
		writeFn   func(*os.File) error
		name      string
		dir       string
		finalName string
	}{
		{name: "empty_filename", dir: validDir, finalName: "", writeFn: noopWrite},
		{name: "dot_filename", dir: validDir, finalName: ".", writeFn: noopWrite},
		{name: "dotdot_filename", dir: validDir, finalName: "..", writeFn: noopWrite},
		{name: "slash_filename", dir: validDir, finalName: "sub/file.tar", writeFn: noopWrite},
		{name: "backslash_filename", dir: validDir, finalName: `sub\file.tar`, writeFn: noopWrite},
		{name: "null_filename", dir: validDir, finalName: "file\x00.tar", writeFn: noopWrite},
		{name: "nil_callback", dir: validDir, finalName: "ok.tar", writeFn: nil},
		{name: "missing_directory", dir: filepath.Join(validDir, "missing"), finalName: "ok.tar", writeFn: noopWrite},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := Write(tc.dir, tc.finalName, 0, tc.writeFn); err == nil {
				t.Fatalf("expected Write failure for %s", tc.name)
			}
		})
	}
}

func TestWriteCleanupOnError(t *testing.T) {
	t.Parallel()

	t.Run("callback_error_preserves_existing_target_and_cleans_part", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		targetName := "preserve.tar"
		if err := os.WriteFile(filepath.Join(dir, targetName), []byte("healthy"), 0o600); err != nil {
			t.Fatalf("seed target: %v", err)
		}

		err := Write(dir, targetName, 0, func(f *os.File) error {
			if _, wErr := f.WriteString("partial"); wErr != nil {
				return wErr
			}
			return errors.New("simulated write failure")
		})
		if err == nil || !strings.Contains(err.Error(), "simulated write failure") {
			t.Fatalf("expected write failure, got %v", err)
		}
		if data := readTestFile(t, filepath.Join(dir, targetName)); string(data) != "healthy" {
			t.Fatalf("expected healthy target preserved, got %q", data)
		}
		assertNoPartFiles(t, dir)
	})

	t.Run("require_non_empty_rejects_empty_file_before_rename", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		targetName := "empty.tar"
		err := Write(dir, targetName, 0, func(*os.File) error {
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "unexpectedly empty") {
			t.Fatalf("expected empty file error, got %v", err)
		}
		if _, statErr := os.Stat(filepath.Join(dir, targetName)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected target not created, got statErr=%v", statErr)
		}
		assertNoPartFiles(t, dir)
	})
}

func TestWriteExclusiveCollisionRetry(t *testing.T) {
	origRandRead := randRead
	t.Cleanup(func() {
		randRead = origRandRead
	})

	t.Run("exclusive_collision_retries_then_succeeds", func(t *testing.T) {
		dir := t.TempDir()
		existingPart := filepath.Join(dir, partFilePrefix+"0000000000000000"+partFileSuffix)
		if err := os.WriteFile(existingPart, []byte("occupied"), 0o600); err != nil {
			t.Fatalf("seed colliding part: %v", err)
		}

		calls := 0
		randRead = func(b []byte) (int, error) {
			calls++
			for i := range b {
				if calls == 1 {
					b[i] = 0
				} else {
					b[i] = 0xab
				}
			}
			return len(b), nil
		}

		err := Write(dir, "retry.tar", 0, func(f *os.File) error {
			_, wErr := f.WriteString("retried-ok")
			return wErr
		})
		if err != nil {
			t.Fatalf("expected retry success, got %v", err)
		}
		if calls != 2 {
			t.Fatalf("expected 2 randRead attempts, got %d", calls)
		}
	})

	t.Run("exclusive_collision_exhaustion_fails", func(t *testing.T) {
		dir := t.TempDir()
		existingPart := filepath.Join(dir, partFilePrefix+"0101010101010101"+partFileSuffix)
		if err := os.WriteFile(existingPart, []byte("occupied"), 0o600); err != nil {
			t.Fatalf("seed colliding part: %v", err)
		}
		randRead = func(b []byte) (int, error) {
			for i := range b {
				b[i] = 1
			}
			return len(b), nil
		}

		err := Write(dir, "exhausted.tar", 0, func(*os.File) error { return nil })
		if err == nil || !strings.Contains(err.Error(), "exhausted unique name attempts") {
			t.Fatalf("expected exhaustion error, got %v", err)
		}
	})
}

func TestWriteMockedErrors(t *testing.T) {
	origRandRead := randRead
	origRootClose := rootClose
	origRootOpenFile := rootOpenFile
	origRootRemove := rootRemove
	origRootRename := rootRename
	origFileSync := fileSync
	origFileChmod := fileChmod
	origFileClose := fileClose
	origFileStat := fileStat

	resetHooks := func() {
		randRead = origRandRead
		rootClose = origRootClose
		rootOpenFile = origRootOpenFile
		rootRemove = origRootRemove
		rootRename = origRootRename
		fileSync = origFileSync
		fileChmod = origFileChmod
		fileClose = origFileClose
		fileStat = origFileStat
	}
	t.Cleanup(resetHooks)

	mockCases := []struct {
		setup    func()
		name     string
		wantSub  string
		keepPart bool
	}{
		{
			name: "rand_read_error",
			setup: func() {
				randRead = func([]byte) (int, error) { return 0, errors.New("rand failed") }
			},
			wantSub: "rand failed",
		},
		{
			name: "open_part_non_exist_error",
			setup: func() {
				rootOpenFile = func(*os.Root, string, int, fs.FileMode) (*os.File, error) {
					return nil, errors.New("open part failed")
				}
			},
			wantSub: "open part failed",
		},
		{
			name: "file_stat_error",
			setup: func() {
				fileStat = func(*os.File) (fs.FileInfo, error) { return nil, errors.New("stat failed") }
			},
			wantSub: "stat failed",
		},
		{
			name: "file_sync_error",
			setup: func() {
				fileSync = func(*os.File) error { return errors.New("sync failed") }
			},
			wantSub: "sync failed",
		},
		{
			name: "file_chmod_error",
			setup: func() {
				fileChmod = func(*os.File, fs.FileMode) error { return errors.New("chmod failed") }
			},
			wantSub: "chmod failed",
		},
		{
			name: "file_close_error",
			setup: func() {
				fileClose = func(f *os.File) error {
					return errors.Join(origFileClose(f), errors.New("close failed"))
				}
			},
			wantSub: "close failed",
		},
		{
			name: "cleanup_remove_error_joined",
			setup: func() {
				fileSync = func(*os.File) error { return errors.New("sync boom") }
				rootRemove = func(*os.Root, string) error { return errors.New("remove boom") }
			},
			wantSub:  "remove boom",
			keepPart: true,
		},
		{
			name: "rename_error_cleans_part",
			setup: func() {
				rootRename = func(*os.Root, string, string) error { return errors.New("rename failed") }
			},
			wantSub: "rename failed",
		},
		{
			name: "write_root_close_error",
			setup: func() {
				rootClose = func(r *os.Root) error {
					return errors.Join(origRootClose(r), errors.New("root close failed"))
				}
			},
			wantSub:  "root close failed",
			keepPart: true,
		},
	}

	for _, tc := range mockCases {
		t.Run(tc.name, func(t *testing.T) {
			resetHooks()
			tc.setup()
			dir := t.TempDir()
			err := Write(dir, "mock.tar", 0, func(f *os.File) error {
				_, wErr := f.WriteString("payload")
				return wErr
			})
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("Write error = %v, want substring %q", err, tc.wantSub)
			}
			if !tc.keepPart {
				assertNoPartFiles(t, dir)
			}
		})
	}
}

func TestWriteDirSyncBehavior(t *testing.T) {
	origRootOpen := rootOpen
	origFileSync := fileSync
	origFileClose := fileClose

	resetHooks := func() {
		rootOpen = origRootOpen
		fileSync = origFileSync
		fileClose = origFileClose
	}
	t.Cleanup(resetHooks)

	t.Run("dir_sync_unsupported_errnos_ignored", func(t *testing.T) {
		for _, ignoredErr := range []error{syscall.EINVAL, syscall.ENOTSUP, syscall.EOPNOTSUPP, syscall.ENOSYS} {
			resetHooks()
			dir := t.TempDir()
			syncCalls := 0
			fileSync = func(f *os.File) error {
				syncCalls++
				if syncCalls == 1 {
					return origFileSync(f)
				}
				return ignoredErr
			}

			err := Write(dir, "ignored.tar", 0, func(f *os.File) error {
				_, wErr := f.WriteString("ok")
				return wErr
			})
			if err != nil {
				t.Fatalf("expected %v dir sync error ignored, got %v", ignoredErr, err)
			}
		}
	})

	t.Run("dir_sync_real_error_keeps_final_file", func(t *testing.T) {
		resetHooks()
		dir := t.TempDir()
		syncCalls := 0
		fileSync = func(f *os.File) error {
			syncCalls++
			if syncCalls == 1 {
				return origFileSync(f)
			}
			return syscall.EIO
		}

		targetName := "durable.tar"
		err := Write(dir, targetName, 0, func(f *os.File) error {
			_, wErr := f.WriteString("valuable-data")
			return wErr
		})
		if err == nil || !errors.Is(err, syscall.EIO) {
			t.Fatalf("expected EIO error, got %v", err)
		}
		if data := readTestFile(t, filepath.Join(dir, targetName)); string(data) != "valuable-data" {
			t.Fatalf("expected published file kept intact, got %q", data)
		}
		assertNoPartFiles(t, dir)
	})

	dirSyncErrCases := []struct {
		setup   func()
		name    string
		wantSub string
	}{
		{
			name: "open_dot_fails",
			setup: func() {
				rootOpen = func(*os.Root, string) (*os.File, error) {
					return nil, errors.New("open dot failed")
				}
			},
			wantSub: "open dot failed",
		},
		{
			name: "dir_close_fails",
			setup: func() {
				closeCalls := 0
				fileClose = func(f *os.File) error {
					closeCalls++
					err := origFileClose(f)
					if closeCalls == 2 {
						return errors.Join(err, errors.New("dir close failed"))
					}
					return err
				}
			},
			wantSub: "dir close failed",
		},
	}

	for _, tc := range dirSyncErrCases {
		t.Run(tc.name, func(t *testing.T) {
			resetHooks()
			tc.setup()
			dir := t.TempDir()
			targetName := "kept.tar"
			err := Write(dir, targetName, 0, func(f *os.File) error {
				_, wErr := f.WriteString("kept-data")
				return wErr
			})
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("expected %q, got %v", tc.wantSub, err)
			}
			if _, statErr := os.Stat(filepath.Join(dir, targetName)); statErr != nil {
				t.Fatalf("expected final file intact, got %v", statErr)
			}
		})
	}
}

func TestWriteChmodBeforeSyncOrder(t *testing.T) {
	origFileChmod := fileChmod
	origFileSync := fileSync
	t.Cleanup(func() {
		fileChmod = origFileChmod
		fileSync = origFileSync
	})

	t.Run("chmod_runs_before_sync", func(t *testing.T) {
		var order []string
		fileChmod = func(f *os.File, mode fs.FileMode) error {
			order = append(order, "chmod")
			return origFileChmod(f, mode)
		}
		fileSync = func(f *os.File) error {
			order = append(order, "sync")
			return origFileSync(f)
		}

		dir := t.TempDir()
		err := Write(dir, "ordered.tar", 0o600, func(f *os.File) error {
			_, wErr := f.WriteString("ordered-payload")
			return wErr
		})
		if err != nil {
			t.Fatalf("Write error: %v", err)
		}
		want := []string{"chmod", "sync", "sync"}
		if !slices.Equal(order, want) {
			t.Fatalf("call order = %v, want %v", order, want)
		}
	})

	t.Run("chmod_error_skips_sync", func(t *testing.T) {
		syncCalled := false
		fileChmod = func(*os.File, fs.FileMode) error {
			return errors.New("chmod order failure")
		}
		fileSync = func(*os.File) error {
			syncCalled = true
			return nil
		}

		dir := t.TempDir()
		err := Write(dir, "skip-sync.tar", 0, func(f *os.File) error {
			_, wErr := f.WriteString("payload")
			return wErr
		})
		if err == nil || !strings.Contains(err.Error(), "chmod order failure") {
			t.Fatalf("expected chmod error, got %v", err)
		}
		if syncCalled {
			t.Fatal("expected fileSync not to be called after fileChmod error")
		}
	})
}

func TestPruneStaleParts(t *testing.T) {
	t.Parallel()

	t.Run("prunes_only_regular_matching_part_files", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		victim := filepath.Join(t.TempDir(), "victim.tar")
		if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
			t.Fatalf("write victim: %v", err)
		}

		seededFiles := []struct {
			name string
			keep bool
		}{
			{name: ".bro-0123456789abcdef.part", keep: false},
			{name: ".bro-fedcba9876543210.part", keep: false},
			{name: ".bro-.part", keep: true},
			{name: "app-prune_2026-11-16_12-00-00.tar", keep: true},
			{name: "notes.txt", keep: true},
		}
		want := []string{".bro-dir.part", ".bro-link.part"}
		for _, item := range seededFiles {
			if err := os.WriteFile(filepath.Join(dir, item.name), []byte("x"), 0o600); err != nil {
				t.Fatalf("write %s: %v", item.name, err)
			}
			if item.keep {
				want = append(want, item.name)
			}
		}
		slices.Sort(want)
		if err := os.Mkdir(filepath.Join(dir, ".bro-dir.part"), 0o700); err != nil {
			t.Fatalf("mkdir .bro-dir.part: %v", err)
		}
		if err := os.Symlink(victim, filepath.Join(dir, ".bro-link.part")); err != nil {
			t.Fatalf("symlink .bro-link.part: %v", err)
		}

		if err := PruneStaleParts(dir); err != nil {
			t.Fatalf("PruneStaleParts error: %v", err)
		}

		entries, readErr := os.ReadDir(dir)
		if readErr != nil {
			t.Fatalf("ReadDir error: %v", readErr)
		}
		remaining := make([]string, 0, len(entries))
		for _, entry := range entries {
			remaining = append(remaining, entry.Name())
		}
		slices.Sort(remaining)
		if !slices.Equal(remaining, want) {
			t.Fatalf("remaining entries = %v, want %v", remaining, want)
		}
		if data := readTestFile(t, victim); string(data) != "keep" {
			t.Fatalf("victim altered: %q", data)
		}
	})

	t.Run("missing_dir_is_noop", func(t *testing.T) {
		t.Parallel()
		if err := PruneStaleParts(filepath.Join(t.TempDir(), "absent")); err != nil {
			t.Fatalf("expected nil for missing dir, got %v", err)
		}
	})

	t.Run("file_as_dir_returns_error", func(t *testing.T) {
		t.Parallel()
		filePath := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
			t.Fatalf("write file: %v", err)
		}
		if err := PruneStaleParts(filePath); err == nil {
			t.Fatal("expected error for file path")
		}
	})
}

func TestPruneStalePartsReadOnlyDir(t *testing.T) {
	t.Parallel()

	cleanReadOnly := t.TempDir()
	if err := os.WriteFile(filepath.Join(cleanReadOnly, "app-ro_2026-11-16_12-00-00.tar"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write tar: %v", err)
	}
	makeReadOnlyTestDir(t, cleanReadOnly)
	if err := PruneStaleParts(cleanReadOnly); err != nil {
		t.Fatalf("expected clean readonly dir to succeed, got %v", err)
	}

	dirtyReadOnly := t.TempDir()
	if err := os.WriteFile(filepath.Join(dirtyReadOnly, ".bro-deadbeef.part"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write part: %v", err)
	}
	makeReadOnlyTestDir(t, dirtyReadOnly)
	if err := PruneStaleParts(dirtyReadOnly); err == nil {
		t.Fatal("expected error when removing part in readonly dir")
	}
}

func TestPruneStalePartsMockedErrors(t *testing.T) {
	origRootOpen := rootOpen
	origRootClose := rootClose
	origRootLstat := rootLstat
	origRootRemove := rootRemove
	origFileReadDir := fileReadDir
	resetPruneHooks := func() {
		rootOpen = origRootOpen
		rootClose = origRootClose
		rootLstat = origRootLstat
		rootRemove = origRootRemove
		fileReadDir = origFileReadDir
	}
	t.Cleanup(resetPruneHooks)

	pruneMockCases := []struct {
		setup   func()
		name    string
		wantErr string
	}{
		{
			name: "root_open_error",
			setup: func() {
				rootOpen = func(*os.Root, string) (*os.File, error) { return nil, errors.New("open dot err") }
			},
			wantErr: "open dot err",
		},
		{
			name: "readdir_error",
			setup: func() {
				fileReadDir = func(*os.File, int) ([]fs.DirEntry, error) { return nil, errors.New("readdir err") }
			},
			wantErr: "readdir err",
		},
		{
			name: "lstat_not_exist_ignored",
			setup: func() {
				rootLstat = func(*os.Root, string) (fs.FileInfo, error) { return nil, os.ErrNotExist }
			},
		},
		{
			name: "lstat_error",
			setup: func() {
				rootLstat = func(*os.Root, string) (fs.FileInfo, error) { return nil, errors.New("lstat err") }
			},
			wantErr: "lstat err",
		},
		{
			name: "remove_not_exist_ignored",
			setup: func() {
				rootRemove = func(*os.Root, string) error { return os.ErrNotExist }
			},
		},
		{
			name: "remove_error",
			setup: func() {
				rootRemove = func(*os.Root, string) error { return errors.New("remove err") }
			},
			wantErr: "remove err",
		},
		{
			name: "prune_root_close_error",
			setup: func() {
				rootClose = func(r *os.Root) error {
					return errors.Join(origRootClose(r), errors.New("close root err"))
				}
			},
			wantErr: "close root err",
		},
	}

	for _, tc := range pruneMockCases {
		t.Run(tc.name, func(t *testing.T) {
			resetPruneHooks()
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, ".bro-11112222.part"), []byte("x"), 0o600); err != nil {
				t.Fatalf("seed part: %v", err)
			}
			tc.setup()
			err := PruneStaleParts(dir)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected nil error, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func readTestFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %q: %v", path, err)
	}
	return data
}

func makeReadOnlyTestDir(t *testing.T, dir string) {
	t.Helper()
	readOnlyPerm := os.FileMode(0o500)
	writablePerm := os.FileMode(0o700)
	if err := os.Chmod(dir, readOnlyPerm); err != nil {
		t.Fatalf("chmod 0500: %v", err)
	}
	t.Cleanup(func() {
		if cErr := os.Chmod(dir, writablePerm); cErr != nil {
			t.Errorf("cleanup chmod: %v", cErr)
		}
	})
}

func assertNoPartFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir %q: %v", dir, err)
	}
	for _, entry := range entries {
		if isPartFileName(entry.Name()) {
			t.Fatalf("unexpected leftover partial file %q in %q", entry.Name(), dir)
		}
	}
}
