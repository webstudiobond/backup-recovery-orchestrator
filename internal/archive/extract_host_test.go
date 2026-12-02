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

func TestExtractHostFilesSecurityAndFiltering(t *testing.T) {
	hostDir := t.TempDir()
	origHostBaseDir := hostExtractBaseDir
	hostExtractBaseDir = hostDir
	t.Cleanup(func() {
		hostExtractBaseDir = origHostBaseDir
	})

	tmp := t.TempDir()
	rawTar := makeCustomTarBytes(t, []customTarEntry{
		{header: &tar.Header{Name: ".", Mode: 0o755, Typeflag: tar.TypeDir}},
		{header: &tar.Header{Name: "etc/ignored_dir", Mode: 0o755, Typeflag: tar.TypeDir}},
		{header: &tar.Header{Name: "etc/allowed_dir", Mode: 0o700, Typeflag: tar.TypeDir}},
		{header: &tar.Header{Name: "etc/cron.d/allowed_job", Mode: 0o4600, Typeflag: tar.TypeReg, Size: 7}, body: []byte("allowed")},
		{header: &tar.Header{Name: "etc/cron.d/unlisted_job", Mode: 0o600, Typeflag: tar.TypeReg, Size: 8}, body: []byte("unlisted")},
	})
	archivePath := filepath.Join(tmp, "host.tar.zst")
	if err := os.WriteFile(archivePath, rawTar, 0o600); err != nil {
		t.Fatalf("write host archive: %v", err)
	}

	engine := NewEngine(&fakeArchiveRunner{})
	err := engine.ExtractHostFiles(
		context.Background(),
		archivePath,
		[]string{"etc/cron.d/allowed_job"},
		int64(len(rawTar)),
		OwnerRemap{},
	)
	if err != nil {
		t.Fatalf("ExtractHostFiles error: %v", err)
	}

	hostRoot, openErr := os.OpenRoot(hostDir)
	if openErr != nil {
		t.Fatalf("open hostDir root: %v", openErr)
	}
	defer func() {
		if closeErr := hostRoot.Close(); closeErr != nil {
			t.Errorf("close hostDir root: %v", closeErr)
		}
	}()
	got, readErr := hostRoot.ReadFile(filepath.Join("etc", "cron.d", "allowed_job"))
	if readErr != nil || string(got) != "allowed" {
		t.Fatalf("expected allowed_job extracted, got %q, err=%v", string(got), readErr)
	}
	info, statErr := os.Stat(filepath.Join(hostDir, "etc", "cron.d", "allowed_job"))
	if statErr != nil || info.Mode()&os.ModeSetuid != 0 {
		t.Fatalf("expected stripped setuid bit on host file, err=%v, mode=%v", statErr, info.Mode())
	}
	for _, skippedRel := range []string{"etc/cron.d/unlisted_job", "etc/ignored_dir", "etc/allowed_dir"} {
		if _, err := os.Stat(filepath.Join(hostDir, filepath.FromSlash(skippedRel))); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be skipped", skippedRel)
		}
	}
}

func TestExtractHostFilesRejections(t *testing.T) {
	tmp := t.TempDir()

	tests := []struct {
		setupHost func(t *testing.T, hostDir string)
		entries   []customTarEntry
		name      string
		allowed   []string
		corrupt   bool
	}{
		{
			name:    "symlink_entry_rejected",
			allowed: []string{"etc/link"},
			entries: []customTarEntry{
				{header: &tar.Header{Name: "etc/link", Typeflag: tar.TypeSymlink, Linkname: "host_symlink_target"}},
			},
		},
		{
			name:    "hardlink_entry_rejected",
			allowed: []string{"etc/hard"},
			entries: []customTarEntry{
				{header: &tar.Header{Name: "etc/hard", Typeflag: tar.TypeLink, Linkname: "host_hardlink_target"}},
			},
		},
		{
			name:    "unsafe_member_path_rejected",
			allowed: []string{"etc/ok"},
			entries: []customTarEntry{
				{header: &tar.Header{Name: "../escape", Typeflag: tar.TypeReg, Size: 2}, body: []byte("no")},
			},
		},
		{
			name:    "corrupt_tar_stream_rejected",
			allowed: []string{"etc/ok"},
			corrupt: true,
		},
		{
			name:    "dir_entry_for_allowed_file_rejected",
			allowed: []string{"etc/expected_file"},
			entries: []customTarEntry{
				{header: &tar.Header{Name: "etc/expected_file", Mode: 0o777, Typeflag: tar.TypeDir}},
			},
		},
		{
			name:    "file_parent_mkdir_blocked_by_file",
			allowed: []string{"etc/sub/file.conf"},
			setupHost: func(t *testing.T, hostDir string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(hostDir, "etc"), []byte("file"), 0o600); err != nil {
					t.Fatalf("write blocker: %v", err)
				}
			},
			entries: []customTarEntry{
				{header: &tar.Header{Name: "etc/sub/file.conf", Mode: 0o600, Typeflag: tar.TypeReg, Size: 2}, body: []byte("ok")},
			},
		},
	}

	origHostBaseDir := hostExtractBaseDir
	t.Cleanup(func() {
		hostExtractBaseDir = origHostBaseDir
	})

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hostDir := t.TempDir()
			if tt.setupHost != nil {
				tt.setupHost(t, hostDir)
			}
			hostExtractBaseDir = hostDir

			payload := []byte("corrupt-host-tar")
			if !tt.corrupt {
				payload = makeCustomTarBytes(t, tt.entries)
			}
			archivePath := filepath.Join(tmp, tt.name+".tar.zst")
			if err := os.WriteFile(archivePath, payload, 0o600); err != nil {
				t.Fatalf("write host tar: %v", err)
			}

			engine := NewEngine(&fakeArchiveRunner{})
			if err := engine.ExtractHostFiles(context.Background(), archivePath, tt.allowed, 1024, OwnerRemap{}); err == nil {
				t.Fatalf("expected error for %s", tt.name)
			}
		})
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := extractHostTarStream(canceledCtx, tar.NewReader(bytes.NewReader(nil)), t.TempDir(), nil, OwnerRemap{}); err == nil {
		t.Fatal("expected canceled context error in extractHostTarStream")
	}

	t.Run("reg_lchown_error", func(t *testing.T) {
		dirRoot := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dirRoot, "etc"), 0o750); err != nil {
			t.Fatalf("mkdir etc: %v", err)
		}

		origEuid := currentEuid
		origLchown := rootLchown
		t.Cleanup(func() {
			currentEuid = origEuid
			rootLchown = origLchown
		})
		currentEuid = func() int { return 0 }
		rootLchown = func(*os.Root, string, int, int) error {
			return errors.New("simulated host lchown error")
		}
		hdr := &tar.Header{Name: "etc/lchown.conf", Typeflag: tar.TypeReg, Mode: 0o600, Size: 2, Uid: 1000, Gid: 1000}
		err := extractHostEntry(dirRoot, hdr, "etc/lchown.conf", bytes.NewReader([]byte("hi")), map[string]struct{}{"etc/lchown.conf": {}}, OwnerRemap{})
		if err == nil || !strings.Contains(err.Error(), "simulated host lchown error") {
			t.Fatalf("expected simulated host lchown error, got %v", err)
		}
	})
}

func TestHostValidatedArchiveTwoPassAndErrors(t *testing.T) {
	ctx := context.Background()

	hostTempRoot := t.TempDir()
	existingFile := filepath.Join(hostTempRoot, "etc", "existing_host_conf")
	if err := os.MkdirAll(filepath.Dir(existingFile), 0o750); err != nil {
		t.Fatalf("mkdir host temp root: %v", err)
	}
	if err := os.WriteFile(existingFile, []byte("original-content"), 0o600); err != nil {
		t.Fatalf("write existing host file: %v", err)
	}

	origHostBaseDir := hostExtractBaseDir
	hostExtractBaseDir = hostTempRoot
	t.Cleanup(func() {
		hostExtractBaseDir = origHostBaseDir
	})

	poisonAfterValidTar := makeCustomTarBytes(t, []customTarEntry{
		{header: &tar.Header{Name: "etc/existing_host_conf", Typeflag: tar.TypeReg, Mode: 0o600, Size: 8}, body: []byte("mutated!")},
		{header: &tar.Header{Name: "etc/poison_link", Typeflag: tar.TypeSymlink, Linkname: "/etc/gshadow"}},
	})
	archivePath := filepath.Join(t.TempDir(), "poison_host.tar.zst")
	if err := os.WriteFile(archivePath, poisonAfterValidTar, 0o600); err != nil {
		t.Fatalf("write archive: %v", err)
	}

	engine := NewEngine(&fakeArchiveRunner{})
	if err := engine.ExtractHostFiles(ctx, archivePath, []string{"etc/existing_host_conf"}, 4096, OwnerRemap{}); err == nil || !strings.Contains(err.Error(), "pre-validate host_files") {
		t.Fatalf("expected pre-validate host_files error, got %v", err)
	}
	gotBody, readErr := readFileInDir(t, filepath.Dir(existingFile), "existing_host_conf")
	if readErr != nil || string(gotBody) != "original-content" {
		t.Fatalf("expected host file to remain untouched on pass-1 rejection, got %q (err=%v)", gotBody, readErr)
	}
}

func TestValidateAndExtractHostArchiveFileErrors(t *testing.T) {
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	archiveDir := t.TempDir()
	archiveName := "host_err.tar.zst"
	if err := os.WriteFile(filepath.Join(archiveDir, archiveName), makeDefaultFakeTarBytes(), 0o600); err != nil {
		t.Fatalf("write dummy archive: %v", err)
	}
	archRoot, openRootErr := os.OpenRoot(archiveDir)
	if openRootErr != nil {
		t.Fatalf("open archive root: %v", openRootErr)
	}
	t.Cleanup(func() {
		if cErr := archRoot.Close(); cErr != nil {
			t.Errorf("close archive root: %v", cErr)
		}
	})
	dummyFile, err := archRoot.Open(archiveName)
	if err != nil {
		t.Fatalf("open dummy host file: %v", err)
	}
	t.Cleanup(func() {
		if cErr := dummyFile.Close(); cErr != nil {
			t.Errorf("close dummyFile: %v", cErr)
		}
	})

	engine := NewEngine(&fakeArchiveRunner{})
	if valErr := engine.ValidateHostArchiveFile(canceledCtx, dummyFile, "canceled.tar.zst", 4096); valErr == nil || !strings.Contains(valErr.Error(), "context canceled") {
		t.Fatalf("expected canceled error, got %v", valErr)
	}
	if extErr := engine.ExtractValidatedHostArchiveFile(ctx, dummyFile, "empty_allow.tar.zst", nil, 4096, OwnerRemap{}); extErr != nil {
		t.Fatalf("expected nil on empty allowed paths, got %v", extErr)
	}
	if extErr := engine.ExtractValidatedHostArchiveFile(ctx, dummyFile, "bad_allow.tar.zst", []string{"../escape"}, 4096, OwnerRemap{}); extErr == nil {
		t.Fatal("expected unsafe allowed path error")
	}

	origSeek := fileSeekFn
	fileSeekFn = func(*os.File, int64, int) (int64, error) {
		return 0, errors.New("seek failed host")
	}
	t.Cleanup(func() {
		fileSeekFn = origSeek
	})

	if valErr := engine.ValidateHostArchiveFile(ctx, dummyFile, "seek_val.tar.zst", 4096); valErr == nil || !strings.Contains(valErr.Error(), "seek failed host") {
		t.Fatalf("expected seek error in ValidateHostArchiveFile, got %v", valErr)
	}
	if extErr := engine.ExtractValidatedHostArchiveFile(ctx, dummyFile, "seek_ext.tar.zst", []string{"etc/allow_seek_conf"}, 4096, OwnerRemap{}); extErr == nil || !strings.Contains(extErr.Error(), "seek failed host") {
		t.Fatalf("expected seek error in ExtractValidatedHostArchiveFile, got %v", extErr)
	}
}

func TestExtractHostFilesWithLimitsErrors(t *testing.T) {
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	archiveDir := t.TempDir()
	archiveName := "host_limits_err.tar.zst"
	if err := os.WriteFile(filepath.Join(archiveDir, archiveName), makeDefaultFakeTarBytes(), 0o600); err != nil {
		t.Fatalf("write dummy archive: %v", err)
	}

	engine := NewEngine(&fakeArchiveRunner{})
	if err := engine.ExtractHostFiles(canceledCtx, filepath.Join(archiveDir, archiveName), []string{"etc/canceled_host_conf"}, 4096, OwnerRemap{}); err == nil || !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("expected canceled context error in ExtractHostFiles, got %v", err)
	}
	if err := engine.ExtractHostFiles(ctx, filepath.Join(archiveDir, "absent_host.tar.zst"), []string{"etc/absent_host_conf"}, 4096, OwnerRemap{}); err == nil || !strings.Contains(err.Error(), "open compressed host archive") {
		t.Fatalf("expected open error in ExtractHostFiles, got %v", err)
	}
}

func TestExtractHostTarStreamDirectBranches(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	hostDir := t.TempDir()

	if err := extractHostTarStream(ctx, tar.NewReader(strings.NewReader("bad-tar")), hostDir, nil, OwnerRemap{}); err == nil || !strings.Contains(err.Error(), "read host_files archive entry") {
		t.Fatalf("expected tar read error in extractHostTarStream, got %v", err)
	}

	unsafeTar := makeCustomTarBytes(t, []customTarEntry{
		{header: &tar.Header{Name: "../host_stream_escape", Typeflag: tar.TypeReg, Size: 1}, body: []byte("x")},
	})
	if err := extractHostTarStream(ctx, tar.NewReader(bytes.NewReader(unsafeTar)), hostDir, nil, OwnerRemap{}); err == nil || !strings.Contains(err.Error(), "host_stream_escape") {
		t.Fatalf("expected unsafe path error in extractHostTarStream, got %v", err)
	}

	if err := os.WriteFile(filepath.Join(hostDir, "stream_block_file"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write stream_block_file: %v", err)
	}
	entryErrTar := makeCustomTarBytes(t, []customTarEntry{
		{header: &tar.Header{Name: "stream_block_file/stream_child.conf", Typeflag: tar.TypeReg, Mode: 0o600, Size: 1}, body: []byte("x")},
	})
	allowed := map[string]struct{}{"stream_block_file/stream_child.conf": {}}
	if err := extractHostTarStream(ctx, tar.NewReader(bytes.NewReader(entryErrTar)), hostDir, allowed, OwnerRemap{}); err == nil || !strings.Contains(err.Error(), "create host parent directory") {
		t.Fatalf("expected entry error propagation in extractHostTarStream, got %v", err)
	}
}

func TestExtractHostEntryDirectBranches(t *testing.T) {
	t.Parallel()

	hostDir := t.TempDir()

	if err := os.WriteFile(filepath.Join(hostDir, "entry_block_file"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write entry_block_file: %v", err)
	}
	if err := extractHostEntry(hostDir, &tar.Header{Name: "etc/unlisted_dir", Typeflag: tar.TypeDir, Mode: 0o750}, "etc/unlisted_dir", bytes.NewReader(nil), nil, OwnerRemap{}); err != nil {
		t.Fatalf("expected unlisted TypeDir to be skipped, got %v", err)
	}
	if err := extractHostEntry(hostDir, &tar.Header{Name: "etc/dir_for_file", Typeflag: tar.TypeDir, Mode: 0o750}, "etc/dir_for_file", bytes.NewReader(nil), map[string]struct{}{"etc/dir_for_file": {}}, OwnerRemap{}); err == nil || !strings.Contains(err.Error(), "expected regular file for host_file") {
		t.Fatalf("expected directory-for-file error, got %v", err)
	}
	if err := extractHostEntry(hostDir, &tar.Header{Name: "entry_block_file/sub.conf", Typeflag: tar.TypeReg, Mode: 0o600, Size: 1}, "entry_block_file/sub.conf", bytes.NewReader([]byte("x")), map[string]struct{}{"entry_block_file/sub.conf": {}}, OwnerRemap{}); err == nil || !strings.Contains(err.Error(), "create host parent directory") {
		t.Fatalf("expected create host parent directory error, got %v", err)
	}
	if err := extractHostEntry(hostDir, &tar.Header{Name: "etc/sym_unsupported", Typeflag: tar.TypeSymlink, Linkname: "target"}, "etc/sym_unsupported", bytes.NewReader(nil), nil, OwnerRemap{}); err == nil || !strings.Contains(err.Error(), "unsupported host tar entry type") {
		t.Fatalf("expected unsupported host tar entry type error, got %v", err)
	}
}

func TestExtractHostFilesOSParentSymlinksAndLeafNoFollow(t *testing.T) {
	hostDir := t.TempDir()
	origHostBaseDir := hostExtractBaseDir
	hostExtractBaseDir = hostDir
	t.Cleanup(func() {
		hostExtractBaseDir = origHostBaseDir
	})

	if err := os.MkdirAll(filepath.Join(hostDir, "usr", "lib"), 0o750); err != nil {
		t.Fatalf("mkdir usr/lib: %v", err)
	}
	if err := os.Symlink("usr/lib", filepath.Join(hostDir, "lib")); err != nil {
		t.Fatalf("symlink lib: %v", err)
	}
	absRunLock := filepath.Join(hostDir, "run", "lock")
	if err := os.MkdirAll(absRunLock, 0o750); err != nil {
		t.Fatalf("mkdir run/lock: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(hostDir, "var"), 0o750); err != nil {
		t.Fatalf("mkdir var: %v", err)
	}
	if err := os.Symlink(absRunLock, filepath.Join(hostDir, "var", "lock")); err != nil {
		t.Fatalf("symlink var/lock: %v", err)
	}

	rawTar := makeCustomTarBytes(t, []customTarEntry{
		{header: &tar.Header{Name: "lib/systemd/system/custom.service", Typeflag: tar.TypeReg, Mode: 0o644, Size: 4}, body: []byte("unit")},
		{header: &tar.Header{Name: "var/lock/app.state", Typeflag: tar.TypeReg, Mode: 0o600, Size: 5}, body: []byte("state")},
	})
	archivePath := filepath.Join(t.TempDir(), "os_parent_symlinks.tar.zst")
	if err := os.WriteFile(archivePath, rawTar, 0o600); err != nil {
		t.Fatalf("write os_parent_symlinks tar: %v", err)
	}

	engine := NewEngine(&fakeArchiveRunner{})
	allowed := []string{"lib/systemd/system/custom.service", "var/lock/app.state"}
	if err := engine.ExtractHostFiles(context.Background(), archivePath, allowed, 4096, OwnerRemap{}); err != nil {
		t.Fatalf("expected OS parent symlink extraction to succeed, got %v", err)
	}

	gotUnit, unitErr := readFileInDir(t, filepath.Join(hostDir, "usr", "lib", "systemd", "system"), "custom.service")
	if unitErr != nil || string(gotUnit) != "unit" {
		t.Fatalf("expected unit extracted via lib -> usr/lib symlink, got %q err=%v", string(gotUnit), unitErr)
	}
	gotState, stateErr := readFileInDir(t, absRunLock, "app.state")
	if stateErr != nil || string(gotState) != "state" {
		t.Fatalf("expected state extracted via var/lock -> run/lock symlink, got %q err=%v", string(gotState), stateErr)
	}
}

func TestExtractHostFilesLeafSymlinkNoFollow(t *testing.T) {
	t.Parallel()

	hostDir := t.TempDir()
	absRunLock := filepath.Join(hostDir, "run", "lock")
	if err := os.MkdirAll(absRunLock, 0o750); err != nil {
		t.Fatalf("mkdir run/lock: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(hostDir, "var"), 0o750); err != nil {
		t.Fatalf("mkdir var: %v", err)
	}
	if err := os.Symlink(absRunLock, filepath.Join(hostDir, "var", "lock")); err != nil {
		t.Fatalf("symlink var/lock: %v", err)
	}

	outsideTarget := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outsideTarget, []byte("untouched"), 0o600); err != nil {
		t.Fatalf("write outsideTarget: %v", err)
	}
	if err := os.Symlink(outsideTarget, filepath.Join(absRunLock, "leaf_sym.txt")); err != nil {
		t.Fatalf("symlink leaf_sym.txt: %v", err)
	}
	if err := os.Symlink(filepath.Dir(outsideTarget), filepath.Join(absRunLock, "leaf_sym_dir")); err != nil {
		t.Fatalf("symlink leaf_sym_dir: %v", err)
	}

	if err := extractHostEntry(hostDir, &tar.Header{Name: "var/lock/leaf_sym.txt", Typeflag: tar.TypeReg, Mode: 0o600, Size: 3}, "var/lock/leaf_sym.txt", bytes.NewReader([]byte("pwn")), map[string]struct{}{"var/lock/leaf_sym.txt": {}}, OwnerRemap{}); err == nil {
		t.Fatal("expected O_NOFOLLOW rejection on leaf symlink file")
	}
	if err := extractHostEntry(hostDir, &tar.Header{Name: "var/lock/leaf_sym_dir", Typeflag: tar.TypeReg, Mode: 0o600, Size: 3}, "var/lock/leaf_sym_dir", bytes.NewReader([]byte("pwn")), map[string]struct{}{"var/lock/leaf_sym_dir": {}}, OwnerRemap{}); err == nil {
		t.Fatal("expected O_NOFOLLOW rejection on leaf symlink directory")
	}
	if body, err := readFileInDir(t, filepath.Dir(outsideTarget), "outside.txt"); err != nil || string(body) != "untouched" {
		t.Fatalf("expected outside target untouched, got %q err=%v", string(body), err)
	}
}

func TestExtractHostFilesWithRemap(t *testing.T) {
	hostDir := t.TempDir()
	outsideDir := t.TempDir()
	optDir := filepath.Join(hostDir, "opt")
	if err := os.MkdirAll(optDir, 0o750); err != nil {
		t.Fatalf("mkdir optDir: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(optDir, "sym_subdir")); err != nil {
		t.Fatalf("symlink sym_subdir: %v", err)
	}

	origHostBaseDir := hostExtractBaseDir
	origEuid := currentEuid
	origLchown := rootLchown
	hostExtractBaseDir = hostDir
	currentEuid = func() int { return 0 }
	recorded := make(map[string][2]int)
	rootLchown = func(_ *os.Root, relPath string, uid, gid int) error {
		recorded[relPath] = [2]int{uid, gid}
		return nil
	}
	t.Cleanup(func() {
		hostExtractBaseDir = origHostBaseDir
		currentEuid = origEuid
		rootLchown = origLchown
	})

	rawTar := makeCustomTarBytes(t, []customTarEntry{
		{header: &tar.Header{Name: "opt/custom_dir", Mode: 0o777, Typeflag: tar.TypeDir, Uid: 1001, Gid: 1001}},
		{header: &tar.Header{Name: "opt/custom_dir/remap.conf", Mode: 0o640, Typeflag: tar.TypeReg, Size: 3, Uid: 1001, Gid: 1001}, body: []byte("cfg")},
		{header: &tar.Header{Name: "opt/sym_subdir/evil.conf", Mode: 0o644, Typeflag: tar.TypeReg, Size: 4, Uid: 0, Gid: 0}, body: []byte("evil")},
		{header: &tar.Header{Name: "etc/cron.d/remap_job", Mode: 0o644, Typeflag: tar.TypeReg, Size: 3, Uid: 0, Gid: 0}, body: []byte("job")},
	})
	archivePath := filepath.Join(t.TempDir(), "host_remap.tar.zst")
	if err := os.WriteFile(archivePath, rawTar, 0o600); err != nil {
		t.Fatalf("write archive: %v", err)
	}

	engine := NewEngine(&fakeArchiveRunner{})
	remap := NewOwnerRemap(config.UserConfig{UID: 1001, GID: 1001}, config.UserConfig{UID: 1010, GID: 1010})
	if err := engine.ExtractHostFiles(context.Background(), archivePath, []string{"opt/custom_dir/remap.conf", "etc/cron.d/remap_job"}, int64(len(rawTar)), remap); err != nil {
		t.Fatalf("ExtractHostFiles failed: %v", err)
	}

	if _, statErr := os.Stat(filepath.Join(outsideDir, "evil.conf")); !os.IsNotExist(statErr) {
		t.Fatalf("expected unlisted nested entry through symlink subdir not to be extracted, err=%v", statErr)
	}

	want := map[string][2]int{
		"remap.conf": {1010, 1010},
		"remap_job":  {0, 0},
	}
	if len(recorded) != len(want) {
		t.Fatalf("expected %d lchown calls, got %v", len(want), recorded)
	}
	for k, wantIDs := range want {
		got, ok := recorded[k]
		if !ok || got != wantIDs {
			t.Fatalf("owner for %q = %v (present=%t), want %v", k, got, ok, wantIDs)
		}
	}
}
