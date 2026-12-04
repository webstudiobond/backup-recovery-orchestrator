package archive

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

func TestStageAssembleVerifyAndUnpack(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	stagingDir := filepath.Join(root, "staging")

	reverseProxyStack, stackReverseProxy := prepareReverseProxyFixtures(t, root)

	if err := StageReverseProxyAssets(ctx, &reverseProxyStack, &stackReverseProxy, stagingDir); err != nil {
		t.Fatalf("StageReverseProxyAssets error: %v", err)
	}
	const testStamp = "2026-11-16_12-00-00"
	filesName := StackFilesArchiveName("app-beta", testStamp)
	dbName := StackDBArchiveName("app-beta", "", testStamp, 1)
	if err := os.WriteFile(filepath.Join(stagingDir, filesName), []byte("files-zst"), 0o600); err != nil {
		t.Fatalf("write staged files: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stagingDir, dbName), []byte("db-zst"), 0o600); err != nil {
		t.Fatalf("write staged db: %v", err)
	}

	engine := &Engine{
		Runner: &fakeArchiveRunner{},
		Now:    func() time.Time { return time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC) },
	}
	manifest := Manifest{
		StackName:    "app-beta",
		FilesArchive: filesName,
		User:         config.UserConfig{Name: "app-beta", UID: 1015, GID: 1015},
		ReverseProxy: stackReverseProxy,
	}

	containerPath := filepath.Join(root, "backups", "app-beta_"+testStamp+".tar")
	if err := engine.AssembleContainer(ctx, &manifest, stagingDir, containerPath); err != nil {
		t.Fatalf("AssembleContainer error: %v", err)
	}

	verified, verifyErr := VerifyContainer(ctx, containerPath)
	if verifyErr != nil {
		t.Fatalf("VerifyContainer error: %v", verifyErr)
	}
	if verified.StackName != manifest.StackName || len(verified.Artifacts) != 5 {
		t.Fatalf("unexpected verified manifest: %+v", verified)
	}

	unpackDir := filepath.Join(root, "unpacked")
	if err := UnpackContainer(ctx, containerPath, unpackDir); err != nil {
		t.Fatalf("UnpackContainer error: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(unpackDir, "certs", "svc-chat", "certificate.pem")); statErr != nil {
		t.Fatalf("expected unpacked cert: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(unpackDir, "stream", "rtc-turn.inc")); statErr != nil {
		t.Fatalf("expected unpacked stream conf: %v", statErr)
	}
}

func TestAssembleContainerErrors(t *testing.T) {
	root := t.TempDir()
	validStaging := filepath.Join(root, "valid_staging")
	if err := os.MkdirAll(validStaging, 0o750); err != nil {
		t.Fatalf("mkdir valid staging: %v", err)
	}
	sampleFile := filepath.Join(validStaging, "sample.txt")
	if err := os.WriteFile(sampleFile, []byte("sample"), 0o600); err != nil {
		t.Fatalf("write sample: %v", err)
	}

	blockingFile := filepath.Join(root, "container_blocker")
	if err := os.WriteFile(blockingFile, []byte("data"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	origJSONMarshal := jsonMarshalIndent
	origSHA256 := sha256FileFn
	t.Cleanup(func() {
		jsonMarshalIndent = origJSONMarshal
		sha256FileFn = origSHA256
	})

	baseManifest := &Manifest{
		StackName: "test-stack",
	}

	prefilledManifest := &Manifest{
		SchemaVersion: ManifestSchemaVersion,
		CreatedAt:     "2026-11-22T10:00:00Z",
		StackName:     "prefilled-stack",
	}

	tests := []struct {
		manifest   *Manifest
		ctx        context.Context
		setupMock  func(t *testing.T)
		name       string
		stagingDir string
		targetPath string
		wantErr    bool
	}{
		{
			name:       "canceled_container_context",
			ctx:        canceledCtx,
			manifest:   baseManifest,
			stagingDir: validStaging,
			targetPath: filepath.Join(root, "tar1.tar"),
			wantErr:    true,
		},
		{
			name:       "nil_manifest",
			ctx:        context.Background(),
			manifest:   nil,
			stagingDir: validStaging,
			targetPath: filepath.Join(root, "tar2.tar"),
			wantErr:    true,
		},
		{
			name:       "nil_engine_now_and_prefilled_manifest",
			ctx:        context.Background(),
			manifest:   prefilledManifest,
			stagingDir: validStaging,
			targetPath: filepath.Join(root, "tar3.tar"),
			wantErr:    false,
		},
		{
			name:       "collect_staged_files_error",
			ctx:        context.Background(),
			manifest:   baseManifest,
			stagingDir: filepath.Join(root, "nonexistent_staging"),
			targetPath: filepath.Join(root, "tar4.tar"),
			wantErr:    true,
		},
		{
			name:       "sha256_hash_error",
			ctx:        context.Background(),
			manifest:   baseManifest,
			stagingDir: validStaging,
			targetPath: filepath.Join(root, "tar5.tar"),
			setupMock: func(t *testing.T) {
				t.Helper()
				sha256FileFn = func(string) (string, error) {
					return "", errors.New("simulated sha256 error")
				}
			},
			wantErr: true,
		},
		{
			name:       "json_marshal_error",
			ctx:        context.Background(),
			manifest:   baseManifest,
			stagingDir: validStaging,
			targetPath: filepath.Join(root, "tar6.tar"),
			setupMock: func(t *testing.T) {
				t.Helper()
				jsonMarshalIndent = func(any, string, string) ([]byte, error) {
					return nil, errors.New("simulated marshal error")
				}
			},
			wantErr: true,
		},
		{
			name:       "target_dir_mkdir_error",
			ctx:        context.Background(),
			manifest:   baseManifest,
			stagingDir: validStaging,
			targetPath: filepath.Join(blockingFile, "tar7.tar"),
			wantErr:    true,
		},
		{
			name:       "write_tar_error",
			ctx:        context.Background(),
			manifest:   baseManifest,
			stagingDir: validStaging,
			targetPath: "/dev/null/impossible/tar8.tar",
			wantErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jsonMarshalIndent = origJSONMarshal
			sha256FileFn = origSHA256
			if tt.setupMock != nil {
				tt.setupMock(t)
			}

			engine := &Engine{}
			err := engine.AssembleContainer(tt.ctx, tt.manifest, tt.stagingDir, tt.targetPath)
			if (err != nil) != tt.wantErr {
				t.Fatalf("AssembleContainer error = %v, wantErr = %v", err, tt.wantErr)
			}
		})
	}
}

func TestCollectStagedFiles(t *testing.T) {
	root := t.TempDir()

	validDir := filepath.Join(root, "stage_valid")
	if err := os.MkdirAll(filepath.Join(validDir, "sub"), 0o750); err != nil {
		t.Fatalf("mkdir validDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(validDir, "manifest.json"), []byte("{}"), 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(validDir, "sub", "app.tar.zst"), []byte("payload"), 0o600); err != nil {
		t.Fatalf("write app.tar.zst: %v", err)
	}

	symlinkDir := filepath.Join(root, "stage_symlink")
	if err := os.MkdirAll(symlinkDir, 0o750); err != nil {
		t.Fatalf("mkdir symlinkDir: %v", err)
	}
	targetFile := filepath.Join(root, "symlink_target.txt")
	if err := os.WriteFile(targetFile, []byte("target"), 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	if err := os.Symlink(targetFile, filepath.Join(symlinkDir, "link.txt")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	origWalk := walkDir
	t.Cleanup(func() {
		walkDir = origWalk
	})

	tests := []struct {
		setupMock func(t *testing.T)
		name      string
		stagePath string
		wantCount int
		wantErr   bool
	}{
		{
			name:      "skips_manifest_json_and_includes_sub_files",
			stagePath: validDir,
			wantCount: 1,
			wantErr:   false,
		},
		{
			name:      "rejects_symlink_entry",
			stagePath: symlinkDir,
			wantErr:   true,
		},
		{
			name:      "walk_directory_initial_error",
			stagePath: filepath.Join(root, "missing_stage"),
			wantErr:   true,
		},
		{
			name:      "stat_entry_info_error",
			stagePath: validDir,
			setupMock: func(t *testing.T) {
				t.Helper()
				walkDir = func(_ string, fn fs.WalkDirFunc) error {
					return fn(filepath.Join(validDir, "bad.txt"), fakeDirEntry{
						name:    "bad.txt",
						infoErr: errors.New("simulated info error"),
					}, nil)
				}
			},
			wantErr: true,
		},
		{
			name:      "compute_relative_path_error",
			stagePath: validDir,
			setupMock: func(t *testing.T) {
				t.Helper()
				walkDir = func(_ string, fn fs.WalkDirFunc) error {
					return fn("relative/path", fakeDirEntry{name: "relative"}, nil)
				}
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			walkDir = origWalk
			if tt.setupMock != nil {
				tt.setupMock(t)
			}

			files, err := collectStagedFiles(tt.stagePath)
			if (err != nil) != tt.wantErr {
				t.Fatalf("collectStagedFiles error = %v, wantErr = %v", err, tt.wantErr)
			}
			if !tt.wantErr && len(files) != tt.wantCount {
				t.Fatalf("collectStagedFiles count = %d, want %d", len(files), tt.wantCount)
			}
		})
	}
}

func TestWriteUncompressedTarErrors(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	validData := filepath.Join(root, "valid.txt")
	if err := os.WriteFile(validData, []byte("data"), 0o600); err != nil {
		t.Fatalf("write valid data: %v", err)
	}

	readOnlyPerm := os.FileMode(0o500)
	writablePerm := os.FileMode(0o700)
	readOnlyTargetDir := filepath.Join(root, "ro_target")
	if err := os.MkdirAll(readOnlyTargetDir, writablePerm); err != nil {
		t.Fatalf("mkdir ro_target: %v", err)
	}
	if err := os.WriteFile(filepath.Join(readOnlyTargetDir, ".bro-deadbeef.part"), []byte("stale"), 0o600); err != nil {
		t.Fatalf("write stale part: %v", err)
	}
	if err := os.Chmod(readOnlyTargetDir, readOnlyPerm); err != nil {
		t.Fatalf("chmod 0500: %v", err)
	}
	t.Cleanup(func() {
		if cErr := os.Chmod(readOnlyTargetDir, writablePerm); cErr != nil {
			t.Errorf("cleanup chmod: %v", cErr)
		}
	})

	tests := []struct {
		name       string
		targetPath string
		files      []stagedFile
		wantErr    bool
	}{
		{
			name:       "open_file_failure",
			targetPath: "/dev/null/impossible/archive.tar",
			files:      nil,
			wantErr:    true,
		},
		{
			name:       "staged_file_write_error",
			targetPath: filepath.Join(root, "tar_fail1.tar"),
			files: []stagedFile{
				{absPath: filepath.Join(root, "nonexistent.txt"), relPath: "missing.txt"},
			},
			wantErr: true,
		},
		{
			name:       "stale_part_in_readonly_dir",
			targetPath: filepath.Join(readOnlyTargetDir, "tar_fail2.tar"),
			files: []stagedFile{
				{absPath: validData, relPath: "valid.txt", size: 4, mode: 0o600},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := writeUncompressedTar(tt.targetPath, []byte("manifest"), tt.files, time.Now())
			if (err != nil) != tt.wantErr {
				t.Fatalf("writeUncompressedTar error = %v, wantErr = %v", err, tt.wantErr)
			}
		})
	}
}

func TestWriteUncompressedTarPrunesStaleParts(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stalePart := filepath.Join(dir, ".bro-1111222233334444.part")
	if err := os.WriteFile(stalePart, []byte("old-part"), 0o600); err != nil {
		t.Fatalf("write stale part: %v", err)
	}
	keepDir := filepath.Join(dir, ".bro-keepdir.part")
	if err := os.Mkdir(keepDir, 0o700); err != nil {
		t.Fatalf("mkdir keepDir: %v", err)
	}

	target := filepath.Join(dir, "app-atomic_2026-11-16_12-00-00.tar")
	if err := writeUncompressedTar(target, []byte("manifest\n"), nil, time.Now()); err != nil {
		t.Fatalf("writeUncompressedTar error: %v", err)
	}

	info, statErr := os.Stat(target)
	if statErr != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 container, got mode=%v err=%v", info.Mode().Perm(), statErr)
	}
	if _, err := os.Stat(stalePart); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stale part pruned, got err=%v", err)
	}
	if _, err := os.Stat(keepDir); err != nil {
		t.Fatalf("expected directory preserved, got err=%v", err)
	}
}

func TestWriteUncompressedTarErrorPreservesExisting(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	target := filepath.Join(dir, "existing.tar")
	if err := os.WriteFile(target, []byte("healthy-tar"), 0o600); err != nil {
		t.Fatalf("write existing: %v", err)
	}

	err := writeUncompressedTar(target, []byte("manifest\n"), []stagedFile{
		{absPath: filepath.Join(dir, "missing.txt"), relPath: "missing.txt", size: 5, mode: 0o600},
	}, time.Now())
	if err == nil {
		t.Fatal("expected writeUncompressedTar error")
	}

	data, readErr := os.ReadFile(filepath.Clean(target))
	if readErr != nil || string(data) != "healthy-tar" {
		t.Fatalf("existing archive altered: %q err=%v", data, readErr)
	}
	entries, dirErr := os.ReadDir(dir)
	if dirErr != nil {
		t.Fatalf("ReadDir: %v", dirErr)
	}
	if len(entries) != 1 || entries[0].Name() != "existing.tar" {
		t.Fatalf("unexpected directory entries after failed write: %v", entries)
	}
}

func TestWriteUncompressedTarReplacesSymlink(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	victim := filepath.Join(t.TempDir(), "victim.txt")
	if err := os.WriteFile(victim, []byte("untouched"), 0o600); err != nil {
		t.Fatalf("write victim: %v", err)
	}
	target := filepath.Join(dir, "symlinked.tar")
	if err := os.Symlink(victim, target); err != nil {
		t.Fatalf("create symlink: %v", err)
	}

	if err := writeUncompressedTar(target, []byte("manifest\n"), nil, time.Now()); err != nil {
		t.Fatalf("writeUncompressedTar error: %v", err)
	}

	linfo, lerr := os.Lstat(target)
	if lerr != nil || !linfo.Mode().IsRegular() {
		t.Fatalf("expected regular file at target, got mode=%v err=%v", linfo.Mode(), lerr)
	}
	victimData, vErr := os.ReadFile(filepath.Clean(victim))
	if vErr != nil || string(victimData) != "untouched" {
		t.Fatalf("victim altered: %q err=%v", victimData, vErr)
	}
}

func TestWriteManifestEntryErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		writer   io.Writer
		name     string
		closeTar bool
		wantErr  bool
	}{
		{
			name:     "header_write_error_on_closed_tar",
			writer:   &bytes.Buffer{},
			closeTar: true,
			wantErr:  true,
		},
		{
			name: "body_write_error_on_failing_writer",
			writer: &failAfterBytesWriter{
				err:      errors.New("simulated body write failure"),
				maxBytes: 512,
			},
			closeTar: false,
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tw := tar.NewWriter(tt.writer)
			if tt.closeTar {
				if cErr := tw.Close(); cErr != nil {
					t.Fatalf("close tar: %v", cErr)
				}
			}

			err := writeManifestEntry(tw, []byte("manifest content"), time.Now())
			if (err != nil) != tt.wantErr {
				t.Fatalf("writeManifestEntry error = %v, wantErr = %v", err, tt.wantErr)
			}
		})
	}
}

func TestWriteStagedFileEntryErrors(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	validFile := filepath.Join(root, "source.txt")
	if err := os.WriteFile(validFile, []byte("payload content"), 0o600); err != nil {
		t.Fatalf("write source: %v", err)
	}

	tests := []struct {
		writer   io.Writer
		name     string
		item     stagedFile
		closeTar bool
		wantErr  bool
	}{
		{
			name: "header_write_error_on_closed_tar",
			item: stagedFile{
				absPath: validFile,
				relPath: "source.txt",
				size:    7,
				mode:    0o600,
			},
			writer:   &bytes.Buffer{},
			closeTar: true,
			wantErr:  true,
		},
		{
			name: "open_source_failure_on_nonexistent_file",
			item: stagedFile{
				absPath: filepath.Join(root, "missing_source.txt"),
				relPath: "missing_source.txt",
				size:    7,
				mode:    0o600,
			},
			writer:   &bytes.Buffer{},
			closeTar: false,
			wantErr:  true,
		},
		{
			name: "copy_error_on_failing_writer",
			item: stagedFile{
				absPath: validFile,
				relPath: "source.txt",
				size:    15,
				mode:    0o600,
			},
			writer: &failAfterBytesWriter{
				err:      errors.New("simulated copy write failure"),
				maxBytes: 512,
			},
			closeTar: false,
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tw := tar.NewWriter(tt.writer)
			if tt.closeTar {
				if cErr := tw.Close(); cErr != nil {
					t.Fatalf("close tar: %v", cErr)
				}
			}

			err := writeStagedFileEntry(tw, tt.item, time.Now())
			if (err != nil) != tt.wantErr {
				t.Fatalf("writeStagedFileEntry error = %v, wantErr = %v", err, tt.wantErr)
			}
		})
	}
}
