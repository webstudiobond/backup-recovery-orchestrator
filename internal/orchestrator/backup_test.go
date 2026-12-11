package orchestrator

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/archive"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/cmdexec"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

func TestBackupPipelineDryRunAndEndToEnd(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	stackName := "app-alpha"
	bundle := buildTestBundle(t, root, stackName)
	pPath, gPath := writeFakeAccounts(t, root, stackName)

	localDir := filepath.Join(bundle.Global.BackupRoot, stackName)
	if err := os.MkdirAll(localDir, 0o700); err != nil {
		t.Fatalf("mkdir local backup dir: %v", err)
	}
	olderLocal := filepath.Join(localDir, stackName+"_2026-11-15_15-00-00.tar")
	if err := os.WriteFile(olderLocal, []byte("yesterday"), 0o600); err != nil {
		t.Fatalf("write older archive: %v", err)
	}

	runner := &fakeOrchRunner{
		snapMount: bundle.Global.LVM.MountPoint,
		stackName: stackName,
		psOutput:  []byte(`{"Service":"pg","State":"running","Health":"healthy"}`),
	}
	orch := newTestOrchestrator(runner, pPath, gPath, nil)

	var dryBuf bytes.Buffer
	if err := orch.Backup(ctx, mustValidateBundle(t, &bundle), &BackupOptions{DryRun: true, Out: &dryBuf}); err != nil {
		t.Fatalf("dry-run backup failed: %v", err)
	}
	if !strings.Contains(dryBuf.String(), "cloud-primary(fuse:keep=5)") {
		t.Fatalf("expected dry-run destination summary, got %q", dryBuf.String())
	}

	var runBuf bytes.Buffer
	if err := orch.Backup(ctx, mustValidateBundle(t, &bundle), &BackupOptions{Out: &runBuf}); err != nil {
		t.Fatalf("Backup failed: %v", err)
	}

	remoteArchive := filepath.Join(bundle.Global.Destinations[0].BackupDir, stackName, stackName+"_2026-11-16_15-00-00.tar")
	if _, statErr := os.Stat(remoteArchive); statErr != nil {
		t.Fatalf("expected remote archive at %q: %v", remoteArchive, statErr)
	}

	localArchive := filepath.Join(localDir, stackName+"_2026-11-16_15-00-00.tar")
	if _, statErr := os.Stat(localArchive); statErr != nil {
		t.Fatalf("expected newest local archive retained (local_count=1): %v", statErr)
	}
	if _, statErr := os.Stat(olderLocal); !os.IsNotExist(statErr) {
		t.Fatalf("expected older local archive pruned beyond local_count=1")
	}

	assertBashContainerLayout(ctx, t, localArchive, stackName)

	var restoreDryBuf bytes.Buffer
	if err := orch.Restore(ctx, mustValidateBundle(t, &bundle), &RestoreOptions{
		ArchivePath:      remoteArchive,
		ReverseProxyMode: RestoreModeAll,
		HostFilesMode:    RestoreModeAll,
		DryRun:           true,
		Out:              &restoreDryBuf,
	}); err != nil {
		t.Fatalf("Restore dry-run failed: %v", err)
	}
	if !strings.Contains(restoreDryBuf.String(), "alpha.example.com.conf") {
		t.Fatalf("expected reverse_proxy domain in restore dry-run output, got %q", restoreDryBuf.String())
	}
	if !strings.Contains(restoreDryBuf.String(), "turn.example.com.inc") {
		t.Fatalf("expected reverse_proxy stream in restore dry-run output, got %q", restoreDryBuf.String())
	}

	var restoreBuf bytes.Buffer
	if err := orch.Restore(ctx, mustValidateBundle(t, &bundle), &RestoreOptions{
		ArchivePath:      remoteArchive,
		ReverseProxyMode: RestoreModeAll,
		Out:              &restoreBuf,
	}); err != nil {
		t.Fatalf("Restore failed: %v", err)
	}
}

func TestBackupSkipsFailingDestinationAndContinues(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	stackName := "app-gamma"
	bundle := buildTestBundle(t, root, stackName)
	pPath, gPath := writeFakeAccounts(t, root, stackName)

	brokenMount := filepath.Join(root, "mnt", "broken")
	healthyDir := filepath.Join(root, "usb-backups")
	if err := os.MkdirAll(brokenMount, 0o750); err != nil {
		t.Fatalf("mkdir broken mount: %v", err)
	}

	bundle.Global.Destinations = []config.DestinationConfig{
		{
			Name:           "broken-cloud",
			Type:           "fuse",
			MountPoint:     brokenMount,
			BackupDir:      filepath.Join(brokenMount, "backups"),
			WaitTimeoutSec: 1,
		},
		{
			Name:      "usb-drive",
			Type:      "dir",
			BackupDir: healthyDir,
		},
	}

	runner := &fakeOrchRunner{
		snapMount: bundle.Global.LVM.MountPoint,
		stackName: stackName,
	}
	orch := newTestOrchestrator(runner, pPath, gPath, func(_ string) (int64, error) {
		return 0xef53, nil
	})
	orch.Storage.Verifier.PollInterval = time.Millisecond

	bundle.Global.Destinations[0].Type = "mount"
	runner.failMatch = "mountpoint -q " + brokenMount

	var outBuf bytes.Buffer
	err := orch.Backup(ctx, mustValidateBundle(t, &bundle), &BackupOptions{Out: &outBuf})
	if err == nil || !strings.Contains(err.Error(), "broken-cloud") {
		t.Fatalf("expected error mentioning broken-cloud, got %v", err)
	}

	usbArchive := filepath.Join(healthyDir, stackName, stackName+"_2026-11-16_15-00-00.tar")
	if _, statErr := os.Stat(usbArchive); statErr != nil {
		t.Fatalf("expected backup to continue to healthy usb-drive destination: %v", statErr)
	}
}

func TestBackupTimezoneModes(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	eet := time.FixedZone("EET", 2*3600)
	fixedNow := time.Date(2026, 11, 16, 17, 0, 0, 0, eet)

	cases := []struct {
		name          string
		timezone      string
		wantStamp     string
		wantCreatedAt string
	}{
		{
			name:          "utc",
			timezone:      config.TimezoneUTC,
			wantStamp:     "2026-11-16_15-00-00_UTC",
			wantCreatedAt: "2026-11-16T15:00:00Z",
		},
		{
			name:          "local",
			timezone:      config.TimezoneLocal,
			wantStamp:     "2026-11-16_17-00-00",
			wantCreatedAt: "2026-11-16T17:00:00+02:00",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			stackName := "app-tz-" + tc.name
			bundle := buildTestBundle(t, root, stackName)
			bundle.Global.Timezone = tc.timezone
			pPath, gPath := writeFakeAccounts(t, root, stackName)

			runner := &fakeOrchRunner{
				snapMount: bundle.Global.LVM.MountPoint,
				stackName: stackName,
			}
			orch := newTestOrchestrator(runner, pPath, gPath, nil)
			orch.Now = func() time.Time { return fixedNow }

			if err := orch.Backup(ctx, mustValidateBundle(t, &bundle), &BackupOptions{Out: io.Discard}); err != nil {
				t.Fatalf("Backup failed: %v", err)
			}

			archivePath := filepath.Join(bundle.Global.BackupRoot, stackName, stackName+"_"+tc.wantStamp+".tar")
			verified, err := archive.VerifyContainer(ctx, archivePath)
			if err != nil {
				t.Fatalf("VerifyContainer(%q) failed: %v", archivePath, err)
			}

			wantFiles := stackName + "_files_" + tc.wantStamp + ".tar.zst"
			if verified.FilesArchive != wantFiles {
				t.Fatalf("expected files_archive %q, got %q", wantFiles, verified.FilesArchive)
			}
			wantHost := stackName + "_host_files_" + tc.wantStamp + ".tar.zst"
			if verified.HostFilesArchive != wantHost {
				t.Fatalf("expected host_files_archive %q, got %q", wantHost, verified.HostFilesArchive)
			}
			wantDB := stackName + "_db_" + tc.wantStamp + ".sql.zst"
			if len(verified.Databases) != 1 || verified.Databases[0].ArtifactPath != wantDB {
				t.Fatalf("expected single db artifact %q, got %+v", wantDB, verified.Databases)
			}
			if verified.CreatedAt != tc.wantCreatedAt {
				t.Fatalf("expected created_at %q, got %q", tc.wantCreatedAt, verified.CreatedAt)
			}
		})
	}
}

func TestBackupOptionsAndValidation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	stackName := "app-opt"
	bundle := buildTestBundle(t, root, stackName)
	pPath, gPath := writeFakeAccounts(t, root, stackName)
	runner := &fakeOrchRunner{
		snapMount: bundle.Global.LVM.MountPoint,
		stackName: stackName,
	}
	orch := newTestOrchestrator(runner, pPath, gPath, nil)

	validated := mustValidateBundle(t, &bundle)
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := orch.Backup(canceledCtx, validated, nil); err == nil || !strings.Contains(err.Error(), "context canceled before backup") {
		t.Fatalf("expected context canceled error, got %v", err)
	}

	if err := orch.Backup(ctx, nil, nil); err == nil {
		t.Fatal("expected error on nil bundle")
	}

	if err := orch.Backup(ctx, validated, &BackupOptions{Stacks: []string{"unknown-stack"}, Out: io.Discard}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected unknown stack error, got %v", err)
	}

	badRootFile := filepath.Join(root, "backup_root_is_file")
	if err := os.WriteFile(badRootFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("write bad root file: %v", err)
	}
	badRootBundle := bundle
	badRootBundle.Global.BackupRoot = badRootFile
	if err := orch.Backup(ctx, mustValidateBundle(t, &badRootBundle), nil); err == nil || !strings.Contains(err.Error(), "prepare backup work directory") {
		t.Fatalf("expected prepare backup work directory error on nil opts, got %v", err)
	}

	if err := orch.Backup(ctx, validated, &BackupOptions{DryRun: true, Stacks: []string{stackName}, Out: io.Discard}); err != nil {
		t.Fatalf("dry-run with explicit stack failed: %v", err)
	}

	origSystemd := orch.systemdDir
	orch.systemdDir = filepath.Join(root, "file_not_dir")
	if err := os.WriteFile(orch.systemdDir, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := orch.Backup(ctx, validated, &BackupOptions{DryRun: true, Out: io.Discard}); err == nil {
		t.Fatal("expected error in dry run self backup")
	}
	orch.systemdDir = origSystemd

	callCount := 0
	breakCtx, breakCancel := context.WithCancel(ctx)
	orch.LVM.AvailBytesFn = func(_ string) (uint64, error) {
		callCount++
		breakCancel()
		return 0, errors.New("check space error")
	}
	if err := orch.Backup(breakCtx, validated, &BackupOptions{Out: io.Discard}); err == nil {
		t.Fatal("expected error with canceled context")
	}
	if callCount != 1 {
		t.Fatalf("expected loop to break on canceled context, calls=%d", callCount)
	}
}

func TestBackupSingleStackErrors(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	stackName := "app-err"
	bundle := buildTestBundle(t, root, stackName)
	pPath, gPath := writeFakeAccounts(t, root, stackName)

	runner := &fakeOrchRunner{
		snapMount: bundle.Global.LVM.MountPoint,
		stackName: stackName,
	}
	orch := newTestOrchestrator(runner, pPath, gPath, nil)

	reverseProxyStack := bundle.ReverseProxyStack()

	orch.LVM.AvailBytesFn = func(_ string) (uint64, error) {
		return 0, errors.New("disk check fail")
	}
	if err := orch.backupSingleStack(ctx, io.Discard, &bundle.Global, reverseProxyStack, &bundle.Stacks[0], true); err == nil || !strings.Contains(err.Error(), "check free space") {
		t.Fatalf("expected check free space error, got %v", err)
	}
	orch.LVM.AvailBytesFn = func(_ string) (uint64, error) { return 100 << 30, nil }

	origNow := orch.Now
	orch.Now = nil
	if err := orch.backupSingleStack(ctx, io.Discard, &bundle.Global, reverseProxyStack, &bundle.Stacks[0], true); err != nil {
		t.Fatalf("backupSingleStack with nil Now failed: %v", err)
	}
	orch.Now = origNow

	origBackupRoot := bundle.Global.BackupRoot
	fileAsDir := filepath.Join(root, "file_as_dir")
	if err := os.WriteFile(fileAsDir, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	bundle.Global.BackupRoot = fileAsDir
	if err := orch.backupSingleStack(ctx, io.Discard, &bundle.Global, reverseProxyStack, &bundle.Stacks[0], true); err == nil || !strings.Contains(err.Error(), "create local backup directory") {
		t.Fatalf("expected create local backup directory error, got %v", err)
	}
	bundle.Global.BackupRoot = origBackupRoot

	bundle.Stacks[0].Hooks.PreDump = []config.HookStep{{Command: []string{"fail-stage"}}}
	runner.failMatch = "fail-stage"
	if err := orch.backupSingleStack(ctx, io.Discard, &bundle.Global, reverseProxyStack, &bundle.Stacks[0], true); err == nil || !strings.Contains(err.Error(), "run pre_dump hooks") {
		t.Fatalf("expected stage error, got %v", err)
	}
	runner.failMatch = ""
	bundle.Stacks[0].Hooks.PreDump = nil

	origTZ := bundle.Global.Timezone
	bundle.Global.Timezone = config.TimezoneUTC
	fixedTime := time.Date(2026, 11, 16, 15, 0, 0, 0, time.UTC)
	orch.Now = func() time.Time { return fixedTime }
	_, stamp := resolveBackupTime(fixedTime, bundle.Global.Timezone)
	conflictTar := filepath.Join(bundle.Global.BackupRoot, stackName, fmt.Sprintf("%s_%s.tar", stackName, stamp))
	if err := os.MkdirAll(conflictTar, 0o700); err != nil {
		t.Fatalf("mkdir conflict dir: %v", err)
	}
	if err := orch.backupSingleStack(ctx, io.Discard, &bundle.Global, reverseProxyStack, &bundle.Stacks[0], true); err == nil {
		t.Fatal("expected AssembleContainer error")
	}
	if err := os.RemoveAll(conflictTar); err != nil {
		t.Fatalf("remove conflict dir: %v", err)
	}
	orch.Now = origNow
	bundle.Global.Timezone = origTZ

	bundle.Stacks[0].Retention.LocalCount = 0
	if err := orch.backupSingleStack(ctx, io.Discard, &bundle.Global, reverseProxyStack, &bundle.Stacks[0], true); err == nil || !strings.Contains(err.Error(), "prune local backups") {
		t.Fatalf("expected prune local backups error, got %v", err)
	}
}

func TestBackupSingleStackMkdirTempError(t *testing.T) {
	origRootMkdir := rootMkdir
	rootMkdir = mockFailingRootMkdir
	t.Cleanup(func() {
		rootMkdir = origRootMkdir
	})

	root := t.TempDir()
	stackName := "app-stage-err"
	bundle := buildTestBundle(t, root, stackName)
	pPath, gPath := writeFakeAccounts(t, root, stackName)
	runner := &fakeOrchRunner{snapMount: bundle.Global.LVM.MountPoint, stackName: stackName}
	orch := newTestOrchestrator(runner, pPath, gPath, nil)

	err := orch.backupSingleStack(context.Background(), io.Discard, &bundle.Global, bundle.ReverseProxyStack(), &bundle.Stacks[0], true)
	if err == nil || !strings.Contains(err.Error(), "create staging directory") {
		t.Fatalf("expected create staging directory error, got %v", err)
	}
}

func TestStageStackBackupStepsAndErrors(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	stackName := "app-stage"
	bundle := buildTestBundle(t, root, stackName)
	pPath, gPath := writeFakeAccounts(t, root, stackName)
	runner := &fakeOrchRunner{
		snapMount: bundle.Global.LVM.MountPoint,
		stackName: stackName,
	}
	orch := newTestOrchestrator(runner, pPath, gPath, nil)
	stack := &bundle.Stacks[0]
	stagingDir := filepath.Join(root, "staging")
	if err := os.MkdirAll(stagingDir, 0o750); err != nil {
		t.Fatalf("mkdir staging: %v", err)
	}
	now := time.Now()
	stamp := "2026-11-16_15-00-00"

	reverseProxyStack := bundle.ReverseProxyStack()
	cases := []struct {
		setup   func()
		wantErr string
	}{
		{wantErr: "pre_dump hooks", setup: func() {
			stack.Hooks.PreDump = []config.HookStep{{Command: []string{"fail"}}}
			runner.failMatch = "fail"
		}},
		{wantErr: "dump database", setup: func() { stack.Hooks.PreDump = nil; runner.failMatch = "pg_dump" }},
		{wantErr: "pre_snapshot hooks", setup: func() {
			runner.failMatch = "fail-snap"
			stack.Hooks.PreSnapshot = []config.HookStep{{Command: []string{"fail-snap"}}}
		}},
		{wantErr: "create snapshot", setup: func() { stack.Hooks.PreSnapshot = nil; runner.failMatch = "--snapshot" }},
		{wantErr: "archive host_files", setup: func() { runner.failMatch = "tar -cpf -" }},
		{wantErr: "stage reverse-proxy assets", setup: func() {
			runner.failMatch = ""
			reverseProxyStack.ReverseProxyProvider.DomainsDir = "missing/domains"
		}},
	}
	maxUncompressed := int64(1 << 30)
	for _, tc := range cases {
		tc.setup()
		if _, err := orch.stageStackBackup(ctx, io.Discard, maxUncompressed, reverseProxyStack, stack, stagingDir, now, stamp); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
		}
	}

	reverseProxyStack.ReverseProxyProvider.DomainsDir = "data/conf.d/domains"
	hostSymlinkDir := filepath.Join(root, "host_dir_warn")
	if err := os.MkdirAll(hostSymlinkDir, 0o750); err != nil {
		t.Fatalf("mkdir host_dir_warn: %v", err)
	}
	if err := os.WriteFile(filepath.Join(hostSymlinkDir, "real.conf"), []byte("ok"), 0o600); err != nil {
		t.Fatalf("write real.conf: %v", err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(hostSymlinkDir, "skip_sym")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	stack.HostFiles = []config.HostFileConfig{{Path: filepath.Join(root, "missing_host_file"), Owner: "app:app", FileMode: "0600", Optional: true}}
	manifest, err := orch.stageStackBackup(ctx, io.Discard, maxUncompressed, reverseProxyStack, stack, stagingDir, now, stamp)
	if err != nil {
		t.Fatalf("stageStackBackup with missing host file failed: %v", err)
	}
	if manifest.HostFilesArchive != "" {
		t.Fatalf("expected empty HostFilesArchive when no host files present, got %q", manifest.HostFilesArchive)
	}

	var hostWarnBuf bytes.Buffer
	baseHostWarnRunner := &fakeOrchRunner{
		snapMount: bundle.Global.LVM.MountPoint,
		stackName: stackName,
	}
	hostWarnOrch := newTestOrchestrator(baseHostWarnRunner, pPath, gPath, nil)
	hostWarnOrch.Archive = archive.NewEngine(&hostWarnArchiveRunner{
		fallback: baseHostWarnRunner,
		hostDir:  hostSymlinkDir,
	})
	stack.HostFiles = []config.HostFileConfig{{Path: filepath.Join(hostSymlinkDir, "real.conf"), Owner: "app:app", FileMode: "0600"}}
	if _, warnErr := hostWarnOrch.stageStackBackup(ctx, &hostWarnBuf, maxUncompressed, reverseProxyStack, stack, stagingDir, now, stamp); warnErr != nil {
		t.Fatalf("stageStackBackup with host symlink warning failed: %v", warnErr)
	}
	if !strings.Contains(hostWarnBuf.String(), "[backup-warn]") {
		t.Fatalf("expected [backup-warn] for host_files symlink skip, got %q", hostWarnBuf.String())
	}
}

type hostWarnArchiveRunner struct {
	fallback *fakeOrchRunner
	hostDir  string
}

func (r *hostWarnArchiveRunner) Run(ctx context.Context, spec *cmdexec.Spec) error {
	if spec.Name == cmdexec.BinTar && spec.Stdout != nil && slices.Contains(spec.Args, "/") {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		if err := tw.WriteHeader(&tar.Header{
			Name:     strings.TrimPrefix(filepath.Join(r.hostDir, "skip_sym"), "/"),
			Typeflag: tar.TypeSymlink,
			Linkname: "/etc/group",
		}); err != nil {
			return err
		}
		if err := tw.Close(); err != nil {
			return err
		}
		_, err := spec.Stdout.Write(buf.Bytes())
		return err
	}
	return r.fallback.Run(ctx, spec)
}

func (r *hostWarnArchiveRunner) Output(ctx context.Context, spec *cmdexec.Spec) ([]byte, error) {
	return r.fallback.Output(ctx, spec)
}

func TestBackupVerifiesSnapshotOrigin(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	stackName := "app-origin"
	bundle := buildTestBundle(t, root, stackName)
	pPath, gPath := writeFakeAccounts(t, root, stackName)
	runner := &fakeOrchRunner{
		snapMount: bundle.Global.LVM.MountPoint,
		stackName: stackName,
	}
	orch := newTestOrchestrator(runner, pPath, gPath, nil)
	stack := bundle.Stacks[0]
	filesOut := filepath.Join(root, "origin-files.tar.zst")

	var gotLive, gotSnapshot string
	orch.LVM.VerifyOriginFn = func(liveDir, snapshotDir string) error {
		gotLive, gotSnapshot = liveDir, snapshotDir
		return nil
	}
	uncompressed, err := orch.snapshotAndArchiveFiles(ctx, io.Discard, &stack, int64(1<<30), filesOut)
	if err != nil {
		t.Fatalf("snapshotAndArchiveFiles with a matching origin: %v", err)
	}
	if uncompressed <= 0 {
		t.Fatalf("expected a non-empty archive, got %d uncompressed bytes", uncompressed)
	}
	wantSnapshot := filepath.Join(bundle.Global.LVM.MountPoint, stackName)
	if gotLive != stack.StackDir || gotSnapshot != wantSnapshot {
		t.Fatalf("expected live %q and snapshot %q, got %q and %q", stack.StackDir, wantSnapshot, gotLive, gotSnapshot)
	}

	assertSnapshotCleanedUp(t, runner.calls)

	orch.LVM.VerifyOriginFn = mockDifferingOrigin
	callsBefore := len(runner.calls)
	if _, err := orch.snapshotAndArchiveFiles(ctx, io.Discard, &stack, int64(1<<30), filesOut); err == nil || !strings.Contains(err.Error(), "verify snapshot origin") {
		t.Fatalf("expected a differing origin to stop the backup, got %v", err)
	}
	assertSnapshotCleanedUp(t, runner.calls[callsBefore:])
}

func TestBackupRunsPostSnapshotHooksBeforeOriginCheck(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	stackName := "app-hook-order"
	bundle := buildTestBundle(t, root, stackName)
	pPath, gPath := writeFakeAccounts(t, root, stackName)
	runner := &fakeOrchRunner{
		snapMount: bundle.Global.LVM.MountPoint,
		stackName: stackName,
	}
	orch := newTestOrchestrator(runner, pPath, gPath, nil)
	stack := bundle.Stacks[0]
	checkpoint := filepath.Join(stack.StackDir, "backup_checkpoint")
	stack.Hooks.PostSnapshot = []config.HookStep{{Action: "remove_path", Path: checkpoint}}
	filesOut := filepath.Join(root, "hook-order-files.tar.zst")

	t.Run("matching origin", func(t *testing.T) {
		if err := os.MkdirAll(checkpoint, 0o750); err != nil {
			t.Fatalf("mkdir checkpoint: %v", err)
		}
		orch.LVM.VerifyOriginFn = func(_, _ string) error {
			assertPathAbsent(t, checkpoint)
			return nil
		}
		if _, err := orch.snapshotAndArchiveFiles(ctx, io.Discard, &stack, int64(1<<30), filesOut); err != nil {
			t.Fatalf("snapshotAndArchiveFiles with a matching origin: %v", err)
		}
	})

	t.Run("differing origin", func(t *testing.T) {
		if err := os.MkdirAll(checkpoint, 0o750); err != nil {
			t.Fatalf("mkdir checkpoint: %v", err)
		}
		orch.LVM.VerifyOriginFn = mockDifferingOrigin
		callsBefore := len(runner.calls)
		if _, err := orch.snapshotAndArchiveFiles(ctx, io.Discard, &stack, int64(1<<30), filesOut); err == nil || !strings.Contains(err.Error(), "verify snapshot origin") {
			t.Fatalf("expected a differing origin to stop the backup, got %v", err)
		}
		assertPathAbsent(t, checkpoint)
		assertSnapshotCleanedUp(t, runner.calls[callsBefore:])
	})
}

func TestDumpAllDatabasesAndSnapshotDetails(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	stackName := "app-details"
	bundle := buildTestBundle(t, root, stackName)
	pPath, gPath := writeFakeAccounts(t, root, stackName)
	runner := &fakeOrchRunner{
		snapMount: bundle.Global.LVM.MountPoint,
		stackName: stackName,
	}
	orch := newTestOrchestrator(runner, pPath, gPath, nil)
	stack := &bundle.Stacks[0]

	stack.Databases = nil
	dbs, err := orch.dumpAllDatabases(ctx, stack, root, "stamp", int64(1<<30))
	if err != nil || dbs != nil {
		t.Fatalf("expected nil dbs on empty databases: %v, %v", dbs, err)
	}

	filesOut := filepath.Join(root, "files.tar.zst")
	cases := []struct {
		setup   func()
		wantErr string
	}{
		{wantErr: "cleanup snapshot", setup: func() {
			created := false
			runner.onRun = func(spec *cmdexec.Spec) error {
				if spec.Name == "lvcreate" {
					created = true
				}
				if created && spec.Name == "lvremove" {
					return errors.New("simulated cleanup fail")
				}
				return nil
			}
		}},
		{wantErr: "post_snapshot hooks", setup: func() {
			runner.onRun = nil
			runner.failMatch = "fail-post"
			stack.Hooks.PostSnapshot = []config.HookStep{{Command: []string{"fail-post"}}}
		}},
		{wantErr: "archive snapshot files", setup: func() {
			runner.onRun = nil
			stack.Hooks.PostSnapshot = nil
			runner.failMatch = "--wildcards"
		}},
	}
	for _, tc := range cases {
		tc.setup()
		if _, err := orch.snapshotAndArchiveFiles(ctx, io.Discard, stack, int64(1<<30), filesOut); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
		}
	}

	allDests := []config.DestinationConfig{
		{Name: "dest-included", Type: "local-store"},
		{Name: "dest-skipped", Type: "remote-store"},
	}
	stack.Destinations = []string{"dest-included"}
	summary := formatStackDestinations(allDests, stack)
	if !strings.Contains(summary, "dest-included") || strings.Contains(summary, "dest-skipped") {
		t.Fatalf("expected formatStackDestinations to skip untargeted destinations, got %q", summary)
	}
}

func TestBackupSnapshotSanitizerWarnings(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	stackName := "app-warn"
	bundle := buildTestBundle(t, root, stackName)
	pPath, gPath := writeFakeAccounts(t, root, stackName)
	stack := &bundle.Stacks[0]
	filesOut := filepath.Join(root, "warn-files.tar.zst")

	poisonedTar, err := makeWarnOrchTarBytes()
	if err != nil {
		t.Fatalf("build tar with non-restorable entry: %v", err)
	}

	var warnBuf bytes.Buffer
	baseRunner := &fakeOrchRunner{
		snapMount: bundle.Global.LVM.MountPoint,
		stackName: stackName,
	}
	warnOrch := newTestOrchestrator(baseRunner, pPath, gPath, nil)
	warnOrch.Archive = archive.NewEngine(&cannedTarRunner{
		fallback: baseRunner,
		payload:  poisonedTar,
	})
	if err := warnOrch.LVM.CreateSnapshot(ctx, &stack.LVM); err != nil {
		t.Fatalf("CreateSnapshot: %v", err)
	}
	if _, err := warnOrch.snapshotAndArchiveFiles(ctx, &warnBuf, stack, int64(1<<30), filesOut); err != nil {
		t.Fatalf("snapshotAndArchiveFiles with warnings failed: %v", err)
	}
	if !strings.Contains(warnBuf.String(), "[backup-warn] stack="+stackName) {
		t.Fatalf("expected [backup-warn] log in output, got:\n%s", warnBuf.String())
	}
}

type cannedTarRunner struct {
	fallback *fakeOrchRunner
	payload  []byte
}

func (r *cannedTarRunner) Run(ctx context.Context, spec *cmdexec.Spec) error {
	if spec.Name == cmdexec.BinTar && spec.Stdout != nil {
		_, err := spec.Stdout.Write(r.payload)
		return err
	}
	return r.fallback.Run(ctx, spec)
}

func (r *cannedTarRunner) Output(ctx context.Context, spec *cmdexec.Spec) ([]byte, error) {
	return r.fallback.Output(ctx, spec)
}

func makeWarnOrchTarBytes() ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	content := []byte("ok\n")
	if err := tw.WriteHeader(&tar.Header{
		Name:     "warn-app.txt",
		Mode:     0o600,
		Typeflag: tar.TypeReg,
		Size:     int64(len(content)),
	}); err != nil {
		return nil, err
	}
	if _, err := tw.Write(content); err != nil {
		return nil, err
	}
	if err := tw.WriteHeader(&tar.Header{
		Name:     "runtime.pipe",
		Mode:     0o600,
		Typeflag: tar.TypeFifo,
	}); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func TestBackupSingleStackPrunesStalePartsBeforeFreeSpace(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	stackName := "app-part-prune"
	pPath, gPath := writeFakeAccounts(t, root, stackName)
	bundle := buildTestBundle(t, root, stackName)
	runner := &fakeOrchRunner{
		snapMount: bundle.Global.LVM.MountPoint,
		stackName: stackName,
	}
	orch := newTestOrchestrator(runner, pPath, gPath, nil)

	localStackDir := filepath.Join(bundle.Global.BackupRoot, stackName)
	if err := os.MkdirAll(localStackDir, 0o700); err != nil {
		t.Fatalf("mkdir localStackDir: %v", err)
	}
	stalePart := filepath.Join(localStackDir, ".bro-stale1234.part")
	if err := os.WriteFile(stalePart, []byte("stale-partial-archive"), 0o600); err != nil {
		t.Fatalf("write stale part: %v", err)
	}

	checkedFreeSpace := false
	orch.LVM.AvailBytesFn = func(_ string) (uint64, error) {
		checkedFreeSpace = true
		if _, err := os.Stat(stalePart); !errors.Is(err, os.ErrNotExist) {
			return 0, errors.New("stale part still present during CheckFreeSpace")
		}
		return 100 << 30, nil
	}

	if err := orch.backupSingleStack(ctx, io.Discard, &bundle.Global, bundle.ReverseProxyStack(), &bundle.Stacks[0], true); err != nil {
		t.Fatalf("backupSingleStack failed: %v", err)
	}
	if !checkedFreeSpace {
		t.Fatal("expected CheckFreeSpace to run")
	}

	readOnlyPerm := os.FileMode(0o500)
	writablePerm := os.FileMode(0o700)
	roRoot := t.TempDir()
	roBundle := buildTestBundle(t, roRoot, stackName)
	roStackDir := filepath.Join(roBundle.Global.BackupRoot, stackName)
	if err := os.MkdirAll(roStackDir, writablePerm); err != nil {
		t.Fatalf("mkdir roStackDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(roStackDir, ".bro-stuck.part"), []byte("stuck"), 0o600); err != nil {
		t.Fatalf("write stuck part: %v", err)
	}
	if err := os.Chmod(roStackDir, readOnlyPerm); err != nil {
		t.Fatalf("chmod 0500: %v", err)
	}
	t.Cleanup(func() {
		if cErr := os.Chmod(roStackDir, writablePerm); cErr != nil {
			t.Errorf("cleanup chmod: %v", cErr)
		}
	})

	roOrch := newTestOrchestrator(runner, pPath, gPath, nil)
	if err := roOrch.backupSingleStack(ctx, io.Discard, &roBundle.Global, roBundle.ReverseProxyStack(), &roBundle.Stacks[0], true); err == nil || !strings.Contains(err.Error(), "prune stale partial archives") {
		t.Fatalf("expected prune stale partial archives error, got %v", err)
	}
}

func appendSecondTestStack(t *testing.T, root string, bundle *config.Bundle, name string, uid uint32) {
	t.Helper()
	secondDir := filepath.Join(root, "home", name)
	if err := os.MkdirAll(secondDir, 0o750); err != nil {
		t.Fatalf("mkdir secondDir: %v", err)
	}
	secondCompose := filepath.Join(secondDir, "docker-compose.yaml")
	if err := os.WriteFile(secondCompose, []byte("services: {}\n"), 0o600); err != nil {
		t.Fatalf("write secondCompose: %v", err)
	}
	secondStack := bundle.Stacks[0]
	secondStack.Name = name
	secondStack.StackDir = secondDir
	secondStack.ComposeFile = secondCompose
	secondStack.User = config.UserConfig{Name: name, UID: uid, GID: uid}
	secondStack.HostFiles = nil
	secondStack.DAC = nil
	secondStack.Databases = nil
	secondStack.ReverseProxy = config.StackReverseProxyConfig{}
	secondStack.RestoreSteps = nil
	bundle.Stacks = append(bundle.Stacks, secondStack)
}

func TestBackupPrunesAllStalePartsUpFront(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	pPath, gPath := writeFakeAccounts(t, root, "app-first")
	bundle := buildTestBundle(t, root, "app-first")
	secondName := "app-second-upfront"
	appendSecondTestStack(t, root, &bundle, secondName, 1011)

	staleSecond := filepath.Join(bundle.Global.BackupRoot, secondName, ".bro-second.part")
	staleSelf := filepath.Join(bundle.Global.BackupRoot, config.ReservedSelfBackupName, ".bro-self.part")
	for _, p := range []string{staleSecond, staleSelf} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatalf("mkdir %q: %v", filepath.Dir(p), err)
		}
		if err := os.WriteFile(p, []byte("stale"), 0o600); err != nil {
			t.Fatalf("write %q: %v", p, err)
		}
	}

	runner := &fakeOrchRunner{
		snapMount: bundle.Global.LVM.MountPoint,
		stackName: "app-first",
		onRun: func(spec *cmdexec.Spec) error {
			if spec.Name == cmdexec.BinLVCreate {
				return os.MkdirAll(filepath.Join(bundle.Global.LVM.MountPoint, secondName), 0o750)
			}
			return nil
		},
	}
	orch := newTestOrchestrator(runner, pPath, gPath, nil)
	availChecks := 0
	orch.LVM.AvailBytesFn = func(_ string) (uint64, error) {
		availChecks++
		if availChecks == 1 {
			for _, p := range []string{staleSecond, staleSelf} {
				if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
					return 0, errors.New("stale part still present on first CheckFreeSpace: " + p)
				}
			}
		}
		return 100 << 30, nil
	}

	if err := orch.Backup(ctx, mustValidateBundle(t, &bundle), &BackupOptions{Out: io.Discard, NoSync: true}); err != nil {
		t.Fatalf("Backup failed: %v", err)
	}
	if availChecks == 0 {
		t.Fatal("expected CheckFreeSpace to run")
	}
}

func TestBackupLocatesStackInsideSnapshotByStackName(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	stackName := "app-snap-source"
	bundle := buildTestBundle(t, root, stackName)
	pPath, gPath := writeFakeAccounts(t, root, stackName)

	bundle.Stacks[0].StackDir = filepath.Join(root, "home", "legacy-location")

	runner := &fakeOrchRunner{snapMount: bundle.Global.LVM.MountPoint, stackName: stackName}
	orch := newTestOrchestrator(runner, pPath, gPath, nil)

	if err := orch.Backup(ctx, mustValidateBundle(t, &bundle), &BackupOptions{Out: io.Discard, NoSync: true}); err != nil {
		t.Fatalf("Backup failed: %v", err)
	}

	wantSource := filepath.Join(bundle.Global.LVM.MountPoint, stackName)
	wantInfo, err := os.Stat(wantSource)
	if err != nil {
		t.Fatalf("stat snapshot stack directory: %v", err)
	}
	sourceCalls := 0
	for _, call := range runner.calls {
		if call.name == cmdexec.BinTar && slices.Contains(call.args, cmdexec.ChildDirPath) && call.dirInfo != nil && os.SameFile(call.dirInfo, wantInfo) {
			sourceCalls++
		}
	}
	if sourceCalls != 1 {
		t.Fatalf("expected exactly one tar call reading %q from the snapshot by descriptor, got %d in %+v", wantSource, sourceCalls, runner.calls)
	}
}

func TestBackupPruneWarnDoesNotBlockHealthyStack(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	pPath, gPath := writeFakeAccounts(t, root, "app-first")
	bundle := buildTestBundle(t, root, "app-first")
	secondName := "app-second-healthy"
	appendSecondTestStack(t, root, &bundle, secondName, 1011)

	readOnlyPerm := os.FileMode(0o500)
	writablePerm := os.FileMode(0o700)
	for _, dirName := range []string{"app-first", config.ReservedSelfBackupName} {
		lockedDir := filepath.Join(bundle.Global.BackupRoot, dirName)
		if err := os.MkdirAll(lockedDir, writablePerm); err != nil {
			t.Fatalf("mkdir %q: %v", lockedDir, err)
		}
		if err := os.WriteFile(filepath.Join(lockedDir, ".bro-stuck.part"), []byte("stuck"), 0o600); err != nil {
			t.Fatalf("write stuck part in %q: %v", lockedDir, err)
		}
		if err := os.Chmod(lockedDir, readOnlyPerm); err != nil {
			t.Fatalf("chmod 0500 %q: %v", lockedDir, err)
		}
		dirCopy := lockedDir
		t.Cleanup(func() {
			if cErr := os.Chmod(dirCopy, writablePerm); cErr != nil {
				t.Errorf("cleanup chmod %q: %v", dirCopy, cErr)
			}
		})
	}

	runner := &fakeOrchRunner{
		snapMount: bundle.Global.LVM.MountPoint,
		stackName: secondName,
	}
	orch := newTestOrchestrator(runner, pPath, gPath, nil)

	var outBuf bytes.Buffer
	err := orch.Backup(ctx, mustValidateBundle(t, &bundle), &BackupOptions{Out: &outBuf, NoSync: true})
	if err == nil {
		t.Fatal("expected Backup error from locked stack and selfbackup directories")
	}
	outStr := outBuf.String()
	assertContainsAll(t, outStr, []string{
		"[backup-warn] stack=app-first prune_stale_parts_err=",
		"[backup-warn] stack=" + config.ReservedSelfBackupName + " prune_stale_parts_err=",
	})
	secondArchive := filepath.Join(bundle.Global.BackupRoot, secondName, secondName+"_2026-11-16_15-00-00.tar")
	if _, statErr := os.Stat(secondArchive); statErr != nil {
		t.Fatalf("expected healthy second stack archive created despite first stack warning: %v", statErr)
	}
}
