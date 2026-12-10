package orchestrator

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/archive"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/dac"
)

func TestRestoreHostFilesAndErrors(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	pPath, gPath := writeFakeAccounts(t, root, "app-hf")
	orch := newTestOrchestrator(&fakeOrchRunner{}, pPath, gPath, nil)

	rctx := &restoreExecutionContext{
		stack: &config.StackConfig{
			User: config.UserConfig{Name: "app-hf", UID: 1010, GID: 1010},
		},
		manifest: &archive.Manifest{},
	}

	if err := orch.restoreHostFiles(ctx, rctx); err != nil {
		t.Fatalf("expected nil for empty hostFiles, got %v", err)
	}

	rctx.hostFiles = []string{"etc/logrotate.d/app"}
	if err := orch.restoreHostFiles(ctx, rctx); err == nil || !strings.Contains(err.Error(), "manifest missing host_files_archive") {
		t.Fatalf("expected missing host_files_archive error, got %v", err)
	}

	rctx.manifest.HostFilesArchive = "host_files.tar.zst"
	rctx.unpackDir = root
	tarBytes, tarErr := makeFakeOrchTarBytes()
	if tarErr != nil {
		t.Fatalf("makeFakeOrchTarBytes: %v", tarErr)
	}
	if err := orch.restoreHostFiles(ctx, rctx); err == nil || !strings.Contains(err.Error(), "staged host_files archive was not prepared") {
		t.Fatalf("expected unprepared host_files archive error, got %v", err)
	}
	rctx.hostFile = openTestHostArchive(t, root, rctx.manifest.HostFilesArchive, tarBytes)
	rctx.hostLimit = 1 << 20

	failRunner := &fakeOrchRunner{failMatch: "zstd -dc"}
	failOrch := newTestOrchestrator(failRunner, pPath, gPath, nil)
	if err := failOrch.restoreHostFiles(ctx, rctx); err == nil || !strings.Contains(err.Error(), "extract host_files") {
		t.Fatalf("expected extract host_files error, got %v", err)
	}

	realFile := filepath.Join(root, "host_file")
	if err := os.WriteFile(realFile, []byte("data"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	rctx.hostDAC = []config.HostFileConfig{
		{Path: realFile, Owner: "unknown-user", FileMode: "0600"},
	}
	dacErrOrch := newTestOrchestrator(&fakeOrchRunner{}, pPath, gPath, nil)
	dacErrOrch.DAC = &dac.Applier{
		LookupUser: func(_ string) (int, error) { return 0, os.ErrNotExist },
	}
	if err := dacErrOrch.restoreHostFiles(ctx, rctx); err == nil || !strings.Contains(err.Error(), "apply host_files DAC") {
		t.Fatalf("expected apply host_files DAC error, got %v", err)
	}

	rctx.hostDAC[0].Owner = ""
	okOrch := newTestOrchestrator(&fakeOrchRunner{}, pPath, gPath, nil)
	if err := okOrch.restoreHostFiles(ctx, rctx); err != nil {
		t.Fatalf("expected success, got %v", err)
	}
}

func openTestHostArchive(t *testing.T, dir, name string, payload []byte) *os.File {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), payload, 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	rootFS, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	t.Cleanup(func() {
		if cErr := rootFS.Close(); cErr != nil {
			t.Errorf("close rootFS: %v", cErr)
		}
	})
	f, openErr := rootFS.Open(name)
	if openErr != nil {
		t.Fatalf("open %s: %v", name, openErr)
	}
	t.Cleanup(func() {
		if cErr := f.Close(); cErr != nil {
			t.Errorf("close %s: %v", name, cErr)
		}
	})
	return f
}

func TestMoveStackContentsValidation(t *testing.T) {
	root := t.TempDir()
	stackDir := filepath.Join(root, "stack")
	srcSub := filepath.Join(stackDir, "src_data")
	if err := os.MkdirAll(srcSub, 0o700); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := moveStackContents(canceledCtx, stackDir, "src_data", "dst_data"); err == nil || !strings.Contains(err.Error(), "context canceled before moving contents") {
		t.Fatalf("expected canceled context error, got %v", err)
	}

	origAbs := filepathAbs
	filepathAbs = func(_ string) (string, error) { return "", errors.New("simulated abs error") }
	errAbs := moveStackContents(context.Background(), stackDir, "src_data", "dst_data")
	filepathAbs = origAbs
	if errAbs == nil || !strings.Contains(errAbs.Error(), "resolve stack_dir") {
		t.Fatalf("expected resolve stack_dir error, got %v", errAbs)
	}

	origOpenRoot := osOpenRoot
	osOpenRoot = func(_ string) (*os.Root, error) { return nil, errors.New("simulated open root error") }
	errOpenRoot := moveStackContents(context.Background(), stackDir, "src_data", "dst_data")
	osOpenRoot = origOpenRoot
	if errOpenRoot == nil || !strings.Contains(errOpenRoot.Error(), "open stack_dir") {
		t.Fatalf("expected open stack_dir error, got %v", errOpenRoot)
	}

	cases := []struct {
		fromRel string
		toRel   string
		wantErr string
		name    string
	}{
		{fromRel: "", toRel: "dst_v1", wantErr: "source path", name: "empty source"},
		{fromRel: "src_v1", toRel: "", wantErr: "destination path", name: "empty destination"},
		{fromRel: "src_v2", toRel: "src_v2", wantErr: "source and destination must differ", name: "same paths"},
		{fromRel: "src_v3", toRel: "src_v3/nested", wantErr: "cannot reside inside source", name: "nested destination"},
		{fromRel: "missing_dir", toRel: "dst_v2", wantErr: "stat source directory", name: "missing source"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := moveStackContents(context.Background(), stackDir, tc.fromRel, tc.toRel)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestMoveStackContentsExecution(t *testing.T) {
	root := t.TempDir()
	stackDir := filepath.Join(root, "stack_exec")
	srcSub := filepath.Join(stackDir, "src_exec")
	if err := os.MkdirAll(srcSub, 0o700); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}

	filePath := filepath.Join(stackDir, "file_as_dir")
	if err := os.WriteFile(filePath, []byte("data"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := moveStackContents(context.Background(), stackDir, "file_as_dir", "dst_exec"); err == nil || !strings.Contains(err.Error(), "must be a real directory") {
		t.Fatalf("expected file as source error, got %v", err)
	}

	if err := moveStackContents(context.Background(), stackDir, "src_exec", "file_as_dir"); err == nil {
		t.Fatal("expected file as destination error, got nil")
	}

	origRemove := rootRemove
	rootRemove = func(_ *os.Root, _ string) error { return errors.New("simulated rm error") }
	errRm := moveStackContents(context.Background(), stackDir, "src_exec", "dst_rm")
	rootRemove = origRemove
	if errRm == nil || !strings.Contains(errRm.Error(), "remove empty source directory") {
		t.Fatalf("expected remove empty source error, got %v", errRm)
	}

	failEntryDir := filepath.Join(stackDir, "src_fail_entry")
	if err := os.MkdirAll(failEntryDir, 0o700); err != nil {
		t.Fatalf("mkdir src_fail_entry: %v", err)
	}
	if err := os.WriteFile(filepath.Join(failEntryDir, "file.txt"), []byte("data"), 0o600); err != nil {
		t.Fatalf("write fail entry: %v", err)
	}

	origRename := rootRename
	rootRename = func(_, _, _ *os.Root, _, _, _ string) error { return errors.New("simulated rename error") }
	errEntry := moveStackContents(context.Background(), stackDir, "src_fail_entry", "dst_fail_entry")
	rootRename = origRename
	if errEntry == nil || !strings.Contains(errEntry.Error(), "simulated rename error") {
		t.Fatalf("expected moveDirectoryEntries error in moveStackContents, got %v", errEntry)
	}
}

func TestMoveStackContentsNestedSuccess(t *testing.T) {
	t.Parallel()

	stackDir := filepath.Join(t.TempDir(), "stack_nested")
	remDir := filepath.Join(stackDir, "nested", "src_ok")
	if err := os.MkdirAll(remDir, 0o700); err != nil {
		t.Fatalf("mkdir nested src_ok: %v", err)
	}
	if err := os.WriteFile(filepath.Join(remDir, "moved.txt"), []byte("data"), 0o600); err != nil {
		t.Fatalf("write moved.txt: %v", err)
	}
	if err := moveStackContents(context.Background(), stackDir, "nested/src_ok", "nested/dst_ok"); err != nil {
		t.Fatalf("expected moveStackContents success, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(stackDir, "nested", "dst_ok", "moved.txt")); statErr != nil {
		t.Fatalf("expected moved.txt at destination: %v", statErr)
	}
	if _, statErr := os.Stat(remDir); !os.IsNotExist(statErr) {
		t.Fatalf("expected nested src_ok removed, statErr=%v", statErr)
	}
}

func TestMoveDirectoryEntriesErrors(t *testing.T) {
	root := t.TempDir()
	srcDir := filepath.Join(root, "src_entries")
	dstDir := filepath.Join(root, "dst_entries")
	if err := os.MkdirAll(srcDir, 0o700); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}
	if err := os.MkdirAll(dstDir, 0o700); err != nil {
		t.Fatalf("mkdir dst: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "entry1.txt"), []byte("val1"), 0o600); err != nil {
		t.Fatalf("write entry1: %v", err)
	}

	stackRoot, openErr := os.OpenRoot(root)
	if openErr != nil {
		t.Fatalf("open root: %v", openErr)
	}
	defer closeOrchRoot(t, stackRoot)
	srcRoot, errSrc := stackRoot.OpenRoot("src_entries")
	if errSrc != nil {
		t.Fatalf("open srcRoot: %v", errSrc)
	}
	defer closeOrchRoot(t, srcRoot)
	dstRoot, errDst := stackRoot.OpenRoot("dst_entries")
	if errDst != nil {
		t.Fatalf("open dstRoot: %v", errDst)
	}
	defer closeOrchRoot(t, dstRoot)

	origReadDir := rootReadDir
	rootReadDir = func(_ *os.Root) ([]fs.DirEntry, error) { return nil, errors.New("simulated readdir error") }
	errRead := moveDirectoryEntries(context.Background(), stackRoot, srcRoot, dstRoot, "src_entries", "dst_entries")
	rootReadDir = origReadDir
	if errRead == nil || !strings.Contains(errRead.Error(), "read source directory") {
		t.Fatalf("expected read source directory error, got %v", errRead)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := moveDirectoryEntries(canceledCtx, stackRoot, srcRoot, dstRoot, "src_entries", "dst_entries"); err == nil || !strings.Contains(err.Error(), "context canceled during move_contents") {
		t.Fatalf("expected canceled context error, got %v", err)
	}
}

func TestMoveDirectoryEntriesConflictAndRenameErrors(t *testing.T) {
	root := t.TempDir()
	srcDir := filepath.Join(root, "src_entries")
	dstDir := filepath.Join(root, "dst_entries")
	if err := os.MkdirAll(srcDir, 0o700); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}
	if err := os.MkdirAll(dstDir, 0o700); err != nil {
		t.Fatalf("mkdir dst: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "entry1.txt"), []byte("val1"), 0o600); err != nil {
		t.Fatalf("write entry1: %v", err)
	}

	stackRoot, openErr := os.OpenRoot(root)
	if openErr != nil {
		t.Fatalf("open root: %v", openErr)
	}
	defer closeOrchRoot(t, stackRoot)
	srcRoot, errSrc := stackRoot.OpenRoot("src_entries")
	if errSrc != nil {
		t.Fatalf("open srcRoot: %v", errSrc)
	}
	defer closeOrchRoot(t, srcRoot)
	dstRoot, errDst := stackRoot.OpenRoot("dst_entries")
	if errDst != nil {
		t.Fatalf("open dstRoot: %v", errDst)
	}
	defer closeOrchRoot(t, dstRoot)

	if err := os.WriteFile(filepath.Join(dstDir, "entry1.txt"), []byte("dup"), 0o600); err != nil {
		t.Fatalf("write dup entry: %v", err)
	}
	if err := moveDirectoryEntries(context.Background(), stackRoot, srcRoot, dstRoot, "src_entries", "dst_entries"); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected already exists error, got %v", err)
	}
	if err := os.Remove(filepath.Join(dstDir, "entry1.txt")); err != nil {
		t.Fatalf("remove dup entry: %v", err)
	}

	origRename := rootRename
	rootRename = func(_, _, _ *os.Root, _, _, _ string) error { return errors.New("simulated rename error") }
	errRen := moveDirectoryEntries(context.Background(), stackRoot, srcRoot, dstRoot, "src_entries", "dst_entries")
	rootRename = origRename
	if errRen == nil || !strings.Contains(errRen.Error(), "move") {
		t.Fatalf("expected rename error, got %v", errRen)
	}

	origLstat := rootLstat
	rootLstat = mockFailingRootLstat
	errLstat := moveDirectoryEntries(context.Background(), stackRoot, srcRoot, dstRoot, "src_entries", "dst_entries")
	rootLstat = origLstat
	if errLstat == nil || !strings.Contains(errLstat.Error(), "stat destination entry") {
		t.Fatalf("expected stat destination entry error, got %v", errLstat)
	}
}

func TestMoveStackContentsRejectsSymlinksAndTOCTOU(t *testing.T) {
	baseDir := t.TempDir()
	stackDir := filepath.Join(baseDir, "stack")
	outsideDir := filepath.Join(baseDir, "outside")
	outsideFile := filepath.Join(outsideDir, "important.txt")
	realSrc := filepath.Join(stackDir, "real_src")
	internalTarget := filepath.Join(stackDir, "secrets")

	for _, dir := range []string{stackDir, outsideDir, realSrc, internalTarget} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %q: %v", dir, err)
		}
	}
	if err := os.WriteFile(outsideFile, []byte("keep"), 0o600); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	if err := os.WriteFile(filepath.Join(realSrc, "item.txt"), []byte("item"), 0o600); err != nil {
		t.Fatalf("write item: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(stackDir, "ext_link")); err != nil {
		t.Fatalf("symlink ext: %v", err)
	}
	if err := os.Symlink(internalTarget, filepath.Join(stackDir, "int_link")); err != nil {
		t.Fatalf("symlink int: %v", err)
	}

	cases := []struct {
		name    string
		fromRel string
		toRel   string
	}{
		{name: "source external symlink", fromRel: "ext_link", toRel: "dst_a"},
		{name: "source internal symlink", fromRel: "int_link", toRel: "dst_b"},
		{name: "destination external symlink", fromRel: "real_src", toRel: "ext_link/sub"},
		{name: "destination internal symlink", fromRel: "real_src", toRel: "int_link/sub"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := moveStackContents(context.Background(), stackDir, tc.fromRel, tc.toRel)
			if err == nil || !strings.Contains(err.Error(), "must be a real directory") {
				t.Fatalf("expected symlink rejection error, got %v", err)
			}
		})
	}

	if _, err := os.Stat(outsideFile); err != nil {
		t.Fatalf("expected outside file untouched: %v", err)
	}

	origSameFile := rootSameFile
	rootSameFile = func(_, _ os.FileInfo) bool { return false }
	errTOCTOU := moveStackContents(context.Background(), stackDir, "real_src", "dst_toctou")
	rootSameFile = origSameFile
	if errTOCTOU == nil || !strings.Contains(errTOCTOU.Error(), "concurrent path replacement") {
		t.Fatalf("expected concurrent replacement error, got %v", errTOCTOU)
	}
}

func TestResolveSafeStackSubdir(t *testing.T) {
	root := t.TempDir()

	origRel := filepathRel
	filepathRel = func(_, _ string) (string, error) { return "", errors.New("simulated rel error") }
	_, errRel := resolveSafeStackSubdir(root, "valid/sub")
	filepathRel = origRel
	if errRel == nil || !strings.Contains(errRel.Error(), "escapes") {
		t.Fatalf("expected escapes error on rel failure, got %v", errRel)
	}

	cases := []struct {
		rawRel  string
		wantErr string
		name    string
	}{
		{rawRel: " \t ", wantErr: "must be non-empty and relative", name: "whitespace"},
		{rawRel: "/abs/path", wantErr: "must be non-empty and relative", name: "absolute path"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := resolveSafeStackSubdir(root, tc.rawRel)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}

	for _, raw := range []string{".", "..", "../sibling"} {
		if _, err := resolveSafeStackSubdir(root, raw); err == nil || !strings.Contains(err.Error(), "escapes stack_dir") {
			t.Fatalf("expected escapes error for %q, got %v", raw, err)
		}
	}

	got, err := resolveSafeStackSubdir(root, "valid/sub")
	if err != nil || got != "valid/sub" {
		t.Fatalf("expected valid subdir relative path, got %q, err=%v", got, err)
	}
}

func TestRestoreDatabaseStep(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	pPath, gPath := writeFakeAccounts(t, root, "app-db")
	okOrch := newTestOrchestrator(&fakeOrchRunner{}, pPath, gPath, nil)
	failOrch := newTestOrchestrator(&fakeOrchRunner{failMatch: "docker"}, pPath, gPath, nil)

	dumpFile := filepath.Join(root, "db_main.sql.zst")
	if err := os.WriteFile(dumpFile, []byte("DUMP"), 0o600); err != nil {
		t.Fatalf("write dump: %v", err)
	}

	cases := []struct {
		orch         *Orchestrator
		name         string
		stepDBID     string
		manDriver    string
		manPath      string
		digestKey    string
		wantErr      string
		hasStackDB   bool
		explicitDBID bool
		omitManifest bool
	}{
		{
			orch:    okOrch,
			name:    "no configured databases",
			wantErr: "no databases configured for stack",
		},
		{
			orch:       okOrch,
			name:       "unknown step database_id",
			hasStackDB: true,
			stepDBID:   "nonexistent",
			wantErr:    "not found in stack configuration",
		},
		{
			orch:         okOrch,
			name:         "missing manifest db",
			hasStackDB:   true,
			explicitDBID: true,
			omitManifest: true,
			wantErr:      "not found in manifest",
		},
		{
			orch:         okOrch,
			name:         "mismatched driver",
			hasStackDB:   true,
			explicitDBID: true,
			manDriver:    "postgres",
			wantErr:      "driver mismatch",
		},
		{
			orch:         okOrch,
			name:         "empty manifest driver rejected",
			hasStackDB:   true,
			explicitDBID: true,
			manDriver:    "empty",
			wantErr:      "configured=",
		},
		{
			orch:         okOrch,
			name:         "unsafe artifact path",
			hasStackDB:   true,
			explicitDBID: true,
			manPath:      "../escape.sql.zst",
			wantErr:      "unsafe artifact path",
		},
		{
			orch:         okOrch,
			name:         "manifest file path rejected",
			hasStackDB:   true,
			explicitDBID: true,
			manPath:      "manifest.json",
			wantErr:      "cannot reference manifest file",
		},
		{
			orch:         okOrch,
			name:         "empty artifacts rejected",
			hasStackDB:   true,
			explicitDBID: true,
			digestKey:    "none",
			wantErr:      "missing from verified manifest digests",
		},
		{
			orch:         okOrch,
			name:         "digest missing artifact",
			hasStackDB:   true,
			explicitDBID: true,
			digestKey:    "other.sql.zst",
			wantErr:      "missing from verified manifest digests",
		},
		{
			orch:       failOrch,
			name:       "import error on empty step db_id",
			hasStackDB: true,
			wantErr:    "import database",
		},
		{
			orch:       okOrch,
			name:       "import success on empty step db_id",
			hasStackDB: true,
		},
		{
			orch:         okOrch,
			name:         "import success on explicit step db_id",
			hasStackDB:   true,
			explicitDBID: true,
		},
	}

	composeFile := filepath.Join(root, "docker-compose.yaml")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				stackDBs []config.DatabaseConfig
				manDBs   []archive.ManifestDB
				stepID   = tc.stepDBID
			)
			if tc.hasStackDB {
				stackDBs = []config.DatabaseConfig{{
					ID:      "db_main",
					Driver:  "mariadb",
					Service: "pg",
					Secrets: newTestSecrets(),
				}}
				if tc.explicitDBID {
					stepID = stackDBs[0].ID
				}
				if !tc.omitManifest {
					driver := defaultTestString(tc.manDriver, "mariadb")
					if tc.manDriver == "empty" {
						driver = ""
					}
					manDBs = []archive.ManifestDB{{
						ID:           stackDBs[0].ID,
						Driver:       driver,
						ArtifactPath: defaultTestString(tc.manPath, "db_main.sql.zst"),
					}}
				}
			}
			rctx := &restoreExecutionContext{
				stack: &config.StackConfig{
					ComposeFile: composeFile,
					Databases:   stackDBs,
				},
				manifest: &archive.Manifest{
					Databases: manDBs,
					Artifacts: buildTestDBArtifacts(tc.digestKey),
				},
				unpackDir: root,
			}
			assertContainsErr(t, tc.orch.restoreDatabaseStep(ctx, rctx, stepID), tc.wantErr)
		})
	}

	missingUnpackRctx := &restoreExecutionContext{
		stack:     &config.StackConfig{ComposeFile: composeFile, Databases: []config.DatabaseConfig{{ID: "db_open", Driver: "wp-cli", Service: "pg"}}},
		manifest:  &archive.Manifest{Databases: []archive.ManifestDB{{ID: "db_open", Driver: "wp-cli", ArtifactPath: "missing.sql.zst"}}, Artifacts: map[string]string{"missing.sql.zst": "hash_open"}},
		unpackDir: filepath.Join(root, "absent-unpack"),
	}
	assertContainsErr(t, okOrch.restoreDatabaseStep(ctx, missingUnpackRctx, "db_open"), "open restore unpack directory")

	missingDumpRctx := &restoreExecutionContext{
		stack:     missingUnpackRctx.stack,
		manifest:  missingUnpackRctx.manifest,
		unpackDir: root,
	}
	assertContainsErr(t, okOrch.restoreDatabaseStep(ctx, missingDumpRctx, "db_open"), "open staged database dump")
}

func defaultTestString(val, fallback string) string {
	if val == "" {
		return fallback
	}
	return val
}

func buildTestDBArtifacts(digestKey string) map[string]string {
	switch digestKey {
	case "none":
		return nil
	case "":
		return map[string]string{"db_main.sql.zst": "abcd"}
	default:
		return map[string]string{digestKey: "abcd"}
	}
}

func assertContainsErr(t *testing.T, err error, wantErr string) {
	t.Helper()
	if wantErr != "" && (err == nil || !strings.Contains(err.Error(), wantErr)) {
		t.Fatalf("expected error containing %q, got %v", wantErr, err)
	}
	if wantErr == "" && err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestFindManifestDB(t *testing.T) {
	t.Parallel()

	dbs := []archive.ManifestDB{
		{ID: "primary", Driver: "mariadb"},
		{ID: "secondary", Driver: "redis"},
	}
	for _, tc := range []struct {
		id     string
		driver string
		wantOK bool
	}{
		{id: "secondary", driver: "redis", wantOK: true},
		{id: "missing_db", wantOK: false},
	} {
		got, ok := findManifestDB(dbs, tc.id)
		if ok != tc.wantOK || (tc.wantOK && got.Driver != tc.driver) {
			t.Fatalf("findManifestDB(%q) = (%+v, %v), want ok=%v driver=%q", tc.id, got, ok, tc.wantOK, tc.driver)
		}
	}
}

func TestResolveHostFileRestorePlan(t *testing.T) {
	t.Parallel()

	appConf := config.HostFileConfig{Path: "/etc/conf.d/custom-app.conf", Owner: "root:stack", FileMode: "0640"}
	optConf := config.HostFileConfig{Path: "/etc/opt/optional.conf", Optional: true}
	reqConf := config.HostFileConfig{Path: "/etc/conf.d/required.conf", Optional: false}
	manApp := archive.ManifestHostFile{Path: appConf.Path, TarPath: "etc/conf.d/custom-app.conf", Present: true}
	manRogue := archive.ManifestHostFile{Path: "/etc/cron.d/unmanaged", TarPath: "etc/cron.d/unmanaged", Present: true}
	manOptMissing := archive.ManifestHostFile{Path: optConf.Path, TarPath: "etc/opt/optional.conf", Present: false}
	manBadTar := archive.ManifestHostFile{Path: appConf.Path, TarPath: "etc/other.conf", Present: true}

	cases := []struct {
		name       string
		mode       string
		wantErr    string
		wantRels   []string
		configured []config.HostFileConfig
		items      []archive.ManifestHostFile
	}{
		{
			name:       "empty mode",
			configured: []config.HostFileConfig{appConf, optConf},
			items:      []archive.ManifestHostFile{manApp, manRogue, manOptMissing},
		},
		{
			name:       "all mode filters rogue and absent optional",
			mode:       RestoreModeAll,
			configured: []config.HostFileConfig{appConf, optConf},
			items:      []archive.ManifestHostFile{manApp, manRogue, manOptMissing},
			wantRels:   []string{"etc/conf.d/custom-app.conf"},
		},
		{
			name:       "required missing error",
			mode:       RestoreModeAll,
			configured: []config.HostFileConfig{reqConf},
			items:      []archive.ManifestHostFile{manApp},
			wantErr:    "is not present in archive",
		},
		{
			name:       "tar path mismatch error",
			mode:       RestoreModeAll,
			configured: []config.HostFileConfig{appConf},
			items:      []archive.ManifestHostFile{manBadTar},
			wantErr:    "does not match expected",
		},
		{
			name:    "unsupported mode",
			mode:    "unsupported_mode",
			wantErr: "unsupported host-files mode",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rels, dacItems, err := resolveHostFileRestorePlan(tc.configured, tc.items, tc.mode)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(rels) != len(tc.wantRels) || len(dacItems) != len(tc.wantRels) {
				t.Fatalf("expected %d items, got rels=%+v dac=%+v", len(tc.wantRels), rels, dacItems)
			}
			for i := range tc.wantRels {
				if rels[i] != tc.wantRels[i] {
					t.Fatalf("rels[%d] = %q, want %q", i, rels[i], tc.wantRels[i])
				}
			}
		})
	}
}

func TestMoveStackContentsCloseAndStatErrors(t *testing.T) {
	root := t.TempDir()
	stackDir := filepath.Join(root, "stack_errs")
	if err := os.MkdirAll(filepath.Join(stackDir, "src_exec"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	origClose := rootClose
	rootClose = mockFailingRootClose
	errClose := moveStackContents(context.Background(), stackDir, "src_exec", "dst_close")
	rootClose = origClose
	if errClose == nil || !strings.Contains(errClose.Error(), "close stack_dir") {
		t.Fatalf("expected close stack_dir error, got %v", errClose)
	}

	origStat := rootStat
	statCalls := 0
	rootStat = func(r *os.Root, name string) (fs.FileInfo, error) {
		statCalls++
		if statCalls == 1 {
			return origStat(r, name)
		}
		return nil, errors.New("simulated stat source error")
	}
	errStat := moveStackContents(context.Background(), stackDir, "src_exec", "dst_stat")
	rootStat = origStat
	if errStat == nil || !strings.Contains(errStat.Error(), "stat source directory") {
		t.Fatalf("expected stat source directory error, got %v", errStat)
	}
}

func TestRestoreSingleStackDBCloseError(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	stackName := "app-db-close"
	bundle := buildTestBundle(t, root, stackName)
	dbCfg := bundle.Stacks[0].Databases[0]
	if err := os.WriteFile(filepath.Join(root, "db_close.sql.zst"), []byte("DUMP"), 0o600); err != nil {
		t.Fatalf("write dump: %v", err)
	}
	pPath, gPath := writeFakeAccounts(t, root, stackName)
	orch := newTestOrchestrator(&fakeOrchRunner{}, pPath, gPath, nil)

	origFileClose := fileClose
	fileClose = func(f *os.File) error {
		if closeErr := f.Close(); closeErr != nil {
			return closeErr
		}
		return errors.New("forced staged dump close error")
	}
	t.Cleanup(func() {
		fileClose = origFileClose
	})

	rctx := &restoreExecutionContext{
		stack: &bundle.Stacks[0],
		manifest: &archive.Manifest{
			Databases: []archive.ManifestDB{{ID: dbCfg.ID, Driver: dbCfg.Driver, ArtifactPath: "db_close.sql.zst"}},
			Artifacts: map[string]string{"db_close.sql.zst": "hash_close"},
		},
		unpackDir: root,
	}
	if err := orch.restoreDatabaseStep(ctx, rctx, dbCfg.ID); err == nil || !strings.Contains(err.Error(), "close staged database dump") {
		t.Fatalf("expected close staged database dump error, got %v", err)
	}
}
