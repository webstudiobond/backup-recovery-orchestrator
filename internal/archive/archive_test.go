package archive

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/cmdexec"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

func TestNewEngine(t *testing.T) {
	t.Parallel()

	engine := NewEngine(nil)
	if engine.Runner == nil {
		t.Fatal("expected non-nil runner in NewEngine(nil)")
	}
	if _, ok := engine.Runner.(cmdexec.OSRunner); !ok {
		t.Fatalf("expected OSRunner, got %T", engine.Runner)
	}
	if engine.Now == nil || engine.Now().IsZero() {
		t.Fatal("expected valid Now function in NewEngine")
	}
}

func TestEnsureNonEmptyFile(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	emptyPath := filepath.Join(root, "empty.tar")
	if err := os.WriteFile(emptyPath, nil, 0o600); err != nil {
		t.Fatalf("write empty file: %v", err)
	}

	validPath := filepath.Join(root, "valid.tar")
	if err := os.WriteFile(validPath, []byte("content"), 0o600); err != nil {
		t.Fatalf("write valid file: %v", err)
	}

	missingPath := filepath.Join(root, "nonexistent.tar")

	tests := []struct {
		name    string
		path    string
		wantErr bool
	}{
		{
			name:    "valid_file",
			path:    validPath,
			wantErr: false,
		},
		{
			name:    "empty_file",
			path:    emptyPath,
			wantErr: true,
		},
		{
			name:    "missing_file",
			path:    missingPath,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := ensureNonEmptyFile(tt.path)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ensureNonEmptyFile(%q) error = %v, wantErr = %v", tt.path, err, tt.wantErr)
			}
		})
	}
}

func TestArchiveStackFiles(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	snapMount := filepath.Join(root, "mnt_snap")
	if err := os.MkdirAll(filepath.Join(snapMount, "site1"), 0o750); err != nil {
		t.Fatalf("mkdir snap source: %v", err)
	}

	runner := &fakeArchiveRunner{}
	engine := NewEngine(runner)

	filesOut := filepath.Join(root, "stage", StackFilesArchiveName("site1", "2026-11-16_12-00-00"))
	filesCfg := config.FilesConfig{
		ExcludesFile: "/etc/bro/rules/app-excludes.conf",
		Excludes:     []string{"*.tmp", "cache/*"},
	}
	res, err := engine.ArchiveStackFiles(ctx, snapMount, "site1", &filesCfg, 9, filesOut)
	if err != nil {
		t.Fatalf("ArchiveStackFiles error: %v", err)
	}
	outBytes, readErr := readFileInDir(t, filepath.Dir(filesOut), filepath.Base(filesOut))
	if readErr != nil {
		t.Fatalf("read filesOut: %v", readErr)
	}
	if res.UncompressedBytes <= 0 || res.UncompressedBytes != int64(len(outBytes)) {
		t.Fatalf("ArchiveStackFiles bytes = %d, want %d", res.UncompressedBytes, len(outBytes))
	}
	if len(res.Warnings) != 0 {
		t.Fatalf("expected no warnings, got %+v", res.Warnings)
	}

	tarCall, ok := findRecordedCall(runner.calls, "tar")
	if !ok || !slices.Contains(tarCall.args, "--") || !slices.Contains(tarCall.args, "--exclude=cache/*") {
		t.Fatalf("expected tar -- --exclude=cache/* call, got %+v", runner.calls)
	}
	assertTarReadsStackDirectory(t, runner, filepath.Join(snapMount, "site1"))
	if slices.Contains(tarCall.args, "--hard-dereference") {
		t.Fatalf("did not expect --hard-dereference flag in tar call, got %+v", tarCall.args)
	}
	if slices.Contains(tarCall.args, "--no-wildcards-match-slash") {
		t.Fatalf("did not expect --no-wildcards-match-slash by default, got %+v", tarCall.args)
	}
	zstdCall, zstdOK := findRecordedCall(runner.calls, cmdexec.BinZstd)
	if !zstdOK || !slices.Equal(zstdCall.args, []string{"-9", "-q"}) {
		t.Fatalf("expected zstd -9 -q call, got %+v", runner.calls)
	}
}

func TestArchiveStackFilesNoWildcardsMatchSlash(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	snapMount := filepath.Join(root, "mnt_snap")
	if err := os.MkdirAll(filepath.Join(snapMount, "site_slash"), 0o750); err != nil {
		t.Fatalf("mkdir snap source: %v", err)
	}
	runner := &fakeArchiveRunner{}
	engine := NewEngine(runner)
	filesOut := filepath.Join(root, "stage", StackFilesArchiveName("site_slash", "2026-11-16_12-00-00"))
	filesNoSlashCfg := config.FilesConfig{
		NoWildcardsMatchSlash: true,
		Excludes:              []string{"./tuwunel/data/*.sst"},
	}
	if _, err := engine.ArchiveStackFiles(ctx, snapMount, "site_slash", &filesNoSlashCfg, 9, filesOut); err != nil {
		t.Fatalf("ArchiveStackFiles with no-wildcards-match-slash error: %v", err)
	}
	tarCall, ok := findRecordedCall(runner.calls, "tar")
	if !ok || !slices.Contains(tarCall.args, "--no-wildcards-match-slash") {
		t.Fatalf("expected --no-wildcards-match-slash in tar call, got %+v", runner.calls)
	}
}

func TestArchiveStackFilesSanitizerWarnings(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	snapMount := filepath.Join(root, "mnt_snap")
	if err := os.MkdirAll(filepath.Join(snapMount, "site2"), 0o750); err != nil {
		t.Fatalf("mkdir snap source: %v", err)
	}
	filesOut := filepath.Join(root, "stage", StackFilesArchiveName("site2", "2026-11-16_12-00-00"))

	fifoRunner := &fakeArchiveRunner{
		tarPayload: makeCustomTarBytes(t, []customTarEntry{
			{header: &tar.Header{Name: "warn_keep.txt", Typeflag: tar.TypeReg, Mode: 0o640, Size: 2, ModTime: time.Unix(1700000000, 0)}, body: []byte("ok")},
			{header: &tar.Header{Name: "run.pipe", Typeflag: tar.TypeFifo, Mode: 0o600}},
			{header: &tar.Header{Name: "bad_link", Typeflag: tar.TypeSymlink, Linkname: "/var/empty/shadow"}},
		}),
	}
	warnEngine := NewEngine(fifoRunner)
	warnRes, warnErr := warnEngine.ArchiveStackFilesWithLimits(ctx, snapMount, "site2", &config.FilesConfig{}, 6, filesOut, 4096)
	if warnErr != nil {
		t.Fatalf("ArchiveStackFilesWithLimits error: %v", warnErr)
	}
	if len(warnRes.Warnings) != 2 {
		t.Fatalf("expected 2 sanitizer warnings, got %+v", warnRes.Warnings)
	}
	sanitizedRaw, readSanErr := readFileInDir(t, filepath.Dir(filesOut), filepath.Base(filesOut))
	if readSanErr != nil {
		t.Fatalf("read sanitized archive: %v", readSanErr)
	}
	sanStats, valErr := validateStackTarStream(ctx, tar.NewReader(bytes.NewReader(sanitizedRaw)))
	if valErr != nil || sanStats.Inodes != 1 {
		t.Fatalf("expected sanitized tar stream with 1 entry, stats=%+v err=%v", sanStats, valErr)
	}
}

func TestArchiveHostFiles(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	hostFile := filepath.Join(root, "cron-job")
	if err := os.WriteFile(hostFile, []byte("0 2 * * * root true\n"), 0o600); err != nil {
		t.Fatalf("write host file: %v", err)
	}

	runner := &fakeArchiveRunner{}
	engine := NewEngine(runner)

	hostOut := filepath.Join(root, "stage", StackHostFilesArchiveName("site1", "2026-11-16_12-00-00"))
	hostRecords, hostBytes, hostErr := engine.ArchiveHostFiles(ctx, []config.HostFileConfig{
		{Path: hostFile, Owner: "root:root", FileMode: "0400"},
		{Path: filepath.Join(root, "missing-optional"), Optional: true},
	}, 6, hostOut)
	if hostErr != nil {
		t.Fatalf("ArchiveHostFiles error: %v", hostErr)
	}
	wantHostBytes := int64(len(makeDefaultFakeTarBytes()))
	if hostBytes != wantHostBytes {
		t.Fatalf("ArchiveHostFiles bytes = %d, want %d", hostBytes, wantHostBytes)
	}
	if len(hostRecords) != 2 || !hostRecords[0].Present || hostRecords[1].Present {
		t.Fatalf("unexpected host records: %+v", hostRecords)
	}
	hostTarCall, hostTarOK := findRecordedCall(runner.calls, "tar")
	if !hostTarOK || !slices.Contains(hostTarCall.args, "--") {
		t.Fatalf("expected host tar call with -- delimiter, got %+v", runner.calls)
	}
}

func findRecordedCall(calls []recordedTarCall, name string) (recordedTarCall, bool) {
	for _, call := range calls {
		if call.name == name {
			return call, true
		}
	}
	return recordedTarCall{}, false
}

func TestArchiveStackFilesErrors(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	validSnapMount := filepath.Join(root, "valid_snap")
	validSnap := filepath.Join(validSnapMount, "site")
	if err := os.MkdirAll(validSnap, 0o750); err != nil {
		t.Fatalf("mkdir valid snap: %v", err)
	}

	fileAsSnap := filepath.Join(root, "file_snap")
	if err := os.WriteFile(fileAsSnap, []byte("not-a-dir"), 0o600); err != nil {
		t.Fatalf("write file snap: %v", err)
	}

	blockingFile := filepath.Join(root, "blocker")
	if err := os.WriteFile(blockingFile, []byte("data"), 0o600); err != nil {
		t.Fatalf("write blocking file: %v", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		runnerErr   error
		ctx         context.Context
		name        string
		snapMount   string
		stackRelDir string
		outDir      string
		excludes    []string
		skipWrite   bool
		writeEmpty  bool
		wantErr     bool
	}{
		{
			name:    "canceled_stack_context",
			ctx:     canceledCtx,
			outDir:  filepath.Join(root, "out1"),
			wantErr: true,
		},
		{
			name:      "missing_snap_dir",
			ctx:       context.Background(),
			snapMount: filepath.Join(root, "missing_snap"),
			outDir:    filepath.Join(root, "out2"),
			wantErr:   true,
		},
		{
			name:        "snap_source_is_file",
			ctx:         context.Background(),
			snapMount:   root,
			stackRelDir: "file_snap",
			outDir:      filepath.Join(root, "out3"),
			wantErr:     true,
		},
		{
			name:    "mkdir_outpath_failure",
			ctx:     context.Background(),
			outDir:  blockingFile,
			wantErr: true,
		},
		{
			name:     "empty_excludes_skipped",
			ctx:      context.Background(),
			outDir:   filepath.Join(root, "out4"),
			excludes: []string{"", "   ", "*.bak"},
			wantErr:  false,
		},
		{
			name:      "runner_failure",
			ctx:       context.Background(),
			outDir:    filepath.Join(root, "out5"),
			runnerErr: errors.New("simulated tar run error"),
			wantErr:   true,
		},
		{
			name:      "missing_output_file",
			ctx:       context.Background(),
			outDir:    filepath.Join(root, "out6"),
			skipWrite: true,
			wantErr:   true,
		},
		{
			name:       "empty_output_file",
			ctx:        context.Background(),
			outDir:     filepath.Join(root, "out7"),
			writeEmpty: true,
			wantErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runner := &fakeArchiveRunner{
				runErr:     tt.runnerErr,
				skipWrite:  tt.skipWrite,
				writeEmpty: tt.writeEmpty,
			}
			engine := NewEngine(runner)
			cfg := &config.FilesConfig{
				Excludes: tt.excludes,
			}

			snapMount := tt.snapMount
			if snapMount == "" {
				snapMount = validSnapMount
			}
			stackRelDir := tt.stackRelDir
			if stackRelDir == "" {
				stackRelDir = "site"
			}

			outPath := filepath.Join(tt.outDir, "archive.tar.zst")
			_, err := engine.ArchiveStackFiles(tt.ctx, snapMount, stackRelDir, cfg, 3, outPath)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ArchiveStackFiles error = %v, wantErr = %v", err, tt.wantErr)
			}
		})
	}
}

func TestArchiveStackFilesRefusesSymlinkedStackDirectory(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	snapMount := filepath.Join(root, "mnt_snap")
	liveDir := filepath.Join(root, "live_site")
	for _, dir := range []string{snapMount, liveDir} {
		if err := os.Mkdir(dir, 0o750); err != nil {
			t.Fatalf("mkdir %q: %v", dir, err)
		}
	}
	if err := os.Symlink(liveDir, filepath.Join(snapMount, "site1")); err != nil {
		t.Fatalf("symlink stack directory: %v", err)
	}
	runner := &fakeArchiveRunner{}
	engine := NewEngine(runner)
	outPath := filepath.Join(root, "stage", "site1_files.tar.zst")

	_, err := engine.ArchiveStackFiles(context.Background(), snapMount, "site1", &config.FilesConfig{}, 3, outPath)

	if err == nil || !strings.Contains(err.Error(), "open snapshot source directory") {
		t.Fatalf("expected the symlinked stack directory to be refused, got %v", err)
	}
	if _, ran := findRecordedCall(runner.calls, cmdexec.BinTar); ran {
		t.Fatal("expected tar not to run for a symlinked stack directory")
	}
}

func TestArchiveStackFilesStopsWhenStackDirectoryCannotBeOpened(t *testing.T) {
	origOpenStackDir := openStackDir
	t.Cleanup(func() { openStackDir = origOpenStackDir })
	openStackDir = mockFailingOpenStackDir

	root := t.TempDir()
	snapMount := filepath.Join(root, "mnt_snap")
	if err := os.MkdirAll(filepath.Join(snapMount, "site1"), 0o750); err != nil {
		t.Fatalf("mkdir snap source: %v", err)
	}
	runner := &fakeArchiveRunner{}
	engine := NewEngine(runner)
	outPath := filepath.Join(root, "stage", "site1_files.tar.zst")

	_, err := engine.ArchiveStackFiles(context.Background(), snapMount, "site1", &config.FilesConfig{}, 3, outPath)

	if err == nil || !strings.Contains(err.Error(), "simulated stack directory open failure") {
		t.Fatalf("expected the failed open to stop the backup, got %v", err)
	}
	if _, ran := findRecordedCall(runner.calls, cmdexec.BinTar); ran {
		t.Fatal("expected tar not to run when the stack directory cannot be opened")
	}
}

func TestArchiveStackFilesReportsStackDirectoryCloseFailure(t *testing.T) {
	origOpenStackDir := openStackDir
	t.Cleanup(func() { openStackDir = origOpenStackDir })
	openStackDir = mockClosedOpenStackDir

	root := t.TempDir()
	snapMount := filepath.Join(root, "mnt_snap")
	if err := os.MkdirAll(filepath.Join(snapMount, "site1"), 0o750); err != nil {
		t.Fatalf("mkdir snap source: %v", err)
	}
	runner := &fakeArchiveRunner{}
	engine := NewEngine(runner)
	outPath := filepath.Join(root, "stage", "site1_files.tar.zst")

	_, err := engine.ArchiveStackFiles(context.Background(), snapMount, "site1", &config.FilesConfig{}, 3, outPath)

	if err == nil || !strings.Contains(err.Error(), "close snapshot source directory") || !errors.Is(err, os.ErrClosed) {
		t.Fatalf("expected the failed close of the stack directory to be reported, got %v", err)
	}
	if _, ran := findRecordedCall(runner.calls, cmdexec.BinTar); ran {
		t.Fatal("expected tar not to run when the stack directory descriptor is unusable")
	}
}

func TestArchiveStackFilesClosesStackDirectoryDescriptor(t *testing.T) {
	origOpenRoot, origOpenStackDir := openRoot, openStackDir
	t.Cleanup(func() { openRoot, openStackDir = origOpenRoot, origOpenStackDir })
	openStackDir = recordingOpenStackDir

	cases := []struct {
		runner  *fakeArchiveRunner
		setup   func()
		name    string
		wantErr string
		wantTar bool
	}{
		{name: "archive created", runner: &fakeArchiveRunner{}, wantTar: true},
		{name: "tar exited with an error", runner: &fakeArchiveRunner{runErr: errors.New("tar exited with status 2")}, wantErr: "status 2", wantTar: true},
		{name: "sanitizer root differs", runner: &fakeArchiveRunner{}, setup: func() { openRoot = mockParentOpenRoot }, wantErr: "differs from the directory passed to tar"},
		{name: "archive unexpectedly empty", runner: &fakeArchiveRunner{writeEmpty: true}, wantErr: "unexpectedly empty", wantTar: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			openRoot = origOpenRoot
			if tc.setup != nil {
				tc.setup()
			}
			root := t.TempDir()
			snapMount := filepath.Join(root, "mnt_snap")
			if err := os.MkdirAll(filepath.Join(snapMount, "site1"), 0o750); err != nil {
				t.Fatalf("mkdir snap source: %v", err)
			}
			outPath := filepath.Join(root, "stage", "site1_files.tar.zst")
			engine := NewEngine(tc.runner)
			recordedStackDir = nil

			_, err := engine.ArchiveStackFiles(context.Background(), snapMount, "site1", &config.FilesConfig{}, 3, outPath)

			if tc.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
			if recordedStackDir == nil {
				t.Fatal("expected the stack directory to be opened")
			}
			if _, statErr := recordedStackDir.Stat(); !errors.Is(statErr, os.ErrClosed) {
				t.Fatalf("expected the stack directory descriptor to be closed, got %v", statErr)
			}
			_, ran := findRecordedCall(tc.runner.calls, cmdexec.BinTar)
			if ran != tc.wantTar {
				t.Fatalf("expected tar to run: %t, got %t", tc.wantTar, ran)
			}
			if ran && tc.runner.directoryInfo() == nil {
				t.Fatal("expected tar to receive the stack directory descriptor")
			}
		})
	}
}

func TestArchiveStackFilesRejectsUnsafeStackRelDir(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	snapMount := filepath.Join(root, "mnt_snap")
	if err := os.MkdirAll(filepath.Join(snapMount, "site"), 0o750); err != nil {
		t.Fatalf("mkdir snap source: %v", err)
	}

	cases := []struct {
		wantErrText string
		inputs      []string
	}{
		{
			wantErrText: "must not be empty",
			inputs:      []string{""},
		},
		{
			wantErrText: "must name a subdirectory",
			inputs:      []string{"."},
		},
		{
			wantErrText: "must be a relative path inside its base directory",
			inputs:      []string{"..", "../mnt_snap/site", "/home/site"},
		},
		{
			wantErrText: "must be a clean canonical path",
			inputs:      []string{"./site"},
		},
		{
			wantErrText: "contains control character",
			inputs:      []string{"site\n"},
		},
	}

	for _, tc := range cases {
		for _, stackRelDir := range tc.inputs {
			t.Run(fmt.Sprintf("unsafe_%q", stackRelDir), func(t *testing.T) {
				t.Parallel()

				runner := &fakeArchiveRunner{}
				engine := NewEngine(runner)
				outPath := filepath.Join(t.TempDir(), "archive.tar.zst")

				_, err := engine.ArchiveStackFiles(context.Background(), snapMount, stackRelDir, &config.FilesConfig{}, 3, outPath)
				if err == nil || !strings.Contains(err.Error(), tc.wantErrText) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErrText, err)
				}
				if _, ran := findRecordedCall(runner.calls, "tar"); ran {
					t.Fatalf("expected tar not to run for unsafe stack directory %q", stackRelDir)
				}
			})
		}
	}
}

func TestArchiveHostFilesErrors(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	validFile := filepath.Join(root, "existing.txt")
	if err := os.WriteFile(validFile, []byte("host-data"), 0o600); err != nil {
		t.Fatalf("write valid host file: %v", err)
	}

	blockingFile := filepath.Join(root, "dir_blocker")
	if err := os.WriteFile(blockingFile, []byte("data"), 0o600); err != nil {
		t.Fatalf("write blocking file: %v", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		runnerErr  error
		ctx        context.Context
		name       string
		outDir     string
		items      []config.HostFileConfig
		emptyItems bool
		writeEmpty bool
		wantErr    bool
	}{
		{
			name:    "canceled_host_context",
			ctx:     canceledCtx,
			outDir:  filepath.Join(root, "host_out1"),
			wantErr: true,
		},
		{
			name:       "empty_items_list",
			ctx:        context.Background(),
			emptyItems: true,
			outDir:     filepath.Join(root, "host_out2"),
			wantErr:    false,
		},
		{
			name:    "missing_required_file",
			ctx:     context.Background(),
			items:   []config.HostFileConfig{{Path: filepath.Join(root, "missing_req.txt"), Optional: false}},
			outDir:  filepath.Join(root, "host_out3"),
			wantErr: true,
		},
		{
			name:    "all_optional_files_missing",
			ctx:     context.Background(),
			items:   []config.HostFileConfig{{Path: filepath.Join(root, "missing_opt.txt"), Optional: true}},
			outDir:  filepath.Join(root, "host_out4"),
			wantErr: false,
		},
		{
			name:    "mkdir_outpath_failure",
			ctx:     context.Background(),
			outDir:  blockingFile,
			wantErr: true,
		},
		{
			name:      "runner_failure",
			ctx:       context.Background(),
			outDir:    filepath.Join(root, "host_out5"),
			runnerErr: errors.New("simulated tar run error"),
			wantErr:   true,
		},
		{
			name:       "empty_output_file",
			ctx:        context.Background(),
			outDir:     filepath.Join(root, "host_out6"),
			writeEmpty: true,
			wantErr:    true,
		},
		{
			name:    "unsafe_leading_dash_host_path",
			ctx:     context.Background(),
			items:   []config.HostFileConfig{{Path: "/-checkpoint-action=exec=sh"}},
			outDir:  filepath.Join(root, "host_out7"),
			wantErr: true,
		},
		{
			name:    "relative_host_path_rejected",
			ctx:     context.Background(),
			items:   []config.HostFileConfig{{Path: "etc/passwd"}},
			outDir:  filepath.Join(root, "host_out8"),
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runner := &fakeArchiveRunner{
				runErr:     tt.runnerErr,
				writeEmpty: tt.writeEmpty,
			}
			engine := NewEngine(runner)
			outPath := filepath.Join(tt.outDir, "host.tar.zst")

			items := tt.items
			if !tt.emptyItems && len(items) == 0 {
				items = []config.HostFileConfig{{Path: validFile}}
			}

			records, bytesCount, err := engine.ArchiveHostFiles(tt.ctx, items, 3, outPath)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ArchiveHostFiles error = %v, wantErr = %v", err, tt.wantErr)
			}
			if !tt.wantErr && tt.emptyItems && (records != nil || bytesCount != 0) {
				t.Fatalf("expected nil records and zero bytes for empty items, got %+v, %d", records, bytesCount)
			}
		})
	}
}

func TestStreamTarToZstdFileErrors(t *testing.T) {
	root := t.TempDir()
	outPath := filepath.Join(root, "stream.tar.zst")
	stackDir := openTestDirectory(t, root)

	origPipe := archivePipe
	origCreate := archiveCreateFile
	origClose := archiveCloseFile
	t.Cleanup(func() {
		archivePipe = origPipe
		archiveCreateFile = origCreate
		archiveCloseFile = origClose
	})

	cases := []struct {
		setup   func()
		zstdErr error
		name    string
	}{
		{
			name:    "zstd_error",
			zstdErr: errors.New("zstd failed"),
		},
		{
			name: "pipe_error",
			setup: func() {
				archivePipe = func() (*os.File, *os.File, error) {
					return nil, nil, errors.New("pipe failed")
				}
			},
		},
		{
			name: "create_file_error",
			setup: func() {
				archiveCreateFile = func(string) (*os.File, error) {
					return nil, errors.New("create failed")
				}
			},
		},
		{
			name: "close_output_error",
			setup: func() {
				archiveCloseFile = func(f *os.File) error {
					if err := f.Close(); err != nil {
						return err
					}
					if f.Name() == outPath {
						return errors.New("close output failed")
					}
					return nil
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			archivePipe = origPipe
			archiveCreateFile = origCreate
			archiveCloseFile = origClose
			if tc.setup != nil {
				tc.setup()
			}
			engine := NewEngine(&fakeArchiveRunner{zstdErr: tc.zstdErr})
			if _, err := engine.streamSanitizedStackTarToZstdFile(context.Background(), root, stackDir, []string{"-cpf", "-"}, 3, outPath, 1<<20); err == nil {
				t.Fatalf("expected streamSanitizedStackTarToZstdFile error for %s", tc.name)
			}
		})
	}

	selfTarget := filepath.Join(root, "self_src.yaml")
	if err := os.WriteFile(selfTarget, []byte("ok"), 0o600); err != nil {
		t.Fatalf("write selfTarget: %v", err)
	}
	selfEngine := NewEngine(&fakeArchiveRunner{})
	selfRes, selfErr := selfEngine.ArchiveSelfBackupFilesWithLimits(
		context.Background(),
		[]config.HostFileConfig{{Path: selfTarget}},
		3,
		filepath.Join(root, "self_out", "self.tar.zst"),
		1<<20,
	)
	if selfErr != nil {
		t.Fatalf("ArchiveSelfBackupFilesWithLimits failed: %v", selfErr)
	}
	if len(selfRes.Records) != 1 || !selfRes.Records[0].Present || selfRes.UncompressedBytes <= 0 {
		t.Fatalf("unexpected ArchiveSelfBackupFilesWithLimits result: %+v", selfRes)
	}

	if _, err := defaultArchiveCreateFile(t.TempDir()); err == nil {
		t.Fatal("expected error creating archive at directory path")
	}
	closedTmp, openErr := os.CreateTemp(t.TempDir(), "already-closed")
	if openErr != nil {
		t.Fatalf("create temp: %v", openErr)
	}
	if closeErr := closedTmp.Close(); closeErr != nil {
		t.Fatalf("close temp: %v", closeErr)
	}
	if err := defaultArchiveCloseFile(closedTmp); err == nil {
		t.Fatal("expected error closing already closed archive file")
	}
}
